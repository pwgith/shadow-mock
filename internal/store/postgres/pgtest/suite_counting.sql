-- A stand-in for the suite's shared counting, for the engine's tests only: the two functions and what they read.
-- The functions and the metering tables are copied from the platform's SaaS migration 0031_usage_counting.sql; the
-- saas tables hold only the columns the functions use. Update this file when that migration changes.
-- Packages are tested at the same time, so only one of them creates this at once.
select pg_advisory_xact_lock(7212027);
create schema if not exists saas;
create schema if not exists metering;
create schema if not exists access;
create table if not exists saas.orgs (id uuid primary key, billing_day integer not null);
create table if not exists saas.teams (id uuid primary key, org_id uuid not null);
create table if not exists saas.apps (id uuid primary key, key text not null unique);
create table if not exists saas.entitlements (org_id uuid primary key, document jsonb not null);
create table if not exists saas.usage_limits (
  org_id uuid not null, app_id uuid not null, team_id uuid, scope text not null, measure text not null,
  percent integer, id uuid default gen_random_uuid() primary key);
insert into saas.apps values (gen_random_uuid(), 'shadowmock'), (gen_random_uuid(), 'test-data-cache')
  on conflict (key) do nothing;

create table if not exists metering.usage_hours (
  org_id uuid not null,
  app_id uuid not null,
  team_id uuid,
  credential_id uuid,
  meter text not null,
  hour timestamptz not null,
  quantity bigint not null,
  constraint uq_usage_hours unique nulls not distinct (org_id, app_id, team_id, credential_id, meter, hour),
  constraint ck_usage_hours check (date_trunc('hour', hour) = hour and quantity >= 0)
);
create index if not exists ix_usage_hours_org_time on metering.usage_hours (org_id, hour);

create table if not exists metering.period_totals (
  org_id uuid not null,
  app_id uuid not null,
  team_id uuid,
  meter text not null,
  period_start date not null,
  quantity bigint not null,
  constraint uq_period_totals unique nulls not distinct (org_id, period_start, meter, app_id, team_id),
  constraint ck_period_totals check (meter in ('requests', 'emails', 'transfer_bytes') and quantity >= 0)
);

create table if not exists metering.levels (
  org_id uuid not null,
  app_id uuid not null,
  team_id uuid,
  meter text not null,
  quantity bigint not null,
  reported_at timestamptz not null,
  constraint uq_levels unique nulls not distinct (org_id, meter, app_id, team_id),
  constraint ck_levels check (meter in ('stored_bytes', 'sessions') and quantity >= 0)
);

create table if not exists metering.count_batches (
  batch_id uuid primary key,
  received_at timestamptz not null
);

create table if not exists metering.limit_notices (
  org_id uuid not null,
  app_id uuid,
  team_id uuid,
  meter text not null,
  period_start date not null,
  level smallint not null,
  created_at timestamptz not null,
  sent_at timestamptz,
  constraint uq_limit_notices unique nulls not distinct (org_id, period_start, meter, app_id, team_id, level),
  constraint ck_limit_notices_level check (level in (80, 100))
);
create index if not exists ix_limit_notices_unsent on metering.limit_notices (created_at) where sent_at is null;

create or replace function metering.period_start(p_day integer, p_now timestamptz) returns date language sql immutable as $$
  with t as (select (p_now at time zone 'utc')::date as today),
  m as (select today, date_trunc('month', today)::date as this_month,
          (date_trunc('month', today) - interval '1 month')::date as last_month from t),
  a as (select today,
          this_month + least(p_day, extract(day from this_month + interval '1 month - 1 day')::integer) - 1 as here,
          last_month + least(p_day, extract(day from this_month - 1)::integer) - 1 as before from m)
  select case when here <= today then here else before end from a
$$;

-- Every limit that applies to this org in this app: the org's, the app's, and each team's.
-- team_id null is the whole org or app. Rows with no cap are left out. The entitlement document names
-- its allowances as the SaaS app's code does; here they become meter names. resets_at is when a monthly
-- meter starts again, and null for what is held rather than used up.
create or replace function access.limit_state(p_org uuid, p_app text, p_now timestamptz)
returns table (org_id uuid, scope text, team_id uuid, meter text, used bigint, cap bigint, resets_at timestamptz)
language sql security definer set search_path = access, saas, metering, pg_temp as $$
  with o as (
    select o.id, o.billing_day, metering.period_start(o.billing_day, p_now) as start,
           e.document->'allowances' as allowances, (select a.id from saas.apps a where a.key = p_app) as app
      from saas.orgs o join saas.entitlements e on e.org_id = o.id where o.id = p_org),
  following as (
    select (date_trunc('month', o.start::timestamp) + interval '1 month') as month, o.billing_day from o),
  reset as (
    select ((f.month::date + least(f.billing_day, extract(day from f.month + interval '1 month - 1 day')::integer) - 1)
             ::timestamp at time zone 'utc') as next_start
      from following f),
  meters as (
    select case m.key when 'transferBytes' then 'transfer_bytes' when 'storedBytes' then 'stored_bytes'
                      else m.key end as meter,
           m.value::bigint as allowance
      from o, jsonb_each_text(o.allowances) m),
  used as (
    select p.app_id, p.team_id, p.meter, p.quantity from metering.period_totals p, o
      where p.org_id = o.id and p.period_start = o.start
    union all
    select l.app_id, l.team_id, l.meter, l.quantity from metering.levels l, o where l.org_id = o.id)
  select o.id, 'org', null::uuid, m.meter,
         coalesce((select sum(u.quantity) from used u where u.meter = m.meter), 0)::bigint, m.allowance,
         case when m.meter in ('requests', 'emails', 'transfer_bytes') then r.next_start end
    from o, meters m, reset r
  union all
  select o.id, 'app', null::uuid, m.meter,
         coalesce((select sum(u.quantity) from used u where u.meter = m.meter and u.app_id = o.app), 0)::bigint,
         m.allowance * case when l.id is null then 80 else l.percent end / 100,
         case when m.meter in ('requests', 'transfer_bytes') then r.next_start end
    from o cross join reset r join meters m on m.meter in ('requests', 'transfer_bytes', 'stored_bytes')
    left join saas.usage_limits l on l.org_id = o.id and l.app_id = o.app and l.scope = 'app' and l.measure = m.meter
   where l.id is null or l.percent is not null
  union all
  select o.id, 'team', t.id, m.meter,
         coalesce((select sum(u.quantity) from used u where u.meter = m.meter and u.app_id = o.app and u.team_id = t.id), 0)::bigint,
         m.allowance * case when own.id is null then def.percent else own.percent end / 100,
         case when m.meter in ('requests', 'emails', 'transfer_bytes') then r.next_start end
    from o cross join reset r join saas.teams t on t.org_id = o.id cross join meters m
    left join saas.usage_limits own on own.org_id = o.id and own.app_id = o.app and own.scope = 'team'
      and own.team_id = t.id and own.measure = m.meter
    left join saas.usage_limits def on def.org_id = o.id and def.app_id = o.app and def.scope = 'team_default'
      and def.measure = m.meter
   where case when own.id is null then def.percent else own.percent end is not null
$$;

-- p_rows: [{"org","team","credential","meter","quantity"}]. requests, emails and transfer_bytes add up;
-- stored_bytes and sessions replace what this app holds for the team. A batch is counted once.
create or replace function access.count_usage(p_app text, p_batch uuid, p_rows jsonb, p_now timestamptz)
returns table (org_id uuid, scope text, team_id uuid, meter text, used bigint, cap bigint, resets_at timestamptz)
language plpgsql security definer set search_path = access, saas, metering, pg_temp as $$
#variable_conflict use_column
declare app uuid; fresh integer;
begin
  select id into app from saas.apps where key = p_app;
  if app is null then raise exception 'unknown_app'; end if;
  insert into metering.count_batches values (p_batch, p_now) on conflict do nothing;
  get diagnostics fresh = row_count;
  if fresh = 1 then
    insert into metering.usage_hours as h
      select r.org, app, r.team, r.credential, r.meter, date_trunc('hour', p_now), sum(r.quantity)
        from jsonb_to_recordset(p_rows) as r(org uuid, team uuid, credential uuid, meter text, quantity bigint)
       where r.meter in ('requests', 'emails', 'transfer_bytes')
       group by 1, 3, 4, 5
    on conflict (org_id, app_id, team_id, credential_id, meter, hour) do update set quantity = h.quantity + excluded.quantity;
    insert into metering.period_totals as t
      select r.org, app, r.team, r.meter, metering.period_start(o.billing_day, p_now), sum(r.quantity)
        from jsonb_to_recordset(p_rows) as r(org uuid, team uuid, meter text, quantity bigint)
        join saas.orgs o on o.id = r.org
       where r.meter in ('requests', 'emails', 'transfer_bytes')
       group by 1, 3, 4, 5
    on conflict (org_id, period_start, meter, app_id, team_id) do update set quantity = t.quantity + excluded.quantity;
    insert into metering.levels as l
      select r.org, app, r.team, r.meter, max(r.quantity), p_now
        from jsonb_to_recordset(p_rows) as r(org uuid, team uuid, meter text, quantity bigint)
       where r.meter in ('stored_bytes', 'sessions')
       group by 1, 3, 4
    on conflict (org_id, meter, app_id, team_id) do update set quantity = excluded.quantity, reported_at = excluded.reported_at;
  end if;
  return query
    with state as (
      select s.* from (select distinct (r->>'org')::uuid as id from jsonb_array_elements(p_rows) r) orgs
      cross join lateral access.limit_state(orgs.id, p_app, p_now) s),
    noticed as (
      insert into metering.limit_notices (org_id, app_id, team_id, meter, period_start, level, created_at)
        select s.org_id, case when s.scope = 'org' then null else app end, s.team_id, s.meter,
               metering.period_start(o.billing_day, p_now), v.level, p_now
          from state s join saas.orgs o on o.id = s.org_id
          cross join (values (80::smallint), (100::smallint)) as v(level)
         where s.used * 100 >= s.cap * v.level and s.meter <> 'sessions'
      on conflict do nothing)
    select * from state;
end $$;

