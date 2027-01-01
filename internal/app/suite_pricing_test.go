package app_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cucumber/godog"

	"github.com/pwgith/shadow-mock/internal/allowance"
	"github.com/pwgith/shadow-mock/internal/auth"
	"github.com/pwgith/shadow-mock/internal/auth/authtest"
	"github.com/pwgith/shadow-mock/internal/clock"
	"github.com/pwgith/shadow-mock/internal/config"
	"github.com/pwgith/shadow-mock/internal/ids"
	"github.com/pwgith/shadow-mock/internal/store/postgres/pgtest"
	"github.com/pwgith/shadow-mock/internal/tenant"
)

// suiteOrg is one org on the engine, counting against the platform's allowances on Postgres.
type suiteOrg struct {
	m           *managed
	db          *pgtest.DB
	org, team   string
	handle, key string
	status      int
	reason      string
}

const suiteMapping = "00000000-0000-0000-0000-000000000002"

func newSuiteOrg(ctx context.Context, t *testing.T, db *pgtest.DB, sessions, storedBytes int) (*suiteOrg, error) {
	t.Helper()
	s := &suiteOrg{db: db, org: ids.NewUUID(), team: ids.NewUUID(), key: authtest.RandomKey()}
	s.handle = "s" + strings.ReplaceAll(ids.NewUUID(), "-", "")[:10]
	hash := auth.HashKey(s.key)
	mapping := `{"id":"` + suiteMapping + `","request":{"method":"GET","url":"/hello"},"response":{"status":200,"body":"hello"}}`
	document := fmt.Sprintf(`{"allowances":{"requests":1000,"emails":0,"transferBytes":100000,"storedBytes":%d,"sessions":%d}}`, storedBytes, sessions)
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{"INSERT INTO engine.orgs (id, handle) VALUES ($1, $2)", []any{s.org, s.handle}},
		{"INSERT INTO saas.orgs (id, billing_day) VALUES ($1, 1)", []any{s.org}},
		{"INSERT INTO saas.teams (id, org_id) VALUES ($1, $2)", []any{s.team, s.org}},
		{"INSERT INTO saas.entitlements (org_id, document) VALUES ($1, $2)", []any{s.org, document}},
		{"INSERT INTO engine.api_keys (hash, org_id, label, scopes) VALUES ($1, $2, 'ci', '{sessions,read}')", []any{hash[:], s.org}},
		{"INSERT INTO engine.mappings (org_id, id, body, team_id) VALUES ($1, $2, $3, $4)", []any{s.org, suiteMapping, mapping, s.team}},
	} {
		if err := db.Exec(ctx, q.sql, q.args...); err != nil {
			return nil, fmt.Errorf("%s: %w", q.sql, err)
		}
	}
	t.Cleanup(func() {
		bg := context.WithoutCancel(ctx)
		for _, table := range []string{"mappings", "api_keys", "audit_log", "usage"} {
			_ = db.Exec(bg, "DELETE FROM engine."+table+" WHERE org_id = $1", s.org)
		}
		_ = db.Exec(bg, "DELETE FROM engine.orgs WHERE id = $1", s.org)
	})
	return s, nil
}

// start runs the engine, after whatever the scenario set up.
func (s *suiteOrg) start(t *testing.T) {
	t.Helper()
	clk := clock.Real{}
	issuer := authtest.NewIssuer("management-app", "https://shadowmock.example", "mocks-test", clk)
	s.m = newManagedWith(t, clk, issuer, func(c *config.Config) {
		c.Storage.Global.Driver = "postgres"
		c.Storage.Postgres = config.Postgres{DSNEnv: pgtest.DSNVar, DSN: s.db.DSN, Migrate: true, SharedUsage: config.SharedUsage{App: "shadowmock", URL: "https://saas.test/usage"}}
		c.Storage.Blobs.Driver = "memory"
	})
}

func (s *suiteOrg) get(path string) {
	code, body, _ := s.m.do("GET", "/"+s.handle+path, "", "")
	s.status, s.reason = code, errorOf(body)
}

func (s *suiteOrg) open() {
	code, body, _ := s.m.do("POST", "/"+s.handle+"/__admin/sessions/url-based", s.key, `{}`)
	s.status, s.reason = code, errorOf(body)
}

// lateness is a meter that learns of another instance's use only when it reads again.
func lateness(ctx context.Context) error {
	const org = tenant.ID("org-late")
	clk := clock.NewFake(time.Date(2027, 1, 2, 9, 0, 0, 0, time.UTC))
	store := allowance.NewMemory()
	store.AddOrg(org, allowance.OrgPlan{BillingDay: 1, Allowances: map[allowance.Measure]int64{allowance.Requests: 10}})
	meter := &allowance.Meter{Counter: store.Counter("shadowmock", clk), Clock: clk, Logger: slog.New(slog.DiscardHandler)}
	check := func() (*allowance.Limit, error) { return meter.Check(ctx, org, "", allowance.Requests) }
	if l, err := check(); err != nil || l != nil {
		return fmt.Errorf("the first call was not let in: %v %w", l, err)
	}
	other := store.Counter("shadowmock", clk)
	if _, err := other.Count(ctx, ids.NewUUID(), []allowance.Row{{Org: org, Measure: allowance.Requests, Quantity: 10}}); err != nil {
		return err
	}
	clk.Advance(time.Minute)
	if _, err := check(); err != nil {
		return err
	}
	meter.Tick(ctx)
	if l, err := check(); err != nil || l == nil {
		return fmt.Errorf("still served 60 seconds after the allowance was used up: %w", err)
	}
	return nil
}

// checkingTime is the 95th percentile of what checking and counting a call takes.
func checkingTime(ctx context.Context) (time.Duration, error) {
	const org = tenant.ID("org-quick")
	clk := clock.Real{}
	store := allowance.NewMemory()
	store.AddOrg(org, allowance.OrgPlan{BillingDay: 1, Allowances: map[allowance.Measure]int64{allowance.Requests: 1 << 40}})
	meter := &allowance.Meter{Counter: store.Counter("shadowmock", clk), Clock: clk, Logger: slog.New(slog.DiscardHandler)}
	times := make([]time.Duration, 1000)
	for i := range times {
		started := time.Now()
		if _, err := meter.Check(ctx, org, "", allowance.Requests, allowance.TransferBytes); err != nil {
			return 0, err
		}
		meter.Add(org, "", allowance.Requests, 1)
		times[i] = time.Since(started)
	}
	slices.Sort(times)
	return times[len(times)*95/100], nil
}

func expect(got, want int, reason string) error {
	if got != want {
		return fmt.Errorf("answered %d %s, want %d", got, reason, want)
	}
	return nil
}

func suiteSteps(t *testing.T, db *pgtest.DB, sc *godog.ScenarioContext) {
	t.Helper()
	var s *suiteOrg
	set := func(ctx context.Context, sessions, stored int) (err error) {
		s, err = newSuiteOrg(ctx, t, db, sessions, stored)
		return err
	}
	sc.Step(`^Acme on Free has (\d+) live sessions$`, func(ctx context.Context, n int) error {
		if err := set(ctx, n, 1000); err != nil {
			return err
		}
		s.start(t) //nolint:contextcheck // the harness takes the test's context
		for range n {
			s.open() //nolint:contextcheck // the harness takes the test's context
			if s.status != 201 {
				return expect(s.status, 201, s.reason)
			}
		}
		return nil
	})
	sc.Step(`^a third is opened$`, func() { s.open() })
	sc.Step(`^it is refused$`, func() error {
		if s.reason != "org_allowance" {
			return fmt.Errorf("refused as %q", s.reason)
		}
		return expect(s.status, 429, s.reason)
	})
	sc.Step(`^a team limit on Shadow Mock$`, func(ctx context.Context) error {
		if err := set(ctx, 2, 1000); err != nil {
			return err
		}
		// One percent of 200 requests: the team may make two.
		if err := s.db.Exec(ctx, "UPDATE saas.entitlements SET document = jsonb_set(document, '{allowances,requests}', '200') WHERE org_id = $1", s.org); err != nil {
			return err
		}
		if err := s.db.Exec(ctx, `INSERT INTO saas.usage_limits (org_id, app_id, team_id, scope, measure, percent)
			SELECT $1, id, $2, 'team', 'requests', 1 FROM saas.apps WHERE key = 'shadowmock'`, s.org, s.team); err != nil {
			return err
		}
		s.start(t) //nolint:contextcheck // the harness takes the test's context
		return nil
	})
	sc.Step(`^shared mock traffic is served by a set the team owns$`, func() error {
		for range 2 {
			s.get("/hello")
			if s.status != 200 {
				return expect(s.status, 200, s.reason)
			}
		}
		return nil
	})
	sc.Step(`^it counts for the team$`, func() error {
		s.get("/hello")
		if s.reason != "team_limit" {
			return fmt.Errorf("the third call answered %d %s", s.status, s.reason)
		}
		return nil
	})
	sc.Step(`^an unmatched call counts for no team$`, func() error {
		s.get("/nothing")
		return expect(s.status, 404, s.reason)
	})
	sc.Step(`^Acme is at its stored data limit$`, func(ctx context.Context) error {
		// No stored data is allowed at all, so whatever the org holds is at the limit.
		if err := set(ctx, 2, 0); err != nil {
			return err
		}
		s.start(t) //nolint:contextcheck // the harness takes the test's context
		return nil
	})
	sc.Step(`^mocks keep answering$`, func() error {
		s.get("/hello")
		return expect(s.status, 200, s.reason)
	})
	sc.Step(`^a refusal is at most 60 seconds late$`, lateness)
	sc.Step(`^checking adds at most 5 ms to a mock call$`, func(ctx context.Context) error {
		took, err := checkingTime(ctx)
		if err == nil && took > 5*time.Millisecond {
			err = errors.New("checking took " + took.String())
		}
		return err
	})
}

func TestSuitePricingScenarios(t *testing.T) {
	// Connected once: a second connection in the same test would wait for the first to end.
	db := pgtest.Connect(t)
	db.SuiteCounting(t)
	suite := godog.TestSuite{
		ScenarioInitializer: func(sc *godog.ScenarioContext) { suiteSteps(t, db, sc) },
		Options: &godog.Options{
			Format: "progress", Paths: []string{"testdata/suite_pricing.feature"},
			Strict: true, NoColors: true, TestingT: t,
		},
	}
	if suite.Run() != 0 {
		t.Fatal("the suite pricing scenarios failed")
	}
}
