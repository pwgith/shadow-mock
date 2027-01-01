package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/pwgith/shadow-mock/internal/allowance"
	"github.com/pwgith/shadow-mock/internal/clock"
	"github.com/pwgith/shadow-mock/internal/tenant"
)

// Allowance is the suite's shared count, through the two functions the platform's database gives every app.
type Allowance struct {
	db  *DB
	app string
	clk clock.Clock
}

var (
	_ allowance.Counter = (*Allowance)(nil)
	_ allowance.Teams   = (*Allowance)(nil)
)

// Allowance returns the shared count as the app with this key in the platform's catalogue.
func (d *DB) Allowance(app string, clk clock.Clock) *Allowance {
	return &Allowance{db: d, app: app, clk: clk}
}

type countRow struct {
	Org        string  `json:"org"`
	Team       *string `json:"team"`
	Credential *string `json:"credential"`
	Meter      string  `json:"meter"`
	Quantity   int64   `json:"quantity"`
}

func orNull(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// Count implements allowance.Counter.
func (a *Allowance) Count(ctx context.Context, batch string, rows []allowance.Row) ([]allowance.Limit, error) {
	sent := make([]countRow, 0, len(rows))
	for _, r := range rows {
		sent = append(sent, countRow{Org: string(r.Org), Team: orNull(r.Team), Credential: orNull(r.Credential), Meter: string(r.Measure), Quantity: r.Quantity})
	}
	doc, err := json.Marshal(sent)
	if err != nil {
		return nil, fmt.Errorf("postgres count: %w", err)
	}
	return a.limits(ctx, `SELECT org_id::text, scope, coalesce(team_id::text, ''), meter, used, cap, resets_at
		FROM access.count_usage($1, $2, $3::jsonb, $4)`, a.app, batch, string(doc), a.clk.Now().UTC())
}

// State implements allowance.Counter.
func (a *Allowance) State(ctx context.Context, org tenant.ID) ([]allowance.Limit, error) {
	return a.limits(ctx, `SELECT org_id::text, scope, coalesce(team_id::text, ''), meter, used, cap, resets_at
		FROM access.limit_state($1, $2, $3)`, string(org), a.app, a.clk.Now().UTC())
}

func (a *Allowance) limits(ctx context.Context, query string, args ...any) ([]allowance.Limit, error) {
	rows, err := a.db.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("postgres count: %w", err)
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (allowance.Limit, error) {
		var (
			l                   allowance.Limit
			org, scope, measure string
			resets              *time.Time
		)
		if scanErr := row.Scan(&org, &scope, &l.Team, &measure, &l.Used, &l.Cap, &resets); scanErr != nil {
			return l, scanErr
		}
		l.Org, l.Scope, l.Measure = tenant.ID(org), allowance.Scope(scope), allowance.Measure(measure)
		if resets != nil {
			l.ResetsAt = resets.UTC()
		}
		return l, nil
	})
	if err != nil {
		return nil, fmt.Errorf("postgres count: %w", err)
	}
	return out, nil
}

// Teams implements allowance.Teams: the team of each global mapping that has one.
func (a *Allowance) Teams(ctx context.Context) (map[tenant.ID]map[string]string, error) {
	rows, err := a.db.pool.Query(ctx, "SELECT org_id, id, team_id FROM engine.mappings WHERE team_id IS NOT NULL")
	if err != nil {
		return nil, fmt.Errorf("postgres mapping teams: %w", err)
	}
	out := map[tenant.ID]map[string]string{}
	var org, id, team string
	_, err = pgx.ForEachRow(rows, []any{&org, &id, &team}, func() error {
		if out[tenant.ID(org)] == nil {
			out[tenant.ID(org)] = map[string]string{}
		}
		out[tenant.ID(org)][id] = team
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("postgres mapping teams: %w", err)
	}
	return out, nil
}
