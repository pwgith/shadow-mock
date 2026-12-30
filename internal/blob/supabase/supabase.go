// Package supabase is a blob.Store over Supabase's own storage API, reached as a user of the project whose storage
// policy allows one bucket. Unlike an S3 access key, which opens every bucket of a project, this gives the engine
// its own bucket and nothing else. It signs in with the project's public (publishable) key and the user's password.
//
// The API answers most errors as HTTP 400 with the real status and a short code in the body.
package supabase

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/pwgith/shadow-mock/internal/blob"
	"github.com/pwgith/shadow-mock/internal/clock"
)

// Config is how to reach a bucket.
type Config struct {
	// URL is the project's address, such as https://<ref>.supabase.co.
	URL string
	// PublishableKey names the project and grants nothing by itself.
	PublishableKey string
	Bucket         string
	// Email and Password are the storage user's.
	Email    string
	Password string
	// Timeout bounds each request. Zero means 10 seconds.
	Timeout time.Duration
}

const (
	// maxAnswer bounds how much of an answer that is not a file is read.
	maxAnswer = 4 << 20
	// page is how many keys one listing asks for.
	page = 1000
)

// Client is a blob.Store over one bucket.
type Client struct {
	cfg     Config
	http    *http.Client
	session *session
}

var _ blob.Store = (*Client)(nil)

// New checks the configuration and returns a client. It makes no request.
func New(cfg Config, clk clock.Clock) (*Client, error) {
	if cfg.Bucket == "" || cfg.PublishableKey == "" || cfg.Email == "" || cfg.Password == "" {
		return nil, errors.New("supabase: bucket, publishable key, email and password are needed")
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 10 * time.Second
	}
	cfg.URL = strings.TrimRight(cfg.URL, "/")
	base, err := url.Parse(cfg.URL)
	if err != nil || (base.Scheme != "https" && base.Scheme != "http") || base.Host == "" {
		return nil, fmt.Errorf("supabase: url %q must be an http or https URL", cfg.URL)
	}
	hc := &http.Client{Timeout: cfg.Timeout}
	return &Client{cfg: cfg, http: hc, session: &session{cfg: cfg, http: hc, clk: clk}}, nil
}

// apiError is an answer that refused a call.
type apiError struct {
	status int
	code   string
}

func (e *apiError) Error() string {
	return strings.TrimSpace(strconv.Itoa(e.status) + " " + e.code)
}

// refusal reads the status and code an error answer stands for.
func refusal(resp *http.Response) *apiError {
	var body struct {
		StatusCode string `json:"statusCode"`
		Code       string `json:"code"`
	}
	_ = json.NewDecoder(io.LimitReader(resp.Body, maxAnswer)).Decode(&body) //nolint:errcheck // the status still tells
	status, err := strconv.Atoi(body.StatusCode)
	if err != nil {
		status = resp.StatusCode
	}
	return &apiError{status: status, code: body.Code}
}

// missing reports that a file is not there. A missing bucket also answers 404, but that is a broken store.
func missing(err error) bool {
	var e *apiError
	return errors.As(err, &e) && e.status == http.StatusNotFound && e.code != "NoSuchBucket"
}

// call is one request to the storage API.
type call struct {
	method string
	route  string
	body   []byte
	header http.Header
}

// do sends a signed-in request and returns a successful response, which the caller closes. A refused token is
// replaced and the call sent once more. A network failure or a server error is blob.ErrUnavailable; a range past
// the end of a file comes back as its response, for Get to read.
func (c *Client) do(ctx context.Context, in call) (*http.Response, error) {
	for attempt := 1; ; attempt++ {
		token, err := c.session.token(ctx)
		if err != nil {
			return nil, err
		}
		req, err := http.NewRequestWithContext(ctx, in.method, c.cfg.URL+"/storage/v1"+in.route, bytes.NewReader(in.body))
		if err != nil {
			return nil, fmt.Errorf("supabase: build request: %w", err)
		}
		for k, v := range in.header {
			req.Header[k] = v
		}
		req.Header.Set("apikey", c.cfg.PublishableKey)
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := c.http.Do(req)
		if err != nil {
			return nil, fmt.Errorf("supabase %s %s: %w: %w", in.method, in.route, blob.ErrUnavailable, err)
		}
		if resp.StatusCode/100 == 2 || resp.StatusCode == http.StatusRequestedRangeNotSatisfiable {
			return resp, nil
		}
		refused := refusal(resp)
		_ = resp.Body.Close()
		switch {
		case refused.status >= 500 || refused.status == http.StatusTooManyRequests || refused.status == http.StatusRequestTimeout:
			return nil, fmt.Errorf("supabase %s %s: %w: %w", in.method, in.route, blob.ErrUnavailable, refused)
		case attempt == 1 && (refused.status == http.StatusUnauthorized || refused.status == http.StatusForbidden):
			c.session.forget(token)
		default:
			return nil, fmt.Errorf("supabase %s %s: %w", in.method, in.route, refused)
		}
	}
}

// send makes a call whose answer is not wanted.
func (c *Client) send(ctx context.Context, in call) error {
	resp, err := c.do(ctx, in)
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, resp.Body) //nolint:errcheck // draining so the connection can be reused
	return resp.Body.Close()
}

// object is the route of one key. Keys are checked by blob.ValidKey, so each segment only needs escaping.
func (c *Client) object(kind, key string) string {
	parts := strings.Split(key, "/")
	for i := range parts {
		parts[i] = url.PathEscape(parts[i])
	}
	return "/object/" + kind + url.PathEscape(c.cfg.Bucket) + "/" + strings.Join(parts, "/")
}

// Put implements blob.Store.
func (c *Client) Put(ctx context.Context, key string, data []byte, meta blob.Meta) error {
	if err := blob.ValidKey(key); err != nil {
		return err
	}
	contentType := meta.ContentType
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	h := http.Header{"Content-Type": {contentType}, "X-Upsert": {"true"}}
	return c.send(ctx, call{method: http.MethodPost, route: c.object("", key), body: data, header: h})
}

// Get implements blob.Store.
func (c *Client) Get(ctx context.Context, key string, rng *blob.Range) (io.ReadCloser, error) {
	if err := blob.ValidKey(key); err != nil {
		return nil, err
	}
	h := http.Header{}
	if rng != nil {
		spec := "bytes=" + strconv.FormatInt(rng.Off, 10) + "-"
		if rng.Len > 0 {
			spec += strconv.FormatInt(rng.Off+rng.Len-1, 10)
		}
		h.Set("Range", spec)
	}
	resp, err := c.do(ctx, call{method: http.MethodGet, route: c.object("authenticated/", key), header: h})
	if missing(err) {
		return nil, fmt.Errorf("%s: %w", key, blob.ErrNotFound)
	}
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusRequestedRangeNotSatisfiable {
		_ = resp.Body.Close()
		return io.NopCloser(bytes.NewReader(nil)), nil
	}
	return resp.Body, nil
}

// Stat implements blob.Store.
func (c *Client) Stat(ctx context.Context, key string) (blob.Info, error) {
	if err := blob.ValidKey(key); err != nil {
		return blob.Info{}, err
	}
	var info struct {
		Size        int64  `json:"size"`
		ContentType string `json:"content_type"` //nolint:tagliatelle // Supabase's name
	}
	err := c.answer(ctx, call{method: http.MethodGet, route: c.object("info/authenticated/", key)}, &info)
	if missing(err) {
		return blob.Info{}, fmt.Errorf("%s: %w", key, blob.ErrNotFound)
	}
	if err != nil {
		return blob.Info{}, err
	}
	return blob.Info{Size: info.Size, ContentType: info.ContentType}, nil
}

// answer makes a call and reads its JSON answer into out.
func (c *Client) answer(ctx context.Context, in call, out any) error {
	resp, err := c.do(ctx, in)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if err = json.NewDecoder(io.LimitReader(resp.Body, maxAnswer)).Decode(out); err != nil {
		return fmt.Errorf("supabase %s %s: %w: %w", in.method, in.route, blob.ErrUnavailable, err)
	}
	return nil
}

// Delete implements blob.Store. Removing what is not there is not an error.
func (c *Client) Delete(ctx context.Context, key string) error {
	if err := blob.ValidKey(key); err != nil {
		return err
	}
	body, err := json.Marshal(map[string][]string{"prefixes": {key}})
	if err != nil {
		return fmt.Errorf("supabase delete %s: %w", key, err)
	}
	h := http.Header{"Content-Type": {"application/json"}}
	return c.send(ctx, call{method: http.MethodDelete, route: "/object/" + url.PathEscape(c.cfg.Bucket), body: body, header: h})
}

// listing is one page of the keys under a prefix, nested folders included.
type listing struct {
	HasNext    bool   `json:"hasNext"`
	NextCursor string `json:"nextCursor"`
	Objects    []struct {
		Name string `json:"name"`
	} `json:"objects"`
}

// List implements blob.Store.
func (c *Client) List(ctx context.Context, prefix string) ([]string, error) {
	if err := blob.ValidPrefix(prefix); err != nil {
		return nil, err
	}
	out := []string{}
	cursor := ""
	for {
		ask := map[string]any{"prefix": prefix, "limit": page, "with_delimiter": false}
		if cursor != "" {
			ask["cursor"] = cursor
		}
		body, err := json.Marshal(ask)
		if err != nil {
			return nil, fmt.Errorf("supabase list %s: %w", prefix, err)
		}
		var res listing
		h := http.Header{"Content-Type": {"application/json"}}
		route := "/object/list-v2/" + url.PathEscape(c.cfg.Bucket)
		if err := c.answer(ctx, call{method: http.MethodPost, route: route, body: body, header: h}, &res); err != nil {
			return nil, err
		}
		for _, o := range res.Objects {
			if strings.HasPrefix(o.Name, prefix) {
				out = append(out, o.Name)
			}
		}
		if !res.HasNext || res.NextCursor == "" {
			slices.Sort(out)
			return out, nil
		}
		cursor = res.NextCursor
	}
}
