package provider

import (
	"net/http"
	"strings"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

// The fake's RUM side: rum-query-service's applicationList query, as the
// UI sends it to /rum/graph/api.

type fakeRum struct {
	apps []client.RumApplication
	// errorMessage answers every query with this GraphQL error.
	errorMessage string
}

func (f *fakeUMS) rum() *fakeRum {
	if f.rumState == nil {
		f.rumState = &fakeRum{apps: []client.RumApplication{
			{ID: "app-web-1", Name: "web", Type: "browser"},
			{ID: "app-ios-1", Name: "mobile", Type: "ios"},
			{ID: "app-android-1", Name: "mobile", Type: "android"},
		}}
	}
	return f.rumState
}

// withRum runs fn on the fake's RUM state under the lock.
func (f *fakeUMS) withRum(fn func(r *fakeRum)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f.rum())
}

func (f *fakeUMS) serveRumQuery(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Query string `json:"query"`
	}
	if !decodeBody(r, &body) || !strings.Contains(body.Query, "applicationList") {
		writeJSON(w, http.StatusOK, map[string]any{"errors": []map[string]string{{"message": "unexpected query: " + body.Query}}})
		return
	}
	s := f.rum()
	if s.errorMessage != "" {
		writeJSON(w, http.StatusOK, map[string]any{"data": nil, "errors": []map[string]string{{"message": s.errorMessage}}})
		return
	}
	// As rum-query-service answers: a list, [] when there are none.
	apps := []map[string]any{}
	for _, a := range s.apps {
		apps = append(apps, map[string]any{"id": a.ID, "name": a.Name, "type": a.Type})
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": map[string]any{"applicationList": apps}})
}
