package export

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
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
	if len(bad) > 0 {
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
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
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

// One error that every part of the set fails with, naming no object, stops
// the search after a few plans instead of blaming each object.
func TestIsolateFailuresSharedError(t *testing.T) {
	bin, counter := stubTerraform(t, nil, "Invalid provider configuration")
	dir := t.TempDir()
	tf, err := newTerraform(dir, bin, Config{Log: os.Stderr})
	if err != nil {
		t.Fatal(err)
	}
	found, err := isolateFailures(context.Background(), tf, stubObjects(),
		filepath.Join(dir, importsFile), filepath.Join(dir, resourcesFile))
	if err == nil || !strings.Contains(err.Error(), "fails the same way for every part") {
		t.Fatalf("found %v, err %v", found, err)
	}
	// The whole set, its quarters, then four parts at each level of every
	// quarter down to one object: 1 + 4 + 4×(4 + 4) for 64.
	if n := plans(t, counter); n > 37 {
		t.Errorf("%d plans, want at most 37", n)
	}
}

// Objects that fail on their own, with the same message, are still each
// found: they don't fail every part.
func TestIsolateFailuresSameMessage(t *testing.T) {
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

// One object with the same error in each quarter isn't a shared failure:
// each is found.
func TestIsolateFailuresOnePerQuarter(t *testing.T) {
	bin, counter := stubTerraform(t, []string{"f05", "f20", "f37", "f60"}, "Duplicate Set Element")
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
	if len(found) != 4 {
		t.Errorf("found %v", found)
	}
	t.Logf("%d plans", plans(t, counter))
}

// A whole quarter of bad objects, next to quarters with one each, isn't a
// shared failure: the others' good objects still export.
func TestIsolateFailuresBadQuarter(t *testing.T) {
	var bad []string
	for i := 0; i < 16; i++ {
		bad = append(bad, fmt.Sprintf("f%02d", i))
	}
	bad = append(bad, "f20", "f37", "f60")
	bin, counter := stubTerraform(t, bad, "Duplicate Set Element")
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
	if len(found) != len(bad) {
		t.Errorf("found %d, want %d: %v", len(found), len(bad), found)
	}
	t.Logf("%d plans", plans(t, counter))
}
