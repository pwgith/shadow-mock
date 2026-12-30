package supabase

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/pwgith/shadow-mock/internal/blob"
	"github.com/pwgith/shadow-mock/internal/clock"
)

// renewEarly is how long before a token ends it is replaced.
const renewEarly = time.Minute

// session is the storage user's sign-in, made when first needed and shared by every request.
type session struct {
	cfg  Config
	http *http.Client
	clk  clock.Clock

	mu    sync.Mutex
	value string
	until time.Time
}

// token returns the current token, signing in when there is none or it is about to end.
func (s *session) token(ctx context.Context) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.value != "" && s.clk.Now().Before(s.until) {
		return s.value, nil
	}
	body, err := json.Marshal(map[string]string{"email": s.cfg.Email, "password": s.cfg.Password})
	if err != nil {
		return "", fmt.Errorf("supabase sign-in: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.cfg.URL+"/auth/v1/token?grant_type=password", bytes.NewReader(body))
	if err != nil {
		return "", fmt.Errorf("supabase sign-in: %w", err)
	}
	req.Header.Set("apikey", s.cfg.PublishableKey)
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("supabase sign-in: %w: %w", blob.ErrUnavailable, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		// The answer's text is left out: it can repeat what was sent.
		return "", fmt.Errorf("supabase sign-in: %w: %s", blob.ErrUnavailable, resp.Status)
	}
	var answer struct {
		AccessToken string `json:"access_token"` //nolint:tagliatelle // Supabase's name
		ExpiresIn   int    `json:"expires_in"`   //nolint:tagliatelle // Supabase's name
	}
	if err = json.NewDecoder(io.LimitReader(resp.Body, maxAnswer)).Decode(&answer); err != nil || answer.AccessToken == "" {
		return "", fmt.Errorf("supabase sign-in: %w: %w", blob.ErrUnavailable, errors.New("no session in the answer"))
	}
	s.value = answer.AccessToken
	s.until = s.clk.Now().Add(time.Duration(answer.ExpiresIn)*time.Second - renewEarly)
	return s.value, nil
}

// forget drops a token the store refused, unless another request has replaced it already.
func (s *session) forget(token string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.value == token {
		s.value = ""
	}
}
