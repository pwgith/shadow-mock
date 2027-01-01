// Package allowance counts what an org uses against the suite's shared allowances, and says when one is used up.
//
// The engine adds up in memory and sends a batch every few seconds (SP-NF-3): nothing waits on the database before
// a response. The answer is every limit that applies with what is used, and requests are refused from that. When the
// count cannot be reached, the last answer holds for an hour, and then traffic is refused (SP-NF-2).
package allowance

import (
	"context"
	"time"

	"github.com/pwgith/shadow-mock/internal/tenant"
)

// Measure is what is counted.
type Measure string

// The measures the engine knows. Requests and transfer add up over a period; stored bytes and sessions are levels,
// replaced by each report.
const (
	Requests      Measure = "requests"
	Emails        Measure = "emails"
	TransferBytes Measure = "transfer_bytes"
	StoredBytes   Measure = "stored_bytes"
	Sessions      Measure = "sessions"
)

// Scope is whose limit it is.
type Scope string

// Scopes, outermost first.
const (
	ScopeOrg  Scope = "org"
	ScopeApp  Scope = "app"
	ScopeTeam Scope = "team"
)

// Row is what one team used, or holds, of one measure. Team and Credential are empty where there is none.
type Row struct {
	Org        tenant.ID
	Team       string
	Credential string
	Measure    Measure
	Quantity   int64
}

// Limit is one limit that applies to an org, with what is used of it. ResetsAt is zero for what is held.
type Limit struct {
	Org      tenant.ID
	Scope    Scope
	Team     string
	Measure  Measure
	Used     int64
	Cap      int64
	ResetsAt time.Time
}

// Counter is where the whole suite's usage is counted.
type Counter interface {
	// Count adds the rows, once for a batch id however often it is sent, and answers the limits of their orgs.
	Count(ctx context.Context, batch string, rows []Row) ([]Limit, error)
	// State answers the limits that apply to an org.
	State(ctx context.Context, org tenant.ID) ([]Limit, error)
}
