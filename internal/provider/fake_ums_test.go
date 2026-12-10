package provider

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

// fakeUMS is an in-memory stand-in for the user-mgmt-service REST API under
// /rbac. It mirrors the real handlers' status codes and plain-text errors
// (pkg/handlers/policy_handler.go) closely enough to test full resource
// lifecycles through the Terraform CLI.
type fakeUMS struct {
	t   *testing.T
	srv *httptest.Server

	mu       sync.Mutex
	policies map[string]client.Policy
	// writesWithoutHeader counts writes missing X-Kloudfuse-Managed-By.
	writesWithoutHeader int
	// failGets makes the next n policy GETs return 500 (not retried).
	failGets int
}

func newFakeUMS(t *testing.T) *fakeUMS {
	t.Helper()
	f := &fakeUMS{t: t, policies: map[string]client.Policy{}}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeUMS) URL() string { return f.srv.URL }

func (f *fakeUMS) serve(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer test-token" {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()

	if r.Method != http.MethodGet && r.Header.Get(client.HeaderManagedBy) != "terraform" {
		f.writesWithoutHeader++
	}

	const prefix = "/rbac/policies"
	switch {
	case r.URL.Path == prefix && r.Method == http.MethodPost:
		var p client.Policy
		if err := json.NewDecoder(r.Body).Decode(&p); err != nil || p.Name == "" {
			http.Error(w, "Invalid request payload", http.StatusBadRequest)
			return
		}
		if msg := validateFakePolicy(p); msg != "" {
			http.Error(w, msg, http.StatusBadRequest)
			return
		}
		if _, ok := f.policies[p.Name]; ok {
			http.Error(w, "policy already exists with the given name", http.StatusConflict)
			return
		}
		f.policies[p.Name] = p
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(p)

	case strings.HasPrefix(r.URL.Path, prefix+"/"):
		name, err := url.PathUnescape(strings.TrimPrefix(r.URL.EscapedPath(), prefix+"/"))
		if err != nil || name == "" || strings.Contains(name, "/") {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		p, ok := f.policies[name]
		if !ok {
			http.Error(w, "RbacPolicy '"+name+"' not found", http.StatusNotFound)
			return
		}
		switch r.Method {
		case http.MethodGet:
			if f.failGets > 0 {
				f.failGets--
				http.Error(w, "Failed to get policy", http.StatusInternalServerError)
				return
			}
			_ = json.NewEncoder(w).Encode(p)
		case http.MethodPut:
			var in client.Policy
			if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
				http.Error(w, "Invalid request payload", http.StatusBadRequest)
				return
			}
			in.Name = name // the path wins: policies can't be renamed
			if msg := validateFakePolicy(in); msg != "" {
				http.Error(w, msg, http.StatusBadRequest)
				return
			}
			f.policies[name] = in
			_ = json.NewEncoder(w).Encode(in)
		case http.MethodDelete:
			delete(f.policies, name)
			w.WriteHeader(http.StatusNoContent)
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}

	default:
		f.t.Errorf("fakeUMS: unexpected request %s %s", r.Method, r.URL.String())
		http.Error(w, "not found", http.StatusNotFound)
	}
}

// validateFakePolicy mirrors PolicyScope.ValidateScope in user-mgmt-service.
func validateFakePolicy(p client.Policy) string {
	if p.Scope == nil {
		return ""
	}
	hasStream, data := false, 0
	for _, f := range p.Scope.Filters {
		if f.Key == client.PolicyStreamKey {
			hasStream = true
		} else {
			data++
		}
	}
	if !hasStream {
		return "policy scope is invalid"
	}
	if p.Scope.Type != client.PolicyTypeCustom && data > 0 {
		return "policy scope is invalid"
	}
	return ""
}

// policy returns a copy of the stored policy (for assertions).
func (f *fakeUMS) policy(name string) (client.Policy, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p, ok := f.policies[name]
	return p, ok
}

// setPolicy changes a policy behind Terraform's back (simulates a UI edit).
func (f *fakeUMS) setPolicy(p client.Policy) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.policies[p.Name] = p
}
