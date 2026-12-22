package client

import (
	"context"
	"encoding/json"
	"errors"
	"io"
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

// An HTML page from a proxy is summarized, not pasted into the error.
func TestErrorMessageHTML(t *testing.T) {
	login := `<html><head><script>location.replace("/oauth2/sign_in?rd="+encodeURIComponent(location.pathname));</script></head><body>Redirecting to login...</body></html>`
	for body, want := range map[string]string{
		login: "the install's login page: the token wasn't accepted",
		"<!DOCTYPE html>\n<html><body>502 Bad Gateway</body></html>": "an HTML page, not the API: check the URL",
		`{"message":"folder not found"}`:                             "folder not found",
		"plain text":                                                 "plain text",
	} {
		if got := errorMessage([]byte(body)); got != want {
			t.Errorf("%.30q: got %q, want %q", body, got, want)
		}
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
	t.Run("404 names the full URL", func(t *testing.T) {
		srv := httptest.NewServer(http.NotFoundHandler())
		defer srv.Close()
		c, err := New(Config{URL: srv.URL + "/kfuse", HTTPClient: srv.Client(), MaxRetries: -1})
		if err != nil {
			t.Fatal(err)
		}
		_, err = c.GetCapabilities(context.Background())
		var unsupported *ErrCapabilitiesUnsupported
		if !errors.As(err, &unsupported) || !strings.Contains(err.Error(), srv.URL+"/kfuse/config/graph/api") {
			t.Fatalf("err = %v, want ErrCapabilitiesUnsupported naming the full URL", err)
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

func TestRedirectNotFollowed(t *testing.T) {
	var targetCalls atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetCalls.Add(1)
	}))
	defer target.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+r.URL.Path, http.StatusMovedPermanently)
	}))
	defer srv.Close()

	err := newTestClient(t, srv, 3).Post(context.Background(), "/x", map[string]string{"a": "b"}, nil)
	var redirErr *RedirectError
	if !errors.As(err, &redirErr) {
		t.Fatalf("err = %v, want RedirectError", err)
	}
	if !strings.Contains(err.Error(), target.URL+"/x") {
		t.Errorf("error %q does not name the redirect target", err)
	}
	if targetCalls.Load() != 0 {
		t.Errorf("redirect target was called %d times", targetCalls.Load())
	}
}

func TestDecodeBoundsBody(t *testing.T) {
	resp := &http.Response{Body: io.NopCloser(io.LimitReader(zeroReader{}, maxResponseBytes+10))}
	var out map[string]any
	if err := decode(resp, &out); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("err = %v, want size error", err)
	}
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = ' '
	}
	return len(p), nil
}

func TestRetryDelay(t *testing.T) {
	c := &Client{minBackoff: time.Second, maxBackoff: 8 * time.Second, maxRetryAfter: 60 * time.Second}
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	bg := context.Background()
	for _, tc := range []struct {
		name   string
		header string
		ctx    context.Context
		want   time.Duration
		ok     bool
	}{
		{"none uses backoff", "", bg, 2 * time.Second, true},
		{"garbage uses backoff", "soon", bg, 2 * time.Second, true},
		{"seconds above max backoff honoured", "30", bg, 30 * time.Second, true},
		{"seconds at cap", "60", bg, 60 * time.Second, true},
		{"seconds above cap", "61", bg, 0, false},
		{"http date", now.Add(45 * time.Second).Format(http.TimeFormat), bg, 45 * time.Second, true},
		{"http date in past", now.Add(-time.Minute).Format(http.TimeFormat), bg, 0, true},
		{"http date above cap", now.Add(2 * time.Minute).Format(http.TimeFormat), bg, 0, false},
	} {
		got, ok := c.retryDelay(tc.ctx, 1, tc.header, now)
		if got != tc.want || ok != tc.ok {
			t.Errorf("%s: got (%v, %v), want (%v, %v)", tc.name, got, ok, tc.want, tc.ok)
		}
	}

	ctx, cancel := context.WithDeadline(bg, now.Add(10*time.Second))
	defer cancel()
	if _, ok := c.retryDelay(ctx, 1, "30", now); ok {
		t.Error("Retry-After beyond the context deadline should not be waited for")
	}
	if d, ok := c.retryDelay(ctx, 1, "5", now); !ok || d != 5*time.Second {
		t.Errorf("Retry-After within deadline: got (%v, %v)", d, ok)
	}
}

func TestRetryAfterAboveCapReturnsError(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Retry-After", "3600")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()

	err := newTestClient(t, srv, 3).Get(context.Background(), "/x", nil, nil)
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("err = %v", err)
	}
	if !strings.Contains(err.Error(), "3600") || calls.Load() != 1 {
		t.Fatalf("err=%v calls=%d", err, calls.Load())
	}
}

// "." and ".." would be sent unescaped and normalized away by a proxy or
// router, so mapping requests with them are refused before anything is sent.
func TestPolicyMappingRefusesDotSegments(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request %s %s", r.Method, r.URL.EscapedPath())
	}))
	defer srv.Close()
	c := newTestClient(t, srv, 0)
	ctx := context.Background()
	for _, n := range []string{".", ".."} {
		if err := c.UnassignPolicy(ctx, n, EntityTypeTeam, "ops"); err == nil {
			t.Errorf("UnassignPolicy(%q) succeeded", n)
		}
		if err := c.AssignPolicy(ctx, n, EntityTypeTeam, "ops"); err == nil {
			t.Errorf("AssignPolicy(%q) succeeded", n)
		}
		if err := c.UnassignPolicy(ctx, "p", EntityTypeTeam, n); err == nil {
			t.Errorf("UnassignPolicy entity %q succeeded", n)
		}
	}
}
