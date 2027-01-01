// Package allowancetest holds what any allowance.Counter must do. The cases are those of the platform's own
// counter contract (packages/access), so the fake and the database functions answer alike.
package allowancetest

import (
	"testing"
	"time"

	"github.com/pwgith/shadow-mock/internal/allowance"
	"github.com/pwgith/shadow-mock/internal/clock"
	"github.com/pwgith/shadow-mock/internal/ids"
	"github.com/pwgith/shadow-mock/internal/tenant"
)

// Allowances is what every org of the contract is allowed.
func Allowances() map[allowance.Measure]int64 {
	return map[allowance.Measure]int64{
		allowance.Requests: 1000, allowance.Emails: 100, allowance.TransferBytes: 5000, allowance.StoredBytes: 2000, allowance.Sessions: 2,
	}
}

// Harness makes orgs and counters over one count.
type Harness interface {
	// Org makes an org on Allowances with this billing day and number of teams.
	Org(t *testing.T, billingDay, teams int) (tenant.ID, []string)
	// Limit sets or removes an app or team limit.
	Limit(t *testing.T, org tenant.ID, s allowance.LimitSetting)
	// Counter is the count as the app sees it.
	Counter(app string, clk clock.Clock) allowance.Counter
}

const (
	mocks = "shadowmock"
	cache = "test-data-cache"
)

// january is when the contract's clock starts.
func january() time.Time { return time.Date(2027, 1, 20, 12, 0, 0, 0, time.UTC) }

func find(limits []allowance.Limit, scope allowance.Scope, measure allowance.Measure, team string) *allowance.Limit {
	for _, l := range limits {
		if l.Scope == scope && l.Measure == measure && l.Team == team {
			return &l
		}
	}
	return nil
}

type run struct {
	t   *testing.T
	h   Harness
	clk *clock.Fake
}

func (r run) count(app, batch string, rows ...allowance.Row) []allowance.Limit {
	r.t.Helper()
	limits, err := r.h.Counter(app, r.clk).Count(r.t.Context(), batch, rows)
	if err != nil {
		r.t.Fatal(err)
	}
	return limits
}

func (r run) state(app string, org tenant.ID) []allowance.Limit {
	r.t.Helper()
	limits, err := r.h.Counter(app, r.clk).State(r.t.Context(), org)
	if err != nil {
		r.t.Fatal(err)
	}
	return limits
}

func (r run) used(limits []allowance.Limit, scope allowance.Scope, measure allowance.Measure, team string, want int64) {
	r.t.Helper()
	if l := find(limits, scope, measure, team); l == nil || l.Used != want {
		r.t.Errorf("%s %s used = %+v, want %d", scope, measure, l, want)
	}
}

func (r run) cap(limits []allowance.Limit, scope allowance.Scope, measure allowance.Measure, team string, want int64) {
	r.t.Helper()
	l := find(limits, scope, measure, team)
	switch {
	case want < 0 && l != nil:
		r.t.Errorf("%s %s = %+v, want none", scope, measure, l)
	case want >= 0 && (l == nil || l.Cap != want):
		r.t.Errorf("%s %s = %+v, want a cap of %d", scope, measure, l, want)
	}
}

func row(org tenant.ID, team string, measure allowance.Measure, quantity int64) allowance.Row {
	return allowance.Row{Org: org, Team: team, Measure: measure, Quantity: quantity}
}

func percent(n int) *int { return &n }

// Run runs the contract.
func Run(t *testing.T, h Harness) {
	t.Helper()
	cases := map[string]func(run){
		"a new org has its allowances and an app limit of 80 percent": newOrg,
		"use adds up across apps, and each app sees its own share":    shared,
		"a batch is counted once":                                     once,
		"what is held is replaced, not added":                         held,
		"a team has a limit only where one is set":                    teamLimits,
		"monthly use starts again on the billing day":                 periods,
	}
	for name, fn := range cases {
		t.Run(name, func(t *testing.T) {
			fn(run{t: t, h: h, clk: clock.NewFake(january())})
		})
	}
}

func newOrg(r run) {
	org, _ := r.h.Org(r.t, 15, 1)
	state := r.state(cache, org)
	r.cap(state, allowance.ScopeOrg, allowance.Requests, "", 1000)
	r.cap(state, allowance.ScopeApp, allowance.Requests, "", 800)
	r.cap(state, allowance.ScopeApp, allowance.StoredBytes, "", 1600)
	r.cap(state, allowance.ScopeOrg, allowance.Sessions, "", 2)
	r.cap(state, allowance.ScopeApp, allowance.Emails, "", -1)
	want := time.Date(2027, 2, 15, 0, 0, 0, 0, time.UTC)
	if l := find(state, allowance.ScopeOrg, allowance.Requests, ""); l == nil || !l.ResetsAt.Equal(want) {
		r.t.Errorf("requests reset at %+v, want %s", l, want)
	}
}

func shared(r run) {
	org, teams := r.h.Org(r.t, 1, 2)
	r.count(mocks, ids.NewUUID(), row(org, teams[0], allowance.Requests, 5))
	state := r.count(cache, ids.NewUUID(),
		row(org, teams[0], allowance.Requests, 2), row(org, teams[1], allowance.Requests, 1), row(org, teams[1], allowance.TransferBytes, 300))
	r.used(state, allowance.ScopeOrg, allowance.Requests, "", 8)
	r.used(state, allowance.ScopeApp, allowance.Requests, "", 3)
	r.used(state, allowance.ScopeOrg, allowance.TransferBytes, "", 300)
	r.used(r.state(mocks, org), allowance.ScopeApp, allowance.Requests, "", 5)
}

func once(r run) {
	org, teams := r.h.Org(r.t, 1, 1)
	batch := ids.NewUUID()
	r.count(mocks, batch, row(org, teams[0], allowance.Requests, 4))
	r.used(r.count(mocks, batch, row(org, teams[0], allowance.Requests, 4)), allowance.ScopeOrg, allowance.Requests, "", 4)
}

func held(r run) {
	org, teams := r.h.Org(r.t, 1, 2)
	r.count(mocks, ids.NewUUID(), row(org, teams[0], allowance.StoredBytes, 900))
	r.count(mocks, ids.NewUUID(), row(org, teams[1], allowance.StoredBytes, 100))
	state := r.count(mocks, ids.NewUUID(), row(org, teams[0], allowance.StoredBytes, 50), row(org, "", allowance.Sessions, 2))
	r.used(state, allowance.ScopeOrg, allowance.StoredBytes, "", 150)
	r.used(state, allowance.ScopeOrg, allowance.Sessions, "", 2)
}

func teamLimits(r run) {
	org, teams := r.h.Org(r.t, 1, 2)
	a, b := teams[0], teams[1]
	r.h.Limit(r.t, org, allowance.LimitSetting{App: mocks, Scope: "team_default", Measure: allowance.Requests, Percent: percent(10)})
	r.h.Limit(r.t, org, allowance.LimitSetting{App: mocks, Scope: "team", Team: b, Measure: allowance.Requests})
	r.h.Limit(r.t, org, allowance.LimitSetting{App: mocks, Scope: "app", Measure: allowance.TransferBytes, Percent: percent(25)})
	state := r.count(mocks, ids.NewUUID(), row(org, a, allowance.Requests, 7))
	r.cap(state, allowance.ScopeTeam, allowance.Requests, a, 100)
	r.used(state, allowance.ScopeTeam, allowance.Requests, a, 7)
	r.cap(state, allowance.ScopeTeam, allowance.Requests, b, -1)
	r.cap(state, allowance.ScopeApp, allowance.TransferBytes, "", 1250)
}

func periods(r run) {
	org, teams := r.h.Org(r.t, 31, 1)
	r.clk.Advance(time.Date(2027, 2, 27, 23, 0, 0, 0, time.UTC).Sub(january()))
	state := r.count(mocks, ids.NewUUID(), row(org, teams[0], allowance.Requests, 3), row(org, teams[0], allowance.StoredBytes, 70))
	if l := find(state, allowance.ScopeOrg, allowance.Requests, ""); l == nil || l.ResetsAt.Day() != 28 {
		r.t.Errorf("resets at %+v, want 28 February", l)
	}
	r.clk.Advance(time.Hour)
	state = r.state(mocks, org)
	r.used(state, allowance.ScopeOrg, allowance.Requests, "", 0)
	r.used(state, allowance.ScopeOrg, allowance.StoredBytes, "", 70)
}
