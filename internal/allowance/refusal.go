package allowance

import (
	"math"
	"net/http"
	"strconv"
	"time"

	"github.com/pwgith/shadow-mock/internal/apierr"
)

// Page says where an org looks at its usage, for a refusal to name.
type Page struct {
	App string
	URL string
}

func codeOf(s Scope) apierr.Code {
	switch s {
	case ScopeApp:
		return apierr.AppLimit
	case ScopeTeam:
		return apierr.TeamLimit
	case ScopeOrg:
	}
	return apierr.OrgAllowance
}

// Refuse answers a request that a limit turns away (ARCHITECTURE §8.5): 429, with when it may be tried again.
func (p Page) Refuse(w http.ResponseWriter, l Limit, org string, now time.Time) {
	code := codeOf(l.Scope)
	e := apierr.New(http.StatusTooManyRequests, code, "The %s limit on %s is reached; an owner or admin of %s can see the usage.", l.Scope, l.Measure, org)
	e.Fields = map[string]any{"limit": string(l.Measure), "app": p.App, "who": "an owner or admin of " + org}
	if p.URL != "" {
		e.Fields["url"] = p.URL
	}
	if !l.ResetsAt.IsZero() {
		e.Fields["resets_at"] = l.ResetsAt.UTC().Format(time.RFC3339)
		w.Header().Set("Retry-After", strconv.Itoa(max(int(math.Ceil(l.ResetsAt.Sub(now).Seconds())), 1)))
	}
	w.Header().Set(apierr.ReasonHeader, string(code))
	e.Write(w)
}

// Unavailable answers a request that cannot be let in because the limits cannot be read.
func Unavailable(w http.ResponseWriter) {
	w.Header().Set(apierr.ReasonHeader, string(apierr.LimitsUnavailable))
	apierr.New(http.StatusServiceUnavailable, apierr.LimitsUnavailable, "The plan's limits cannot be read at the moment; try again.").Write(w)
}
