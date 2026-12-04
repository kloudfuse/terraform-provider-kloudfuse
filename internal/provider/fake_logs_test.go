package provider

import (
	"bytes"
	"encoding/json"
	"fmt"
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

// serveLogsGraph serves a JSON GraphQL request, or a multipart upload (as
// lookup tables send: operations + map + files), whose files reach the
// handler as fakeUpload variables.
func (f *fakeUMS) serveLogsGraph(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Query     string         `json:"query"`
		Variables map[string]any `json:"variables"`
	}
	if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data") {
		if err := decodeLogsUpload(r, &body.Query, &body.Variables); err != nil {
			http.Error(w, "bad multipart body: "+err.Error(), http.StatusBadRequest)
			return
		}
		f.serveLogsOp(w, r, body.Query, body.Variables)
		return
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

// fakeUpload is an uploaded file, as a multipart request's handler sees it
// in its variables (decodeVar decodes it).
type fakeUpload struct {
	Filename string `json:"filename"`
	Content  []byte `json:"content"`
}

// decodeLogsUpload decodes a GraphQL multipart request: the operations
// part's query and variables, with each file put at the variable the map
// part points it at.
func decodeLogsUpload(r *http.Request, query *string, vars *map[string]any) error {
	if err := r.ParseMultipartForm(64 << 20); err != nil {
		return err
	}
	var ops struct {
		Query     string         `json:"query"`
		Variables map[string]any `json:"variables"`
	}
	if err := json.Unmarshal([]byte(r.FormValue("operations")), &ops); err != nil {
		return fmt.Errorf("operations: %w", err)
	}
	var fileMap map[string][]string
	if err := json.Unmarshal([]byte(r.FormValue("map")), &fileMap); err != nil {
		return fmt.Errorf("map: %w", err)
	}
	for part, paths := range fileMap {
		fhs := r.MultipartForm.File[part]
		if len(fhs) != 1 {
			return fmt.Errorf("file part %q missing", part)
		}
		fh, err := fhs[0].Open()
		if err != nil {
			return err
		}
		content, err := io.ReadAll(fh)
		_ = fh.Close()
		if err != nil {
			return err
		}
		// The upload, as JSON would carry it, so decodeVar can decode it.
		var up map[string]any
		raw, _ := json.Marshal(fakeUpload{Filename: fhs[0].Filename, Content: content})
		_ = json.Unmarshal(raw, &up)
		for _, p := range paths {
			keys := strings.Split(p, ".")
			if len(keys) < 2 || keys[0] != "variables" {
				return fmt.Errorf("map path %q", p)
			}
			m := ops.Variables
			for _, k := range keys[1 : len(keys)-1] {
				next, ok := m[k].(map[string]any)
				if !ok {
					return fmt.Errorf("map path %q: %s isn't an object", p, k)
				}
				m = next
			}
			last := keys[len(keys)-1]
			if v, set := m[last]; !set || v != nil {
				return fmt.Errorf("map path %q: the variable isn't a null placeholder", p)
			}
			m[last] = up
		}
	}
	*query, *vars = ops.Query, ops.Variables
	return nil
}
