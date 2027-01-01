package allowance

import (
	"context"
	"sync"
	"time"

	"github.com/pwgith/shadow-mock/internal/clock"
	"github.com/pwgith/shadow-mock/internal/tenant"
)

// Memory is the shared count in memory, for tests. It passes the same contract as the database functions.
type Memory struct {
	mu      sync.Mutex
	orgs    map[tenant.ID]OrgPlan
	limits  map[limitKey]*int
	totals  map[countKey]int64
	levels  map[countKey]int64
	batches map[string]bool
}

// OrgPlan is an org as the fake knows it.
type OrgPlan struct {
	BillingDay int
	Allowances map[Measure]int64
	Teams      []string
}

// LimitSetting is a share of an allowance that an org has set. A nil Percent removes the limit.
type LimitSetting struct {
	App     string
	Scope   string // "app", "team" or "team_default"
	Team    string
	Measure Measure
	Percent *int
}

type limitKey struct {
	org     tenant.ID
	app     string
	scope   string
	team    string
	measure Measure
}

type countKey struct {
	org     tenant.ID
	app     string
	team    string
	measure Measure
	period  string
}

// NewMemory returns an empty count.
func NewMemory() *Memory {
	return &Memory{orgs: map[tenant.ID]OrgPlan{}, limits: map[limitKey]*int{}, totals: map[countKey]int64{}, levels: map[countKey]int64{}, batches: map[string]bool{}}
}

// AddOrg puts an org on a plan.
func (m *Memory) AddOrg(org tenant.ID, plan OrgPlan) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.orgs[org] = plan
}

// SetLimit sets or removes an app or team limit.
func (m *Memory) SetLimit(org tenant.ID, s LimitSetting) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.limits[limitKey{org, s.App, s.Scope, s.Team, s.Measure}] = s.Percent
}

// Counter is the count as one app sees it.
func (m *Memory) Counter(app string, clk clock.Clock) Counter {
	return &memoryCounter{m: m, app: app, clk: clk}
}

type memoryCounter struct {
	m   *Memory
	app string
	clk clock.Clock
}

func isLevel(measure Measure) bool { return measure == StoredBytes || measure == Sessions }

func billingDate(year int, month time.Month, day int) time.Time {
	last := time.Date(year, month+1, 0, 0, 0, 0, 0, time.UTC).Day()
	return time.Date(year, month, min(day, last), 0, 0, 0, 0, time.UTC)
}

// period is the first day of the period holding now, and of the next.
func period(day int, now time.Time) (start string, next time.Time) {
	now = now.UTC()
	year, month := now.Year(), now.Month()
	if billingDate(year, month, day).After(now) {
		month--
	}
	first := billingDate(year, month, day)
	return first.Format(time.DateOnly), billingDate(first.Year(), first.Month()+1, day)
}

// Count implements Counter.
func (c *memoryCounter) Count(_ context.Context, id string, rows []Row) ([]Limit, error) {
	c.m.mu.Lock()
	defer c.m.mu.Unlock()
	now := c.clk.Now()
	if !c.m.batches[id] {
		c.m.batches[id] = true
		for _, r := range rows {
			if isLevel(r.Measure) {
				c.m.levels[countKey{org: r.Org, app: c.app, team: r.Team, measure: r.Measure}] = r.Quantity
				continue
			}
			plan, ok := c.m.orgs[r.Org]
			if !ok {
				continue
			}
			start, _ := period(plan.BillingDay, now)
			c.m.totals[countKey{r.Org, c.app, r.Team, r.Measure, start}] += r.Quantity
		}
	}
	var out []Limit
	seen := map[tenant.ID]bool{}
	for _, r := range rows {
		if !seen[r.Org] {
			seen[r.Org] = true
			out = append(out, c.stateOf(r.Org, now)...)
		}
	}
	return out, nil
}

// State implements Counter.
func (c *memoryCounter) State(_ context.Context, org tenant.ID) ([]Limit, error) {
	c.m.mu.Lock()
	defer c.m.mu.Unlock()
	return c.stateOf(org, c.clk.Now()), nil
}

func (c *memoryCounter) used(org tenant.ID, measure Measure, start string, match func(countKey) bool) int64 {
	from := c.m.totals
	if isLevel(measure) {
		from, start = c.m.levels, ""
	}
	var n int64
	for k, q := range from {
		if k.org == org && k.measure == measure && k.period == start && match(k) {
			n += q
		}
	}
	return n
}

func (c *memoryCounter) stateOf(org tenant.ID, now time.Time) []Limit {
	plan, ok := c.m.orgs[org]
	if !ok {
		return nil
	}
	start, next := period(plan.BillingDay, now)
	var out []Limit
	add := func(scope Scope, team string, measure Measure, percent int, resets bool, match func(countKey) bool) {
		l := Limit{Org: org, Scope: scope, Team: team, Measure: measure, Used: c.used(org, measure, start, match), Cap: plan.Allowances[measure] * int64(percent) / 100}
		if resets {
			l.ResetsAt = next
		}
		out = append(out, l)
	}
	for measure := range plan.Allowances {
		add(ScopeOrg, "", measure, 100, !isLevel(measure), func(countKey) bool { return true })
		if share, limited := c.appShare(org, measure); limited {
			add(ScopeApp, "", measure, share, !isLevel(measure), func(k countKey) bool { return k.app == c.app })
		}
		for _, team := range plan.Teams {
			if share := c.teamShare(org, team, measure); share != nil {
				add(ScopeTeam, team, measure, *share, !isLevel(measure), func(k countKey) bool { return k.app == c.app && k.team == team })
			}
		}
	}
	return out
}

// appShare is the app's own limit on a measure, where it has one: 80 percent unless set otherwise.
func (c *memoryCounter) appShare(org tenant.ID, measure Measure) (int, bool) {
	if measure != Requests && measure != TransferBytes && measure != StoredBytes {
		return 0, false
	}
	percent, set := c.m.limits[limitKey{org, c.app, "app", "", measure}]
	switch {
	case !set:
		return 80, true
	case percent == nil:
		return 0, false
	}
	return *percent, true
}

// teamShare is a team's limit on a measure: its own, or else the default for teams; nil is none.
func (c *memoryCounter) teamShare(org tenant.ID, team string, measure Measure) *int {
	if percent, set := c.m.limits[limitKey{org, c.app, "team", team, measure}]; set {
		return percent
	}
	return c.m.limits[limitKey{org, c.app, "team_default", "", measure}]
}
