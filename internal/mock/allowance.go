package mock

import (
	"context"
	"net/http"

	"github.com/pwgith/shadow-mock/internal/allowance"
	"github.com/pwgith/shadow-mock/internal/engine"
)

// countingWriter counts the bytes of a response body.
type countingWriter struct {
	http.ResponseWriter
	bytes int64
}

// Write implements io.Writer.
func (w *countingWriter) Write(b []byte) (int, error) {
	n, err := w.ResponseWriter.Write(b)
	w.bytes += int64(n)
	return n, err //nolint:wrapcheck // the writer's own error, passed on
}

// Flush keeps chunked delivery working through the wrapper.
func (w *countingWriter) Flush() {
	_ = http.NewResponseController(w.ResponseWriter).Flush()
}

// Unwrap lets http.ResponseController reach the real writer, to hijack it.
func (w *countingWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// withinTeamLimit refuses a call that a team's mapping matched, once that team's limit is reached (SP-D.5). The
// server has already checked the org's and the app's.
func (s *Service) withinTeamLimit(ctx context.Context, w http.ResponseWriter, sv *served, res engine.Result) bool {
	if s.Allowance == nil || res.Layer.Scope.SessionID != "" {
		return true
	}
	t := sv.entry.Tenant
	sv.team = s.Allowance.Team(t, res.Stub.Mapping.ID)
	if sv.team == "" {
		return true
	}
	reached, err := s.Allowance.Check(ctx, t, sv.team, allowance.Requests, allowance.TransferBytes)
	if err != nil || reached == nil {
		return true // the server let the call in on what is known
	}
	sv.refused = true
	handle := string(t)
	if o := s.org(t); o != nil {
		handle = o.Handle
	}
	s.UsagePage.Refuse(w, *reached, handle, s.Clock.Now())
	sv.entry.Response.Status = http.StatusTooManyRequests
	return false
}

// count adds a served call and the bytes sent back to the shared count (SP-B.1, B.2). A refused call is not counted.
func (s *Service) count(sv *served, w *countingWriter) {
	if sv.refused {
		return
	}
	t := sv.entry.Tenant
	s.Allowance.Add(t, sv.team, allowance.Requests, 1)
	s.Allowance.Add(t, sv.team, allowance.TransferBytes, w.bytes)
}
