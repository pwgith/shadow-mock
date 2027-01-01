package app_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/pwgith/shadow-mock/internal/auth"
	"github.com/pwgith/shadow-mock/internal/auth/authtest"
	"github.com/pwgith/shadow-mock/internal/clock"
	"github.com/pwgith/shadow-mock/internal/config"
	"github.com/pwgith/shadow-mock/internal/ids"
	"github.com/pwgith/shadow-mock/internal/store/postgres/pgtest"
)

// TestTheSuitesSharedLimits runs the engine on Postgres counting against the platform's allowances: what it serves
// is counted for the org and for the team whose set served it, and refused at the limits (SP-C, SP-D.5).
func TestTheSuitesSharedLimits(t *testing.T) {
	t.Parallel()
	db := pgtest.Connect(t)
	db.SuiteCounting(t)
	ctx := t.Context()
	exec := func(sql string, args ...any) {
		t.Helper()
		if err := db.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	org, team, handle := ids.NewUUID(), ids.NewUUID(), "t"+strings.ReplaceAll(ids.NewUUID(), "-", "")[:10]
	// The org's own monthly cap gives way to the shared count.
	exec("INSERT INTO engine.orgs (id, handle, monthly_request_cap) VALUES ($1, $2, 1)", org, handle)
	t.Cleanup(func() {
		bg := context.WithoutCancel(ctx)
		for _, table := range []string{"mappings", "api_keys", "audit_log", "usage"} {
			_ = db.Exec(bg, "DELETE FROM engine."+table+" WHERE org_id = $1", org)
		}
		_ = db.Exec(bg, "DELETE FROM engine.orgs WHERE id = $1", org)
	})
	exec("INSERT INTO saas.orgs (id, billing_day) VALUES ($1, 1)", org)
	exec("INSERT INTO saas.teams (id, org_id) VALUES ($1, $2)", team, org)
	exec(`INSERT INTO saas.entitlements (org_id, document) VALUES ($1,
		'{"allowances":{"requests":1000,"emails":0,"transferBytes":100000,"storedBytes":1000,"sessions":1}}')`, org)
	// The team may make two calls a month.
	exec(`INSERT INTO saas.usage_limits (org_id, app_id, team_id, scope, measure, percent)
		SELECT $1, id, $2, 'team', 'requests', 1 FROM saas.apps WHERE key = 'shadowmock'`, org, team)
	exec("UPDATE saas.entitlements SET document = jsonb_set(document, '{allowances,requests}', '200') WHERE org_id = $1", org)
	key := authtest.RandomKey()
	hash := auth.HashKey(key)
	exec("INSERT INTO engine.api_keys (hash, org_id, label, scopes) VALUES ($1, $2, 'ci', '{sessions,read}')", hash[:], org)
	mapping := `{"id":"00000000-0000-0000-0000-000000000001","request":{"method":"GET","url":"/hello"},"response":{"status":200,"body":"hello"}}`
	exec("INSERT INTO engine.mappings (org_id, id, body, team_id) VALUES ($1, '00000000-0000-0000-0000-000000000001', $2, $3)", org, mapping, team)

	clk := clock.Real{}
	issuer := authtest.NewIssuer("management-app", "https://shadowmock.example", "mocks-test", clk)
	m := newManagedWith(t, clk, issuer, func(c *config.Config) {
		c.Storage.Global.Driver = "postgres"
		c.Storage.Postgres = config.Postgres{DSNEnv: pgtest.DSNVar, DSN: db.DSN, Migrate: true, SharedUsage: config.SharedUsage{App: "shadowmock", URL: "https://saas.test/usage"}}
		c.Storage.Blobs.Driver = "memory"
	})
	base := "/" + handle

	for range 2 {
		if code, body, _ := m.do("GET", base+"/hello", "", ""); code != 200 {
			t.Fatalf("GET /hello = %d %s", code, body)
		}
	}
	code, body, header := m.do("GET", base+"/hello", "", "")
	if code != 429 || errorOf(body) != "team_limit" || header.Get("Retry-After") == "" {
		t.Fatalf("third call for the team = %d %s", code, body)
	}
	// A call nothing matches counts for no team, so the org still serves it.
	if code, _, _ = m.do("GET", base+"/nothing", "", ""); code != 404 {
		t.Fatalf("unmatched = %d", code)
	}

	// One shadow mock is the allowance.
	create := `{}`
	if code, body, _ = m.do("POST", base+"/__admin/sessions/url-based", key, create); code != 201 {
		t.Fatalf("first shadow mock = %d %s", code, body)
	}
	if code, body, _ = m.do("POST", base+"/__admin/sessions/url-based", key, create); code != 429 || errorOf(body) != "org_allowance" {
		t.Fatalf("second shadow mock = %d %s", code, body)
	}

	// Closing the engine sends what was counted: two calls for the team, one for nobody, and the bytes.
	if err := m.app.Close(); err != nil {
		t.Fatal(err)
	}
	var calls, teamCalls, sent int64
	deadline := time.Now().Add(5 * time.Second)
	for calls < 3 && time.Now().Before(deadline) {
		if err := db.QueryRow(ctx, `SELECT coalesce(sum(quantity) FILTER (WHERE meter = 'requests'), 0),
				coalesce(sum(quantity) FILTER (WHERE meter = 'requests' AND team_id = $2), 0),
				coalesce(sum(quantity) FILTER (WHERE meter = 'transfer_bytes'), 0)
			FROM metering.period_totals WHERE org_id = $1`, org, team).Scan(&calls, &teamCalls, &sent); err != nil {
			t.Fatal(err)
		}
	}
	if calls != 3 || teamCalls != 2 || sent < 10 {
		t.Errorf("counted %d calls, %d for the team, %d bytes", calls, teamCalls, sent)
	}
}
