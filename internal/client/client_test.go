package client

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func newTestClient(t *testing.T, srv *httptest.Server, retries int) *Client {
	t.Helper()
	c, err := New(Config{
		URL:        srv.URL,
		Token:      "secret",
		UserAgent:  "terraform-provider-kloudfuse/test",
		MaxRetries: retries,
		HTTPClient: srv.Client(),
		minBackoff: time.Millisecond,
		maxBackoff: 5 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestNewValidatesURL(t *testing.T) {
	for _, bad := range []string{"", "  ", "ftp://x", "kfuse.example.com", "https://"} {
		if _, err := New(Config{URL: bad}); err == nil {
			t.Errorf("New(%q) succeeded, want error", bad)
		}
	}
	if _, err := New(Config{URL: "https://kfuse.example.com/"}); err != nil {
		t.Errorf("valid url: %v", err)
	}
}

func TestGetSendsAuthAndDecodes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer secret" {
			t.Errorf("Authorization = %q", got)
		}
		if got := r.Header.Get("User-Agent"); got != "terraform-provider-kloudfuse/test" {
			t.Errorf("User-Agent = %q", got)
		}
		if r.URL.Path != "/grafana/api/search" || r.URL.Query().Get("type") != "dash-folder" || r.URL.Query().Get("query") != "Ops" {
			t.Errorf("unexpected request %s", r.URL.String())
		}
		_ = json.NewEncoder(w).Encode([]SearchHit{{UID: "abc", Title: "Ops", Type: "dash-folder"}})
	}))
	defer srv.Close()

	hits, err := newTestClient(t, srv, -1).SearchFolders(context.Background(), "Ops")
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 || hits[0].UID != "abc" {
		t.Fatalf("hits = %+v", hits)
	}
}

func TestBaseURLPathIsKept(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/prefix/grafana/api/search" {
			t.Errorf("path = %s", r.URL.Path)
		}
		_, _ = w.Write([]byte("[]"))
	}))
	defer srv.Close()

	c, err := New(Config{URL: srv.URL + "/prefix/", HTTPClient: srv.Client()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.SearchFolders(context.Background(), "x"); err != nil {
		t.Fatal(err)
	}
}

func TestAPIErrorMapping(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"folder not found"}`))
	}))
	defer srv.Close()

	err := newTestClient(t, srv, -1).Get(context.Background(), "/grafana/api/folders/x", nil, nil)
	if !IsNotFound(err) {
		t.Fatalf("IsNotFound(%v) = false", err)
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Body != "folder not found" {
		t.Fatalf("err = %#v", err)
	}
	if IsConflict(err) {
		t.Fatal("IsConflict on a 404")
	}
}

func TestRetriesIdempotentOn503(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) < 3 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	var out struct{ OK bool }
	if err := newTestClient(t, srv, 3).Get(context.Background(), "/x", nil, &out); err != nil {
		t.Fatal(err)
	}
	if !out.OK || calls.Load() != 3 {
		t.Fatalf("ok=%v calls=%d", out.OK, calls.Load())
	}
}

func TestPostNotRetriedOn503ButOn429(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	err := newTestClient(t, srv, 3).Post(context.Background(), "/x", map[string]string{"a": "b"}, nil)
	if err == nil || calls.Load() != 1 {
		t.Fatalf("err=%v calls=%d, want one attempt", err, calls.Load())
	}

	calls.Store(0)
	srv429 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		if r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("Content-Type = %q", r.Header.Get("Content-Type"))
		}
		w.WriteHeader(http.StatusCreated)
	}))
	defer srv429.Close()

	if err := newTestClient(t, srv429, 3).Post(context.Background(), "/x", map[string]string{"a": "b"}, nil); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 2 {
		t.Fatalf("calls = %d, want 2", calls.Load())
	}
}

func TestRetriesGiveUp(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer srv.Close()

	err := newTestClient(t, srv, 2).Get(context.Background(), "/x", nil, nil)
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusBadGateway {
		t.Fatalf("err = %v", err)
	}
	if calls.Load() != 3 {
		t.Fatalf("calls = %d, want 3 (1 + 2 retries)", calls.Load())
	}
}

func TestPathSegmentsEscapedOnce(t *testing.T) {
	var gotRaw, gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotRaw, gotPath = r.URL.EscapedPath(), r.URL.Path
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	c := newTestClient(t, srv, -1)
	for _, name := range []string{"payments read", "a/b", "100%", "ünï"} {
		if _, err := c.GetPolicy(context.Background(), name); err != nil {
			t.Fatal(err)
		}
		if want := "/rbac/policies/" + url.PathEscape(name); gotRaw != want {
			t.Errorf("%q: escaped path = %q, want %q", name, gotRaw, want)
		}
		if want := "/rbac/policies/" + name; gotPath != want {
			t.Errorf("%q: decoded path = %q, want %q", name, gotPath, want)
		}
	}
}

func TestDoOnceNeverRetries(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	err := newTestClient(t, srv, 3).DoOnce(context.Background(), http.MethodDelete, "/x", nil, nil, nil)
	if err == nil || calls.Load() != 1 {
		t.Fatalf("err=%v calls=%d, want one attempt", err, calls.Load())
	}
}

func TestGetCapabilities(t *testing.T) {
	t.Run("ok and cached", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			if r.URL.Path != "/config/graph/api" || r.Method != http.MethodPost {
				t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			}
			_, _ = w.Write([]byte(`{"data":{"capabilities":{"kfuseVersion":"4.4.0","apiVersion":1,"features":[],"resources":[{"type":"kloudfuse_team","kind":"resource","schemaVersion":1,"available":true,"reason":null}]}}}`))
		}))
		defer srv.Close()
		c := newTestClient(t, srv, -1)
		for i := 0; i < 2; i++ {
			caps, err := c.GetCapabilities(context.Background())
			if err != nil || caps.KfuseVersion != "4.4.0" || caps.Lookup("kloudfuse_team", "resource") == nil {
				t.Fatalf("caps=%+v err=%v", caps, err)
			}
		}
		if calls.Load() != 1 {
			t.Errorf("calls = %d, want 1 (cached)", calls.Load())
		}
	})
	t.Run("missing query (gqlgen 422)", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = w.Write([]byte(`{"errors":[{"message":"Cannot query field \"capabilities\" on type \"Query\"."}],"data":null}`))
		}))
		defer srv.Close()
		_, err := newTestClient(t, srv, -1).GetCapabilities(context.Background())
		var unsupported *ErrCapabilitiesUnsupported
		if !errors.As(err, &unsupported) {
			t.Fatalf("err = %v, want ErrCapabilitiesUnsupported", err)
		}
	})
	t.Run("missing query (200 with errors)", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"errors":[{"message":"Cannot query field \"capabilities\" on type \"Query\"."}]}`))
		}))
		defer srv.Close()
		_, err := newTestClient(t, srv, -1).GetCapabilities(context.Background())
		var unsupported *ErrCapabilitiesUnsupported
		if !errors.As(err, &unsupported) {
			t.Fatalf("err = %v, want ErrCapabilitiesUnsupported", err)
		}
	})
	t.Run("other errors are not cached", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if calls.Add(1) == 1 {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			_, _ = w.Write([]byte(`{"data":{"capabilities":{"kfuseVersion":"4.4.0","apiVersion":1,"features":[],"resources":[]}}}`))
		}))
		defer srv.Close()
		c := newTestClient(t, srv, -1)
		if _, err := c.GetCapabilities(context.Background()); err == nil {
			t.Fatal("want error on first call")
		}
		if _, err := c.GetCapabilities(context.Background()); err != nil {
			t.Fatalf("second call: %v", err)
		}
	})
}

// The capabilities query is a POST but only reads, so transient failures
// are retried like a GET.
func TestGetCapabilitiesRetriesTransientErrors(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) < 3 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(`{"data":{"capabilities":{"kfuseVersion":"4.4.0","apiVersion":1,"features":[],"resources":[]}}}`))
	}))
	defer srv.Close()
	if _, err := newTestClient(t, srv, 3).GetCapabilities(context.Background()); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 3 {
		t.Fatalf("calls = %d, want 3", calls.Load())
	}
}

// Grafana returns numbers as written; GetDashboard keeps them exact, and
// NormalizeDashboardJSON compares them by value.
func TestGetDashboardKeepsNumbersAndComparesByValue(t *testing.T) {
	const stored = `{"uid":"n","a":10.0,"b":0.50,"c":1e3,"d":9007199254740993,"version":3}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"dashboard":` + stored + `,"meta":{"folderUid":"f","url":"/d/n"}}`))
	}))
	defer srv.Close()
	d, err := newTestClient(t, srv, 0).GetDashboard(context.Background(), "n")
	if err != nil {
		t.Fatal(err)
	}
	if d.Meta.FolderUID != "f" || d.Dashboard["d"] != json.Number("9007199254740993") || d.Dashboard["a"] != json.Number("10.0") {
		t.Fatalf("decoded %#v", d)
	}
	got, err := NormalizeDashboardJSON(d.Dashboard, true)
	if err != nil {
		t.Fatal(err)
	}
	// The same dashboard as the configuration spells it.
	var mine map[string]any
	dec := json.NewDecoder(strings.NewReader(`{"d":9007199254740993,"c":1000,"b":0.5,"a":10,"uid":"n"}`))
	dec.UseNumber()
	if err := dec.Decode(&mine); err != nil {
		t.Fatal(err)
	}
	want, _ := NormalizeDashboardJSON(mine, true)
	if got != want {
		t.Errorf("normalized server copy %s != configuration %s", got, want)
	}
}

func TestCanonicalNumber(t *testing.T) {
	for in, want := range map[string]string{
		"0": "0", "-0": "0", "0.000": "0", "10": "1e1", "10.0": "1e1", "1e1": "1e1", "0.50": "5e-1",
		"1e3": "1e3", "1000": "1e3", "1.5E+2": "15e1", "-2.50e-3": "-25e-4", "9007199254740993": "9007199254740993",
		"123": "123", "0.1": "1e-1",
	} {
		if got := canonicalNumber(in); string(got) != want {
			t.Errorf("canonicalNumber(%q) = %q, want %q", in, got, want)
		}
	}
}
