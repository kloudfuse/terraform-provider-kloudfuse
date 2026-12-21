package export

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclwrite"
	"github.com/zclconf/go-cty/cty"
)

// Every reference names attributes the provider's schema has, so the table
// can't drift from the resources.
func TestReferencesMatchSchema(t *testing.T) {
	s := providerSchemas()
	for _, r := range references {
		// Both ends hold names: a string, or a list or set of strings.
		if !s[r.typ].names[r.attr] {
			t.Errorf("%s.%s isn't a string or a list of strings", r.typ, r.attr)
		}
		if !s[r.target].names[r.targetAttr] {
			t.Errorf("%s.%s isn't a string or a list of strings", r.target, r.targetAttr)
		}
		if r.whenAttr != "" && !s[r.typ].attrs[r.whenAttr] {
			t.Errorf("%s has no attribute %s", r.typ, r.whenAttr)
		}
	}
	for typ, jf := range jsonFiles {
		if !s[typ].attrs[jf.attr] {
			t.Errorf("%s has no attribute %s", typ, jf.attr)
		}
	}
	for _, l := range listers {
		if _, ok := s[l.typ]; !ok {
			t.Errorf("lister for %s, which the provider doesn't have", l.typ)
		}
	}
}

func parseBlock(t *testing.T, src string) (*hclwrite.File, *hclwrite.Block) {
	t.Helper()
	f, diags := hclwrite.ParseConfig([]byte(src), "", hcl.InitialPos)
	if diags.HasErrors() {
		t.Fatal(diags.Error())
	}
	return f, f.Body().Blocks()[0]
}

func TestStripDefaults(t *testing.T) {
	f, b := parseBlock(t, `resource "kloudfuse_contact_point" "x" {
  name         = "x"
  mute_timings = []
  routed       = null
  integration {
    disable_resolve_message = false
    secure_settings         = null # sensitive
    settings                = jsonencode({ url = "u" })
    type                    = "webhook"
  }
  integration {
    disable_resolve_message = true
    settings                = "{}"
    type                    = "email"
  }
}
`)
	stripDefaults(b.Body(), providerSchemas()["kloudfuse_contact_point"], "")
	got := string(hclwrite.Format(f.Bytes()))
	for _, gone := range []string{"mute_timings", "routed", "secure_settings", "disable_resolve_message = false", `settings                = "{}"`} {
		if strings.Contains(got, gone) {
			t.Errorf("%q should be stripped:\n%s", gone, got)
		}
	}
	for _, kept := range []string{`name = "x"`, "disable_resolve_message = true", `jsonencode({ url = "u" })`} {
		if !strings.Contains(got, kept) {
			t.Errorf("%q should stay:\n%s", kept, got)
		}
	}
}

func TestWriteReferences(t *testing.T) {
	index := referenceIndex(map[string]map[string]any{
		"kloudfuse_folder.sre":        {"uid": "sre-uid"},
		"kloudfuse_mute_timing.night": {"name": "Nights"},
	})
	f, b := parseBlock(t, `resource "kloudfuse_dashboard" "d" {
  folder = "sre-uid"
}
`)
	writeReferences(b.Body(), "kloudfuse_dashboard", index)
	if got := string(f.Bytes()); !strings.Contains(got, "folder = kloudfuse_folder.sre.uid") {
		t.Errorf("got:\n%s", got)
	}
	// A value that isn't exported stays a literal; a set mixes both.
	f, b = parseBlock(t, `resource "kloudfuse_contact_point" "c" {
  mute_timings = ["Nights", "Weekends"]
}
`)
	writeReferences(b.Body(), "kloudfuse_contact_point", index)
	if got := string(hclwrite.Format(f.Bytes())); !strings.Contains(got, `mute_timings = [kloudfuse_mute_timing.night.name, "Weekends"]`) {
		t.Errorf("got:\n%s", got)
	}
	f, b = parseBlock(t, `resource "kloudfuse_dashboard" "d" {
  folder = "elsewhere"
}
`)
	writeReferences(b.Body(), "kloudfuse_dashboard", index)
	if got := string(f.Bytes()); !strings.Contains(got, `folder = "elsewhere"`) {
		t.Errorf("got:\n%s", got)
	}
}

func TestMoveJSONToFile(t *testing.T) {
	dir := t.TempDir()
	f, b := parseBlock(t, `resource "kloudfuse_dashboard" "d" {
  config_json = jsonencode({ title = "T" })
}
`)
	staged := &stagedFiles{dir: dir}
	stored := `{"schemaVersion":3e1,"title":"T","uid":"d"}`
	if err := moveJSONToFile(staged, b.Body(), "config_json", "dashboards", "d", stored); err != nil {
		t.Fatal(err)
	}
	if got := string(f.Bytes()); !strings.Contains(got, `config_json = file("${path.module}/dashboards/d.json")`) {
		t.Errorf("got:\n%s", got)
	}
	if _, err := os.Stat(filepath.Join(dir, "dashboards", "d.json")); !os.IsNotExist(err) {
		t.Error("nothing is in place before commit")
	}
	if err := staged.commit(func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	// Byte for byte as stored: Terraform plans an update for anything else.
	if b, _ := os.ReadFile(filepath.Join(dir, "dashboards", "d.json")); string(b) != stored {
		t.Errorf("file = %q", b)
	}
	if err := moveJSONToFile(staged, b.Body(), "config_json", "dashboards", "d", "{not json"); err == nil {
		t.Error("invalid JSON should fail")
	}
}

// A failure part way leaves no new file behind.
func TestStagedFilesDiscard(t *testing.T) {
	dir := t.TempDir()
	staged := &stagedFiles{dir: dir}
	if err := staged.write("folders.tf", []byte("x")); err != nil {
		t.Fatal(err)
	}
	if err := staged.write(filepath.Join("dashboards", "d.json"), []byte("{}")); err != nil {
		t.Fatal(err)
	}
	staged.discard()
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Errorf("left behind: %v", entries)
	}
}

// A commit that fails part way, or whose finish fails, puts back the
// directory as it was: no mix of the generated and the tidied files.
func TestStagedFilesCommitRollsBack(t *testing.T) {
	stage := func(t *testing.T, dir string) *stagedFiles {
		t.Helper()
		staged := &stagedFiles{dir: dir}
		for _, n := range []string{"access.tf", filepath.Join("dashboards", "d.json"), "folders.tf"} {
			if err := staged.write(n, []byte("x")); err != nil {
				t.Fatal(err)
			}
		}
		return staged
	}
	keep := func(t *testing.T, dir string, names ...string) {
		t.Helper()
		var got []string
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			got = append(got, e.Name())
		}
		if strings.Join(got, ",") != strings.Join(names, ",") {
			t.Errorf("left %v, want %v", got, names)
		}
	}

	t.Run("rename", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "resources.tf"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		staged := stage(t, dir)
		// folders.tf can't be installed: a directory is in its place.
		if err := os.Mkdir(filepath.Join(dir, "folders.tf"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := staged.commit(func() error { t.Error("finish ran"); return nil }); err == nil {
			t.Fatal("want an error")
		}
		keep(t, dir, "folders.tf", "resources.tf")
	})

	t.Run("finish", func(t *testing.T) {
		dir := t.TempDir()
		staged := stage(t, dir)
		if err := staged.commit(func() error { return os.ErrPermission }); err == nil {
			t.Fatal("want an error")
		}
		keep(t, dir)
	})
}

func TestWithoutGeneratedComment(t *testing.T) {
	_, b := parseBlock(t, "# __generated__ by Terraform from \"x\"\nresource \"kloudfuse_folder\" \"x\" {\n  title = \"X\" # keep me\n}\n")
	got := string(withoutGeneratedComment(b).BuildTokens(nil).Bytes())
	if strings.Contains(got, "__generated__") || !strings.Contains(got, "# keep me") {
		t.Errorf("got:\n%s", got)
	}
}

func TestFolderSet(t *testing.T) {
	listed := []Object{
		{Type: "kloudfuse_folder", ID: "team", Label: "Team"},
		{Type: "kloudfuse_folder", ID: "oncall", Label: "On-call", Folder: "team"},
		{Type: "kloudfuse_folder", ID: "deep", Label: "Deep", Folder: "oncall"},
		{Type: "kloudfuse_folder", ID: "other", Label: "Other"},
		{Type: "kloudfuse_dashboard", ID: "d1", Folder: "deep"},
		{Type: "kloudfuse_dashboard", ID: "d2", Folder: "other"},
		{Type: "kloudfuse_dashboard", ID: "d3"},
		{Type: "kloudfuse_contact_point", ID: "cp"},
	}
	for _, c := range []struct {
		folders []string
		want    string
	}{
		{[]string{"Team/On-call"}, "oncall deep d1"},
		{[]string{"team"}, "team oncall deep d1"},
		{[]string{"/Other/ ", "deep"}, "deep other d1 d2"},
	} {
		set, err := folderSet(context.Background(), Config{Filter: Filter{Folders: c.folders}}, listed)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, o := range listed {
			if set.contains(o) {
				got = append(got, o.ID)
			}
		}
		if strings.Join(got, " ") != c.want {
			t.Errorf("%v: got %v, want %s", c.folders, got, c.want)
		}
	}
	if _, err := folderSet(context.Background(), Config{Filter: Filter{Folders: []string{"Nope"}}}, listed); err == nil {
		t.Error("an unknown folder should fail")
	}
	// Paths match without regard to case.
	set, err := folderSet(context.Background(), Config{Filter: Filter{Folders: []string{"team/ON-CALL"}}}, listed)
	if err != nil || !set["oncall"] || set["team"] {
		t.Errorf("got %v, %v", set, err)
	}
	// A top-level folder titled "Team/On-call" makes that path name two
	// folders; its uid still names it alone.
	clash := append(append([]Object(nil), listed...), Object{Type: "kloudfuse_folder", ID: "slashed", Label: "Team/On-call"})
	if _, err := folderSet(context.Background(), Config{Filter: Filter{Folders: []string{"Team/On-call"}}}, clash); err == nil ||
		!strings.Contains(err.Error(), "more than one folder") {
		t.Errorf("want an ambiguity error, got %v", err)
	}
	if set, err := folderSet(context.Background(), Config{Filter: Filter{Folders: []string{"slashed"}}}, clash); err != nil || !set["slashed"] || set["oncall"] {
		t.Errorf("got %v, %v", set, err)
	}
	if set, _ := folderSet(context.Background(), Config{}, listed); set != nil {
		t.Error("no --folder, no set")
	}
}

func TestStripNestedNullsAndEmptyLists(t *testing.T) {
	f, b := parseBlock(t, `resource "kloudfuse_scheduled_search" "s" {
  contact_point = {
    email = {
      recipients = ["a@example.com"]
    }
    lookup_table = null
  }
  filters = [
  ]
  labels = ["x", null]
}
`)
	stripDefaults(b.Body(), resourceSchema{defaults: map[string]cty.Value{}}, "")
	got := string(hclwrite.Format(f.Bytes()))
	if strings.Contains(got, "lookup_table") || !strings.Contains(got, `recipients = ["a@example.com"]`) {
		t.Errorf("nested null should go, the rest stay:\n%s", got)
	}
	if !strings.Contains(got, "filters = []") {
		t.Errorf("an empty list should print as []:\n%s", got)
	}
	// A null list element keeps its place.
	if !strings.Contains(got, `["x", null]`) {
		t.Errorf("got:\n%s", got)
	}
}

// A value two targets share stays a literal.
func TestReferenceIndexAmbiguous(t *testing.T) {
	index := referenceIndex(map[string]map[string]any{
		"kloudfuse_rum_application.mobile":   {"name": "mobile"},
		"kloudfuse_rum_application.mobile_2": {"name": "mobile"},
		"kloudfuse_rum_application.web":      {"name": "web"},
	})
	got := index["kloudfuse_rum_application.name"]
	if _, ok := got["mobile"]; ok {
		t.Error("an ambiguous name should have no reference")
	}
	if _, ok := got["web"]; !ok {
		t.Error("a unique name should have one")
	}
}
