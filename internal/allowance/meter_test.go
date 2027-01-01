package allowance_test

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/pwgith/shadow-mock/internal/allowance"
	"github.com/pwgith/shadow-mock/internal/clock"
	"github.com/pwgith/shadow-mock/internal/tenant"
)

const org, team = tenant.ID("org-1"), "team-1"

var start = time.Date(2027, 1, 2, 9, 0, 0, 0, time.UTC)

// flaky is a counter that can be down.
type flaky struct {
	allowance.Counter
	down    bool
	batches []string
}

var errDown = errors.New("down")

func (f *flaky) Count(ctx context.Context, batch string, rows []allowance.Row) ([]allowance.Limit, error) {
	f.batches = append(f.batches, batch)
	if f.down {
		return nil, errDown
	}
	return f.Counter.Count(ctx, batch, rows)
}

func (f *flaky) State(ctx context.Context, o tenant.ID) ([]allowance.Limit, error) {
	if f.down {
		return nil, errDown
	}
	return f.Counter.State(ctx, o)
}

type teams map[tenant.ID]map[string]string

func (t teams) Teams(context.Context) (map[tenant.ID]map[string]string, error) { return t, nil }

type rig struct {
	m     *allowance.Meter
	count *flaky
	store *allowance.Memory
	clk   *clock.Fake
	live  map[tenant.ID]int
}

func newRig(requests int64) *rig {
	r := &rig{store: allowance.NewMemory(), clk: clock.NewFake(start), live: map[tenant.ID]int{}}
	r.store.AddOrg(org, allowance.OrgPlan{
		BillingDay: 1, Teams: []string{team},
		Allowances: map[allowance.Measure]int64{allowance.Requests: requests, allowance.Sessions: 2},
	})
	r.store.SetLimit(org, allowance.LimitSetting{App: "shadowmock", Scope: "app", Measure: allowance.Requests})
	r.count = &flaky{Counter: r.store.Counter("shadowmock", r.clk)}
	r.m = &allowance.Meter{
		Counter: r.count, Clock: r.clk, Logger: slog.New(slog.DiscardHandler),
		TeamSource: teams{org: {"mapping-1": team}},
		Live:       func() map[tenant.ID]int { return r.live },
	}
	return r
}

func (r *rig) check(t *testing.T, of string) *allowance.Limit {
	t.Helper()
	l, err := r.m.Check(t.Context(), org, of, allowance.Requests)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func (r *rig) used(t *testing.T, measure allowance.Measure) int64 {
	t.Helper()
	limits, err := r.count.Counter.State(t.Context(), org)
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range limits {
		if l.Scope == allowance.ScopeOrg && l.Measure == measure {
			return l.Used
		}
	}
	return -1
}

func TestTheLimitCountsWhatIsNotSentYet(t *testing.T) {
	t.Parallel()
	r := newRig(2)
	for range 2 {
		if l := r.check(t, ""); l != nil {
			t.Fatalf("refused early: %+v", l)
		}
		r.m.Add(org, "", allowance.Requests, 1)
	}
	if l := r.check(t, ""); l == nil || l.Scope != allowance.ScopeOrg {
		t.Fatalf("limit = %+v, want the org's", l)
	}
	r.m.Tick(t.Context())
	if got := r.used(t, allowance.Requests); got != 2 {
		t.Errorf("counted %d, want 2", got)
	}
	if l := r.check(t, ""); l == nil {
		t.Error("let in after the limit was counted")
	}
	// The next period has room again.
	r.clk.Advance(31 * 24 * time.Hour)
	r.m.Tick(t.Context())
	if l := r.check(t, ""); l != nil {
		t.Errorf("refused in a new period: %+v", l)
	}
}

func TestATeamLimitIsOnlyForThatTeam(t *testing.T) {
	t.Parallel()
	r := newRig(10)
	ten := 10
	r.store.SetLimit(org, allowance.LimitSetting{App: "shadowmock", Scope: "team", Team: team, Measure: allowance.Requests, Percent: &ten})
	r.m.Tick(t.Context())
	if got := r.m.Team(org, "mapping-1"); got != team {
		t.Errorf("team of the mapping = %q", got)
	}
	r.m.Add(org, team, allowance.Requests, 1)
	if l := r.check(t, team); l == nil || l.Scope != allowance.ScopeTeam {
		t.Errorf("team limit = %+v", l)
	}
	if l := r.check(t, ""); l != nil {
		t.Errorf("the team's limit refused a call for no team: %+v", l)
	}
}

func TestABatchThatCannotBeSentIsSentAgainAsItWas(t *testing.T) {
	t.Parallel()
	r := newRig(100)
	r.check(t, "")
	r.count.down = true
	r.m.Add(org, "", allowance.Requests, 3)
	r.m.Flush(t.Context())
	r.m.Add(org, "", allowance.Requests, 2)
	r.count.down = false
	r.m.Flush(t.Context())
	r.m.Flush(t.Context())
	if len(r.count.batches) != 3 || r.count.batches[0] != r.count.batches[1] {
		t.Errorf("batches = %v", r.count.batches)
	}
	if got := r.used(t, allowance.Requests); got != 5 {
		t.Errorf("counted %d, want 5", got)
	}
}

func TestTheLastAnswerHoldsForAnHourAndThenTrafficIsRefused(t *testing.T) {
	t.Parallel()
	r := newRig(100)
	r.check(t, "")
	r.count.down = true
	r.clk.Advance(59 * time.Minute)
	r.m.Tick(t.Context())
	if l := r.check(t, ""); l != nil {
		t.Errorf("refused within the hour: %+v", l)
	}
	r.m.Add(org, "", allowance.Requests, 1)
	r.m.Flush(t.Context())
	r.clk.Advance(2 * time.Minute)
	if _, err := r.m.Check(t.Context(), org, "", allowance.Requests); !errors.Is(err, allowance.ErrUnavailable) {
		t.Errorf("after an hour: %v", err)
	}
	// Usage that could not be counted for an hour is given up.
	r.clk.Advance(time.Hour)
	r.m.Flush(t.Context())
	r.count.down = false
	r.m.Flush(t.Context())
	if got := r.used(t, allowance.Requests); got != 0 {
		t.Errorf("counted %d, want the lost batch dropped", got)
	}
}

func TestAnOrgNeverReadIsRefusedWhileTheCountIsDown(t *testing.T) {
	t.Parallel()
	r := newRig(100)
	r.count.down = true
	if _, err := r.m.Check(t.Context(), org, "", allowance.Requests); !errors.Is(err, allowance.ErrUnavailable) {
		t.Errorf("err = %v", err)
	}
}

func TestSessionsAreReportedAsALevelAndCapped(t *testing.T) {
	t.Parallel()
	r := newRig(100)
	r.live[org] = 2
	r.m.Tick(t.Context())
	if got := r.used(t, allowance.Sessions); got != 2 {
		t.Errorf("sessions = %d, want 2", got)
	}
	for active, refused := range map[int]bool{1: false, 2: true} {
		l, err := r.m.CheckSessions(t.Context(), org, active)
		if err != nil || (l != nil) != refused {
			t.Errorf("with %d active: %+v, %v", active, l, err)
		}
	}
	delete(r.live, org)
	r.m.Tick(t.Context())
	if got := r.used(t, allowance.Sessions); got != 0 {
		t.Errorf("sessions = %d, want 0", got)
	}
}

func TestARefusalNamesTheLimitAndWhenToTryAgain(t *testing.T) {
	t.Parallel()
	w := httptest.NewRecorder()
	allowance.Page{App: "shadowmock", URL: "https://saas.test/usage"}.Refuse(w,
		allowance.Limit{Scope: allowance.ScopeApp, Measure: allowance.Requests, ResetsAt: start.Add(90 * time.Second)}, "acme", start)
	body := w.Body.String()
	for _, want := range []string{`"error":"app_limit"`, `"limit":"requests"`, `"resets_at":"2027-01-02T09:01:30Z"`, `"url":"https://saas.test/usage"`} {
		if !strings.Contains(body, want) {
			t.Errorf("body %s lacks %s", body, want)
		}
	}
	if w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") != "90" {
		t.Errorf("status %d, Retry-After %q", w.Code, w.Header().Get("Retry-After"))
	}
	w = httptest.NewRecorder()
	allowance.Unavailable(w)
	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("unavailable = %d", w.Code)
	}
}
