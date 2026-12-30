package supabase_test

import (
	"context"
	"errors"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/pwgith/shadow-mock/internal/blob"
	"github.com/pwgith/shadow-mock/internal/blob/blobtest"
	"github.com/pwgith/shadow-mock/internal/blob/supabase"
	"github.com/pwgith/shadow-mock/internal/clock"
)

func client(t *testing.T, cfg supabase.Config, clk clock.Clock) *supabase.Client {
	t.Helper()
	c, err := supabase.New(cfg, clk)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func config(url string) supabase.Config {
	return supabase.Config{URL: url + "/", PublishableKey: "sb_publishable_x", Bucket: "mocks", Email: "e@example.com", Password: "pw"}
}

func TestPassesTheSuite(t *testing.T) {
	t.Parallel()
	blobtest.Run(t, func(t *testing.T) blob.Store {
		t.Helper()
		_, srv := newFake(t)
		return client(t, config(srv.URL), clock.Real{})
	})
}

// The same suite against a real project's trial bucket, when the settings are given. It empties that bucket, so
// it takes no other, and needs -parallel 1.
func TestARealProjectPassesTheSuite(t *testing.T) {
	cfg := supabase.Config{
		URL: os.Getenv("SHADOWMOCK_TEST_SUPABASE_URL"), PublishableKey: os.Getenv("SHADOWMOCK_TEST_SUPABASE_KEY"),
		Email: os.Getenv("SHADOWMOCK_TEST_SUPABASE_EMAIL"), Password: os.Getenv("SHADOWMOCK_TEST_SUPABASE_PASSWORD"),
		Bucket: "storage-trial",
	}
	if cfg.URL == "" {
		t.Skip("SHADOWMOCK_TEST_SUPABASE_URL is not set")
	}
	t.Parallel()
	blobtest.Run(t, func(t *testing.T) blob.Store {
		t.Helper()
		c := client(t, cfg, clock.Real{})
		keys, err := c.List(t.Context(), "")
		if err != nil {
			t.Fatal(err)
		}
		for _, k := range keys {
			// Keys the trial itself left may not be ones the engine makes.
			if err = c.Delete(t.Context(), k); err != nil && !errors.Is(err, blob.ErrBadKey) {
				t.Fatal(err)
			}
		}
		return c
	})
}

func TestSignsInOnceAndAgainBeforeTheTokenEnds(t *testing.T) {
	t.Parallel()
	f, srv := newFake(t)
	clk := clock.NewFake(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	c := client(t, config(srv.URL), clk)
	put := func() {
		t.Helper()
		if err := c.Put(t.Context(), "k/a", []byte("x"), blob.Meta{}); err != nil {
			t.Fatal(err)
		}
	}
	signIns := func() (n int) {
		f.set(func(f *fake) { n = f.issued })
		return n
	}
	put()
	put()
	if signIns() != 1 {
		t.Errorf("signed in %d times, want once", signIns())
	}
	clk.Advance(time.Hour)
	put()
	if signIns() != 2 {
		t.Errorf("signed in %d times after the token ended, want twice", signIns())
	}
	// A token the store refuses is replaced, and the call sent again.
	f.set(func(f *fake) { f.issued++ })
	put()
}

func TestSaysWhatIsWrong(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f, srv := newFake(t)

	wrong := config(srv.URL)
	wrong.Bucket = "other"
	c := client(t, wrong, clock.Real{})
	for name, err := range map[string]error{
		"stat": second(c.Stat(ctx, "k/a")),
		"get":  second(c.Get(ctx, "k/a", nil)),
		"list": second(c.List(ctx, "")),
	} {
		if err == nil || errors.Is(err, blob.ErrNotFound) || !strings.Contains(err.Error(), "NoSuchBucket") {
			t.Errorf("%s on a missing bucket: %v, want the bucket named as missing", name, err)
		}
	}

	c = client(t, config(srv.URL), clock.Real{})
	f.set(func(f *fake) { f.fail = http.StatusServiceUnavailable })
	if err := c.Delete(ctx, "k/a"); !errors.Is(err, blob.ErrUnavailable) {
		t.Errorf("delete: %v, want ErrUnavailable", err)
	}

	f.set(func(f *fake) { f.fail, f.refuseSignIn = 0, true })
	err := client(t, config(srv.URL), clock.Real{}).Put(ctx, "k/a", nil, blob.Meta{})
	if !errors.Is(err, blob.ErrUnavailable) || strings.Contains(err.Error(), "pw") {
		t.Errorf("a refused sign-in: %v", err)
	}

	if err := client(t, config("http://127.0.0.1:1"), clock.Real{}).Delete(ctx, "k/a"); !errors.Is(err, blob.ErrUnavailable) {
		t.Errorf("nothing listening: %v, want ErrUnavailable", err)
	}
}

func second[T any](_ T, err error) error { return err }

func TestNewRefusesAnIncompleteConfiguration(t *testing.T) {
	t.Parallel()
	good := config("https://ref.supabase.co")
	for name, change := range map[string]func(*supabase.Config){
		"no bucket":   func(c *supabase.Config) { c.Bucket = "" },
		"no password": func(c *supabase.Config) { c.Password = "" },
		"no url":      func(c *supabase.Config) { c.URL = "" },
		"not a url":   func(c *supabase.Config) { c.URL = "ref.supabase.co" },
	} {
		cfg := good
		change(&cfg)
		if _, err := supabase.New(cfg, clock.Real{}); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
