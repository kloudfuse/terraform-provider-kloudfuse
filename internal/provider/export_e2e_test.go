package provider

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

// The exporter's end-to-end tests run the real kloudfuse-tf-export and
// terraform binaries against the fake install, with Terraform using a
// provider built from this checkout (dev_overrides). They need terraform on
// PATH, as the other tests here do.

var (
	exportBinsOnce sync.Once
	exportBinsDir  string
	exportBinsErr  error
)

// TestMain makes the directory exportBins builds into, and removes it.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "kloudfuse-tf-export-bins")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	exportBinsDir = dir
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

// exportBins builds the provider and the exporter once per test run.
func exportBins(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("terraform"); err != nil {
		t.Skip("terraform isn't on PATH")
	}
	if testing.Short() {
		t.Skip("builds binaries; skipped with -short")
	}
	exportBinsOnce.Do(func() {
		dir := exportBinsDir
		// The provider goes into a filesystem mirror in the unpacked layout,
		// so terraform init installs it as it would from the Registry.
		// The provider is built for Terraform's platform, which can differ
		// from Go's (an x86 Go on an arm64 Mac).
		platform, err := terraformPlatform()
		if err != nil {
			exportBinsErr = err
			return
		}
		goos, goarch, _ := strings.Cut(platform, "_")
		provider := filepath.Join("mirror", "registry.terraform.io", "kloudfuse", "kloudfuse", "0.0.1",
			platform, "terraform-provider-kloudfuse_v0.0.1")
		for pkg, out := range map[string]string{
			"github.com/kloudfuse/terraform-provider-kloudfuse":                         provider,
			"github.com/kloudfuse/terraform-provider-kloudfuse/cmd/kloudfuse-tf-export": "kloudfuse-tf-export",
		} {
			cmd := exec.Command("go", "build", "-o", filepath.Join(dir, out), pkg)
			if out == provider {
				cmd.Env = append(os.Environ(), "GOOS="+goos, "GOARCH="+goarch)
			}
			if b, err := cmd.CombinedOutput(); err != nil {
				exportBinsErr = fmt.Errorf("go build %s: %v\n%s", pkg, err, b)
				return
			}
		}
	})
	if exportBinsErr != nil {
		t.Fatal(exportBinsErr)
	}
	return exportBinsDir
}

// terraformPlatform returns the os_arch of the terraform on PATH.
func terraformPlatform() (string, error) {
	out, err := exec.Command("terraform", "version", "-json").Output()
	if err != nil {
		return "", fmt.Errorf("terraform version -json: %w", err)
	}
	var v struct {
		Platform string `json:"platform"`
	}
	if err := json.Unmarshal(out, &v); err != nil {
		return "", fmt.Errorf("terraform version -json: %w", err)
	}
	if v.Platform == "" {
		return runtime.GOOS + "_" + runtime.GOARCH, nil
	}
	return v.Platform, nil
}

type exportRun struct {
	code   int
	stderr string
	dir    string
}

// file returns a file of the export. In .tf files, runs of spaces are one
// space, so checks don't depend on how Terraform aligns a block, which
// differs between versions (1.5 writes JSON as a one-line string where 1.14
// writes jsonencode).
func (r exportRun) file(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(r.dir, name))
	if err != nil {
		t.Fatalf("%s: %v\nexporter output:\n%s", name, err, r.stderr)
	}
	if strings.HasSuffix(name, ".tf") {
		return spaceRuns.ReplaceAllString(string(b), "$1 ")
	}
	return string(b)
}

var spaceRuns = regexp.MustCompile(`(\S) {2,}`)

// runExport runs kloudfuse-tf-export against the fake into a new directory.
func runExport(t *testing.T, f *fakeUMS, args ...string) exportRun {
	t.Helper()
	bins := exportBins(t)
	work := t.TempDir()
	cliConfig := filepath.Join(work, "terraformrc")
	if err := os.WriteFile(cliConfig, []byte(fmt.Sprintf(`provider_installation {
  filesystem_mirror {
    path = %q
    include = ["kloudfuse/kloudfuse"]
  }
  direct {
    exclude = ["kloudfuse/kloudfuse"]
  }
}
`, filepath.Join(bins, "mirror"))), 0o644); err != nil {
		t.Fatal(err)
	}
	tfPath, err := exec.LookPath("terraform")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(work, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(tfPath, filepath.Join(work, "bin", "terraform")); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(work, "out")
	cmd := exec.Command(filepath.Join(bins, "kloudfuse-tf-export"), append([]string{"--output-dir", out}, args...)...)
	cmd.Dir = work
	cmd.Env = append(os.Environ(),
		"KLOUDFUSE_URL="+f.URL(),
		// A trailing newline, as from a file-backed secret, is trimmed as
		// the provider trims it.
		"KLOUDFUSE_TOKEN=test-token\n",
		"TF_CLI_CONFIG_FILE="+cliConfig,
		"TF_IN_AUTOMATION=1",
		"CHECKPOINT_DISABLE=1",
	)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	cmd.Stdout = &stderr
	err = cmd.Run()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return exportRun{code: code, stderr: stderr.String(), dir: out}
}

// seedExportFixtures gives the fake two folders, three dashboards (two titled
// alike, in different folders) and a second contact point next to the
// default one.
func seedExportFixtures(f *fakeUMS) {
	f.addFolder("sre", "SRE")
	f.addFolder("payments", "Payments")
	f.mu.Lock()
	defer f.mu.Unlock()
	for uid, d := range map[string]struct{ title, folder string }{
		"sre-errors":      {"Errors", "sre"},
		"payments-errors": {"Errors", "payments"},
		"overview":        {"Overview", ""},
	} {
		f.dashboards[uid] = &fakeDashboard{
			model:     map[string]any{"uid": uid, "title": d.title, "panels": []any{}, "schemaVersion": 30, "alpha": 0.5},
			folderUID: d.folder,
			version:   1,
		}
	}
	n := f.notif()
	// Two webhooks, in an API order other than the generated blocks' (type,
	// then UID): the report names each by UID.
	n.integrations = append(n.integrations, &client.ContactPointIntegration{
		UID: "pager-2", Name: "Pager duty", Type: "webhook",
		Settings: map[string]any{"url": "https://hooks.example.com/pager-backup",
			"tlsConfig": map[string]any{"clientKey": "key", "insecureSkipVerify": false}},
	}, &client.ContactPointIntegration{
		UID: "pager-1", Name: "Pager duty", Type: "webhook",
		// A nested secret, which Grafana clears on an update.
		Settings: map[string]any{"url": "https://hooks.example.com/pager",
			"hmacConfig": map[string]any{"secret": "s3cr3t", "header": "X-Signature"}},
	})
}

func TestExport_EndToEnd(t *testing.T) {
	f := newFakeUMS(t)
	seedExportFixtures(f)

	run := runExport(t, f)
	if run.code != 0 {
		t.Fatalf("exit %d\n%s\nREPORT.md:\n%s", run.code, run.stderr, run.file(t, "REPORT.md"))
	}

	imports := run.file(t, "imports.tf")
	for _, want := range []string{
		"to = kloudfuse_folder.payments",
		"to = kloudfuse_folder.sre",
		// Same title: named in import ID order.
		"to = kloudfuse_dashboard.errors\n  id = \"payments-errors\"",
		"to = kloudfuse_dashboard.errors_2\n  id = \"sre-errors\"",
		"to = kloudfuse_dashboard.overview",
		"to = kloudfuse_contact_point.default_email",
		"to = kloudfuse_contact_point.pager_duty\n  id = \"Pager duty\"",
	} {
		if !strings.Contains(imports, want) {
			t.Errorf("imports.tf lacks %q:\n%s", want, imports)
		}
	}
	// Tidied: one file per area, references instead of IDs, JSON in files,
	// and no null or default attributes.
	if _, err := os.Stat(filepath.Join(run.dir, "resources.tf")); !os.IsNotExist(err) {
		t.Errorf("resources.tf should be split into area files: %v", err)
	}
	folders := run.file(t, "folders.tf")
	dashboards := run.file(t, "dashboards.tf")
	alerting := run.file(t, "alerting.tf")
	for file, wants := range map[string][]string{
		folders: {`resource "kloudfuse_folder" "sre" {`, `title = "SRE"`},
		dashboards: {
			`resource "kloudfuse_dashboard" "errors_2" {`,
			`config_json = file("${path.module}/dashboards/errors_2.json")`,
			"folder = kloudfuse_folder.sre.uid",
			"folder = kloudfuse_folder.payments.uid",
		},
		alerting: {`resource "kloudfuse_contact_point" "pager_duty" {`, `uid = "pager-1"`},
	} {
		for _, want := range wants {
			if !strings.Contains(file, want) {
				t.Errorf("lacks %q:\n%s", want, file)
			}
		}
	}
	for _, file := range []string{folders, dashboards, alerting} {
		for _, unwanted := range []string{"= null", "__generated__", "overwrite", "mute_timings = []", "disable_resolve_message = false"} {
			if strings.Contains(file, unwanted) {
				t.Errorf("has %q:\n%s", unwanted, file)
			}
		}
	}
	if j := run.file(t, filepath.Join("dashboards", "errors_2.json")); !strings.Contains(j, `"uid":"sre-errors"`) {
		t.Errorf("dashboards/errors_2.json: %s", j)
	}
	provider := run.file(t, "provider.tf")
	if !strings.Contains(provider, `source = "kloudfuse/kloudfuse"`) || strings.Contains(provider, "version") {
		t.Errorf("provider.tf: a dev build pins no version:\n%s", provider)
	}
	report := run.file(t, "REPORT.md")
	for _, want := range []string{
		"| `kloudfuse_contact_point` | 2 |",
		"| `kloudfuse_dashboard` | 3 |",
		"| `kloudfuse_folder` | 2 |",
		"## Needs attention before applying",
		"| `kloudfuse_contact_point` | all 2 | Secrets can't be read back",
		// The fake's contact points have no routes, so applying adds them.
		"| `kloudfuse_contact_point` | kloudfuse_contact_point.pager_duty | Its route in the notification policy tree is missing",
		"## Must fix before applying",
		"| `kloudfuse_contact_point` | Pager duty | Add these secrets to the integration's `secure_settings` before applying: " +
			"`tlsConfig.clientKey` in the webhook integration with `uid = \"pager-2\"`; `hmacConfig.secret` in the webhook integration with `uid = \"pager-1\"`.",
	} {
		if !strings.Contains(report, want) {
			t.Errorf("REPORT.md lacks %q:\n%s", want, report)
		}
	}
	if strings.Contains(report, "## Plan changes") {
		t.Errorf("the verify plan found changes:\n%s", report)
	}
}

func TestExport_Filters(t *testing.T) {
	f := newFakeUMS(t)
	seedExportFixtures(f)

	t.Run("include and exclude", func(t *testing.T) {
		// A relative --terraform path is relative to where the command runs,
		// not to the output directory Terraform runs in.
		run := runExport(t, f, "--include", "kloudfuse_dashboard.*", "--exclude", "kloudfuse_dashboard.overview",
			"--terraform", "./bin/terraform")
		if run.code != 0 {
			t.Fatalf("exit %d\n%s", run.code, run.stderr)
		}
		imports := run.file(t, "imports.tf")
		if strings.Count(imports, "import {") != 2 || strings.Contains(imports, "overview") || strings.Contains(imports, "kloudfuse_folder") {
			t.Errorf("want the two Errors dashboards only:\n%s", imports)
		}
	})

	t.Run("IDs file", func(t *testing.T) {
		ids := filepath.Join(t.TempDir(), "ids.txt")
		if err := os.WriteFile(ids, []byte("# objects to move\nkloudfuse_dashboard overview\nkloudfuse_contact_point Pager duty\nkloudfuse_folder gone\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		run := runExport(t, f, "--ids-file", ids)
		if run.code != 0 {
			t.Fatalf("exit %d\n%s", run.code, run.stderr)
		}
		imports := run.file(t, "imports.tf")
		if strings.Count(imports, "import {") != 2 || !strings.Contains(imports, `id = "overview"`) || !strings.Contains(imports, `id = "Pager duty"`) {
			t.Errorf("want exactly the overview dashboard and the Pager duty contact point:\n%s", imports)
		}
		if report := run.file(t, "REPORT.md"); !strings.Contains(report, "| `kloudfuse_folder` | gone | It's in the IDs file") {
			t.Errorf("REPORT.md should report the missing folder:\n%s", report)
		}
	})

	t.Run("folder", func(t *testing.T) {
		run := runExport(t, f, "--folder", "SRE")
		if run.code != 0 {
			t.Fatalf("exit %d\n%s", run.code, run.stderr)
		}
		imports := run.file(t, "imports.tf")
		if strings.Count(imports, "import {") != 3 || !strings.Contains(imports, "to = kloudfuse_folder.sre") ||
			!strings.Contains(imports, "to = kloudfuse_folder_permission.sre") || !strings.Contains(imports, `id = "sre-errors"`) {
			t.Errorf("want the SRE folder, its permissions and its dashboard only:\n%s", imports)
		}
		// Only folders were requested, so the dashboard references its folder.
		if d := run.file(t, "dashboards.tf"); !strings.Contains(d, "kloudfuse_folder.sre.uid") {
			t.Errorf("dashboards.tf:\n%s", d)
		}
		// An unknown folder fails before --clobber empties the directory.
		cmd := exec.Command(filepath.Join(exportBins(t), "kloudfuse-tf-export"), "--output-dir", run.dir, "--clobber", "--folder", "Nope")
		cmd.Env = append(os.Environ(), "KLOUDFUSE_URL="+f.URL(), "KLOUDFUSE_TOKEN=test-token")
		out, err := cmd.CombinedOutput()
		if err == nil || !strings.Contains(string(out), `no folder has the uid or path "Nope"`) {
			t.Errorf("an unknown folder should fail, got %v:\n%s", err, out)
		}
		if _, err := os.Stat(filepath.Join(run.dir, "imports.tf")); err != nil {
			t.Errorf("the failed run emptied the output directory: %v", err)
		}
	})

	t.Run("IDs file and exclude", func(t *testing.T) {
		ids := filepath.Join(t.TempDir(), "ids.txt")
		if err := os.WriteFile(ids, []byte("kloudfuse_dashboard overview\nkloudfuse_contact_point Pager duty\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		run := runExport(t, f, "--ids-file", ids, "--exclude", "kloudfuse_contact_point.*")
		if run.code != 0 {
			t.Fatalf("exit %d\n%s", run.code, run.stderr)
		}
		// An object in the IDs file that a pattern leaves out is reported.
		if report := run.file(t, "REPORT.md"); !strings.Contains(report, "| `kloudfuse_contact_point` | Pager duty | It's in the IDs file, but --include or --exclude leaves it out.") {
			t.Errorf("REPORT.md:\n%s", report)
		}
	})

	t.Run("not empty", func(t *testing.T) {
		run := runExport(t, f, "--include", "kloudfuse_folder.*")
		if run.code != 0 {
			t.Fatalf("exit %d\n%s", run.code, run.stderr)
		}
		// A second run into the same directory is refused without --clobber.
		cmd := exec.Command(filepath.Join(exportBins(t), "kloudfuse-tf-export"), "--output-dir", run.dir)
		cmd.Env = append(os.Environ(), "KLOUDFUSE_URL="+f.URL(), "KLOUDFUSE_TOKEN=test-token")
		out, err := cmd.CombinedOutput()
		if err == nil || !strings.Contains(string(out), "holds a previous export; pass --clobber") {
			t.Errorf("want a refusal, got %v:\n%s", err, out)
		}
		// A directory that isn't an export is left alone even with --clobber.
		other := t.TempDir()
		if err := os.WriteFile(filepath.Join(other, "keep.txt"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		cmd = exec.Command(filepath.Join(exportBins(t), "kloudfuse-tf-export"), "--output-dir", other, "--clobber")
		cmd.Env = append(os.Environ(), "KLOUDFUSE_URL="+f.URL(), "KLOUDFUSE_TOKEN=test-token")
		out, err = cmd.CombinedOutput()
		if err == nil || !strings.Contains(string(out), "isn't a previous export") {
			t.Errorf("want a refusal, got %v:\n%s", err, out)
		}
		if _, err := os.Stat(filepath.Join(other, "keep.txt")); err != nil {
			t.Errorf("the directory was emptied: %v", err)
		}
	})

	t.Run("nothing matches", func(t *testing.T) {
		run := runExport(t, f, "--include", "kloudfuse_dashboard.nope*")
		if run.code == 0 || !strings.Contains(run.stderr, "no object matches the filters") {
			t.Errorf("want a failure, got %d:\n%s", run.code, run.stderr)
		}
		// Nothing is written, so nothing points at a report.
		if strings.Contains(run.stderr, "REPORT.md") {
			t.Errorf("the output mentions a report that wasn't written:\n%s", run.stderr)
		}
		if _, err := os.Stat(filepath.Join(run.dir, "REPORT.md")); !os.IsNotExist(err) {
			t.Errorf("REPORT.md: %v", err)
		}
	})
}

// A type that can't be listed fails the run, after exporting the others.
func TestExport_ListingFailure(t *testing.T) {
	f := newFakeUMS(t)
	seedExportFixtures(f)
	f.withNotif(func(n *fakeNotifications) { n.failContactPointList = true })
	run := runExport(t, f)
	if run.code == 0 || !strings.Contains(run.stderr, "couldn't be listed") {
		t.Fatalf("want exit 1, got %d:\n%s", run.code, run.stderr)
	}
	report := run.file(t, "REPORT.md")
	if !strings.Contains(report, "| `kloudfuse_contact_point` | (all) | Listing failed") || !strings.Contains(report, "| `kloudfuse_dashboard` | 3 |") {
		t.Errorf("REPORT.md:\n%s", report)
	}
}

// Import errors that can't be put down to one object by their text are
// isolated by halving the imports, and the run goes on without those objects.
func TestExport_IsolateFailure(t *testing.T) {
	f := newFakeUMS(t)
	seedExportFixtures(f)
	// Two objects share the ID "a/b", which neither import accepts: the
	// contact point's error quotes the ID both have, and the folder's (a
	// schema check) quotes nothing.
	f.addFolder("a/b", "Slashed")
	f.withNotif(func(n *fakeNotifications) {
		n.integrations = append(n.integrations, &client.ContactPointIntegration{
			UID: "slash-1", Name: "a/b", Type: "email", Settings: map[string]any{"addresses": "x@example.com"},
		})
	})
	run := runExport(t, f, "--include", "kloudfuse_folder.*,kloudfuse_contact_point.*")
	if run.code != 0 {
		t.Fatalf("exit %d\n%s\n%s", run.code, run.stderr, run.file(t, "REPORT.md"))
	}
	// The search leaves out the folder whose error names it, tries each type
	// on its own first, and the log counts the errors rather than listing
	// them.
	for _, want := range []string{"1 error doesn't name an object", "Checking the 2 kloudfuse_folder imports."} {
		if !strings.Contains(run.stderr, want) {
			t.Errorf("the output lacks %q:\n%s", want, run.stderr)
		}
	}
	imports := run.file(t, "imports.tf")
	if strings.Contains(imports, `"a/b"`) || strings.Count(imports, "import {") != 4 {
		t.Errorf("want the two folders and two contact points that import, and neither a/b:\n%s", imports)
	}
	report := run.file(t, "REPORT.md")
	for _, want := range []string{
		"| `kloudfuse_folder` | Slashed | Invalid Attribute Value Match",
		"| `kloudfuse_contact_point` | a/b | Invalid import ID",
	} {
		if !strings.Contains(report, want) {
			t.Errorf("REPORT.md lacks %q:\n%s", want, report)
		}
	}
}

// An object whose import fails is reported, and the others still export.
func TestExport_ImportFailure(t *testing.T) {
	f := newFakeUMS(t)
	seedExportFixtures(f)
	f.mu.Lock()
	f.extraSearchHits = []client.SearchHit{{UID: "vanished", Title: "Vanished", Type: "dash-db"}}
	f.mu.Unlock()

	run := runExport(t, f, "--include", "kloudfuse_dashboard.*")
	if run.code != 0 {
		t.Fatalf("exit %d\n%s", run.code, run.stderr)
	}
	imports := run.file(t, "imports.tf")
	if strings.Contains(imports, "vanished") || strings.Count(imports, "import {") != 3 {
		t.Errorf("want the three readable dashboards only:\n%s", imports)
	}
	report := run.file(t, "REPORT.md")
	for _, want := range []string{"| `kloudfuse_dashboard` | 3 |", "## Not exported", "| `kloudfuse_dashboard` | Vanished |"} {
		if !strings.Contains(report, want) {
			t.Errorf("REPORT.md lacks %q:\n%s", want, report)
		}
	}
}

// seedAccessAndAlertingFixtures gives the fake one of each access and
// alerting object: a policy mapped to a team and a user, the team with that
// user as a member, a service account with a token, query priority rows on
// the team, a mute timing, a message template, and an alert written by the
// alert editor (firebird's threshold_basic fixture) in the SRE folder,
// notifying an "oncall" contact point.
func seedAccessAndAlertingFixtures(t *testing.T, f *fakeUMS) {
	t.Helper()
	f.setPolicy(client.Policy{Name: "readers", Scope: &client.PolicyScope{Type: "all",
		Filters: []client.PolicyFilter{{Key: "kf_stream", Op: "=~", Value: "logs"}}}})
	// Saved elsewhere with a stream named twice: it exports, once.
	f.setPolicy(client.Policy{Name: "repeats", Scope: &client.PolicyScope{Type: "all",
		Filters: []client.PolicyFilter{{Key: "kf_stream", Op: "=~", Value: "logs|metrics|logs"}}}})
	f.createTeam("payments", "payments@example.com")
	f.addUser("Ana@example.com")
	f.addTeamMember("payments", "ana@example.com", "Member")
	f.addMapping("readers", "payments")
	f.addUserMapping("readers", "ana@example.com")
	f.mu.Lock()
	f.qp[client.EntityTypeTeam+"|payments"] = client.QuerySlots{
		client.QueryClassInteractive: {"*": qslot("high", 60000)},
	}
	f.mu.Unlock()

	// "aci" is listed before "ci", so UMS's by-name substring search
	// resolves "ci" to it (kloudfuse/bugzilla#1831): ci's tokens can't be
	// listed safely, while aci's can.
	f.mu.Lock()
	f.sas = nil
	f.mu.Unlock()
	f.addSA("aci")
	f.addSA("ci")
	f.addToken("aci", "build", 0)

	alert := func(fixture, uid string) []client.AlertRule {
		b, err := os.ReadFile(filepath.Join("..", "alerts", "testdata", "firebird", fixture))
		if err != nil {
			t.Fatal(err)
		}
		var fx struct {
			Expected struct {
				Main    client.AlertRule `json:"main"`
				Warning client.AlertRule `json:"warning"`
			} `json:"expected"`
		}
		if err := json.Unmarshal(b, &fx); err != nil {
			t.Fatal(err)
		}
		rules := []client.AlertRule{fx.Expected.Main}
		if fx.Expected.Warning != nil {
			rules = append(rules, fx.Expected.Warning)
		}
		mainUID, _ := fx.Expected.Main["uid"].(string)
		for _, r := range rules {
			ruleUID, _ := r["uid"].(string)
			r["uid"] = strings.Replace(ruleUID, mainUID, uid, 1)
			r["folderUID"], r["ruleGroup"] = "sre", "tf_"+uid
			if a := r.Annotations(); a != nil && a["parentRuleUid"] != nil {
				a["parentRuleUid"] = uid
			}
		}
		return rules
	}
	rules := append(alert("threshold_basic.json", "cpu-alert"), alert("apm_warning.json", "apm-alert")...)
	// The alert editor puts an alert in a rule group shared with others, not
	// the provider's tf_<uid>, so it imports with in_sync false.
	rules[0]["ruleGroup"] = "sre-alerts"
	// One the alert editor didn't write (no kfuseAlertVersion), which the
	// provider refuses to import, and one provisioned from a file.
	legacy := alert("threshold_basic.json", "legacy-alert")[0]
	delete(legacy.Annotations(), "kfuseAlertVersion")
	legacy["title"] = "Legacy CPU"
	provisioned := alert("threshold_basic.json", "file-alert")[0]
	provisioned["title"], provisioned["provenance"] = "From a file", "file"
	rules = append(rules, legacy, provisioned)

	// Query priority rows on a user and a service account too; the other
	// entities have none (user-mgmt-service answers every class, empty).
	f.addUser("admin@example.com")
	f.mu.Lock()
	f.qp[client.EntityTypeUser+"|ana@example.com"] = client.QuerySlots{client.QueryClassInteractive: {"*": qslot("low", 30000)}}
	f.qp[client.EntityTypeServiceAccount+"|aci"] = client.QuerySlots{client.QueryClassMachine: {"*": qslot("medium", 30000)}}
	f.mu.Unlock()
	f.withNotif(func(n *fakeNotifications) {
		n.integrations = append(n.integrations, &client.ContactPointIntegration{
			UID: "oncall-1", Name: "oncall", Type: "email", Settings: map[string]any{"addresses": "oncall@example.com"},
		})
		n.muteTimings["Nights"] = client.MuteTiming{Name: "Nights", TimeIntervals: []client.TimeInterval{{
			Times: []client.TimeRange{{StartTime: "22:00", EndTime: "23:59"}},
		}}}
		n.templates["tmpl-footer"] = &client.TemplateGroup{
			Metadata: client.TemplateMetadata{Name: "tmpl-footer", ResourceVersion: "1"},
			Spec:     client.TemplateSpec{Title: "footer", Content: `{{ define "footer" }}Kloudfuse{{ end }}`},
		}
		n.templates["tmpl-file"] = &client.TemplateGroup{
			Metadata: client.TemplateMetadata{Name: "tmpl-file", ResourceVersion: "1",
				Annotations: map[string]string{"grafana.com/provenance": "file"}},
			Spec: client.TemplateSpec{Title: "from_file", Content: `{{ define "from_file" }}x{{ end }}`},
		}
		n.muteTimings["Provisioned"] = client.MuteTiming{Name: "Provisioned", Provenance: "file", TimeIntervals: []client.TimeInterval{{
			Weekdays: []string{"saturday"},
		}}}
		n.rules = append(n.rules, rules...)
		n.alerts().intervals[alertGroupKey{"sre", "sre-alerts"}] = 60
		n.alerts().intervals[alertGroupKey{"sre", "tf_apm-alert"}] = 60
		n.alerts().intervals[alertGroupKey{"sre", "tf_legacy-alert"}] = 60
		n.alerts().intervals[alertGroupKey{"sre", "tf_file-alert"}] = 60
	})
}

func TestExport_AccessAndAlerting(t *testing.T) {
	f := newFakeUMS(t)
	seedExportFixtures(f)
	seedAccessAndAlertingFixtures(t, f)

	run := runExport(t, f)
	if run.code != 0 {
		t.Fatalf("exit %d\n%s\nREPORT.md:\n%s", run.code, run.stderr, run.file(t, "REPORT.md"))
	}
	imports := run.file(t, "imports.tf")
	for _, want := range []string{
		`id = "readers"`,
		`id = "payments"`,
		`id = "ana@example.com"`,
		`id = "ci"`,
		`id = "aci/build"`,
		`id = "apm-alert"`,
		`id = "team/payments"`,
		`id = "user/ana@example.com"`,
		`id = "service_account/aci"`,
		`id = "class-defaults"`,
		"to = kloudfuse_folder_permission.sre",
		`id = "cpu-alert"`,
		`id = "Nights"`,
		`id = "footer"`,
	} {
		if !strings.Contains(imports, want) {
			t.Errorf("imports.tf lacks %q:\n%s", want, imports)
		}
	}
	access := run.file(t, "access.tf")
	alerting := run.file(t, "alerting.tf")
	for file, wants := range map[string][]string{
		access: {
			"members = [kloudfuse_user.ana_example_com.email]",
			"policies = [kloudfuse_policy.readers.name]",
			`streams = ["logs", "metrics"]`,
			"service_account = kloudfuse_service_account.aci.name",
			"entity_name = kloudfuse_team.payments.name",
			"entity_name = kloudfuse_user.ana_example_com.email",
			"entity_name = kloudfuse_service_account.aci.name",
		},
		alerting: {
			"folder = kloudfuse_folder.sre.uid",
			"contact_points = [kloudfuse_contact_point.oncall.name]",
			`resource "kloudfuse_mute_timing" "nights"`,
			`resource "kloudfuse_message_template" "footer"`,
		},
		run.file(t, "install.tf"): {`resource "kloudfuse_query_class_defaults" "class_defaults"`},
		run.file(t, "folders.tf"): {"= kloudfuse_folder.sre.uid"},
	} {
		for _, want := range wants {
			if !strings.Contains(file, want) {
				t.Errorf("lacks %q:\n%s", want, file)
			}
		}
	}
	// A warning rule goes with its main alert, not as an alert of its own.
	if strings.Contains(imports, `id = "apm-alert-w"`) {
		t.Errorf("the warning rule was exported as an alert:\n%s", imports)
	}
	if !strings.Contains(alerting, "warning {") {
		t.Errorf("the APM alert should carry its warning block:\n%s", alerting)
	}
	report := run.file(t, "REPORT.md")
	// The editor-grouped alert plans in_sync, which is explained, not a
	// failure; the one already in tf_<uid> doesn't.
	if n := strings.Count(report, "| An alert made in the alert editor is in a rule group it shares with others"); n != 1 {
		t.Errorf("want one in_sync note, got %d:\n%s", n, report)
	}
	for _, want := range []string{
		"| `kloudfuse_alert` | 2 |",
		"| `kloudfuse_service_account_token` | ci (tokens) | Its tokens can't be listed safely",
		"| `kloudfuse_query_class_defaults` | class defaults | Install-wide",
		"| `kloudfuse_team` | all 1 | Applying makes Terraform own each team's `members`",
		"| `kloudfuse_service_account_token` | all 1 | A token's key can't be read back",
		// The provider refuses the legacy alert, quoting its uid: reported,
		// and the rest still export.
		"| `kloudfuse_alert` | Legacy CPU | Unsupported alert rule",
		"| `kloudfuse_alert` | From a file | It's provisioned from a file",
		"| `kloudfuse_mute_timing` | Provisioned | It's provisioned from a file",
		"| `kloudfuse_message_template` | from_file | It's provisioned from a file",
		"| `kloudfuse_user` | admin@example.com | It's the built-in admin user",
	} {
		if !strings.Contains(report, want) {
			t.Errorf("REPORT.md lacks %q:\n%s", want, report)
		}
	}
}

// writeCLIConfig writes a Terraform CLI configuration into dir that installs
// the provider from the test's filesystem mirror, and returns its path.
func writeCLIConfig(t *testing.T, dir, bins string) string {
	t.Helper()
	p := filepath.Join(dir, "terraformrc")
	if err := os.WriteFile(p, []byte(fmt.Sprintf(`provider_installation {
  filesystem_mirror {
    path = %q
    include = ["kloudfuse/kloudfuse"]
  }
  direct {
    exclude = ["kloudfuse/kloudfuse"]
  }
}
`, filepath.Join(bins, "mirror"))), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// createWithTerraform creates objects on the fake by applying config with the
// provider, then forgets them: the state goes, and so do the "Managed by
// Terraform" markers, so they look as if they were made in the UI. files are
// written next to the configuration.
func createWithTerraform(t *testing.T, f *fakeUMS, config string, files map[string]string) {
	t.Helper()
	bins := exportBins(t)
	dir := t.TempDir()
	cli := writeCLIConfig(t, dir, bins)
	cfgDir := filepath.Join(dir, "cfg")
	if err := os.Mkdir(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	files["main.tf"] = "terraform {\n  required_providers {\n    kloudfuse = { source = \"kloudfuse/kloudfuse\" }\n  }\n}\n\nprovider \"kloudfuse\" {}\n\n" + config
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(cfgDir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{{"init", "-input=false"}, {"apply", "-auto-approve", "-input=false"}} {
		cmd := exec.Command("terraform", args...)
		cmd.Dir = cfgDir
		cmd.Env = append(os.Environ(), "KLOUDFUSE_URL="+f.URL(), "KLOUDFUSE_TOKEN=test-token",
			"TF_CLI_CONFIG_FILE="+cli, "TF_IN_AUTOMATION=1", "CHECKPOINT_DISABLE=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("terraform %s: %v\n%s", args[0], err, out)
		}
	}
	f.mu.Lock()
	for k := range f.markers {
		delete(f.markers, k)
	}
	f.mu.Unlock()
}

// The remaining types, each created through the provider first.
func TestExport_DataTypes(t *testing.T) {
	f := newFakeUMS(t)
	f.addFolder("logs", "Logs")
	createWithTerraform(t, f, `
resource "kloudfuse_saved_query" "checkout_errors" {
  name = "Checkout errors"
  folder = "logs"
  query = "level=\"error\" service=\"checkout\""
}

resource "kloudfuse_scheduled_search" "daily_errors" {
  name = "daily_errors"
  query = "level=\"error\" | count by (service)"
  schedule = "0 0 8 * * *"
  time_range_offset = "24h"
  folder = "logs"
  contact_point = {
    email = { recipients = ["oncall@example.com"] }
  }
}

resource "kloudfuse_scheduled_view" "errors_by_service" {
  view_name = "errors_by_service"
  query = "level=\"error\" | timeslice 1m | count by (_timeslice, service)"
  folder = "logs"
}

resource "kloudfuse_favorite_facet" "pod" {
  display_name = "Pod"
  group = "Kubernetes"
  facet = "@kube.pod_name"
  datatype = "string"
  folder = "logs"
}

resource "kloudfuse_lookup_table" "regions" {
  table_name = "regions"
  file = "${path.module}/regions.csv"
  primary_key_columns = ["code"]
  dimensions = [
    { name = "code", type = "STRING" },
    { name = "region", type = "STRING" },
  ]
  folder = "logs"
}

resource "kloudfuse_derived_metric" "request_rate" {
  output_metric_name = "service:http_requests:rate5m"
  expression = "sum by (service) (rate(http_requests_total[5m]))"
  interval = "5m"
  folder = "logs"
}

resource "kloudfuse_metric_shaping_rule" "http_requests" {
  destination_metric_name = "http_requests"
  source_metric_name = "http_requests_total"
  source_metric_type = "COUNTER"
  aggregations = ["SUM"]
  label_operation = "BY"
  labels = ["service", "code"]
  folder = "logs"
}

resource "kloudfuse_ingest_key" "otel_prod" {
  display_name = "otel-collector-prod"
  labels = { env = "prod" }
}

resource "kloudfuse_rum_application" "shop" {
  name = "shop"
  type = "web"
}

resource "kloudfuse_rum_custom_facet" "city" {
  application = kloudfuse_rum_application.shop.name
  path = "context.work.city"
  friendly_name = "City"
}

resource "kloudfuse_llm_model_price" "internal" {
  model_name = "my-internal-model"
  input_per_token = 100
  output_per_token = 400
}

resource "kloudfuse_slo" "ingest_success" {
  name = "ingest_success"
  type = "Custom"
  good_events_query = "sum(rate(kf_ingester_requests_total{code=\"200\"}[{{.time_window}}]))"
  total_events_query = "sum(rate(kf_ingester_requests_total[{{.time_window}}]))"
  objective = 99.95
  folder = "logs"
}

resource "kloudfuse_rate_control_policy" "metrics" {
  stream_type = "METRICS"
  ingestion_rate = 1000000
  burst = 200000
  default_class = { rate = 800000 }
}

resource "kloudfuse_tiered_storage_policy" "logs" {
  stream = "LOGS"
  rules = [{ class = "__kf_default", object_store_after = "1d" }]
}
`, map[string]string{"regions.csv": "code,region\nus,United States\neu,Europe\n"})
	// Objects the provider can't import, each of which used to abort the
	// whole export: a workbook in an old format, a pipeline the UI made
	// read-only (which fails the strict log pipelines read), and a price
	// named with a "/". And what isn't exported at all: a key from the Helm
	// values, and the built-in prices.
	f.addWorkbook(client.SavedQuery{ID: "legacy-wb", Name: "Legacy", LogsState: "{not a logs state"})
	f.mu.Lock()
	f.pipelinesState().list = append(f.pipelinesState().list, &fakePipeline{ID: "ro", Name: "read-only", Editable: false, Enabled: true})
	f.prices().user["openai/gpt-4o"] = fakePriceRow{pattern: "openai/gpt-4o", rates: [4]int64{1, 2, 0, 0}}
	f.ingestKeys().yaml[client.IngestKeyYAMLIDPrefix+"helm"] = &client.IngestKey{ID: client.IngestKeyYAMLIDPrefix + "helm",
		DisplayName: "helm", Source: client.IngestKeySourceYAML, Enabled: true}
	f.mu.Unlock()

	// Kloudfuse fills the Recents group itself: not something to export.
	f.withFavoriteFacets(func(s *fakeFavoriteFacets) {
		r := &client.FavoriteFacet{Name: "@host", DataType: "string", Group: client.FavoriteFacetRecentsGroup, DisplayName: "host"}
		s.facets[client.FavoriteFacetKey(r.DisplayName, r.Group)] = r
	})

	run := runExport(t, f, "--exclude", "kloudfuse_folder_permission.*")
	if run.code != 0 {
		t.Fatalf("exit %d\n%s\nREPORT.md:\n%s", run.code, run.stderr, run.file(t, "REPORT.md"))
	}
	imports := run.file(t, "imports.tf")
	for _, typ := range []string{
		"kloudfuse_saved_query", "kloudfuse_scheduled_search", "kloudfuse_scheduled_view", "kloudfuse_favorite_facet",
		"kloudfuse_derived_metric", "kloudfuse_metric_shaping_rule", "kloudfuse_ingest_key",
		"kloudfuse_rum_application", "kloudfuse_rum_custom_facet", "kloudfuse_llm_model_price", "kloudfuse_slo",
		"kloudfuse_rate_control_policy", "kloudfuse_tiered_storage_policy",
		"kloudfuse_log_parser_settings", "kloudfuse_archives", "kloudfuse_remap_config", "kloudfuse_tiered_storage_cache",
		"kloudfuse_retention_policy",
	} {
		if !strings.Contains(imports, "to = "+typ+".") {
			t.Errorf("imports.tf has no %s:\n%s", typ, imports)
		}
	}
	report := run.file(t, "REPORT.md")
	for _, want := range []string{
		// Rows can't be read back, so a lookup table is imported by hand.
		"| `kloudfuse_lookup_table` | regions | Its rows can't be read back",
		// token_name plans its default after an import, which only records it.
		"| `kloudfuse_ingest_key` | kloudfuse_ingest_key.otel_collector_prod | `token_name` reads empty",
		"| `kloudfuse_tiered_storage_policy` | LOGS | Install-wide",
		"| `kloudfuse_saved_query` | Legacy | Unsupported saved query",
		"| `kloudfuse_log_pipelines` | log pipelines |",
		"| `kloudfuse_llm_model_price` | openai/gpt-4o |",
		"| `kloudfuse_ingest_key` | helm | It comes from the Helm values",
		"| `kloudfuse_remap_config` | remap config | Install-wide: keep it in exactly one Terraform configuration. It's in install.tf, so leaving it out of this one means deleting that file's block and its import. Destroying it deletes every remap rule",
	} {
		if !strings.Contains(report, want) {
			t.Errorf("REPORT.md lacks %q:\n%s", want, report)
		}
	}
	if strings.Contains(report, "Listing failed") || strings.Contains(report, "## Plan changes") {
		t.Errorf("REPORT.md:\n%s", report)
	}
	// Only the price an admin added is exported, not the built-in ones.
	if strings.Contains(imports, `id = "gpt-4o"`) || strings.Contains(imports, `id = "claude-sonnet-4"`) {
		t.Errorf("built-in prices were exported:\n%s", imports)
	}
	if install := run.file(t, "install.tf"); !strings.Contains(install, "prevent_destroy = true") {
		t.Errorf("install.tf should protect the destructive singletons:\n%s", install)
	}
	if strings.Contains(imports, "Recents") {
		t.Errorf("the Recents group was exported:\n%s", imports)
	}

	// --folder picks the derived metric and shaping rule by their folder too.
	frun := runExport(t, f, "--folder", "Logs", "--include", "kloudfuse_derived_metric.*,kloudfuse_metric_shaping_rule.*")
	if frun.code != 0 {
		t.Fatalf("exit %d\n%s", frun.code, frun.stderr)
	}
	if fimports := frun.file(t, "imports.tf"); !strings.Contains(fimports, "to = kloudfuse_derived_metric.") ||
		!strings.Contains(fimports, "to = kloudfuse_metric_shaping_rule.") {
		t.Errorf("--folder Logs should include the metrics in it:\n%s", fimports)
	}
	for file, wants := range map[string][]string{
		run.file(t, "logs.tf"):    {"folder = kloudfuse_folder.logs.uid"},
		run.file(t, "rum.tf"):     {"application = kloudfuse_rum_application.shop.name"},
		run.file(t, "install.tf"): {`resource "kloudfuse_rate_control_policy" "metrics"`},
	} {
		for _, want := range wants {
			if !strings.Contains(file, want) {
				t.Errorf("lacks %q:\n%s", want, file)
			}
		}
	}
}

// A nested folder refers to its parent; a reference whose target isn't
// exported stays a literal; --folder combines with --include.
func TestExport_FolderReferences(t *testing.T) {
	f := newFakeUMS(t)
	seedExportFixtures(f)
	f.addFolder("sre-oncall", "On-call")
	f.mu.Lock()
	f.folders["sre-oncall"].ParentUID = "sre"
	f.mu.Unlock()

	run := runExport(t, f, "--include", "kloudfuse_folder.*")
	if run.code != 0 {
		t.Fatalf("exit %d\n%s", run.code, run.stderr)
	}
	if folders := run.file(t, "folders.tf"); !strings.Contains(folders, "parent_folder_uid = kloudfuse_folder.sre.uid") {
		t.Errorf("the nested folder should refer to its parent:\n%s", folders)
	}

	// Only SRE's dashboards: the folder isn't exported, so the dashboard
	// keeps its folder uid as a literal.
	run = runExport(t, f, "--folder", "sre", "--include", "kloudfuse_dashboard.*")
	if run.code != 0 {
		t.Fatalf("exit %d\n%s", run.code, run.stderr)
	}
	imports := run.file(t, "imports.tf")
	if strings.Count(imports, "import {") != 1 || !strings.Contains(imports, `id = "sre-errors"`) {
		t.Errorf("want SRE's one dashboard:\n%s", imports)
	}
	if d := run.file(t, "dashboards.tf"); !strings.Contains(d, `folder = "sre"`) {
		t.Errorf("the unexported folder should stay a literal:\n%s", d)
	}
}
