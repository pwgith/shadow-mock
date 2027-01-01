package allowance

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/pwgith/shadow-mock/internal/clock"
	"github.com/pwgith/shadow-mock/internal/ids"
	"github.com/pwgith/shadow-mock/internal/tenant"
)

const (
	// Every is how often what was counted is sent.
	Every = 10 * time.Second
	// fresh is how old an org's limits may be before they are read again.
	fresh = time.Minute
	// stale is how long the last answer holds while the count cannot be reached (SP-NF-2).
	stale = time.Hour
)

// ErrUnavailable says the org's limits are not known, so its traffic cannot be let in.
var ErrUnavailable = errors.New("the plan's limits cannot be read")

// Teams names the team each global mapping's set belongs to, by org and mapping id (SP-D.5).
type Teams interface {
	Teams(ctx context.Context) (map[tenant.ID]map[string]string, error)
}

type use struct {
	org     tenant.ID
	team    string
	measure Measure
}

type orgState struct {
	limits []Limit
	// read is when the limits were last answered, tried when they were last asked for.
	read, tried time.Time
	used        time.Time
}

type batch struct {
	id    string
	rows  []Row
	since time.Time
}

// Meter holds what this instance has counted and not yet sent, and the limits as last answered.
type Meter struct {
	Counter Counter
	Clock   clock.Clock
	Logger  *slog.Logger
	// TeamSource names the teams of the mappings; nil counts nothing for a team.
	TeamSource Teams
	// Live counts each org's active shadow mocks; nil reports none.
	Live func() map[tenant.ID]int

	mu      sync.Mutex
	orgs    map[tenant.ID]*orgState
	pending map[use]int64
	teams   map[tenant.ID]map[string]string
	live    map[tenant.ID]int // as last sent
	flight  *batch
}

// Team is the team the mapping counts for, or "".
func (m *Meter) Team(org tenant.ID, mapping string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.teams[org][mapping]
}

// Add counts use of a measure that adds up.
func (m *Meter) Add(org tenant.ID, team string, measure Measure, quantity int64) {
	if quantity <= 0 {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.pending == nil {
		m.pending = map[use]int64{}
	}
	m.pending[use{org, team, measure}] += quantity
}

// Check answers the first limit on the measures that has no room left, outermost first, or nil. An app or team limit
// is not named while the org's own allowance is used up, because raising it would not help. A team's limits are
// looked at only when a team is given.
func (m *Meter) Check(ctx context.Context, org tenant.ID, team string, measures ...Measure) (*Limit, error) {
	limits, err := m.limits(ctx, org)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, scope := range []Scope{ScopeOrg, ScopeApp, ScopeTeam} {
		for _, l := range limits {
			if l.Scope == scope && (scope != ScopeTeam || (team != "" && l.Team == team)) && m.reached(l, org, measures) {
				return &l, nil
			}
		}
	}
	return nil, nil //nolint:nilnil // no limit reached is an answer, not a failure
}

// reached reports whether the limit is on one of the measures and has no room left. A limit read in a period that
// is over holds nothing back. The caller holds the lock.
func (m *Meter) reached(l Limit, org tenant.ID, measures []Measure) bool {
	if !l.ResetsAt.IsZero() && !m.Clock.Now().Before(l.ResetsAt) {
		return false
	}
	return slices.Contains(measures, l.Measure) && l.Used+m.unsent(l, org) >= l.Cap
}

// CheckSessions answers the limit that keeps an org with this many active shadow mocks from another, or nil.
func (m *Meter) CheckSessions(ctx context.Context, org tenant.ID, active int) (*Limit, error) {
	limits, err := m.limits(ctx, org)
	if err != nil {
		return nil, err
	}
	for _, l := range limits {
		if l.Scope == ScopeOrg && l.Measure == Sessions && int64(active)+1 > l.Cap {
			l.Used = int64(active)
			return &l, nil
		}
	}
	return nil, nil //nolint:nilnil // room is an answer, not a failure
}

// unsent is what this instance has counted against the limit that the last answer does not hold. The caller holds
// the lock.
func (m *Meter) unsent(l Limit, org tenant.ID) int64 {
	var n int64
	counts := func(u use) bool {
		return u.org == org && u.measure == l.Measure && (l.Scope != ScopeTeam || u.team == l.Team)
	}
	for u, q := range m.pending {
		if counts(u) {
			n += q
		}
	}
	if m.flight != nil {
		for _, r := range m.flight.rows {
			if r.Measure != Sessions && counts(use{r.Org, r.Team, r.Measure}) {
				n += r.Quantity
			}
		}
	}
	return n
}

// limits is the org's limits as last answered, asked for now when this is the first time the org is seen.
func (m *Meter) limits(ctx context.Context, org tenant.ID) ([]Limit, error) {
	now := m.Clock.Now()
	m.mu.Lock()
	s := m.state(org)
	s.used = now
	// An org never answered is asked for again only after a while, so a database that is down is not asked on every
	// request.
	ask := s.read.IsZero() && (s.tried.IsZero() || now.Sub(s.tried) >= Every)
	if ask {
		s.tried = now
	}
	m.mu.Unlock()
	if ask {
		m.read(ctx, org)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if s.read.IsZero() || now.Sub(s.read) >= stale {
		return nil, ErrUnavailable
	}
	return s.limits, nil
}

// state is the org's entry. The caller holds the lock.
func (m *Meter) state(org tenant.ID) *orgState {
	if m.orgs == nil {
		m.orgs = map[tenant.ID]*orgState{}
	}
	s := m.orgs[org]
	if s == nil {
		s = &orgState{}
		m.orgs[org] = s
	}
	return s
}

func (m *Meter) read(ctx context.Context, org tenant.ID) {
	limits, err := m.Counter.State(ctx, org)
	if err != nil {
		m.Logger.WarnContext(ctx, "shared count unavailable", "error", err.Error())
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.state(org)
	s.limits, s.read = limits, m.Clock.Now()
}

// Tick reads the teams, sends what was counted, and reads again the limits of orgs in use that are getting old.
func (m *Meter) Tick(ctx context.Context) {
	m.readTeams(ctx)
	m.Flush(ctx)
	now := m.Clock.Now()
	var old []tenant.ID
	m.mu.Lock()
	for org, s := range m.orgs {
		switch {
		case now.Sub(s.used) >= stale:
			delete(m.orgs, org)
		case now.Sub(s.read) >= fresh && s.used.After(s.tried):
			s.tried = now
			old = append(old, org)
		}
	}
	m.mu.Unlock()
	for _, org := range old {
		m.read(ctx, org)
	}
}

func (m *Meter) readTeams(ctx context.Context) {
	if m.TeamSource == nil {
		return
	}
	teams, err := m.TeamSource.Teams(ctx)
	if err != nil {
		m.Logger.WarnContext(ctx, "read mapping teams", "error", err.Error())
		return
	}
	m.mu.Lock()
	m.teams = teams
	m.mu.Unlock()
}

// Flush sends what was counted. A batch that cannot be sent is kept and sent again with the same id, so it is
// counted once; one that has failed for an hour is dropped, in the customer's favour.
func (m *Meter) Flush(ctx context.Context) {
	b := m.take()
	if b == nil {
		return
	}
	limits, err := m.Counter.Count(ctx, b.id, b.rows)
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.Clock.Now()
	if err != nil {
		m.Logger.WarnContext(ctx, "shared count unavailable", "error", err.Error())
		if now.Sub(b.since) >= stale {
			m.Logger.ErrorContext(ctx, "usage dropped: it could not be counted for an hour", "rows", len(b.rows))
			m.flight = nil
		}
		return
	}
	m.flight = nil
	byOrg := map[tenant.ID][]Limit{}
	for _, l := range limits {
		byOrg[l.Org] = append(byOrg[l.Org], l)
	}
	for _, r := range b.rows {
		s := m.state(r.Org)
		s.limits, s.read = byOrg[r.Org], now
		if s.used.IsZero() {
			s.used = now
		}
	}
}

// take is the batch to send now: the one still waiting, or what has been counted since.
func (m *Meter) take() *batch {
	var live map[tenant.ID]int
	if m.Live != nil {
		live = m.Live()
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.flight != nil {
		return m.flight
	}
	var rows []Row
	for u, q := range m.pending {
		rows = append(rows, Row{Org: u.org, Team: u.team, Measure: u.measure, Quantity: q})
	}
	m.pending = nil
	if m.Live != nil {
		for org, n := range live {
			if m.live[org] != n {
				rows = append(rows, Row{Org: org, Measure: Sessions, Quantity: int64(n)})
			}
		}
		for org := range m.live {
			if _, still := live[org]; !still && m.live[org] != 0 {
				rows = append(rows, Row{Org: org, Measure: Sessions})
			}
		}
		m.live = maps.Clone(live) // the caller may keep changing its own
	}
	if len(rows) == 0 {
		return nil
	}
	m.flight = &batch{id: ids.NewUUID(), rows: rows, since: m.Clock.Now()}
	return m.flight
}
