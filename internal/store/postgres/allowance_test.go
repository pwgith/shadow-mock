package postgres_test

import (
	"fmt"
	"testing"

	"github.com/pwgith/shadow-mock/internal/allowance"
	"github.com/pwgith/shadow-mock/internal/allowance/allowancetest"
	"github.com/pwgith/shadow-mock/internal/clock"
	"github.com/pwgith/shadow-mock/internal/ids"
	"github.com/pwgith/shadow-mock/internal/store/postgres/pgtest"
	"github.com/pwgith/shadow-mock/internal/tenant"
)

type suite struct{ db *pgtest.DB }

func (s suite) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if err := s.db.Exec(t.Context(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

// Org implements allowancetest.Harness.
func (s suite) Org(t *testing.T, billingDay, teams int) (tenant.ID, []string) {
	t.Helper()
	org := ids.NewUUID()
	s.exec(t, "INSERT INTO saas.orgs (id, billing_day) VALUES ($1, $2)", org, billingDay)
	a := allowancetest.Allowances()
	s.exec(t, "INSERT INTO saas.entitlements (org_id, document) VALUES ($1, $2::jsonb)", org, fmt.Sprintf(
		`{"allowances":{"requests":%d,"emails":%d,"transferBytes":%d,"storedBytes":%d,"sessions":%d}}`,
		a[allowance.Requests], a[allowance.Emails], a[allowance.TransferBytes], a[allowance.StoredBytes], a[allowance.Sessions]))
	made := make([]string, teams)
	for i := range made {
		made[i] = ids.NewUUID()
		s.exec(t, "INSERT INTO saas.teams (id, org_id) VALUES ($1, $2)", made[i], org)
	}
	return tenant.ID(org), made
}

// Limit implements allowancetest.Harness.
func (s suite) Limit(t *testing.T, org tenant.ID, l allowance.LimitSetting) {
	t.Helper()
	var team *string
	if l.Team != "" {
		team = &l.Team
	}
	s.exec(t, `INSERT INTO saas.usage_limits (org_id, app_id, team_id, scope, measure, percent)
		SELECT $1, id, $2, $3, $4, $5 FROM saas.apps WHERE key = $6`, string(org), team, l.Scope, string(l.Measure), l.Percent, l.App)
}

// Counter implements allowancetest.Harness.
func (s suite) Counter(app string, clk clock.Clock) allowance.Counter {
	return s.db.Allowance(app, clk)
}

func TestSuiteCounter(t *testing.T) {
	t.Parallel()
	db := pgtest.Connect(t)
	db.SuiteCounting(t)
	allowancetest.Run(t, suite{db})
}

func TestTheTeamsOfGlobalMappings(t *testing.T) {
	t.Parallel()
	db := pgtest.Connect(t)
	org, _ := newOrg(t, db, "active")
	raw(t, db, `INSERT INTO engine.mappings (org_id, id, body, team_id) VALUES ($1, 'owned', '{}', 'team-1'), ($1, 'free', '{}', NULL)`, string(org))
	got, err := db.Allowance("shadowmock", clock.Real{}).Teams(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(got[org]) != 1 || got[org]["owned"] != "team-1" {
		t.Errorf("teams = %v", got[org])
	}
}
