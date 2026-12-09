package provider

import (
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
)

// testProtoV6ProviderFactories starts the provider in-process for each
// Terraform CLI command a test runs.
var testProtoV6ProviderFactories = map[string]func() (tfprotov6.ProviderServer, error){
	"kloudfuse": providerserver.NewProtocol6WithError(New("test")()),
}

// testAccPreCheck guards acceptance tests, which run against a real install
// (TF_ACC=1 plus KLOUDFUSE_URL and KLOUDFUSE_TOKEN).
func testAccPreCheck(t *testing.T) {
	t.Helper()
	for _, env := range []string{envURL, envToken} {
		if os.Getenv(env) == "" {
			t.Fatalf("%s must be set for acceptance tests", env)
		}
	}
}

// fakeServer serves canned responses by request path, for unit tests that
// run the real Terraform CLI against the provider without a Kloudfuse install.
func fakeServer(t *testing.T, routes map[string]http.HandlerFunc) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		h, ok := routes[r.URL.Path]
		if !ok {
			h, ok = defaultRoutes[r.URL.Path]
		}
		if !ok {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.String())
			w.WriteHeader(http.StatusNotFound)
			return
		}
		h(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func providerConfig(url string) string {
	return `
provider "kloudfuse" {
  url   = "` + url + `"
  token = "test-token"
}
`
}

// testAccURL is the install URL acceptance tests run against.
func testAccURL() string { return os.Getenv(envURL) }

// defaultRoutes answer the install checks every run makes (capabilities and
// the edit-lock endpoint), so tests only list the routes they're about.
var defaultRoutes = map[string]http.HandlerFunc{
	"/config/graph/api": func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(capabilitiesJSON(1, nil, nil))
	},
	"/rbac/managed-objects": func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"managed_objects":[],"total":0}`))
	},
}

func TestNormalizeToken(t *testing.T) {
	for in, want := range map[string]string{
		"abc":        "abc",
		"abc\n":      "abc",
		"  abc \r\n": "abc",
		"":           "",
		" \n":        "",
	} {
		got, msg := normalizeToken(in)
		if msg != "" || got != want {
			t.Errorf("normalizeToken(%q) = %q, %q; want %q", in, got, msg, want)
		}
	}
	for _, bad := range []string{"ab c", "ab\nc", "ab\x00c"} {
		if _, msg := normalizeToken(bad); msg == "" {
			t.Errorf("normalizeToken(%q) accepted", bad)
		}
	}
}
