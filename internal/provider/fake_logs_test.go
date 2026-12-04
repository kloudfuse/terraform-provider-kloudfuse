package provider

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

// The fake's logs-query-service side: GraphQL at /query. Every operation is
// dispatched by its root field to a configOp registered (in an init, with
// registerLogsOp) by the fake file of the resource that uses it, e.g.
// fake_scheduled_search_test.go. Handlers keep their state with configState
// and run with f.mu held, as config-mgmt-service's do.

// logsOps maps a root field (createScheduledSearch, ...) to its handler.
var logsOps = map[string]configOp{}

func registerLogsOp(field string, op configOp) {
	if _, dup := logsOps[field]; dup {
		panic("logs op registered twice: " + field)
	}
	logsOps[field] = op
}

// logsLocked is logs-query-service's lock (checkManaged): a marked object
// written without the managed-by header is refused.
func (f *fakeUMS) logsLocked(typ, name string, terraform bool) *configErr {
	return f.configLocked(typ, name, terraform)
}

// serveLogsGraph serves a JSON GraphQL request. (A multipart upload, as
// lookup tables send, can be decoded here too: operations + map + files.)
func (f *fakeUMS) serveLogsGraph(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Query     string         `json:"query"`
		Variables map[string]any `json:"variables"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "bad body", http.StatusBadRequest)
		return
	}
	f.serveLogsOp(w, r, body.Query, body.Variables)
}

// serveLogsOp runs one decoded operation. Like logs-query-service, it
// answers HTTP 200 for GraphQL errors.
func (f *fakeUMS) serveLogsOp(w http.ResponseWriter, r *http.Request, query string, vars map[string]any) {
	root := gqlRootField(query)
	op, ok := logsOps[root]
	w.Header().Set("Content-Type", "application/json")
	if !ok {
		w.WriteHeader(http.StatusUnprocessableEntity)
		_ = json.NewEncoder(w).Encode(map[string]any{"errors": []map[string]any{{"message": `Cannot query field "` + root + `"`}}})
		return
	}
	// serve already holds f.mu.
	if strings.HasPrefix(strings.TrimSpace(query), "mutation") {
		f.logsWrites++
	}
	res, gerr := op(f, vars, r.Header.Get(client.HeaderManagedBy) == "terraform")
	if gerr != nil {
		e := map[string]any{"message": gerr.msg}
		ext := map[string]any{"component": "logs-query-service"}
		if gerr.code != "" {
			ext["code"] = gerr.code
		}
		e["extensions"] = ext
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{root: nil}, "errors": []any{e}})
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{root: res}})
}

// rawLogsGraph sends a GraphQL request to the fake as the UI would: without
// the managed-by header.
func rawLogsGraph(t *testing.T, ums *fakeUMS, query string, vars map[string]any) string {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"query": query, "variables": vars})
	req, err := http.NewRequest(http.MethodPost, ums.URL()+client.LogsGraphQLPath, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer test-token")
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return string(b)
}
