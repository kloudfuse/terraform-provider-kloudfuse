package export

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strings"

	"github.com/hashicorp/go-version"
	"github.com/hashicorp/terraform-exec/tfexec"
	tfjson "github.com/hashicorp/terraform-json"

	kfprovider "github.com/kloudfuse/terraform-provider-kloudfuse/internal/provider"
)

// minTerraform is the first release with import blocks and
// -generate-config-out.
var minTerraform = version.Must(version.NewVersion("1.5.0"))

type terraform struct {
	tf  *tfexec.Terraform
	dir string
	cfg Config
}

// findTerraform returns the absolute path of the terraform binary, after
// checking its version.
func findTerraform(ctx context.Context, bin string) (string, error) {
	if bin == "" {
		bin = "terraform"
	}
	path, err := exec.LookPath(bin)
	if err != nil {
		return "", fmt.Errorf("can't find terraform (%s): install Terraform %s or later, or pass --terraform: %w", bin, minTerraform, err)
	}
	// Terraform runs in the output directory, so a relative path has to be
	// made absolute first.
	if path, err = filepath.Abs(path); err != nil {
		return "", err
	}
	tf, err := tfexec.NewTerraform(os.TempDir(), path)
	if err != nil {
		return "", err
	}
	v, _, err := tf.Version(ctx, true)
	if err != nil {
		return "", fmt.Errorf("checking the terraform version: %w", err)
	}
	if v.LessThan(minTerraform) {
		return "", fmt.Errorf("terraform %s is too old: the exporter needs %s or later for import blocks and -generate-config-out", v, minTerraform)
	}
	return path, nil
}

// newTerraform runs the terraform binary at path in dir.
func newTerraform(dir, path string, cfg Config) (*terraform, error) {
	tf, err := tfexec.NewTerraform(dir, path)
	if err != nil {
		return nil, err
	}
	return &terraform{tf: tf, dir: dir, cfg: cfg}, nil
}

func (t *terraform) init(ctx context.Context) error {
	if err := t.tf.Init(ctx); err != nil {
		return fmt.Errorf("terraform init: %w", err)
	}
	return nil
}

// generate runs terraform plan -generate-config-out=out once. When the plan
// fails, it returns its error diagnostics: those tied to a resource address,
// and the rest.
func (t *terraform) generate(ctx context.Context, out string) (failed map[string]string, general []string, err error) {
	// -generate-config-out refuses to overwrite a file.
	if err := os.Remove(out); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, nil, err
	}
	var stdout bytes.Buffer
	_, err = t.tf.PlanJSON(ctx, &stdout, tfexec.GenerateConfigOut(out))
	t.tf.SetStdout(nil)
	failed, general = planDiagnostics(stdout.Bytes())
	return failed, general, err
}

// planDiagnostics reads the error diagnostics of terraform plan -json: those
// tied to a resource address, and the rest.
func planDiagnostics(out []byte) (byAddress map[string]string, general []string) {
	byAddress = map[string]string{}
	sc := bufio.NewScanner(bytes.NewReader(out))
	sc.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	for sc.Scan() {
		var line struct {
			Type       string `json:"type"`
			Diagnostic struct {
				Severity string `json:"severity"`
				Summary  string `json:"summary"`
				Detail   string `json:"detail"`
				Address  string `json:"address"`
			} `json:"diagnostic"`
		}
		if json.Unmarshal(sc.Bytes(), &line) != nil || line.Type != "diagnostic" || line.Diagnostic.Severity != "error" {
			continue
		}
		msg := line.Diagnostic.Summary
		if d := strings.TrimSpace(line.Diagnostic.Detail); d != "" {
			msg += ": " + d
		}
		if a := line.Diagnostic.Address; a != "" {
			if prev := byAddress[a]; prev != "" {
				msg = prev + " " + msg
			}
			byAddress[a] = msg
			continue
		}
		general = append(general, msg)
	}
	return byAddress, general
}

// plan plans the configuration and returns the plan.
func (t *terraform) plan(ctx context.Context) (*tfjson.Plan, error) {
	plan, _, err := t.planWithWarnings(ctx)
	return plan, err
}

// planWithWarnings plans as plan does, and also returns what the provider's
// "imported alert will be rewritten" warnings say differs, by alert uid.
func (t *terraform) planWithWarnings(ctx context.Context) (*tfjson.Plan, map[string][]string, error) {
	planPath := filepath.Join(t.dir, ".kloudfuse-tf-export.plan")
	defer func() { _ = os.Remove(planPath) }()
	var stdout bytes.Buffer
	_, err := t.tf.PlanJSON(ctx, &stdout, tfexec.Out(planPath))
	t.tf.SetStdout(nil)
	rewrites := alertRewrites(stdout.Bytes())
	if err != nil {
		failed, general := planDiagnostics(stdout.Bytes())
		var msgs []string
		for _, a := range sortedTypes(failed) {
			msgs = append(msgs, a+": "+failed[a])
		}
		msgs = append(msgs, general...)
		if len(msgs) == 0 {
			msgs = []string{err.Error()}
		}
		return nil, nil, fmt.Errorf("terraform plan: %s", strings.Join(msgs, "; "))
	}
	plan, err := t.tf.ShowPlanFile(ctx, planPath)
	if err != nil {
		return nil, nil, fmt.Errorf("terraform show: %w", err)
	}
	return plan, rewrites, nil
}

// alertRewrites returns what the provider's "imported alert will be
// rewritten" warnings say differs, by alert uid (the import ID), from
// terraform plan -json.
func alertRewrites(out []byte) map[string][]string {
	found := map[string][]string{}
	for _, detail := range planWarnings(out, kfprovider.ImportRewriteSummary) {
		if uid, drift, ok := kfprovider.ImportRewriteDrift(detail); ok {
			found[uid] = drift
		}
	}
	return found
}

// planWarnings returns the details of the warnings with summary from
// terraform plan -json.
func planWarnings(out []byte, summary string) []string {
	var found []string
	sc := bufio.NewScanner(bytes.NewReader(out))
	sc.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	for sc.Scan() {
		var line struct {
			Type       string `json:"type"`
			Diagnostic struct {
				Severity string `json:"severity"`
				Summary  string `json:"summary"`
				Detail   string `json:"detail"`
				Address  string `json:"address"`
			} `json:"diagnostic"`
		}
		if json.Unmarshal(sc.Bytes(), &line) != nil || line.Type != "diagnostic" ||
			line.Diagnostic.Severity != "warning" || line.Diagnostic.Summary != summary {
			continue
		}
		found = append(found, line.Diagnostic.Detail)
	}
	return found
}

// verify plans the configuration and returns a problem for every change that
// isn't an import with, at most, the expected attribute changes.
func (t *terraform) verify(ctx context.Context) ([]Problem, error) {
	plan, rewrites, err := t.planWithWarnings(ctx)
	if err != nil {
		return nil, err
	}
	return unexpectedChanges(plan, rewrites), nil
}

// expectedChanges are the attributes an import may plan to change. "managed"
// turns true on every import, since apply locks the object; the others are
// explained in the report.
var expectedChanges = map[string]map[string]string{
	"": {"managed": ""},
	"kloudfuse_ingest_key": {
		"token_name": "`token_name` reads empty after an import and plans its default; after an import it's only " +
			"recorded, so applying doesn't rotate the key's token.",
	},
	"kloudfuse_contact_point": {
		"routed": "Its route in the notification policy tree is missing or differs from the one the Kloudfuse UI " +
			"writes. Applying writes that route, so alerts that name this contact point reach it.",
	},
	// in_sync is expected only when the provider's import warning says the
	// rule group is all that differs; see alertInSync.
	"kloudfuse_alert": {"in_sync": alertMoveNote},
}

// alertMoveNote explains an alert whose only difference is its rule group.
// Grafana (12.4) clears a rule's state when its fingerprint changes, and the
// rule group is part of the fingerprint.
const alertMoveNote = "An alert made in the alert editor is in a rule group it shares with others; applying moves " +
	"it, with its warning rule, into a rule group of its own, `tf_<uid>`, and changes nothing else about it. " +
	"The move resets the alert's state: Grafana sends a resolved notification for a firing alert, then " +
	"evaluates it afresh, so its pending period starts over before it fires again. Apply when that's acceptable."

// alertStepNote explains an alert whose query step also changes.
const alertStepNote = "Its query step also changes, to the one the alert editor computes today from the window " +
	"and the datasource's minimum step (since 2026-10); saving the alert in the editor would change it the same way."

// alertInSync decides an alert's planned in_sync change from the provider's
// import warning: expected (why) when the rule group, and perhaps the query
// step, are all that differ, and otherwise unexpected, with what differs
// (detail).
func alertInSync(uid string, rewrites map[string][]string) (why, detail string, expected bool) {
	drift, ok := rewrites[uid]
	switch {
	case !ok:
		return "", "The plan changes in_sync, and the provider didn't say what differs.", false
	}
	if expected, steps := kfprovider.ImportRewriteExpected(drift); expected {
		if steps {
			return alertMoveNote + " " + alertStepNote, "", true
		}
		return alertMoveNote, "", true
	}
	return "", "The first apply rewrites this alert, not only its rule group: " + strings.Join(drift, "; ") +
		". Check that the generated block describes the alert as it should be before applying.", false
}

// unexpectedChanges sorts the planned changes: each change that isn't an
// import with only expected attribute changes is a PlanChange problem, and
// each expected change that needs explaining is a NeedsAttention one.
func unexpectedChanges(plan *tfjson.Plan, rewrites map[string][]string) []Problem {
	var out []Problem
	for _, rc := range plan.ResourceChanges {
		if rc.Change == nil || rc.Mode != tfjson.ManagedResourceMode {
			continue
		}
		typ := rc.Type
		switch {
		case rc.Change.Actions.NoOp() && rc.Change.Importing != nil:
			continue
		case rc.Change.Actions.Update() && rc.Change.Importing != nil:
			var unexpected []string
			for _, attr := range changedAttributes(rc.Change) {
				why, ok := expectedChanges[typ][attr]
				if !ok {
					why, ok = expectedChanges[""][attr]
				}
				if typ == "kloudfuse_alert" && attr == "in_sync" {
					var detail string
					if why, detail, ok = alertInSync(rc.Change.Importing.ID, rewrites); !ok {
						out = append(out, Problem{Kind: PlanChange, Type: typ, Object: rc.Address, Detail: detail})
						continue
					}
				}
				switch {
				case !ok:
					unexpected = append(unexpected, attr)
				case why != "":
					out = append(out, Problem{Kind: NeedsAttention, Type: typ, Object: rc.Address, Detail: why})
				}
			}
			if len(unexpected) == 0 {
				continue
			}
			out = append(out, Problem{Kind: PlanChange, Type: typ, Object: rc.Address,
				Detail: "The plan changes " + strings.Join(unexpected, ", ") + "."})
		case rc.Change.Importing == nil && rc.Change.Actions.NoOp():
			continue
		default:
			out = append(out, Problem{Kind: PlanChange, Type: typ, Object: rc.Address,
				Detail: fmt.Sprintf("The plan would %s it.", actionWords(rc.Change.Actions))})
		}
	}
	return collapseNotes(out)
}

// collapseNotes turns the same explanation on many objects of a type into
// one entry, as an install's alerts all plan in_sync: a row per object says
// nothing more, and the plan lists them.
func collapseNotes(ps []Problem) []Problem {
	const most = 3
	type key struct{ typ, detail string }
	count := map[key]int{}
	for _, p := range ps {
		if p.Kind == NeedsAttention {
			count[key{p.Type, p.Detail}]++
		}
	}
	var out []Problem
	done := map[key]bool{}
	for _, p := range ps {
		k := key{p.Type, p.Detail}
		if p.Kind != NeedsAttention || count[k] <= most {
			out = append(out, p)
			continue
		}
		if done[k] {
			continue
		}
		done[k] = true
		p.Object = fmt.Sprintf("%d objects, such as %s", count[k], p.Object)
		out = append(out, p)
	}
	return out
}

// changedAttributes returns the top-level attributes whose planned value
// differs from the imported one, or isn't known until apply.
func changedAttributes(c *tfjson.Change) []string {
	before, _ := c.Before.(map[string]any)
	after, _ := c.After.(map[string]any)
	unknown, _ := c.AfterUnknown.(map[string]any)
	set := map[string]bool{}
	for k, v := range after {
		if !reflect.DeepEqual(before[k], v) {
			set[k] = true
		}
	}
	for k := range before {
		if _, ok := after[k]; !ok {
			set[k] = true
		}
	}
	for k, v := range unknown {
		if isUnknown(v) {
			set[k] = true
		}
	}
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// isUnknown says whether an after_unknown value marks anything unknown.
func isUnknown(v any) bool {
	switch x := v.(type) {
	case bool:
		return x
	case map[string]any:
		for _, e := range x {
			if isUnknown(e) {
				return true
			}
		}
	case []any:
		for _, e := range x {
			if isUnknown(e) {
				return true
			}
		}
	}
	return false
}

func actionWords(a tfjson.Actions) string {
	switch {
	case a.Create():
		return "create"
	case a.Delete():
		return "delete"
	case a.Replace():
		return "replace"
	case a.Update():
		return "update"
	}
	return fmt.Sprint(a)
}
