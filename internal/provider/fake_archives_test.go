package provider

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"testing"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

// The fake's archive-writer: /archive-writer/archives, with archive-writer's
// strict bodies, validation, dense priorities (a create or delete shifts
// the archives after it), idempotent create of a matching definition (409
// for a differing one), its refusal to change a prefix, the older stop that
// refuses a stopped archive, and the lock on every write: while the
// archive_config/default marker is set, a write without the managed-by
// header is refused with user-mgmt-service's 409.

type fakeArchive struct {
	Name              string
	State             string
	Prefix            string
	Filters           []client.ArchiveCondition
	IndexLogs         bool
	CompressionFormat string
	StartGeneration   int64
}

type fakeArchives struct {
	// list is in priority order: an archive's index is its priority.
	list []*fakeArchive
	// ops records each change: "create a@0", "move a@1", "patch a",
	// "start a", "stop a", "delete a".
	ops []string
	// fail answers this op ("POST a" for a create, "PATCH a", "DELETE a",
	// "POST a/stop") with a 500, without acting.
	fail string
	// lists counts the GETs of the list; onList, when set, runs before
	// each one is answered, with its count (to change the archives
	// between a plan and its apply).
	lists  int
	onList func(n int, s *fakeArchives)
}

func (f *fakeUMS) archives() *fakeArchives {
	if f.archiveState == nil {
		f.archiveState = &fakeArchives{}
	}
	return f.archiveState
}

// withArchives runs fn on the fake's archives under the lock.
func (f *fakeUMS) withArchives(fn func(a *fakeArchives)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f.archives())
}

func (s *fakeArchives) index(name string) int {
	for i, a := range s.list {
		if a.Name == name {
			return i
		}
	}
	return -1
}

// add appends an archive as the UI would create it (started).
func (s *fakeArchives) add(name, prefix string, filters ...client.ArchiveCondition) *fakeArchive {
	a := &fakeArchive{Name: name, State: client.ArchiveStateStarted, Prefix: prefix, Filters: filters, IndexLogs: true, CompressionFormat: "zstd"}
	s.list = append(s.list, a)
	return a
}

// summary is the archives as "name[:stopped]" in priority order.
func (s *fakeArchives) summary() string {
	out := make([]string, len(s.list))
	for i, a := range s.list {
		out[i] = a.Name
		if a.State == client.ArchiveStateStopped {
			out[i] += ":stopped"
		}
	}
	return strings.Join(out, ",")
}

func (s *fakeArchives) json(i int) map[string]any {
	a := s.list[i]
	conds := a.Filters
	if conds == nil {
		conds = []client.ArchiveCondition{}
	}
	full := "s3://kf-archive/"
	if a.Prefix != "" {
		full += a.Prefix + "/"
	}
	return map[string]any{
		"archive_name": a.Name, "lifecycle_state": a.State, "prefix": a.Prefix,
		"filters": map[string]any{"conditions": conds}, "priority": i, "index_logs": a.IndexLogs,
		"is_active": true, "migrated_from_yaml": false, "created_at": "2026-12-01T00:00:00Z",
		"updated_at": "2026-12-01T00:00:00Z", "legacy_bytes": nil, "archived_bytes": 1234,
		"start_generation": a.StartGeneration, "compression_format": a.CompressionFormat,
		"full_path": full + "v2/data/" + a.Name + "/",
	}
}

var (
	fakeArchiveNameRE   = regexp.MustCompile(`^[a-zA-Z0-9_.-]+$`)
	fakeArchivePrefixRE = regexp.MustCompile(`^[a-zA-Z0-9_/-]*$`)
	fakeArchiveOps      = map[string]bool{"==": true, "!=": true, "=~": true, "!~": true, "contains": true,
		"not contains": true, "startswith": true, "not startswith": true, "endswith": true, "not endswith": true,
		"in": true, "not in": true}
	fakeArchiveFormats = map[string]bool{"zstd": true, "gzip": true, "tar": true, "tar.gz": true}
)

func fakeArchivePrefixError(p string) string {
	if len(p) > 128 {
		return "prefix must be 0–128 characters"
	}
	if !fakeArchivePrefixRE.MatchString(p) {
		return "prefix must match [a-zA-Z0-9_/-]*"
	}
	if p == "" {
		return ""
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" {
			return "prefix must not have empty segments (no leading, trailing, or doubled '/')"
		}
		if seg == "." || seg == ".." {
			return "prefix segments must not be '.' or '..'"
		}
	}
	return ""
}

func fakeArchiveFiltersError(conds []client.ArchiveCondition) string {
	for i, c := range conds {
		if c.Field == "" {
			return fmt.Sprintf("filters.conditions[%d].field is required", i)
		}
		op := strings.ToLower(c.Op)
		if !fakeArchiveOps[op] {
			return fmt.Sprintf("filters.conditions[%d].op is not a recognised operator", i)
		}
		if op == "=~" || op == "!~" {
			if _, err := regexp.Compile(c.Value); err != nil {
				return fmt.Sprintf("filters.conditions[%d].value does not compile as a regex: %s", i, err)
			}
		}
	}
	return ""
}

func fakeStrictDecode(r *http.Request, dst any) error {
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return errors.New("invalid request body: " + err.Error())
	}
	var tail json.RawMessage
	if err := dec.Decode(&tail); err != io.EOF {
		return errors.New("invalid request body: unexpected trailing content after JSON value")
	}
	return nil
}

func writeArchiveJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func archiveErr(w http.ResponseWriter, status int, msg string) {
	writeArchiveJSON(w, status, map[string]string{"error": msg})
}

type fakeArchiveFilters struct {
	Conditions []client.ArchiveCondition `json:"conditions"`
}

func (f *fakeUMS) serveArchives(w http.ResponseWriter, r *http.Request, rest []string) {
	s := f.archives()
	if len(rest) == 1 && rest[0] == "" {
		rest = nil
	}
	if r.Method != http.MethodGet {
		if f.markers[client.ManagedTypeArchiveConfig+"/"+client.ArchiveConfigMarkerName] && r.Header.Get(client.HeaderManagedBy) != "terraform" {
			writeArchiveJSON(w, http.StatusConflict, map[string]string{
				"error":       "managed_by_terraform",
				"message":     "Managed by Terraform. Change the archives in Terraform, or ask an admin to detach them.",
				"entity_type": client.ManagedTypeArchiveConfig, "entity_name": client.ArchiveConfigMarkerName,
			})
			return
		}
		op := r.Method + " " + strings.Join(rest, "/")
		if s.fail != "" && op == s.fail {
			archiveErr(w, http.StatusInternalServerError, "internal server error")
			return
		}
	}
	switch {
	case len(rest) == 0 && r.Method == http.MethodGet:
		s.lists++
		if s.onList != nil {
			s.onList(s.lists, s)
		}
		out := make([]map[string]any, len(s.list))
		for i := range s.list {
			out[i] = s.json(i)
		}
		writeArchiveJSON(w, http.StatusOK, out)
	case len(rest) == 0 && r.Method == http.MethodPost:
		f.createArchive(w, r, s)
	case len(rest) == 1 && r.Method == http.MethodGet:
		i := s.index(rest[0])
		if i < 0 {
			archiveErr(w, http.StatusNotFound, "archive not found")
			return
		}
		writeArchiveJSON(w, http.StatusOK, s.json(i))
	case len(rest) == 1 && r.Method == http.MethodPatch:
		f.patchArchive(w, r, s, rest[0])
	case len(rest) == 1 && r.Method == http.MethodDelete:
		i := s.index(rest[0])
		if i < 0 {
			archiveErr(w, http.StatusNotFound, "archive not found")
			return
		}
		s.list = append(s.list[:i], s.list[i+1:]...)
		s.ops = append(s.ops, "delete "+rest[0])
		writeArchiveJSON(w, http.StatusOK, map[string]any{"archive_name": rest[0], "lifecycle_state": "deleted"})
	case len(rest) == 2 && r.Method == http.MethodPost && (rest[1] == "start" || rest[1] == "stop"):
		i := s.index(rest[0])
		if i < 0 {
			archiveErr(w, http.StatusNotFound, "archive not found")
			return
		}
		a := s.list[i]
		if rest[1] == "start" {
			a.State = client.ArchiveStateStarted
			a.StartGeneration++
		} else {
			if a.State != client.ArchiveStateStarted {
				archiveErr(w, http.StatusBadRequest, "invalid lifecycle state transition")
				return
			}
			a.State = client.ArchiveStateStopped
		}
		s.ops = append(s.ops, rest[1]+" "+a.Name)
		writeArchiveJSON(w, http.StatusOK, s.json(i))
	default:
		f.unexpected(w, r)
	}
}

func (f *fakeUMS) createArchive(w http.ResponseWriter, r *http.Request, s *fakeArchives) {
	var body struct {
		ArchiveName       string             `json:"archive_name"`
		Prefix            string             `json:"prefix"`
		Filters           fakeArchiveFilters `json:"filters"`
		Priority          *int               `json:"priority"`
		IndexLogs         *bool              `json:"index_logs"`
		CompressionFormat *string            `json:"compression_format"`
	}
	if err := fakeStrictDecode(r, &body); err != nil {
		archiveErr(w, http.StatusBadRequest, err.Error())
		return
	}
	name := body.ArchiveName
	if s.fail != "" && s.fail == "POST "+name {
		archiveErr(w, http.StatusInternalServerError, "internal server error")
		return
	}
	msg := ""
	switch {
	case name == "":
		msg = "archive_name is required"
	case len(name) > 255:
		msg = "archive_name must be 1–255 characters"
	case !fakeArchiveNameRE.MatchString(name):
		msg = "archive_name must match [a-zA-Z0-9_.-]+"
	case name == "." || name == "..":
		msg = "archive_name must not be '.' or '..' (path-navigation segments)"
	}
	if msg == "" {
		msg = fakeArchivePrefixError(body.Prefix)
	}
	if msg == "" {
		msg = fakeArchiveFiltersError(body.Filters.Conditions)
	}
	switch {
	case msg != "":
	case body.Priority == nil:
		msg = "priority is required"
	case *body.Priority < 0:
		msg = "priority must be non-negative"
	case body.CompressionFormat != nil && !fakeArchiveFormats[*body.CompressionFormat]:
		msg = "compression_format must be one of zstd, gzip, tar, tar.gz"
	}
	if msg != "" {
		archiveErr(w, http.StatusBadRequest, msg)
		return
	}
	a := &fakeArchive{Name: name, State: client.ArchiveStateStarted, Prefix: strings.Trim(body.Prefix, "/"),
		Filters: body.Filters.Conditions, IndexLogs: body.IndexLogs == nil || *body.IndexLogs, CompressionFormat: "zstd"}
	if body.CompressionFormat != nil {
		a.CompressionFormat = *body.CompressionFormat
	}
	p := *body.Priority
	if i := s.index(name); i >= 0 {
		e := s.list[i]
		same := e.Prefix == a.Prefix && e.IndexLogs == a.IndexLogs && fmt.Sprint(e.Filters) == fmt.Sprint(a.Filters) &&
			(body.CompressionFormat == nil || e.CompressionFormat == a.CompressionFormat)
		if !same {
			archiveErr(w, http.StatusConflict, "archive already exists with a differing definition")
			return
		}
		// Like archive-writer, a re-create that differs only in priority
		// moves the existing archive there.
		if p != i {
			if p > len(s.list)-1 {
				archiveErr(w, http.StatusBadRequest, "priority out of range")
				return
			}
			s.list = append(s.list[:i], s.list[i+1:]...)
			s.list = append(s.list[:p], append([]*fakeArchive{e}, s.list[p:]...)...)
			s.ops = append(s.ops, fmt.Sprintf("move %s@%d", name, p))
		}
		writeArchiveJSON(w, http.StatusOK, s.json(p))
		return
	}
	if p > len(s.list) {
		archiveErr(w, http.StatusBadRequest, "priority out of range")
		return
	}
	s.list = append(s.list[:p], append([]*fakeArchive{a}, s.list[p:]...)...)
	s.ops = append(s.ops, fmt.Sprintf("create %s@%d", name, p))
	writeArchiveJSON(w, http.StatusOK, s.json(p))
}

func (f *fakeUMS) patchArchive(w http.ResponseWriter, r *http.Request, s *fakeArchives, name string) {
	var body struct {
		Priority          *int                `json:"priority,omitempty"`
		Prefix            *string             `json:"prefix,omitempty"`
		Filters           *fakeArchiveFilters `json:"filters,omitempty"`
		IndexLogs         *bool               `json:"index_logs,omitempty"`
		CompressionFormat *string             `json:"compression_format,omitempty"`
	}
	if err := fakeStrictDecode(r, &body); err != nil {
		archiveErr(w, http.StatusBadRequest, err.Error())
		return
	}
	content := body.Prefix != nil || body.Filters != nil || body.IndexLogs != nil || body.CompressionFormat != nil
	if body.Priority == nil && !content {
		archiveErr(w, http.StatusBadRequest, "at least one of priority, prefix, filters, index_logs, compression_format is required")
		return
	}
	if body.Priority != nil && *body.Priority < 0 {
		archiveErr(w, http.StatusBadRequest, "priority must be non-negative")
		return
	}
	i := s.index(name)
	if i < 0 {
		archiveErr(w, http.StatusNotFound, "archive not found")
		return
	}
	a := s.list[i]
	if content {
		msg := ""
		if body.Prefix != nil {
			if msg = fakeArchivePrefixError(*body.Prefix); msg == "" && strings.Trim(*body.Prefix, "/") != a.Prefix {
				msg = "cannot change an archive's prefix (older objects would be orphaned from hydration); create a new archive instead"
			}
		}
		if msg == "" && body.Filters != nil {
			msg = fakeArchiveFiltersError(body.Filters.Conditions)
		}
		if msg == "" && body.CompressionFormat != nil && !fakeArchiveFormats[*body.CompressionFormat] {
			msg = "compression_format must be one of zstd, gzip, tar, tar.gz"
		}
		if msg != "" {
			archiveErr(w, http.StatusBadRequest, msg)
			return
		}
		if body.Filters != nil {
			a.Filters = body.Filters.Conditions
		}
		if body.IndexLogs != nil {
			a.IndexLogs = *body.IndexLogs
		}
		if body.CompressionFormat != nil {
			a.CompressionFormat = *body.CompressionFormat
		}
		s.ops = append(s.ops, "patch "+name)
	}
	if body.Priority != nil {
		p := *body.Priority
		if p >= len(s.list) {
			archiveErr(w, http.StatusBadRequest, "priority out of range")
			return
		}
		if p != i {
			s.list = append(s.list[:i], s.list[i+1:]...)
			s.list = append(s.list[:p], append([]*fakeArchive{a}, s.list[p:]...)...)
		}
		s.ops = append(s.ops, fmt.Sprintf("move %s@%d", name, p))
		i = p
	}
	writeArchiveJSON(w, http.StatusOK, s.json(i))
}

// rawArchiveRequest sends a request to the fake's archive-writer as the UI
// would: without the managed-by header. It returns the status and body.
func rawArchiveRequest(t *testing.T, ums *fakeUMS, method, path string, body any) (int, string) {
	t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, ums.URL()+client.ArchivesPath+path, rd)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer test-token")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// A re-create of an identical archive at another priority moves it, as
// archive-writer does (a create racing the provider's list lands there).
func TestFakeArchives_IdenticalCreateMoves(t *testing.T) {
	ums := newFakeUMS(t)
	c, err := client.New(client.Config{URL: ums.URL(), Token: "test-token"})
	if err != nil {
		t.Fatal(err)
	}
	for i, n := range []string{"a", "b", "c"} {
		if _, err := c.CreateArchive(t.Context(), client.ArchiveCreate{Name: n, Prefix: n, Priority: i, IndexLogs: true, CompressionFormat: "zstd"}); err != nil {
			t.Fatalf("create %s: %v", n, err)
		}
	}
	got, err := c.CreateArchive(t.Context(), client.ArchiveCreate{Name: "c", Prefix: "c", Priority: 0, IndexLogs: true, CompressionFormat: "zstd"})
	if err != nil {
		t.Fatalf("re-create c at 0: %v", err)
	}
	if got.Priority != 0 {
		t.Errorf("re-created archive priority = %d, want 0", got.Priority)
	}
	list, err := c.ListArchives(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var order []string
	for _, a := range list {
		order = append(order, a.Name)
	}
	if strings.Join(order, ",") != "c,a,b" {
		t.Errorf("order after the move = %v, want [c a b]", order)
	}
}
