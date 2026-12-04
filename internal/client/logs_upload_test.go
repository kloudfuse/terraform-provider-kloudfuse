package client

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

// The multipart request follows the GraphQL multipart request spec, and
// carries the headers every request does, plus the managed-by header.
func TestLogsGraphQLUpload_Request(t *testing.T) {
	var got struct {
		ops     map[string]any
		fileMap map[string][]string
		files   map[string]string
		names   map[string]string
		header  http.Header
		path    string
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got.header, got.path = r.Header.Clone(), r.URL.Path
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Errorf("parsing the multipart body: %v", err)
			http.Error(w, "bad", http.StatusBadRequest)
			return
		}
		_ = json.Unmarshal([]byte(r.FormValue("operations")), &got.ops)
		_ = json.Unmarshal([]byte(r.FormValue("map")), &got.fileMap)
		got.files, got.names = map[string]string{}, map[string]string{}
		for name, fhs := range r.MultipartForm.File {
			f, _ := fhs[0].Open()
			b, _ := io.ReadAll(f)
			_ = f.Close()
			got.files[name], got.names[name] = string(b), fhs[0].Filename
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"editLookupTable":true}}`))
	}))
	defer srv.Close()
	c := newTestClient(t, srv, 0)

	vars := map[string]any{"tableName": "t1", "editInfo": map[string]any{"overwrite": true, "newFolderUid": "f1"}}
	var ok bool
	err := c.LogsGraphQLUpload(context.Background(), `mutation($tableName: String!, $editInfo: EditLookupTableInput!) { editLookupTable(tableName: $tableName, editInfo: $editInfo) }`,
		vars, []Upload{{Variable: "editInfo.file", Filename: "rows.csv", Content: []byte("a,b\n1,2\n")}}, "editLookupTable", &ok)
	if err != nil || !ok {
		t.Fatalf("LogsGraphQLUpload() = %v, ok %v", err, ok)
	}
	if got.path != LogsGraphQLPath {
		t.Errorf("path = %q", got.path)
	}
	for k, want := range map[string]string{"Authorization": "Bearer secret", "User-Agent": "terraform-provider-kloudfuse/test", HeaderManagedBy: "terraform"} {
		if v := got.header.Get(k); v != want {
			t.Errorf("%s = %q, want %q", k, v, want)
		}
	}
	if ct := got.header.Get("Content-Type"); !strings.HasPrefix(ct, "multipart/form-data; boundary=") {
		t.Errorf("Content-Type = %q", ct)
	}
	wantVars := map[string]any{"tableName": "t1", "editInfo": map[string]any{"overwrite": true, "newFolderUid": "f1", "file": nil}}
	if q, _ := got.ops["query"].(string); !reflect.DeepEqual(got.ops["variables"], wantVars) || !strings.Contains(q, "editLookupTable") {
		t.Errorf("operations = %v", got.ops)
	}
	if !reflect.DeepEqual(got.fileMap, map[string][]string{"0": {"variables.editInfo.file"}}) {
		t.Errorf("map = %v", got.fileMap)
	}
	if got.files["0"] != "a,b\n1,2\n" || got.names["0"] != "rows.csv" {
		t.Errorf("files = %v %v", got.files, got.names)
	}
	// The caller's variables aren't changed.
	if _, set := vars["editInfo"].(map[string]any)["file"]; set {
		t.Errorf("the caller's variables were changed: %v", vars)
	}
}

// GraphQL errors come back as *ConfigGraphQLError, with HTTP 200 or not, so
// IsConfigManagedByTerraform recognizes the lock's refusal.
func TestLogsGraphQLUpload_Errors(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusUnprocessableEntity} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"errors":[{"message":"Managed by Terraform.","extensions":{"code":"MANAGED_BY_TERRAFORM"}}],"data":null}`))
		}))
		c := newTestClient(t, srv, 0)
		err := c.LogsGraphQLUpload(context.Background(), `mutation($file: Upload!) { x(file: $file) }`, nil,
			[]Upload{{Variable: "file", Filename: "a.csv", Content: []byte("a\n")}}, "x", nil)
		var gerr *ConfigGraphQLError
		if !errors.As(err, &gerr) || !IsConfigManagedByTerraform(err) {
			t.Errorf("status %d: got %T %v, want the lock's refusal", status, err, err)
		}
		srv.Close()
	}
	// A body that isn't GraphQL keeps the HTTP error.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
	}))
	defer srv.Close()
	err := newTestClient(t, srv, 0).LogsGraphQLUpload(context.Background(), `mutation($file: Upload!) { x(file: $file) }`, nil,
		[]Upload{{Variable: "file", Filename: "a.csv", Content: []byte("a\n")}}, "x", nil)
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusRequestEntityTooLarge {
		t.Errorf("got %T %v, want the HTTP error", err, err)
	}
}

// A non-object on an upload's path is refused before anything is sent.
func TestWithNullAt(t *testing.T) {
	if _, err := withNullAt(map[string]any{"editInfo": "x"}, []string{"editInfo", "file"}); err == nil {
		t.Error("withNullAt through a string: no error")
	}
	got, err := withNullAt(nil, []string{"a", "b"})
	if err != nil || !reflect.DeepEqual(got, map[string]any{"a": map[string]any{"b": nil}}) {
		t.Errorf("withNullAt(nil) = %v, %v", got, err)
	}
}
