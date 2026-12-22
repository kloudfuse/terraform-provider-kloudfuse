package export

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// stubTerraform writes a terraform stand-in that answers version and fails
// plan whenever imports.tf holds one of the IDs in bad, with msg, or (when
// bad is empty) whenever it holds any import. Each plan appends a line to
// the returned counter file.
func stubTerraform(t *testing.T, bad []string, msg string) (bin, counter string) {
	t.Helper()
	dir := t.TempDir()
	bin, counter = filepath.Join(dir, "terraform"), filepath.Join(dir, "plans")
	match := "grep -q 'id = ' imports.tf"
	switch {
	case len(bad) == 1 && bad[0] == "*always*":
		match = "true"
	case len(bad) == 1 && bad[0] == "*bare*":
		// Fails as terraform does when it can't run at all: no JSON
		// diagnostic, a message on stderr.
		match = "echo 'Error: Failed to load plugin schemas' >&2; exit 1; true"
	case len(bad) > 0:
		var alts []string
		for _, id := range bad {
			alts = append(alts, `id = "`+id+`"`)
		}
		match = "grep -qE '" + strings.Join(alts, "|") + "' imports.tf"
	}
	script := fmt.Sprintf(`#!/bin/sh
case "$1" in
version) echo '{"terraform_version":"1.14.0","platform":"darwin_arm64","provider_selections":{},"terraform_outdated":false}'; exit 0;;
plan)
  echo x >> %q
  if %s; then
    echo '{"type":"diagnostic","@level":"error","diagnostic":{"severity":"error","summary":%q}}'
    exit 1
  fi
  echo '{"type":"version"}'; exit 0;;
esac
exit 0
`, counter, match, msg)
	// The tests run in parallel: while the script is open for writing, a
	// process another test starts can inherit it, and running it then fails
	// with "text file busy". Holding ForkLock keeps processes from starting.
	syscall.ForkLock.Lock()
	err := os.WriteFile(bin, []byte(script), 0o755)
	syscall.ForkLock.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	return bin, counter
}

func plans(t *testing.T, counter string) int {
	t.Helper()
	b, _ := os.ReadFile(counter)
	return strings.Count(string(b), "x")
}

// stubObjects returns 64 folders, f00 to f63.
func stubObjects() []Object {
	const n = 64
	var objs []Object
	for i := 0; i < n; i++ {
		objs = append(objs, Object{Type: "kloudfuse_folder", ID: fmt.Sprintf("f%02d", i), Name: fmt.Sprintf("f%02d", i)})
	}
	return objs
}

// An error a plan with no imports also fails with is the configuration's:
// the run stops after one plan, blaming no object.
func TestIsolateFailuresConfigError(t *testing.T) {
	t.Parallel()
	bin, counter := stubTerraform(t, []string{"*always*"}, "Invalid provider configuration")
	dir := t.TempDir()
	tf, err := newTerraform(dir, bin, Config{Log: os.Stderr})
	if err != nil {
		t.Fatal(err)
	}
	found, err := isolateFailures(context.Background(), tf, stubObjects(),
		filepath.Join(dir, importsFile), filepath.Join(dir, resourcesFile))
	if err == nil || !strings.Contains(err.Error(), "fails even with no imports") || len(found) != 0 {
		t.Fatalf("found %v, err %v", found, err)
	}
	if n := plans(t, counter); n != 1 {
		t.Errorf("%d plans, want 1", n)
	}
}

// A plan with no imports that fails without a diagnostic reports
// terraform's own error, after that one plan.
func TestIsolateFailuresBareError(t *testing.T) {
	t.Parallel()
	bin, counter := stubTerraform(t, []string{"*bare*"}, "")
	dir := t.TempDir()
	tf, err := newTerraform(dir, bin, Config{Log: io.Discard})
	if err != nil {
		t.Fatal(err)
	}
	_, err = isolateFailures(context.Background(), tf, stubObjects(),
		filepath.Join(dir, importsFile), filepath.Join(dir, resourcesFile))
	if err == nil || !strings.Contains(err.Error(), "with no imports failed") ||
		!strings.Contains(err.Error(), "Failed to load plugin schemas") {
		t.Fatalf("err = %v", err)
	}
	if n := plans(t, counter); n != 1 {
		t.Errorf("%d plans, want 1", n)
	}
}

// Objects that all fail the same way are each found, however they sit:
// no arrangement of them passes for a shared error.
func TestIsolateFailuresArrangements(t *testing.T) {
	t.Parallel()
	ids := func(nums ...int) []string {
		var out []string
		for _, n := range nums {
			out = append(out, fmt.Sprintf("f%02d", n))
		}
		return out
	}
	var all, perQuarter []int
	for i := 0; i < 64; i++ {
		all = append(all, i)
	}
	// Offsets 0-3, 4, 8 and 12 of every quarter.
	for q := 0; q < 64; q += 16 {
		perQuarter = append(perQuarter, q, q+1, q+2, q+3, q+4, q+8, q+12)
	}
	for name, bad := range map[string][]string{
		"every object":            ids(all...),
		"two":                     ids(3, 40),
		"one per quarter":         ids(5, 20, 37, 60),
		"a bad quarter and more":  ids(0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 20, 37, 60),
		"spread through quarters": ids(perQuarter...),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			bin, counter := stubTerraform(t, bad, "Duplicate Set Element")
			dir := t.TempDir()
			tf, err := newTerraform(dir, bin, Config{Log: io.Discard})
			if err != nil {
				t.Fatal(err)
			}
			found, err := isolateFailures(context.Background(), tf, stubObjects(),
				filepath.Join(dir, importsFile), filepath.Join(dir, resourcesFile))
			if err != nil {
				t.Fatal(err)
			}
			// 64 objects stay inside the budget whatever fails: at most the
			// empty plan, the type's plan and two per split.
			if n := plans(t, counter); n > 2*64 {
				t.Errorf("%d plans", n)
			}
			if len(found) != len(bad) {
				t.Errorf("found %d, want %d", len(found), len(bad))
			}
			for _, id := range bad {
				if found["kloudfuse_folder."+id] == "" {
					t.Errorf("%s wasn't found", id)
				}
			}
			t.Logf("%d bad: %d plans", len(bad), plans(t, counter))
		})
	}
}

// Objects that fail on their own, with the same message, are still each
// found: they don't fail every part.
func TestIsolateFailuresSameMessage(t *testing.T) {
	t.Parallel()
	bin, counter := stubTerraform(t, []string{"f03", "f40"}, "Duplicate Set Element")
	dir := t.TempDir()
	tf, err := newTerraform(dir, bin, Config{Log: os.Stderr})
	if err != nil {
		t.Fatal(err)
	}
	found, err := isolateFailures(context.Background(), tf, stubObjects(),
		filepath.Join(dir, importsFile), filepath.Join(dir, resourcesFile))
	if err != nil {
		t.Fatal(err)
	}
	if len(found) != 2 || found["kloudfuse_folder.f03"] == "" || found["kloudfuse_folder.f40"] == "" {
		t.Errorf("found %v", found)
	}
	if n := plans(t, counter); n > 40 {
		t.Errorf("%d plans", n)
	}
	t.Logf("%d plans", plans(t, counter))
}

// Past a type's budget, its objects not yet tried are left out and the
// search moves on: the next type gets a budget of its own.
func TestIsolateFailuresBudget(t *testing.T) {
	// Not parallel: it lowers the budget the other tests use.
	defer func(b int) { searchBudget = b }(searchBudget)
	searchBudget = 20
	var objs []Object
	var bad []string
	for i := 0; i < 40; i++ {
		id := fmt.Sprintf("d%03d", i)
		objs = append(objs, Object{Type: "kloudfuse_dashboard", ID: id, Name: id})
		bad = append(bad, id)
	}
	// Folders come after dashboards, with two bad among eight.
	for i := 0; i < 8; i++ {
		id := fmt.Sprintf("x%02d", i)
		objs = append(objs, Object{Type: "kloudfuse_folder", ID: id, Name: id})
	}
	bad = append(bad, "x02", "x05")
	bin, counter := stubTerraform(t, bad, "Unsupported object")
	dir := t.TempDir()
	tf, err := newTerraform(dir, bin, Config{Log: io.Discard})
	if err != nil {
		t.Fatal(err)
	}
	found, err := isolateFailures(context.Background(), tf, objs, filepath.Join(dir, importsFile), filepath.Join(dir, resourcesFile))
	if err != nil {
		t.Fatal(err)
	}
	untried := 0
	for i := 0; i < 40; i++ {
		msg := found[fmt.Sprintf("kloudfuse_dashboard.d%03d", i)]
		switch {
		case msg == "":
			t.Errorf("d%03d isn't left out", i)
		case strings.HasPrefix(msg, "Left out untried"):
			untried++
			if !strings.Contains(msg, "Unsupported object") {
				t.Errorf("d%03d: %s", i, msg)
			}
		}
	}
	if untried == 0 || untried == 40 {
		t.Errorf("%d dashboards untried; want some found and some untried", untried)
	}
	// The folders were searched in full, with a budget of their own.
	var folders []string
	for a := range found {
		if strings.HasPrefix(a, "kloudfuse_folder.") {
			folders = append(folders, a)
		}
	}
	if len(folders) != 2 || found["kloudfuse_folder.x02"] == "" || found["kloudfuse_folder.x05"] == "" {
		t.Errorf("folders found: %v", folders)
	}
	// The empty plan, then per type its own plan and at most the budget.
	if n := plans(t, counter); n > 1+2*(1+searchBudget) {
		t.Errorf("%d plans", n)
	}
}
