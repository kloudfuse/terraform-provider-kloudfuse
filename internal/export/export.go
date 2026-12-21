// Package export writes Terraform configuration for the objects that already
// exist on a Kloudfuse install: it lists them, writes an import block for
// each, has Terraform generate the resource blocks, and checks that the result
// plans with nothing but the imports. cmd/kloudfuse-tf-export is its command
// line.
package export

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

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
	// Log receives progress lines.
	Log io.Writer
	// now is the report's timestamp; tests set it.
	now func() time.Time
}

// ErrVerify is returned when the generated configuration plans changes other
// than the imports. The files and the report are written anyway.
var ErrVerify = errors.New("the generated configuration doesn't plan cleanly; see REPORT.md")

// Result says what a run exported and what it couldn't.
type Result struct {
	// Exported counts the objects in the generated configuration, by resource
	// type.
	Exported map[string]int
	// Problems are the objects left out, and anything else that needs a human.
	Problems []Problem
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

// Run exports the objects cfg.Filter picks into cfg.OutputDir.
func Run(ctx context.Context, cfg Config) (*Result, error) {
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
	// The directory is checked first, so a non-empty one is refused before
	// the listing, but emptied (--clobber) only once discovery has
	// succeeded: a bad --folder or a failed listing leaves it as it was.
	dir, err := checkDir(cfg.OutputDir, cfg.Clobber)
	if err != nil {
		return nil, err
	}
	cfg.OutputDir = dir
	res := &Result{Exported: map[string]int{}}

	objs, err := discover(ctx, cfg, res)
	if err != nil {
		return nil, err
	}
	if err := prepareDir(dir, cfg.Clobber); err != nil {
		return nil, err
	}
	if len(objs) == 0 {
		logf(cfg, "No objects to export.")
		return res, writeReport(cfg, res)
	}

	if err := writeProviderFile(filepath.Join(dir, providerFile), cfg.Version); err != nil {
		return nil, err
	}
	if err := writeImportsFile(filepath.Join(dir, importsFile), objs); err != nil {
		return nil, err
	}

	tf, err := newTerraform(ctx, cfg)
	if err != nil {
		return nil, err
	}
	logf(cfg, "Running terraform init.")
	if err := tf.init(ctx); err != nil {
		return nil, err
	}

	logf(cfg, "Generating configuration for %d objects.", len(objs))
	failed, err := generate(ctx, tf, objs, filepath.Join(dir, importsFile), filepath.Join(dir, resourcesFile))
	if err != nil {
		return nil, err
	}
	kept, err := dropImportsWithoutResources(filepath.Join(dir, importsFile), filepath.Join(dir, resourcesFile))
	if err != nil {
		return nil, err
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

	if len(kept) > 0 {
		logf(cfg, "Tidying the configuration.")
		planned, err := tf.plan(ctx)
		if err != nil {
			return nil, fmt.Errorf("reading the imported values: %w", err)
		}
		if err := tidy(dir, objs, kept, planned); err != nil {
			return nil, fmt.Errorf("tidying the configuration: %w", err)
		}
	}

	var verifyErr error
	if len(kept) > 0 && !cfg.SkipVerify {
		logf(cfg, "Checking that the configuration plans only the imports.")
		changes, err := tf.verify(ctx)
		if err != nil {
			return nil, err
		}
		res.Problems = append(res.Problems, changes...)
		for _, c := range changes {
			if c.Kind == PlanChange {
				verifyErr = ErrVerify
			}
		}
	}
	if err := writeReport(cfg, res); err != nil {
		return nil, err
	}
	return res, verifyErr
}

// checkDir returns dir's absolute path, refusing a directory that isn't
// empty unless clobber is set. It changes nothing.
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
	case errors.Is(err, os.ErrNotExist):
		return abs, nil
	case err != nil:
		return "", err
	case len(entries) > 0 && !clobber:
		return "", fmt.Errorf("output directory %s isn't empty; pass --clobber to empty it first", abs)
	}
	return abs, nil
}

// prepareDir makes the absolute path dir an empty directory. It checks
// again, since files can appear during discovery: without clobber a
// non-empty directory is refused, and only with it is anything removed.
func prepareDir(dir string, clobber bool) error {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return os.MkdirAll(dir, 0o755)
	}
	if err != nil {
		return err
	}
	if len(entries) > 0 && !clobber {
		return fmt.Errorf("output directory %s isn't empty; pass --clobber to empty it first", dir)
	}
	for _, e := range entries {
		if err := os.RemoveAll(filepath.Join(dir, e.Name())); err != nil {
			return err
		}
	}
	return nil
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
// for the report, and the plan runs again, until it succeeds. An error that
// names no import fails the run.
func generate(ctx context.Context, tf *terraform, objs []Object, importsPath, resourcesPath string) (map[string]string, error) {
	failed := map[string]string{}
	for attempt := 0; attempt <= len(objs); attempt++ {
		// -generate-config-out refuses to overwrite a file.
		if err := os.Remove(resourcesPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		byAddr, general, err := tf.generate(ctx, resourcesPath)
		if err == nil {
			return failed, nil
		}
		dropped := map[string]bool{}
		for a, msg := range byAddr {
			failed[a], dropped[a] = msg, true
		}
		var unattributed []string
		for _, msg := range general {
			if a := mentionedAddress(msg, objs); a != "" && !dropped[a] {
				failed[a], dropped[a] = msg, true
				continue
			}
			unattributed = append(unattributed, msg)
		}
		if len(dropped) == 0 {
			if len(unattributed) == 0 {
				return nil, fmt.Errorf("terraform plan -generate-config-out: %w", err)
			}
			return nil, fmt.Errorf("terraform plan -generate-config-out: %s", strings.Join(unattributed, "; "))
		}
		for a := range dropped {
			logf(tf.cfg, "Leaving out %s: %s", a, failed[a])
		}
		if err := removeImports(importsPath, dropped); err != nil {
			return nil, err
		}
	}
	return nil, errors.New("terraform plan -generate-config-out kept failing")
}

// mentionedAddress returns the address of the object that msg names in
// quotes, as Terraform's import errors do, or "".
func mentionedAddress(msg string, objs []Object) string {
	for _, o := range objs {
		if strings.Contains(msg, `"`+o.address()+`"`) {
			return o.address()
		}
	}
	return ""
}
