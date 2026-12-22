package export

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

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
	// The same note on more than three objects is one entry.
	rewrites := map[string][]string{}
	for _, n := range []string{"g1", "g2", "g3", "g4"} {
		plan.ResourceChanges = append(plan.ResourceChanges, change("kloudfuse_alert."+n, "kloudfuse_alert", update,
			map[string]any{"in_sync": false}, map[string]any{"in_sync": true}, &tfjson.Importing{ID: n}))
		rewrites[n] = []string{`ruleGroup: want "tf_` + n + `", have "sre"`}
	}
	// An alert that differs in more than its rule group is a plan change,
	// with what differs; one the provider said nothing about is one too.
	for _, n := range []string{"h", "i"} {
		plan.ResourceChanges = append(plan.ResourceChanges, change("kloudfuse_alert."+n, "kloudfuse_alert", update,
			map[string]any{"in_sync": false}, map[string]any{"in_sync": true}, &tfjson.Importing{ID: n}))
	}
	rewrites["h"] = []string{`ruleGroup: want "tf_h", have "sre"`, `data[0].model.expr: want "a", have "b"`}
	// A step that changes too is expected, with its own note.
	plan.ResourceChanges = append(plan.ResourceChanges, change("kloudfuse_alert.j", "kloudfuse_alert", update,
		map[string]any{"in_sync": false}, map[string]any{"in_sync": true}, &tfjson.Importing{ID: "j"}))
	rewrites["j"] = []string{`ruleGroup: want "tf_j", have "sre"`, `data[0].model.interval: want "20s", have "15s"`}
	got := unexpectedChanges(plan, rewrites)
	for _, p := range got {
		if p.Object == "kloudfuse_alert.j" && !strings.Contains(p.Detail, "query step also changes") {
			t.Errorf("j's note doesn't mention the step: %s", p.Detail)
		}
	}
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
		"attention 4 objects, such as kloudfuse_alert.g1: An alert made in the alert edi",
		"change kloudfuse_alert.h: The first apply rewrites this ",
		"change kloudfuse_alert.i: The plan changes in_sync, and ",
		"attention kloudfuse_alert.j: An alert made in the alert edi",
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

// --clobber leaves a previous export alone once it's in use: applied, under
// git, or reached through a symbolic link.
func TestCheckDirInUse(t *testing.T) {
	export := func(t *testing.T) string {
		t.Helper()
		dir := filepath.Join(t.TempDir(), "out")
		if err := prepareDir(dir, false); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	write := func(t *testing.T, p, content string) {
		t.Helper()
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("planned only", func(t *testing.T) {
		dir := export(t)
		write(t, filepath.Join(dir, "terraform.tfstate"), "") // what a plan leaves
		if _, err := checkDir(dir, true); err != nil {
			t.Errorf("an export that was only planned should be replaceable: %v", err)
		}
	})
	t.Run("applied", func(t *testing.T) {
		dir := export(t)
		write(t, filepath.Join(dir, "terraform.tfstate"), `{"version":4,"resources":[{"type":"kloudfuse_folder"}]}`)
		if _, err := checkDir(dir, true); err == nil || !strings.Contains(err.Error(), "holds Terraform state") {
			t.Errorf("got %v", err)
		}
	})
	t.Run("backend block", func(t *testing.T) {
		dir := export(t)
		write(t, filepath.Join(dir, "backend.tf"), "terraform {\n  backend \"s3\" {\n    bucket = \"b\"\n  }\n}\n")
		if _, err := checkDir(dir, true); err == nil || !strings.Contains(err.Error(), "configures a backend") {
			t.Errorf("got %v", err)
		}
	})
	t.Run("cloud block", func(t *testing.T) {
		dir := export(t)
		write(t, filepath.Join(dir, "provider.tf"), "terraform {\n  cloud {\n    organization = \"o\"\n  }\n}\n")
		if _, err := checkDir(dir, true); err == nil || !strings.Contains(err.Error(), "configures a backend") {
			t.Errorf("got %v", err)
		}
	})
	t.Run("backend in JSON", func(t *testing.T) {
		dir := export(t)
		write(t, filepath.Join(dir, "backend.tf.json"), `{"terraform": {"backend": {"s3": {"bucket": "b"}}}}`)
		if _, err := checkDir(dir, true); err == nil || !strings.Contains(err.Error(), "configures a backend") {
			t.Errorf("got %v", err)
		}
	})
	t.Run("unreadable configuration", func(t *testing.T) {
		if os.Getuid() == 0 {
			t.Skip("root reads any file")
		}
		dir := export(t)
		p := filepath.Join(dir, "backend.tf")
		write(t, p, "x")
		if err := os.Chmod(p, 0); err != nil {
			t.Fatal(err)
		}
		if _, err := checkDir(dir, true); err == nil || !strings.Contains(err.Error(), "can't be read") {
			t.Errorf("got %v", err)
		}
	})
	t.Run("initialized remote backend", func(t *testing.T) {
		dir := export(t)
		if err := os.Mkdir(filepath.Join(dir, ".terraform"), 0o755); err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(dir, ".terraform", "terraform.tfstate"), `{"version":3,"backend":{"type":"gcs","config":{}}}`)
		if _, err := checkDir(dir, true); err == nil || !strings.Contains(err.Error(), "gcs backend") {
			t.Errorf("got %v", err)
		}
	})
	t.Run("git", func(t *testing.T) {
		dir := export(t)
		if err := os.Mkdir(filepath.Join(dir, ".git"), 0o755); err != nil {
			t.Fatal(err)
		}
		if _, err := checkDir(dir, true); err == nil || !strings.Contains(err.Error(), "git checkout") {
			t.Errorf("got %v", err)
		}
	})
	t.Run("symlink", func(t *testing.T) {
		dir := export(t)
		link := filepath.Join(t.TempDir(), "link")
		if err := os.Symlink(dir, link); err != nil {
			t.Fatal(err)
		}
		if _, err := checkDir(link, true); err == nil || !strings.Contains(err.Error(), "symbolic link") {
			t.Errorf("got %v", err)
		}
	})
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
	if _, err := os.Stat(filepath.Join(abs, markerFile)); err != nil {
		t.Errorf("prepareDir should leave the marker: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "x.tf"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	// A previous export: replaced only with --clobber.
	if _, err := checkDir(dir, false); err == nil || !strings.Contains(err.Error(), "--clobber") {
		t.Errorf("a previous export needs --clobber: %v", err)
	}
	if _, err := checkDir(dir, true); err != nil {
		t.Fatal(err)
	}
	if err := prepareDir(abs, true); err != nil {
		t.Fatal(err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 1 || entries[0].Name() != markerFile {
		t.Errorf("prepareDir should empty it but for the marker: %v", entries)
	}

	// Any other non-empty directory is left alone, even with --clobber.
	other := t.TempDir()
	if err := os.Mkdir(filepath.Join(other, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, clobber := range []bool{false, true} {
		if _, err := checkDir(other, clobber); err == nil || !strings.Contains(err.Error(), "isn't a previous export") {
			t.Errorf("clobber=%v: %v", clobber, err)
		}
		if err := prepareDir(other, clobber); err == nil {
			t.Errorf("clobber=%v: prepareDir emptied a directory that isn't an export", clobber)
		}
	}
	if _, err := os.Stat(filepath.Join(other, ".git")); err != nil {
		t.Errorf(".git was removed: %v", err)
	}
}

func TestKeepStoredStrings(t *testing.T) {
	path := filepath.Join(t.TempDir(), resourcesFile)
	src := `resource "kloudfuse_dashboard" "d" {
  config_json = jsonencode({ schemaVersion = 30, alpha = 0.5 })
  folder      = "x"
}

resource "kloudfuse_contact_point" "c" {
  name = "c"
  integration {
    settings = jsonencode({ n = 30 })
    type     = "webhook"
  }
  integration {
    settings = jsonencode({ ok = true })
    type     = "email"
  }
}
`
	if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	imp := &tfjson.Importing{ID: "x"}
	plan := &tfjson.Plan{ResourceChanges: []*tfjson.ResourceChange{
		{Address: "kloudfuse_dashboard.d", Change: &tfjson.Change{Importing: imp,
			Before: map[string]any{"config_json": `{"alpha":5e-1,"schemaVersion":3e1}`, "folder": "x"},
			After:  map[string]any{"config_json": `{"alpha":0.5,"schemaVersion":30}`, "folder": "x"}}},
		{Address: "kloudfuse_contact_point.c", Change: &tfjson.Change{Importing: imp,
			Before: map[string]any{"name": "c", "integration": []any{
				map[string]any{"settings": `{"n":3e1}`}, map[string]any{"settings": `{"ok":true}`}}},
			After: map[string]any{"name": "c", "integration": []any{
				map[string]any{"settings": `{"n":30}`}, map[string]any{"settings": `{"ok":true}`}}}}},
	}}
	if err := keepStoredStrings(path, plan); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(path)
	got := string(b)
	for _, want := range []string{
		`config_json = "{\"alpha\":5e-1,\"schemaVersion\":3e1}"`,
		`settings = "{\"n\":3e1}"`,
		// Unchanged ones keep Terraform's jsonencode.
		`settings = jsonencode({ ok = true })`,
	} {
		if !strings.Contains(strings.Join(strings.Fields(got), " "), strings.Join(strings.Fields(want), " ")) {
			t.Errorf("lacks %s:\n%s", want, got)
		}
	}
}

func TestMentionedObject(t *testing.T) {
	objs := []Object{
		{Type: "kloudfuse_alert", Name: "legacy", ID: "legacy-alert"},
		{Type: "kloudfuse_folder", Name: "x", ID: "dup"},
		{Type: "kloudfuse_contact_point", Name: "y", ID: "dup"},
		{Type: "kloudfuse_saved_query", Name: "old", ID: "22e3b1e4-2408-4387-9669-0ed230fea3e4"},
		{Type: "kloudfuse_team", Name: "odd", ID: "a/b c"},
		{Type: "kloudfuse_dashboard", Name: "d1", ID: "1"},
	}
	for msg, want := range map[string]string{
		`Unsupported alert rule: alert rule "legacy-alert" has no kfuseAlertVersion annotation`: "kloudfuse_alert.legacy",
		`While attempting to import to "kloudfuse_folder.x", ...`:                               "kloudfuse_folder.x",
		`"dup" isn't a valid name`: "", // two objects have that ID
		`something else`:           "",
		// The saved query error puts the ID in parentheses.
		`Unsupported saved query: Saved query "test debug logs" (22e3b1e4-2408-4387-9669-0ed230fea3e4) can't be managed`: "kloudfuse_saved_query.old",
		// A request path, escaped as in the URL.
		`Failed to read team: GET /rbac/groups/a%2Fb%20c: server redirected`: "kloudfuse_team.odd",
		"`1` isn't a dashboard uid": "kloudfuse_dashboard.d1",
		// A bare short ID elsewhere in a message isn't a mention.
		`Failed: 1 error occurred`: "",
	} {
		if got := mentionedObject(msg, objs); got != want {
			t.Errorf("%q: got %q, want %q", msg, got, want)
		}
	}
}

func TestTransientError(t *testing.T) {
	for msg, want := range map[string]bool{
		"GET /grafana/api/dashboards/uid/x: 401: Unauthorized":                                         true,
		"POST /config/graph/api: 503: Service Unavailable":                                             true,
		"Get \"https://x\": context deadline exceeded":                                                 true,
		"reading response: unexpected EOF":                                                             true,
		"Get \"https://x/api\": EOF":                                                                   true,
		"write tcp 10.0.0.1:443: write: broken pipe":                                                   true,
		`Get "https://x": x509: certificate signed by unknown authority`:                               true,
		`Get "https://x": net/http: request canceled (Client.Timeout exceeded while awaiting headers)`: true,
		"dial tcp 10.0.0.1:443: connect: operation timed out":                                          true,
		// An object's error that names one with such a word isn't the install's.
		`Unsupported dashboard: "forbidden_requests" isn't one the editor wrote`:       false,
		`Cannot import non-existent remote object kloudfuse_alert.unauthorized_logins`: false,
		"Unsupported alert rule: alert rule \"x\" has no annotation":                   false,
		"Cannot import non-existent remote object":                                     false,
	} {
		if got := transientError(nil, []string{msg}) != ""; got != want {
			t.Errorf("%q: got %v", msg, got)
		}
	}
}

// A dropped connection on one object's read fails the run rather than
// dropping the object as if it couldn't be imported.
func TestTransientErrorByAddress(t *testing.T) {
	byAddr := map[string]string{
		"kloudfuse_dashboard.a": "Unsupported dashboard",
		"kloudfuse_dashboard.b": "reading response: unexpected EOF",
	}
	if got := transientError(byAddr, nil); got != "kloudfuse_dashboard.b: reading response: unexpected EOF" {
		t.Errorf("got %q", got)
	}
}

func TestSummarize(t *testing.T) {
	msgs := []string{"Duplicate Set Element:\n  logs", strings.Repeat("x", 300), "three", "four", "five"}
	got := summarize(msgs)
	for _, want := range []string{"5 errors don't name an object: Duplicate Set Element: logs; ", strings.Repeat("x", 200) + "…; three; and 2 more"} {
		if !strings.Contains(got, want) {
			t.Errorf("got %q, want it to contain %q", got, want)
		}
	}
	// Cut by character, not byte.
	if got := summarize([]string{strings.Repeat("é", 300)}); !utf8.ValidString(got) || !strings.Contains(got, strings.Repeat("é", 200)+"…") {
		t.Errorf("got %q", got)
	}
	if got := summarize([]string{"one"}); got != "1 error doesn't name an object: one" {
		t.Errorf("got %q", got)
	}
}

func TestUnmatchedPatternsAndCase(t *testing.T) {
	objs := []Object{{Type: "kloudfuse_dashboard", Name: "sre_errors", ID: "Sre-Errors"}}
	f := Filter{Include: []string{"kloudfuse_dashboard.SRE*", "kloudfuse_folder.nope*"}}
	// Resource names match without regard to case.
	if !f.wants("kloudfuse_dashboard", "sre_errors", "Sre-Errors") {
		t.Error("kloudfuse_dashboard.SRE* should match sre_errors")
	}
	if got := f.unmatchedPatterns(objs); len(got) != 1 || got[0] != "kloudfuse_folder.nope*" {
		t.Errorf("got %v", got)
	}
}

func TestRedactURL(t *testing.T) {
	if got := redactURL("https://user:secret@kfuse.example.com/x"); got != "https://kfuse.example.com/x" {
		t.Errorf("got %q", got)
	}
	if got := redactURL("https://kfuse.example.com"); got != "https://kfuse.example.com" {
		t.Errorf("got %q", got)
	}
}

func TestWriteProviderFile(t *testing.T) {
	dir := t.TempDir()
	for _, c := range []struct {
		version    string
		unreleased bool
		want       string
	}{
		{"v1.2.0", false, `version = "1.2.0"`},
		{"dev", false, ""},
		{"1.0.0-SNAPSHOT-d286fbb", true, ""},
		// A tagged release is pinned whatever its version says.
		{"1.1.0-SNAPSHOT.1", false, `version = "1.1.0-SNAPSHOT.1"`},
		{"1.1.0-rc1", false, `version = "1.1.0-rc1"`},
	} {
		version, want := c.version, c.want
		p := filepath.Join(dir, version+".tf")
		if err := writeProviderFile(p, version, c.unreleased); err != nil {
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

// A run that stopped on an error says so first, and doesn't tell anyone to
// apply.
func TestReportFailure(t *testing.T) {
	dir := t.TempDir()
	cfg := Config{OutputDir: dir, now: func() time.Time { return time.Unix(0, 0) }}
	res := &Result{Exported: map[string]int{"kloudfuse_folder": 2}, Failure: "terraform plan: GET /x: 401: the install's login page"}
	if err := writeReport(cfg, res); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(dir, reportFile))
	report := string(b)
	if !strings.Contains(report, "## The run failed") || !strings.Contains(report, "401: the install's login page") {
		t.Errorf("report:\n%s", report)
	}
	if strings.Contains(report, "terraform apply") {
		t.Errorf("a failed run's report says to apply:\n%s", report)
	}
}
