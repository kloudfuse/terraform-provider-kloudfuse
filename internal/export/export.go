// Package export writes Terraform configuration for the objects that already
// exist on a Kloudfuse install: it lists them, writes an import block for
// each, has Terraform generate the resource blocks, and checks that the result
// plans with nothing but the imports. cmd/kloudfuse-tf-export is its command
// line.
package export

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

// Config is one export run.
type Config struct {
	// Client reaches the install. The provider that Terraform runs reads the
	// same install from KLOUDFUSE_URL and KLOUDFUSE_TOKEN.
	Client *client.Client
	// URL is the install's URL, written into the report.
	URL string
	// OutputDir is created if it doesn't exist. An existing directory must be
	// empty unless Clobber is set, which empties it first.
	OutputDir string
	Clobber   bool
	// Filter picks the objects to export.
	Filter Filter
	// Terraform is the path to the terraform binary.
	Terraform string
	// SkipVerify skips the final plan check.
	SkipVerify bool
	// Version is the exporter's version, which is also the provider version
	// written into provider.tf. "dev" or empty writes no version constraint.
	Version string
	// Unreleased says the exporter isn't from a release, such as a snapshot
	// build: no provider release has its version, so none is pinned.
	Unreleased bool
	// Log receives progress lines.
	Log io.Writer
	// now is the report's timestamp; tests set it.
	now func() time.Time
}

// ErrVerify is returned when the generated configuration plans changes other
// than the imports. The files and the report are written anyway.
var ErrVerify = errors.New("the generated configuration doesn't plan cleanly")

// ErrListing is returned when a resource type couldn't be listed: what could
// be exported was, and REPORT.md says which types are missing.
var ErrListing = errors.New("some resource types couldn't be listed")

// ErrNothingExported is returned when objects were found but none could be
// imported: every import failed.
var ErrNothingExported = errors.New("no object could be imported")

// ErrNothingMatched is returned when the filters picked no object.
var ErrNothingMatched = errors.New("no object matches the filters")

// Result says what a run exported and what it couldn't.
type Result struct {
	// Exported counts the objects in the generated configuration, by resource
	// type.
	Exported map[string]int
	// Problems are the objects left out, and anything else that needs a human.
	Problems []Problem
	// Report is the path of the REPORT.md written, or "" when none was.
	Report string
	// Failure is the error the run stopped on, if any; the report leads with
	// it.
	Failure string
	// Touched says the output directory was prepared (created, or emptied for
	// --clobber), so it no longer holds what it did before the run. A run
	// with nothing to export returns before that.
	Touched bool
}

// Problem is one entry of the report.
type Problem struct {
	Kind   ProblemKind
	Type   string // resource type, if it's about one
	Object string // object label or ID, if it's about one
	Detail string
}

// ProblemKind sorts problems into the report's sections.
type ProblemKind int

const (
	// NotExported: the object exists but isn't in the configuration.
	NotExported ProblemKind = iota
	// MustFix: exported, but applying as generated would change the object.
	MustFix
	// NeedsAttention: exported, but a human should look before applying.
	NeedsAttention
	// PlanChange: the verify plan showed a change besides the import.
	PlanChange
)

// Run exports the objects cfg.Filter picks into cfg.OutputDir. Once the
// output directory is prepared, REPORT.md is written whatever happens next.
func Run(ctx context.Context, cfg Config) (res *Result, err error) {
	if cfg.Log == nil {
		cfg.Log = io.Discard
	}
	if cfg.now == nil {
		cfg.now = time.Now
	}
	if cfg.Client == nil {
		return nil, errors.New("no client")
	}
	if err := cfg.Filter.validate(); err != nil {
		return nil, err
	}
	// Everything that can fail without the install is checked before the
	// listing, and nothing is removed until the listing has succeeded.
	dir, err := checkDir(cfg.OutputDir, cfg.Clobber)
	if err != nil {
		return nil, err
	}
	cfg.OutputDir = dir
	tfPath, err := findTerraform(ctx, cfg.Terraform)
	if err != nil {
		return nil, err
	}
	res = &Result{Exported: map[string]int{}}

	objs, listingFailed, err := discover(ctx, cfg, res)
	if err != nil {
		return nil, err
	}
	if len(objs) == 0 {
		// Nothing to write: the directory stays as it was (a previous export
		// isn't replaced by an empty one), and the problems go to the log
		// rather than to a report.
		for _, p := range res.Problems {
			logf(cfg, "%s %s: %s", p.Type, p.Object, p.Detail)
		}
		switch {
		case listingFailed:
			return res, ErrListing
		case cfg.Filter.narrows():
			return res, ErrNothingMatched
		}
		logf(cfg, "No objects to export.")
		return res, nil
	}

	res.Touched = true
	if err := prepareDir(dir, cfg.Clobber); err != nil {
		return res, err
	}
	defer func() {
		// A plan that changes more than the imports, and a type that couldn't
		// be listed, have their own sections; any other error stopped the run.
		if err != nil && !errors.Is(err, ErrVerify) && !errors.Is(err, ErrListing) {
			res.Failure = err.Error()
		}
		if werr := writeReport(cfg, res); werr != nil {
			if err == nil {
				err = werr
			} else {
				logf(cfg, "Writing %s: %v", reportFile, werr)
			}
		}
		if err == nil && listingFailed {
			err = ErrListing
		}
	}()

	if err := writeProviderFile(filepath.Join(dir, providerFile), cfg.Version, cfg.Unreleased); err != nil {
		return res, err
	}
	tf, err := newTerraform(dir, tfPath, cfg)
	if err != nil {
		return res, err
	}
	logf(cfg, "Running terraform init.")
	if err := tf.init(ctx); err != nil {
		return res, err
	}

	logf(cfg, "Generating configuration for %d objects.", len(objs))
	failed, err := generate(ctx, tf, objs, filepath.Join(dir, importsFile), filepath.Join(dir, resourcesFile))
	if err != nil {
		return res, err
	}
	kept, err := dropImportsWithoutResources(filepath.Join(dir, importsFile), filepath.Join(dir, resourcesFile))
	if err != nil {
		return res, err
	}
	for _, o := range objs {
		addr := o.address()
		if kept[addr] {
			res.Exported[o.Type]++
			continue
		}
		detail := failed[addr]
		if detail == "" {
			detail = "Terraform didn't generate a resource block for it."
		}
		res.Problems = append(res.Problems, Problem{Kind: NotExported, Type: o.Type, Object: o.Label, Detail: detail})
	}
	res.Problems = append(res.Problems, attentionNotes(objs, kept)...)
	if len(kept) == 0 {
		return res, ErrNothingExported
	}

	// Terraform generates JSON attributes as jsonencode(...), which can spell
	// a value differently from the stored string (30 for 3e1), and plans
	// compare strings byte for byte: such attributes keep the stored string.
	logf(cfg, "Reading the imported values.")
	planned, err := tf.plan(ctx)
	if err != nil {
		return res, fmt.Errorf("reading the imported values: %w", err)
	}
	if err := keepStoredStrings(filepath.Join(dir, resourcesFile), planned); err != nil {
		return res, err
	}

	logf(cfg, "Tidying the configuration.")
	if err := tidy(dir, objs, kept, planned); err != nil {
		return res, fmt.Errorf("tidying the configuration: %w", err)
	}

	if !cfg.SkipVerify {
		logf(cfg, "Checking that the configuration plans only the imports.")
		changes, err := tf.verify(ctx)
		if err != nil {
			return res, err
		}
		res.Problems = append(res.Problems, changes...)
		for _, c := range changes {
			if c.Kind == PlanChange {
				return res, ErrVerify
			}
		}
	}
	return res, nil
}

// markerFile marks a directory the exporter wrote, which --clobber may empty.
const markerFile = ".kloudfuse-tf-export"

// checkDir returns dir's absolute path. It refuses a directory that isn't
// empty, unless it holds a previous export (markerFile) and clobber is set.
// It changes nothing.
func checkDir(dir string, clobber bool) (string, error) {
	if dir == "" {
		return "", errors.New("no output directory")
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	entries, err := os.ReadDir(abs)
	switch {
	case errors.Is(err, os.ErrNotExist), err == nil && len(entries) == 0:
		return abs, nil
	case err != nil:
		return "", err
	}
	if _, err := os.Stat(filepath.Join(abs, markerFile)); err != nil {
		return "", fmt.Errorf("output directory %s isn't empty and isn't a previous export (it has no %s file), "+
			"so it's left alone, even with --clobber: choose an empty or new directory", abs, markerFile)
	}
	if !clobber {
		return "", fmt.Errorf("output directory %s holds a previous export; pass --clobber to replace it", abs)
	}
	if reason := inUse(abs); reason != "" {
		return "", fmt.Errorf("output directory %s holds a previous export, but %s, so --clobber leaves it alone: "+
			"export into a new directory", abs, reason)
	}
	return abs, nil
}

// backendBlock finds a backend or cloud block in a terraform block.
var backendBlock = regexp.MustCompile(`(?m)^\s*(backend\s+"[^"]*"\s*\{|cloud\s*\{)`)

// backendJSON finds a backend or cloud key in JSON configuration; it may
// match where there's none (in a string), which only refuses --clobber.
var backendJSON = regexp.MustCompile(`"(backend|cloud)"\s*:`)

// inUse says why a previous export's directory mustn't be emptied, or "":
// it's become a working configuration (a state with resources in it, a
// backend that may hold one, or a git checkout), or it's a symbolic link,
// whose target would be emptied.
func inUse(dir string) string {
	if fi, err := os.Lstat(dir); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		return "it's a symbolic link"
	}
	if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
		return "it's a git checkout"
	}
	// A backend or cloud block keeps the state elsewhere, so the local files
	// say nothing about whether it was applied; the exporter writes neither.
	// A configuration file that can't be read counts as one that might.
	for _, pattern := range []string{"*.tf", "*.tf.json"} {
		files, err := filepath.Glob(filepath.Join(dir, pattern))
		if err != nil {
			return "its configuration files can't be listed: " + err.Error()
		}
		for _, f := range files {
			b, err := os.ReadFile(f)
			if err != nil {
				return filepath.Base(f) + " can't be read, so it may configure a backend"
			}
			re := backendBlock
			if strings.HasSuffix(f, ".json") {
				re = backendJSON
			}
			if re.Match(b) {
				return filepath.Base(f) + " configures a backend, which may hold its state"
			}
		}
	}
	if b, err := os.ReadFile(filepath.Join(dir, ".terraform", "terraform.tfstate")); err == nil {
		var meta struct {
			Backend *struct {
				Type string `json:"type"`
			} `json:"backend"`
		}
		if json.Unmarshal(b, &meta) == nil && meta.Backend != nil && meta.Backend.Type != "" && meta.Backend.Type != "local" {
			return "it was initialized with a " + meta.Backend.Type + " backend, which may hold its state"
		}
	}
	for _, name := range []string{"terraform.tfstate", "terraform.tfstate.backup"} {
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil || len(bytes.TrimSpace(b)) == 0 {
			continue
		}
		var state struct {
			Resources []json.RawMessage `json:"resources"`
		}
		if json.Unmarshal(b, &state) != nil || len(state.Resources) > 0 {
			return name + " holds Terraform state (it was applied)"
		}
	}
	return ""
}

// prepareDir makes the absolute path dir an empty directory holding
// markerFile. It checks again, since files can appear while the objects are
// listed: only a previous export, with clobber set, is emptied.
func prepareDir(dir string, clobber bool) error {
	if _, err := checkDir(dir, clobber); err != nil {
		return err
	}
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	for _, e := range entries {
		if err := os.RemoveAll(filepath.Join(dir, e.Name())); err != nil {
			return err
		}
	}
	return os.WriteFile(filepath.Join(dir, markerFile),
		[]byte("Written by kloudfuse-tf-export. --clobber empties only a directory holding this file.\n"), 0o644)
}

func logf(cfg Config, format string, args ...any) {
	_, _ = fmt.Fprintf(cfg.Log, format+"\n", args...)
}

// sortedTypes returns m's keys in order.
func sortedTypes[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// generate has Terraform generate the resource blocks. An import that fails
// fails the whole plan, so each failed import is dropped, with its error kept
// for the report, and the plan runs again, until it succeeds.
//
// A failure is put down to an object when its diagnostic carries the object's
// address, or quotes the import ID of exactly one object; failing that, the
// imports are halved until the failing ones are found. An error that looks
// like the install or the token rather than one object (401, 403, 429, 5xx,
// a timeout) fails the run instead: dropping objects for it would shrink the
// export quietly.
func generate(ctx context.Context, tf *terraform, objs []Object, importsPath, resourcesPath string) (map[string]string, error) {
	failed := map[string]string{}
	remaining := append([]Object(nil), objs...)
	for len(remaining) > 0 {
		if err := writeImportsFile(importsPath, remaining); err != nil {
			return nil, err
		}
		byAddr, general, err := tf.generate(ctx, resourcesPath)
		if err == nil {
			return failed, nil
		}
		if msg := transientError(byAddr, general); msg != "" {
			return nil, fmt.Errorf("terraform plan -generate-config-out failed on what looks like the install, not "+
				"one object; nothing was left out. Check the URL and token and try again: %s", msg)
		}
		dropped := map[string]string{}
		for a, msg := range byAddr {
			dropped[a] = msg
		}
		var unattributed []string
		for _, msg := range general {
			if a := mentionedObject(msg, remaining); a != "" {
				dropped[a] = strings.TrimSpace(dropped[a] + " " + msg)
				continue
			}
			unattributed = append(unattributed, msg)
		}
		if len(unattributed) > 0 {
			logf(tf.cfg, "Finding the imports that fail: %s", summarize(unattributed))
			// The objects already put down to an error are left out of the
			// search, so it only looks for the others.
			var unknown []Object
			for _, o := range remaining {
				if _, ok := dropped[o.address()]; !ok {
					unknown = append(unknown, o)
				}
			}
			found, err := isolateFailures(ctx, tf, unknown, importsPath, resourcesPath)
			if err != nil {
				return nil, err
			}
			for a, msg := range found {
				dropped[a] = msg
			}
		}
		if len(dropped) == 0 {
			if len(general) == 0 {
				return nil, fmt.Errorf("terraform plan -generate-config-out: %w", err)
			}
			return nil, fmt.Errorf("terraform plan -generate-config-out: %s", strings.Join(general, "; "))
		}
		var next []Object
		for _, o := range remaining {
			if msg, ok := dropped[o.address()]; ok {
				failed[o.address()] = msg
				logf(tf.cfg, "Leaving out %s: %s", o.address(), msg)
				continue
			}
			next = append(next, o)
		}
		if len(next) == len(remaining) {
			return nil, fmt.Errorf("terraform plan -generate-config-out failed on objects that aren't being exported: %v", dropped)
		}
		remaining = next
	}
	// Every import failed: leave an empty imports.tf.
	return failed, writeImportsFile(importsPath, nil)
}

// isolateFailures finds the objects whose import fails on its own: it
// generates the configuration for each resource type's objects, then for
// halves of each failing set, until each failing set is one object. A
// failure is usually one or two objects of one type, so trying the types
// first keeps the plans small. First, one plan with no imports tells an
// error of the configuration or the install apart from objects' errors. It
// returns the errors by address. The generated files are scratch; generate
// writes the real ones afterwards.
func isolateFailures(ctx context.Context, tf *terraform, objs []Object, importsPath, resourcesPath string) (map[string]string, error) {
	type result struct {
		byAddr  map[string]string
		general []string
		failed  bool
		err     error // terraform's own error, for a failure with no diagnostics
	}
	gen := func(set []Object) (result, error) {
		if err := writeImportsFile(importsPath, set); err != nil {
			return result{}, err
		}
		byAddr, general, err := tf.generate(ctx, resourcesPath)
		if err == nil {
			return result{}, nil
		}
		if msg := transientError(byAddr, general); msg != "" {
			return result{}, fmt.Errorf("terraform plan -generate-config-out failed on what looks like the install, not one object: %s", msg)
		}
		return result{byAddr: byAddr, general: general, failed: true, err: err}, nil
	}

	// An error that a plan with no imports at all also fails with is the
	// configuration's or the install's, not any object's: say so rather
	// than blame each object in turn. Any other error is searched for.
	empty, err := gen(nil)
	if err != nil {
		return nil, err
	}
	if empty.failed {
		msgs := append(empty.general, mapValues(empty.byAddr)...)
		if len(msgs) == 0 {
			// No diagnostics: terraform itself didn't run as it should.
			return nil, fmt.Errorf("terraform plan -generate-config-out with no imports failed: %w", empty.err)
		}
		return nil, fmt.Errorf("terraform plan -generate-config-out fails even with no imports, so it isn't an object's "+
			"error; nothing was left out: %s", strings.Join(msgs, "; "))
	}

	out := map[string]string{}
	planned := 0 // for the type being searched
	var walk func(set []Object, r result) error
	walk = func(set []Object, r result) error {
		if !r.failed {
			return nil
		}
		if len(set) == 1 {
			msgs := append([]string(nil), r.general...)
			msgs = append(msgs, mapValues(r.byAddr)...)
			out[set[0].address()] = strings.Join(msgs, " ")
			return nil
		}
		half := len(set) / 2
		for _, part := range [][]Object{set[:half], set[half:]} {
			// Many failures that name no object take about two plans each
			// to find. Past the type's budget, the objects not yet tried
			// are left out, as failing ones are, and the search moves on
			// to the next type rather than run plans for hours.
			if planned >= searchBudget {
				for _, o := range part {
					out[o.address()] = fmt.Sprintf("Left out untried: the search for the %s imports that fail "+
						"stopped after %d plans, before reaching this one, so it may import fine. Export it on "+
						"its own (--ids-file) to find out. The failures it was looking for say: %s",
						o.Type, planned, strings.Join(append(append([]string(nil), r.general...), mapValues(r.byAddr)...), "; "))
				}
				continue
			}
			planned++
			pr, err := gen(part)
			if err != nil {
				return err
			}
			if err := walk(part, pr); err != nil {
				return err
			}
		}
		return nil
	}
	byType := map[string][]Object{}
	for _, o := range objs {
		byType[o.Type] = append(byType[o.Type], o)
	}
	for _, typ := range sortedTypes(byType) {
		logf(tf.cfg, "Checking the %d %s imports.", len(byType[typ]), typ)
		planned = 0
		r, err := gen(byType[typ])
		if err != nil {
			return out, err
		}
		if err := walk(byType[typ], r); err != nil {
			return out, err
		}
	}
	return out, nil
}

// searchBudget is how many plans isolateFailures runs looking for one
// type's failing objects before it leaves the rest of them out: enough to
// find about 20 failures among 1,000 objects, where a search usually finds
// one or two (most errors name their object and need no search).
// (A variable so tests can make it small.)
var searchBudget = 300

// mapValues returns m's values in key order.
func mapValues(m map[string]string) []string {
	var out []string
	for _, k := range sortedTypes(m) {
		out = append(out, m[k])
	}
	return out
}

// summarize shortens a list of errors for the log: the count and the first
// few, each cut to a line. The search then reports each failing object's
// error in full.
func summarize(msgs []string) string {
	const show, width = 3, 200
	var parts []string
	for i, m := range msgs {
		if i == show {
			break
		}
		if m = strings.Join(strings.Fields(m), " "); utf8.RuneCountInString(m) > width {
			m = string([]rune(m)[:width]) + "…"
		}
		parts = append(parts, m)
	}
	s := fmt.Sprintf("%d errors don't name an object: %s", len(msgs), strings.Join(parts, "; "))
	if len(msgs) == 1 {
		s = "1 error doesn't name an object: " + parts[0]
	}
	if len(msgs) > show {
		s += fmt.Sprintf("; and %d more", len(msgs)-show)
	}
	return s
}

// mentionedObject returns the address of the object a message names: in
// quotes by its address, as Terraform's own import errors do, or else by its
// import ID, as the provider's do, when exactly one object has that ID.
func mentionedObject(msg string, objs []Object) string {
	for _, o := range objs {
		if strings.Contains(msg, `"`+o.address()+`"`) {
			return o.address()
		}
	}
	found := ""
	for _, o := range objs {
		if mentionsID(msg, o.ID) {
			if found != "" {
				return ""
			}
			found = o.address()
		}
	}
	return found
}

// mentionsID reports whether msg names the import ID id the ways the
// provider's errors do: in quotes or backticks, in parentheses (`Saved
// query "x" (id)`), or as the last segment of a request path ("GET
// /rbac/groups/id: ...", escaped as in the URL).
func mentionsID(msg, id string) bool {
	if id == "" {
		return false
	}
	for _, form := range []string{`"` + id + `"`, "`" + id + "`", "(" + id + ")"} {
		if strings.Contains(msg, form) {
			return true
		}
	}
	for _, seg := range []string{id, url.PathEscape(id)} {
		if strings.Contains(msg, "/"+seg+": ") || strings.Contains(msg, "/"+seg+" ") {
			return true
		}
	}
	return false
}

// transientPattern matches the errors that come from the install or the
// connection rather than from one object.
// The status codes are matched as the client writes an API error ("GET
// /path: 401: ..."), not as words anywhere, so a message quoting an object
// named forbidden_requests isn't one. Go's HTTP client reports a connection
// the install dropped mid-response as EOF or unexpected EOF.
var transientPattern = regexp.MustCompile(`: (401|403|407|408|429|5\d\d)\b|(?i)too many requests|` +
	`context deadline exceeded|Client\.Timeout exceeded|i/o timeout|operation timed out|connection refused|` +
	`connection reset|no such host|TLS handshake|x509: |tls: |unexpected EOF|: EOF\b|broken pipe|` +
	`network is unreachable|no route to host|server closed idle connection`)

// transientError returns the first diagnostic that looks like the install or
// the connection failing, or "".
func transientError(byAddr map[string]string, general []string) string {
	for _, m := range general {
		if transientPattern.MatchString(m) {
			return m
		}
	}
	for _, a := range sortedTypes(byAddr) {
		if transientPattern.MatchString(byAddr[a]) {
			return a + ": " + byAddr[a]
		}
	}
	return ""
}
