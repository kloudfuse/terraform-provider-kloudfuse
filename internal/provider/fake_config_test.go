package provider

import (
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

// The fake's config-mgmt-service side: GraphQL at /config/graph/api. The
// capabilities query is served by serveCapabilities; every other operation
// is dispatched by its root field to a configOp registered (in an init) by
// the fake file of the resource that uses it, e.g. fake_derived_metric_test.go.

// configOp serves one root field. vars are the request's GraphQL variables;
// terraform is whether the request carries the managed-by header. It runs
// with f.mu held. A non-nil *configErr becomes the response's GraphQL error.
type configOp func(f *fakeUMS, vars map[string]any, terraform bool) (any, *configErr)

// configErr is a GraphQL error; code is extensions.code ("" for none).
type configErr struct{ msg, code string }

// configOps maps a root field (createDerivedMetric, ...) to its handler.
var configOps = map[string]configOp{}

func registerConfigOp(field string, op configOp) {
	if _, dup := configOps[field]; dup {
		panic("config op registered twice: " + field)
	}
	configOps[field] = op
}

// configLocked is config-mgmt-service's lock: a marked object written
// without the managed-by header is refused, as checkManaged does.
func (f *fakeUMS) configLocked(typ, name string, terraform bool) *configErr { //nolint:unparam // each resource's fake passes its own type
	if f.markers[typ+"/"+name] && !terraform {
		return &configErr{msg: "Managed by Terraform. Change it in Terraform, or ask an admin to detach it.", code: client.ConfigGraphQLCodeManagedByTerraform}
	}
	return nil
}

// configState returns the fake's state for one resource, creating it with
// mk on first use (each resource's fake keeps its own, under its own key).
func configState[T any](f *fakeUMS, key string, mk func() *T) *T {
	if f.configStates == nil {
		f.configStates = map[string]any{}
	}
	if s, ok := f.configStates[key]; ok {
		t, ok := s.(*T)
		if !ok {
			panic(fmt.Sprintf("config state %q is a %T, not a %T", key, s, t))
		}
		return t
	}
	s := mk()
	f.configStates[key] = s
	return s
}

// withConfig runs fn with f.mu held, for tests that set up or inspect state.
func (f *fakeUMS) withConfig(fn func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn()
}

var gqlRootFieldRE = regexp.MustCompile(`\{\s*([A-Za-z_][A-Za-z0-9_]*)`)

// gqlRootField is the operation's first root field.
func gqlRootField(query string) string {
	if m := gqlRootFieldRE.FindStringSubmatch(query); m != nil {
		return m[1]
	}
	return ""
}

// decodeVar decodes vars[name] into out (through JSON).
func decodeVar(vars map[string]any, name string, out any) error {
	raw, err := json.Marshal(vars[name])
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, out)
}

func (f *fakeUMS) serveConfigGraph(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Query     string         `json:"query"`
		Variables map[string]any `json:"variables"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "bad body", http.StatusBadRequest)
		return
	}
	root := gqlRootField(body.Query)
	if root == "capabilities" || strings.Contains(body.Query, "capabilities {") {
		f.serveCapabilities(w)
		return
	}
	op, ok := configOps[root]
	w.Header().Set("Content-Type", "application/json")
	if !ok {
		w.WriteHeader(http.StatusUnprocessableEntity)
		_ = json.NewEncoder(w).Encode(map[string]any{"errors": []map[string]any{{"message": `Cannot query field "` + root + `"`}}})
		return
	}
	// serve already holds f.mu.
	if strings.HasPrefix(strings.TrimSpace(body.Query), "mutation") {
		f.configWrites++
	}
	res, gerr := op(f, body.Variables, r.Header.Get(client.HeaderManagedBy) == "terraform")
	if gerr != nil {
		e := map[string]any{"message": gerr.msg}
		if gerr.code != "" {
			e["extensions"] = map[string]any{"code": gerr.code}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{root: nil}, "errors": []any{e}})
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{root: res}})
}
