package provider

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"testing"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

// The fake's RUM side: rum-query-service's GraphQL at /rum/graph/api. Its
// applications (applicationList, applicationDetail, addApplication,
// updateApplication, deleteApplication) and custom facets (customFacet,
// customFacetList, addCustomFacet, updateCustomFacet, deleteCustomFacet),
// with rum-query-service's validation and quirks: errors carry kferr's
// extensions.errorType; applicationDetail of a missing application is
// NOT_FOUND; deleteApplication and deleteCustomFacet of a missing one answer
// true; an application whose name is taken is a CONFLICT; a duplicate
// custom facet is a BAD_REQUEST. The lock is on every write to an existing
// object (and on addCustomFacet, whose key is known up front): a marked
// object written without the managed-by header is refused with
// extensions.code MANAGED_BY_TERRAFORM.

type fakeRum struct {
	apps []client.RumApplication
	// facets by json path.
	facets      map[string]*client.RumCustomFacet
	nextFacetID int
	nextAppID   int
	// errorMessage answers every operation with this GraphQL error.
	errorMessage string
	// writes counts the mutations that changed something.
	writes int
	// override answers these root fields in place of their handler.
	override map[string]configOp
}

func (f *fakeUMS) rum() *fakeRum {
	if f.rumState == nil {
		f.rumState = &fakeRum{
			apps: []client.RumApplication{
				{ID: "app-web-1", Name: "web", Type: "browser", ClientToken: "pubweb1"},
				{ID: "app-ios-1", Name: "mobile", Type: "ios", ClientToken: "pubios1"},
				{ID: "app-android-1", Name: "mobile", Type: "android", ClientToken: "pubandroid1"},
			},
			facets: map[string]*client.RumCustomFacet{},
		}
	}
	return f.rumState
}

// withRum runs fn on the fake's RUM state under the lock.
func (f *fakeUMS) withRum(fn func(r *fakeRum)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f.rum())
}

// app returns the application with the id, or nil.
func (r *fakeRum) app(id string) *client.RumApplication {
	for i := range r.apps {
		if r.apps[i].ID == id {
			return &r.apps[i]
		}
	}
	return nil
}

// rumOps maps a root field to its handler.
var rumOps = map[string]configOp{}

func registerRumOp(field string, op configOp) {
	if _, dup := rumOps[field]; dup {
		panic("rum op registered twice: " + field)
	}
	rumOps[field] = op
}

func rumUserError(msg string) *configErr { return &configErr{msg: msg, errType: "BAD_REQUEST"} }

// fakeRumReservedPaths and fakeRumPathRE are validateCustomFacetInput's.
var (
	fakeRumReservedPaths = map[string]bool{"usr.id": true, "usr.name": true, "usr.email": true,
		"context.kf_session_start_ms": true, "context.kf_view_start_ms": true, "context.rrweb_has_replay": true, "context.rrweb_tab_id": true}
	fakeRumPathRE = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]+(\.[a-zA-Z_][a-zA-Z0-9_]+)*$`)
)

// validateRumCustomFacet is rum-query-service's validateCustomFacetInput.
func validateRumCustomFacet(jsonPath, friendlyName string) *configErr {
	switch {
	case friendlyName == "":
		return rumUserError("friendly_name cannot be empty")
	case len(friendlyName) > 255:
		return rumUserError("friendly_name must be <= 255 characters")
	case jsonPath == "":
		return rumUserError("json_path cannot be empty")
	case len(jsonPath) > 255:
		return rumUserError("json_path must be <= 255 characters")
	}
	app, path, ok := strings.Cut(jsonPath, ":")
	switch {
	case !ok || app == "":
		return rumUserError("json_path must have format 'appName:path' (e.g., 'my-app:context.field' or '*:usr.field')")
	case !strings.HasPrefix(path, "usr.") && !strings.HasPrefix(path, "context."):
		return rumUserError("json_path must have prefix usr. or context. after the appName")
	case !fakeRumPathRE.MatchString(path):
		return rumUserError("json_path is invalid")
	case fakeRumReservedPaths[path]:
		return rumUserError(fmt.Sprintf("json_path '%s' is a reserved facet", path))
	}
	return nil
}

func init() {
	str := func(vars map[string]any, k string) string {
		var v string
		_ = decodeVar(vars, k, &v)
		return v
	}
	notFound := func(msg string) *configErr { return &configErr{msg: msg, errType: "NOT_FOUND"} }

	registerRumOp("applicationList", func(f *fakeUMS, _ map[string]any, _ bool) (any, *configErr) {
		// As rum-query-service answers: a list, [] when there are none.
		out := []client.RumApplication{}
		return append(out, f.rum().apps...), nil
	})
	registerRumOp("applicationDetail", func(f *fakeUMS, vars map[string]any, _ bool) (any, *configErr) {
		id := str(vars, "applicationId")
		if a := f.rum().app(id); a != nil {
			return *a, nil
		}
		return nil, notFound("application " + id + " does not exist")
	})
	registerRumOp("addApplication", func(f *fakeUMS, vars map[string]any, _ bool) (any, *configErr) {
		s := f.rum()
		var in struct {
			Name            string `json:"name"`
			Type            string `json:"type"`
			CollectClientIP bool   `json:"collectClientIP"`
		}
		_ = decodeVar(vars, "application", &in)
		switch {
		case strings.TrimSpace(in.Name) == "":
			return nil, rumUserError("application name cannot be empty")
		case strings.Contains(in.Name, ":"):
			return nil, rumUserError("application name cannot contain colons")
		case in.Name == client.RumGlobalApplication:
			return nil, rumUserError("application name cannot be '*' (reserved for global facets)")
		}
		for _, a := range s.apps {
			if a.Name == in.Name {
				return nil, &configErr{msg: fmt.Sprintf("an application named '%s' already exists", in.Name), errType: "CONFLICT"}
			}
		}
		s.nextAppID++
		a := client.RumApplication{
			ID:   fmt.Sprintf("0000%04x-0000-4000-8000-%012x", s.nextAppID, s.nextAppID),
			Name: in.Name, Type: in.Type, CollectClientIP: in.CollectClientIP,
			ClientToken: fmt.Sprintf("pub%032x", s.nextAppID),
		}
		s.apps = append(s.apps, a)
		s.writes++
		return a, nil
	})
	registerRumOp("updateApplication", func(f *fakeUMS, vars map[string]any, terraform bool) (any, *configErr) {
		s := f.rum()
		id := str(vars, "applicationId")
		if e := f.configLocked(client.ManagedTypeRumApplication, id, terraform); e != nil {
			return nil, e
		}
		a := s.app(id)
		if a == nil {
			return nil, notFound("application " + id + " does not exist")
		}
		var collect *bool
		_ = decodeVar(vars, "collectClientIP", &collect)
		if collect != nil {
			a.CollectClientIP = *collect
			s.writes++
		}
		return *a, nil
	})
	registerRumOp("deleteApplication", func(f *fakeUMS, vars map[string]any, terraform bool) (any, *configErr) {
		s := f.rum()
		id := str(vars, "applicationId")
		if e := f.configLocked(client.ManagedTypeRumApplication, id, terraform); e != nil {
			return nil, e
		}
		for i := range s.apps {
			if s.apps[i].ID == id {
				s.apps = append(s.apps[:i], s.apps[i+1:]...)
				s.writes++
				break
			}
		}
		return true, nil
	})

	registerRumOp("customFacet", func(f *fakeUMS, vars map[string]any, _ bool) (any, *configErr) {
		if cf := f.rum().facets[str(vars, "jsonPath")]; cf != nil {
			return *cf, nil
		}
		return nil, nil
	})
	registerRumOp("customFacetList", func(f *fakeUMS, vars map[string]any, _ bool) (any, *configErr) {
		app := str(vars, "applicationName")
		out := []client.RumCustomFacet{}
		for jp, cf := range f.rum().facets {
			if strings.HasPrefix(jp, app+":") || strings.HasPrefix(jp, client.RumGlobalApplication+":") {
				out = append(out, *cf)
			}
		}
		return out, nil
	})
	facetInput := func(vars map[string]any) (jsonPath, friendlyName string) {
		var in struct {
			JSONPath     string `json:"jsonPath"`
			FriendlyName string `json:"friendlyName"`
		}
		_ = decodeVar(vars, "customFacet", &in)
		return in.JSONPath, in.FriendlyName
	}
	registerRumOp("addCustomFacet", func(f *fakeUMS, vars map[string]any, terraform bool) (any, *configErr) {
		s := f.rum()
		jp, fn := facetInput(vars)
		if e := validateRumCustomFacet(jp, fn); e != nil {
			return nil, e
		}
		if e := f.configLocked(client.ManagedTypeRumCustomFacet, jp, terraform); e != nil {
			return nil, e
		}
		if s.facets[jp] != nil {
			return nil, rumUserError(fmt.Sprintf("a custom facet with path '%s' already exists", jp))
		}
		s.nextFacetID++
		cf := &client.RumCustomFacet{ID: s.nextFacetID, JSONPath: jp, FriendlyName: fn}
		s.facets[jp] = cf
		s.writes++
		return *cf, nil
	})
	registerRumOp("updateCustomFacet", func(f *fakeUMS, vars map[string]any, terraform bool) (any, *configErr) {
		s := f.rum()
		jp, fn := facetInput(vars)
		if e := validateRumCustomFacet(jp, fn); e != nil {
			return nil, e
		}
		if e := f.configLocked(client.ManagedTypeRumCustomFacet, jp, terraform); e != nil {
			return nil, e
		}
		cf := s.facets[jp]
		if cf == nil {
			return nil, notFound("custom facet " + jp + " does not exist")
		}
		cf.FriendlyName = fn
		s.writes++
		return *cf, nil
	})
	registerRumOp("deleteCustomFacet", func(f *fakeUMS, vars map[string]any, terraform bool) (any, *configErr) {
		s := f.rum()
		jp := str(vars, "jsonPath")
		if e := f.configLocked(client.ManagedTypeRumCustomFacet, jp, terraform); e != nil {
			return nil, e
		}
		if s.facets[jp] != nil {
			delete(s.facets, jp)
			s.writes++
		}
		return true, nil
	})
}

// serveRumQuery serves a GraphQL request. Like rum-query-service, it
// answers HTTP 200 for GraphQL errors, with kferr's extensions.
func (f *fakeUMS) serveRumQuery(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Query     string         `json:"query"`
		Variables map[string]any `json:"variables"`
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "bad body", http.StatusBadRequest)
		return
	}
	root := gqlRootField(body.Query)
	op, ok := rumOps[root]
	if o := f.rum().override[root]; o != nil {
		op, ok = o, true
	}
	if !ok {
		w.WriteHeader(http.StatusUnprocessableEntity)
		_ = json.NewEncoder(w).Encode(map[string]any{"errors": []map[string]any{{"message": `Cannot query field "` + root + `"`}}})
		return
	}
	s := f.rum()
	if s.errorMessage != "" {
		_ = json.NewEncoder(w).Encode(map[string]any{"data": nil, "errors": []map[string]any{{"message": s.errorMessage,
			"extensions": map[string]any{"component": "postgres", "errorType": "INTERNAL_ERROR"}}}})
		return
	}
	// serve already holds f.mu.
	res, gerr := op(f, body.Variables, r.Header.Get(client.HeaderManagedBy) == "terraform")
	if gerr != nil {
		ext := map[string]any{"component": "rum-query-service"}
		if gerr.code != "" {
			ext["code"] = gerr.code
		}
		errType := gerr.errType
		if errType == "" {
			errType = "BAD_REQUEST"
		}
		ext["errorType"] = errType
		// The schema types most fields non-null: data is null.
		_ = json.NewEncoder(w).Encode(map[string]any{"data": nil, "errors": []any{map[string]any{"message": gerr.msg, "extensions": ext}}})
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{root: res}})
}

// rawRumGraph sends a GraphQL request to the fake as the UI would: without
// the managed-by header.
func rawRumGraph(t *testing.T, ums *fakeUMS, query string, vars map[string]any) string {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"query": query, "variables": vars})
	req, err := http.NewRequest(http.MethodPost, ums.URL()+client.RumGraphQLPath, bytes.NewReader(body))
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
