package export

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	tfjson "github.com/hashicorp/terraform-json"
)

func TestAssignNames(t *testing.T) {
	objs := []Object{
		{Type: "kloudfuse_dashboard", ID: "b", Label: "Errors"},
		{Type: "kloudfuse_dashboard", ID: "a", Label: "Errors"},
		{Type: "kloudfuse_dashboard", ID: "c", Label: "errors_2"},
		{Type: "kloudfuse_dashboard", ID: "d", Label: "2024 Review: Q1 / Q2"},
		{Type: "kloudfuse_dashboard", ID: "e", Label: "  --  "},
		{Type: "kloudfuse_dashboard", ID: "f", Label: "Café — Latency (p99)"},
		{Type: "kloudfuse_folder", ID: "x", Label: "Errors"},
	}
	assignNames(objs)
	got := map[string]string{}
	for _, o := range objs {
		got[o.Type+"/"+o.ID] = o.Name
	}
	want := map[string]string{
		"kloudfuse_dashboard/a": "errors",   // ID order breaks the tie
		"kloudfuse_dashboard/b": "errors_2", // so the next one waits
		"kloudfuse_dashboard/c": "errors_2_2",
		"kloudfuse_dashboard/d": "dashboard_2024_review_q1_q2",
		"kloudfuse_dashboard/e": "e",
		"kloudfuse_dashboard/f": "caf_latency_p99",
		"kloudfuse_folder/x":    "errors", // names are per type
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v\nwant %v", got, want)
	}
	if objs[0].Type != "kloudfuse_folder" {
		t.Errorf("folders sort first, as their dependents need them: %v", objs)
	}
}

func TestFilter(t *testing.T) {
	f := Filter{Include: []string{"kloudfuse_dashboard.*"}, Exclude: []string{"kloudfuse_dashboard.overview"}}
	if err := f.validate(); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		typ, name, id string
		want          bool
	}{
		{"kloudfuse_dashboard", "errors", "sre-errors", true},
		{"kloudfuse_dashboard", "overview", "overview-uid", false},
		{"kloudfuse_folder", "sre", "sre", false},
	} {
		if got := f.wants(c.typ, c.name, c.id); got != c.want {
			t.Errorf("wants(%s.%s) = %v", c.typ, c.name, got)
		}
	}
	if f.wantsType("kloudfuse_folder") || !f.wantsType("kloudfuse_dashboard") {
		t.Error("wantsType")
	}
	// Patterns match the import ID too.
	byID := Filter{Include: []string{"kloudfuse_dashboard.sre-*"}}
	if !byID.wants("kloudfuse_dashboard", "errors", "sre-errors") {
		t.Error("an ID pattern should match")
	}
	for _, bad := range []string{"kloudfuse_dashbord.*", "dashboards", "kloudfuse_folder.", "kloudfuse_folder.[x"} {
		if err := (Filter{Include: []string{bad}}).validate(); err == nil {
			t.Errorf("%q should be refused", bad)
		}
	}
}

func TestParseIDs(t *testing.T) {
	got, err := ParseIDs(strings.NewReader("# comment\n\nkloudfuse_contact_point  Pager duty  \nkloudfuse_dashboard\tsre-errors\nkloudfuse_dashboard sre-errors\n"))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][]string{
		"kloudfuse_contact_point": {"Pager duty"},
		"kloudfuse_dashboard":     {"sre-errors"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v", got)
	}
	if _, err := ParseIDs(strings.NewReader("kloudfuse_dashboard\n")); err == nil {
		t.Error("a line without an ID should be refused")
	}
	f := Filter{IDs: want}
	if f.wantsType("kloudfuse_folder") || !f.wants("kloudfuse_dashboard", "errors", "sre-errors") || f.wants("kloudfuse_dashboard", "x", "other") {
		t.Error("an IDs filter picks exactly its objects")
	}
	missing := f.missingIDs([]Object{{Type: "kloudfuse_dashboard", ID: "sre-errors"}})
	if !reflect.DeepEqual(missing, [][2]string{{"kloudfuse_contact_point", "Pager duty"}}) {
		t.Errorf("missing = %v", missing)
	}
}

func TestDropImportsWithoutResources(t *testing.T) {
	dir := t.TempDir()
	imports, resources := filepath.Join(dir, importsFile), filepath.Join(dir, resourcesFile)
	objs := []Object{
		{Type: "kloudfuse_folder", ID: "a", Name: "a"},
		{Type: "kloudfuse_folder", ID: "b", Name: "b"},
		{Type: "kloudfuse_folder", ID: "c", Name: "c"},
	}
	if err := writeImportsFile(imports, objs); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(resources, []byte("resource \"kloudfuse_folder\" \"a\" {\n  title = \"A\"\n}\n\nresource \"kloudfuse_folder\" \"c\" {\n  title = \"C\"\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	kept, err := dropImportsWithoutResources(imports, resources)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(kept, map[string]bool{"kloudfuse_folder.a": true, "kloudfuse_folder.c": true}) {
		t.Errorf("kept = %v", kept)
	}
	b, _ := os.ReadFile(imports)
	want := "import {\n  to = kloudfuse_folder.a\n  id = \"a\"\n}\n\nimport {\n  to = kloudfuse_folder.c\n  id = \"c\"\n}\n"
	if string(b) != want {
		t.Errorf("imports.tf =\n%s", b)
	}
}

func TestUnexpectedChanges(t *testing.T) {
	imp := &tfjson.Importing{ID: "x"}
	change := func(addr, typ string, actions tfjson.Actions, before, after map[string]any, importing *tfjson.Importing) *tfjson.ResourceChange {
		return &tfjson.ResourceChange{Address: addr, Type: typ, Mode: tfjson.ManagedResourceMode,
			Change: &tfjson.Change{Actions: actions, Before: before, After: after, AfterUnknown: map[string]any{}, Importing: importing}}
	}
	update, noop, create := tfjson.Actions{tfjson.ActionUpdate}, tfjson.Actions{tfjson.ActionNoop}, tfjson.Actions{tfjson.ActionCreate}
	plan := &tfjson.Plan{ResourceChanges: []*tfjson.ResourceChange{
		change("kloudfuse_folder.a", "kloudfuse_folder", noop, map[string]any{"title": "A"}, map[string]any{"title": "A"}, imp),
		change("kloudfuse_folder.b", "kloudfuse_folder", update, map[string]any{"managed": false}, map[string]any{"managed": true}, imp),
		change("kloudfuse_contact_point.c", "kloudfuse_contact_point", update,
			map[string]any{"managed": false, "routed": false}, map[string]any{"managed": true, "routed": true}, imp),
		change("kloudfuse_folder.d", "kloudfuse_folder", update,
			map[string]any{"managed": false, "title": "D"}, map[string]any{"managed": true, "title": "Dee"}, imp),
		change("kloudfuse_folder.e", "kloudfuse_folder", create, nil, map[string]any{"title": "E"}, nil),
		change("kloudfuse_dashboard.f", "kloudfuse_dashboard", update, map[string]any{"routed": false}, map[string]any{"routed": true}, imp),
	}}
	got := unexpectedChanges(plan)
	var summary []string
	for _, p := range got {
		kind := map[ProblemKind]string{PlanChange: "change", NeedsAttention: "attention"}[p.Kind]
		summary = append(summary, kind+" "+p.Object+": "+p.Detail[:min(len(p.Detail), 30)])
	}
	want := []string{
		"attention kloudfuse_contact_point.c: Its route in the notification ",
		"change kloudfuse_folder.d: The plan changes title.",
		"change kloudfuse_folder.e: The plan would create it.",
		// routed is expected only on contact points.
		"change kloudfuse_dashboard.f: The plan changes routed.",
	}
	if !reflect.DeepEqual(summary, want) {
		t.Errorf("got\n%s\nwant\n%s", strings.Join(summary, "\n"), strings.Join(want, "\n"))
	}
}

func TestPlanDiagnostics(t *testing.T) {
	out := `{"@level":"info","type":"version"}
{"@level":"error","type":"diagnostic","diagnostic":{"severity":"error","summary":"Cannot import alert","detail":"It wasn't written by the alert editor.","address":"kloudfuse_alert.a"}}
{"@level":"warn","type":"diagnostic","diagnostic":{"severity":"warning","summary":"ignored","address":"kloudfuse_alert.b"}}
{"@level":"error","type":"diagnostic","diagnostic":{"severity":"error","summary":"Invalid provider configuration"}}
`
	byAddr, general := planDiagnostics([]byte(out))
	if !reflect.DeepEqual(byAddr, map[string]string{"kloudfuse_alert.a": "Cannot import alert: It wasn't written by the alert editor."}) {
		t.Errorf("byAddr = %v", byAddr)
	}
	if !reflect.DeepEqual(general, []string{"Invalid provider configuration"}) {
		t.Errorf("general = %v", general)
	}
}

func TestPrepareDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "out")
	abs, err := checkDir(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(abs); !os.IsNotExist(err) {
		t.Error("checkDir creates nothing")
	}
	if err := prepareDir(abs, false); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "x.tf"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := checkDir(dir, false); err == nil || !strings.Contains(err.Error(), "--clobber") {
		t.Errorf("a non-empty directory needs --clobber: %v", err)
	}
	if _, err := checkDir(dir, true); err != nil {
		t.Fatal(err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 1 {
		t.Errorf("checkDir with --clobber still removes nothing: %v", entries)
	}
	// A file that appeared after checkDir is refused without --clobber,
	// and kept.
	if err := prepareDir(abs, false); err == nil {
		t.Error("prepareDir without clobber should refuse a non-empty directory")
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 1 {
		t.Errorf("prepareDir without clobber removed files: %v", entries)
	}
	if err := prepareDir(abs, true); err != nil {
		t.Fatal(err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Errorf("prepareDir should empty it: %v", entries)
	}
}

func TestWriteProviderFile(t *testing.T) {
	dir := t.TempDir()
	for version, want := range map[string]string{
		"v1.2.0": `version = "1.2.0"`,
		"dev":    "",
	} {
		p := filepath.Join(dir, version+".tf")
		if err := writeProviderFile(p, version); err != nil {
			t.Fatal(err)
		}
		b, _ := os.ReadFile(p)
		if want != "" && !strings.Contains(string(b), want) || want == "" && strings.Contains(string(b), "version") {
			t.Errorf("%s:\n%s", version, b)
		}
		if !strings.Contains(string(b), `provider "kloudfuse" {`) {
			t.Errorf("%s: no provider block:\n%s", version, b)
		}
	}
}

func TestNestedSecrets(t *testing.T) {
	settings := map[string]any{
		"url":      "[REDACTED]", // top level: Grafana keeps it
		"password": "plain",
		"http_config": map[string]any{
			"oauth2": map[string]any{"client_secret": "[REDACTED]", "client_id": "id"},
		},
		"tlsConfig": map[string]any{"clientKey": "[REDACTED]"},
	}
	got := nestedSecrets(settings, "")
	want := []string{"http_config.oauth2.client_secret", "tlsConfig.clientKey"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestAttentionNotes(t *testing.T) {
	objs := []Object{
		{Type: "kloudfuse_contact_point", Name: "a", Label: "A", MustFix: []string{"`hmacConfig.secret` in the webhook integration with `uid = \"w1\"`"}},
		{Type: "kloudfuse_contact_point", Name: "b", Label: "B"},
		{Type: "kloudfuse_contact_point", Name: "c", Label: "C", MustFix: []string{"x"}}, // not exported
	}
	got := attentionNotes(objs, map[string]bool{"kloudfuse_contact_point.a": true, "kloudfuse_contact_point.b": true})
	var kinds []string
	for _, p := range got {
		kinds = append(kinds, map[ProblemKind]string{MustFix: "mustfix", NeedsAttention: "attention"}[p.Kind]+" "+p.Object)
	}
	// Must-fix per object; the type's note once, for both exported objects.
	if !reflect.DeepEqual(kinds, []string{"mustfix A", "attention all 2"}) {
		t.Errorf("got %v", kinds)
	}
	if !strings.Contains(got[0].Detail, "`hmacConfig.secret`") || !strings.Contains(got[1].Detail, "top-level") {
		t.Errorf("details: %q / %q", got[0].Detail, got[1].Detail)
	}
	// An install-wide resource gets its own note.
	got = attentionNotes([]Object{{Type: "kloudfuse_query_class_defaults", Name: "class_defaults", Label: "class defaults"}},
		map[string]bool{"kloudfuse_query_class_defaults.class_defaults": true})
	if len(got) != 1 || !strings.Contains(got[0].Detail, "exactly one Terraform configuration") {
		t.Errorf("got %v", got)
	}
}

// Skipped objects are named and filtered like the rest, and an ID the
// patterns leave out isn't reported missing.
func TestDiscoverSkipAndMissing(t *testing.T) {
	all := []Object{
		{Type: "kloudfuse_contact_point", ID: "Pager duty", Label: "Pager duty", Skip: "provisioned"},
		{Type: "kloudfuse_dashboard", ID: "d1", Label: "Errors"},
	}
	assignNames(all)
	var cp Object
	for _, o := range all {
		if o.Type == "kloudfuse_contact_point" {
			cp = o
		}
	}
	f := Filter{Include: []string{"kloudfuse_contact_point.pager_duty"}}
	if !f.wants(cp.Type, cp.Name, cp.ID) {
		t.Errorf("a skipped object matches by its resource name %q", cp.Name)
	}
	ids := Filter{IDs: map[string][]string{"kloudfuse_dashboard": {"d1", "gone"}}, Exclude: []string{"kloudfuse_dashboard.errors"}}
	if got := ids.missingIDs(all); !reflect.DeepEqual(got, [][2]string{{"kloudfuse_dashboard", "gone"}}) {
		t.Errorf("an excluded ID was found, so only gone is missing: %v", got)
	}
}
