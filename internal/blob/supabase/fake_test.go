package supabase_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// fake is Supabase's sign-in and storage API in memory, answering as the real one was seen to: errors are HTTP 400
// with the status and a code in the body.
type fake struct {
	mu      sync.Mutex
	objects map[string]stored
	issued  int
	// signIns and refuseSignIn let a test watch and break the sign-in.
	refuseSignIn bool
	// fail, when set, is the status every storage call answers.
	fail int
}

type stored struct {
	data        []byte
	contentType string
}

func newFake(t *testing.T) (*fake, *httptest.Server) {
	t.Helper()
	f := &fake{objects: map[string]stored{}}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return f, srv
}

func (f *fake) set(change func(*fake)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change(f)
}

func refuse(w http.ResponseWriter, status int, code string) {
	w.WriteHeader(http.StatusBadRequest)
	_ = json.NewEncoder(w).Encode(map[string]string{"statusCode": strconv.Itoa(status), "code": code})
}

func answer(w http.ResponseWriter, v any) {
	_ = json.NewEncoder(w).Encode(v)
}

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	body, _ := io.ReadAll(r.Body)
	if r.URL.Path == "/auth/v1/token" {
		if f.refuseSignIn {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		f.issued++
		answer(w, map[string]any{"access_token": "token-" + strconv.Itoa(f.issued), "expires_in": 3600})
		return
	}
	switch {
	case f.fail != 0:
		w.WriteHeader(f.fail)
	case r.Header.Get("Authorization") != "Bearer token-"+strconv.Itoa(f.issued):
		refuse(w, http.StatusForbidden, "AccessDenied")
	default:
		f.route(w, r, strings.TrimPrefix(r.URL.Path, "/storage/v1/object/"), body)
	}
}

func (f *fake) route(w http.ResponseWriter, r *http.Request, path string, body []byte) {
	verb, rest := r.Method, path
	info := strings.HasPrefix(rest, "info/authenticated/")
	rest = strings.TrimPrefix(strings.TrimPrefix(rest, "info/authenticated/"), "authenticated/")
	if tail, ok := strings.CutPrefix(rest, "list-v2/"); ok {
		f.list(w, tail, body)
		return
	}
	bucket, key, _ := strings.Cut(rest, "/")
	if bucket != "mocks" {
		refuse(w, http.StatusNotFound, "NoSuchBucket")
		return
	}
	o, there := f.objects[key]
	switch {
	case verb == http.MethodDelete:
		var ask struct {
			Prefixes []string `json:"prefixes"`
		}
		_ = json.Unmarshal(body, &ask)
		for _, k := range ask.Prefixes {
			delete(f.objects, k)
		}
		answer(w, []any{})
	case verb == http.MethodPost:
		if there && r.Header.Get("X-Upsert") != "true" {
			refuse(w, http.StatusConflict, "KeyAlreadyExists")
			return
		}
		f.objects[key] = stored{data: body, contentType: r.Header.Get("Content-Type")}
		answer(w, map[string]string{"Key": key})
	case !there:
		refuse(w, http.StatusNotFound, "NoSuchKey")
	case info:
		answer(w, map[string]any{"size": len(o.data), "content_type": o.contentType})
	default:
		serve(w, r.Header.Get("Range"), o.data)
	}
}

// serve answers a whole file or one range of it.
func serve(w http.ResponseWriter, spec string, data []byte) {
	if spec == "" {
		_, _ = w.Write(data)
		return
	}
	from, to, _ := strings.Cut(strings.TrimPrefix(spec, "bytes="), "-")
	start, _ := strconv.Atoi(from)
	end, err := strconv.Atoi(to)
	if err != nil || end >= len(data) {
		end = len(data) - 1
	}
	if start >= len(data) {
		w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
		return
	}
	w.WriteHeader(http.StatusPartialContent)
	_, _ = w.Write(data[start : end+1])
}

// list pages two keys at a time, so that following the cursor is exercised.
func (f *fake) list(w http.ResponseWriter, bucket string, body []byte) {
	if bucket != "mocks" {
		refuse(w, http.StatusNotFound, "NoSuchBucket")
		return
	}
	var ask struct {
		Prefix string `json:"prefix"`
		Cursor string `json:"cursor"`
	}
	_ = json.Unmarshal(body, &ask)
	keys := []string{}
	for k := range f.objects {
		if strings.HasPrefix(k, ask.Prefix) && k > ask.Cursor {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	more := len(keys) > 2
	if more {
		keys = keys[:2]
	}
	objects := []map[string]string{}
	for _, k := range keys {
		objects = append(objects, map[string]string{"name": k})
	}
	next := ""
	if len(keys) > 0 {
		next = keys[len(keys)-1]
	}
	answer(w, map[string]any{"hasNext": more, "nextCursor": next, "objects": objects})
}
