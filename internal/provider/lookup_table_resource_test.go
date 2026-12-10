package provider

import (
	"bytes"
	"fmt"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

const lookupTableAddr = "kloudfuse_lookup_table.test"

func lookupTableConfig(url, body string) string {
	return providerConfig(url) + `
resource "kloudfuse_lookup_table" "test" {
` + body + `
}
`
}

// writeCSV writes content to name in dir and returns its path.
func writeCSV(t *testing.T, dir, name, content string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// lookupTableBody is a table loaded from file, in folder.
func lookupTableBody(file, folder string) string {
	return `
  table_name          = "regions"
  file                = "` + filepath.ToSlash(file) + `"
  primary_key_columns = ["code"]
  dimensions = [
    { name = "code", type = "STRING" },
    { name = "region", type = "STRING" },
    { name = "zone_count", type = "INT" },
  ]
  folder = "` + folder + `"
`
}

const (
	regionsCSV  = "code,region,zone_count\nus,United States,3\neu,Europe,2\n"
	regionsCSV2 = "code,region,zone_count\nus,United States,4\neu,Europe,2\nap,Asia Pacific,3\n"
)

// checkLookupTable checks the stored table.
func checkLookupTable(ums *fakeUMS, name string, fn func(t *fakeLookupTable, lastEdit map[string]any) error) resource.TestCheckFunc {
	return func(*terraform.State) error {
		var t fakeLookupTable
		var found bool
		var last map[string]any
		ums.withLookupTables(func(s *fakeLookupTables) {
			if p := s.tables[name]; p != nil {
				t, found = *p, true
			}
			last = s.lastEdit
		})
		if !found {
			return fmt.Errorf("lookup table %s not stored", name)
		}
		return fn(&t, last)
	}
}

func lookupTableFolder(t *fakeLookupTable) string {
	if t.table.FolderUID == nil {
		return "<nil>"
	}
	return *t.table.FolderUID
}

func TestLookupTable_Lifecycle(t *testing.T) {
	ums := newFakeUMS(t)
	dir := t.TempDir()
	csv := writeCSV(t, dir, "regions.csv", regionsCSV)
	sum1, sum2 := sha256Hex([]byte(regionsCSV)), sha256Hex([]byte(regionsCSV2))
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		CheckDestroy: func(*terraform.State) error {
			var n int
			ums.withLookupTables(func(s *fakeLookupTables) { n = len(s.tables) })
			if n != 0 {
				return fmt.Errorf("%d lookup tables left", n)
			}
			ums.mu.Lock()
			defer ums.mu.Unlock()
			for k, v := range ums.markers {
				if v && strings.HasPrefix(k, client.ManagedTypeLookupTable+"/") {
					return fmt.Errorf("marker %s left", k)
				}
			}
			return nil
		},
		Steps: []resource.TestStep{
			{
				Config: lookupTableConfig(ums.URL(), lookupTableBody(csv, "")),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(lookupTableAddr, "id", "regions"),
					resource.TestCheckResourceAttr(lookupTableAddr, "file_sha256", sum1),
					resource.TestCheckResourceAttr(lookupTableAddr, "managed", "true"),
					expectMarked(ums, client.ManagedTypeLookupTable, "regions"),
					checkLookupTable(ums, "regions", func(tb *fakeLookupTable, _ map[string]any) error {
						if tb.sha256 != sum1 || tb.filename != "regions.csv" || lookupTableFolder(tb) != "" ||
							len(tb.table.Dimensions) != 3 || tb.table.Dimensions[2] != (client.LookupTableDimension{Name: "zone_count", DataType: "INT"}) ||
							len(tb.table.PrimaryKeyColumns) != 1 || tb.table.PrimaryKeyColumns[0] != "code" {
							return fmt.Errorf("stored = %+v", tb)
						}
						return nil
					}),
				),
			},
			{Config: lookupTableConfig(ums.URL(), lookupTableBody(csv, "")), PlanOnly: true},
			{ResourceName: lookupTableAddr, ImportState: true, ImportStateVerify: true, ImportStateVerifyIgnore: []string{"file", "file_sha256"}},
			{
				// New content: uploaded in place, replacing the rows.
				PreConfig:        func() { writeCSV(t, dir, "regions.csv", regionsCSV2) },
				Config:           lookupTableConfig(ums.URL(), lookupTableBody(csv, "")),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(lookupTableAddr, plancheck.ResourceActionUpdate)}},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(lookupTableAddr, "file_sha256", sum2),
					checkLookupTable(ums, "regions", func(tb *fakeLookupTable, last map[string]any) error {
						if tb.sha256 != sum2 || tb.uploads != 2 || last["overwrite"] != true {
							return fmt.Errorf("stored = %+v, edit = %v", tb, last)
						}
						if _, moved := last["newFolderUid"]; moved {
							return fmt.Errorf("edit = %v, want no folder", last)
						}
						return nil
					}),
				),
			},
			{Config: lookupTableConfig(ums.URL(), lookupTableBody(csv, "")), PlanOnly: true},
			{
				// Into a folder: in place, without an upload.
				Config:           lookupTableConfig(ums.URL(), lookupTableBody(csv, "f1")),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(lookupTableAddr, plancheck.ResourceActionUpdate)}},
				Check: checkLookupTable(ums, "regions", func(tb *fakeLookupTable, last map[string]any) error {
					if lookupTableFolder(tb) != "f1" || tb.uploads != 2 || last["newFolderUid"] != "f1" {
						return fmt.Errorf("stored = %+v, edit = %v", tb, last)
					}
					return nil
				}),
			},
			{
				// Back to the root folder: in place too.
				Config:           lookupTableConfig(ums.URL(), lookupTableBody(csv, "")),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(lookupTableAddr, plancheck.ResourceActionUpdate)}},
				Check: checkLookupTable(ums, "regions", func(tb *fakeLookupTable, last map[string]any) error {
					if lookupTableFolder(tb) != "" || last["newFolderUid"] != "" {
						return fmt.Errorf("stored = %+v, edit = %v", tb, last)
					}
					return nil
				}),
			},
			{
				// The same content at another path: nothing is uploaded.
				PreConfig: func() { writeCSV(t, dir, "copy.csv", regionsCSV2) },
				Config:    lookupTableConfig(ums.URL(), lookupTableBody(filepath.Join(dir, "copy.csv"), "")),
				Check: checkLookupTable(ums, "regions", func(tb *fakeLookupTable, _ map[string]any) error {
					if tb.uploads != 2 {
						return fmt.Errorf("uploads = %d", tb.uploads)
					}
					return nil
				}),
			},
			{
				// New columns replace the table.
				Config: lookupTableConfig(ums.URL(), `
  table_name          = "regions"
  file                = "`+filepath.ToSlash(csv)+`"
  primary_key_columns = ["code"]
  dimensions = [
    { name = "code", type = "STRING" },
    { name = "region", type = "STRING" },
    { name = "zone_count", type = "LONG" },
  ]
`),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(lookupTableAddr, plancheck.ResourceActionDestroyBeforeCreate)}},
				Check: checkLookupTable(ums, "regions", func(tb *fakeLookupTable, _ map[string]any) error {
					if tb.table.Dimensions[2].DataType != "LONG" || tb.uploads != 1 {
						return fmt.Errorf("stored = %+v", tb)
					}
					return nil
				}),
			},
			{
				// So do a new primary key and a new name.
				Config: lookupTableConfig(ums.URL(), `
  table_name          = "regions2"
  file                = "`+filepath.ToSlash(csv)+`"
  primary_key_columns = ["code", "region"]
  dimensions = [
    { name = "code", type = "STRING" },
    { name = "region", type = "STRING" },
    { name = "zone_count", type = "LONG" },
  ]
`),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(lookupTableAddr, plancheck.ResourceActionDestroyBeforeCreate)}},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(lookupTableAddr, "id", "regions2"),
					checkLookupTable(ums, "regions2", func(tb *fakeLookupTable, _ map[string]any) error {
						if len(tb.table.PrimaryKeyColumns) != 2 {
							return fmt.Errorf("stored = %+v", tb)
						}
						return nil
					}),
					func(*terraform.State) error {
						var old bool
						ums.withLookupTables(func(s *fakeLookupTables) { old = s.tables["regions"] != nil })
						if old || ums.isMarked(client.ManagedTypeLookupTable, "regions") {
							return fmt.Errorf("the replaced table or its marker is left")
						}
						return nil
					},
				),
			},
		},
	})
}

// A create over an existing name would replace that table: refused.
func TestLookupTable_CreateOverExisting(t *testing.T) {
	ums := newFakeUMS(t)
	csv := writeCSV(t, t.TempDir(), "regions.csv", regionsCSV)
	root := ""
	ums.withLookupTables(func(s *fakeLookupTables) {
		s.tables["regions"] = &fakeLookupTable{table: client.LookupTable{TableName: "regions", FolderUID: &root}, sha256: "x", uploads: 1}
	})
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config:      lookupTableConfig(ums.URL(), lookupTableBody(csv, "")),
			ExpectError: regexp.MustCompile(`(?s)already exists.*terraform\s+import`),
		}},
	})
	ums.withLookupTables(func(s *fakeLookupTables) {
		if s.writes != 0 || s.tables["regions"].sha256 != "x" {
			t.Errorf("the existing table was written: %+v", s.tables["regions"])
		}
	})
}

// An imported table has no file: the first apply uploads it in place.
func TestLookupTable_ImportThenApply(t *testing.T) {
	ums := newFakeUMS(t)
	csv := writeCSV(t, t.TempDir(), "regions.csv", regionsCSV)
	f1 := "f1"
	ums.withLookupTables(func(s *fakeLookupTables) {
		s.tables["regions"] = &fakeLookupTable{table: client.LookupTable{TableName: "regions", FolderUID: &f1, PrimaryKeyColumns: []string{"code"},
			Dimensions: []client.LookupTableDimension{{Name: "code", DataType: "STRING"}, {Name: "region", DataType: "STRING"}, {Name: "zone_count", DataType: "INT"}}},
			sha256: "ui-upload", uploads: 1}
	})
	cfg := lookupTableConfig(ums.URL(), lookupTableBody(csv, "f1"))
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config:        cfg,
				ResourceName:  lookupTableAddr,
				ImportState:   true,
				ImportStateId: "regions",
				ImportStateCheck: func(s []*terraform.InstanceState) error {
					a := s[0].Attributes
					want := map[string]string{"id": "regions", "table_name": "regions", "folder": "f1", "managed": "false",
						"dimensions.#": "3", "dimensions.2.name": "zone_count", "dimensions.2.type": "INT", "primary_key_columns.0": "code"}
					for k, v := range want {
						if got, ok := a[k]; !ok || got != v {
							return fmt.Errorf("%s = %q, want %q", k, got, v)
						}
					}
					if a["file_sha256"] != "" || a["file"] != "" {
						return fmt.Errorf("file = %q, file_sha256 = %q, want neither", a["file"], a["file_sha256"])
					}
					return nil
				},
				ImportStatePersist: true,
			},
			{
				Config:           cfg,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(lookupTableAddr, plancheck.ResourceActionUpdate)}},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(lookupTableAddr, "managed", "true"),
					resource.TestCheckResourceAttr(lookupTableAddr, "file_sha256", sha256Hex([]byte(regionsCSV))),
					checkLookupTable(ums, "regions", func(tb *fakeLookupTable, last map[string]any) error {
						if tb.sha256 != sha256Hex([]byte(regionsCSV)) || tb.uploads != 2 || last["overwrite"] != true {
							return fmt.Errorf("stored = %+v, edit = %v", tb, last)
						}
						return nil
					}),
				),
			},
			{Config: cfg, PlanOnly: true},
		},
	})
}

func TestLookupTable_Validation(t *testing.T) {
	ums := newFakeUMS(t)
	dir := t.TempDir()
	csv := writeCSV(t, dir, "ok.csv", regionsCSV)
	big := filepath.Join(dir, "big.csv")
	f, err := os.Create(big)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(lookupTableMaxFileBytes + 1); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	empty := writeCSV(t, dir, "empty.csv", "")
	body := func(name, file, pks, dims string) string {
		return `
  table_name          = "` + name + `"
  file                = "` + filepath.ToSlash(file) + `"
  primary_key_columns = ` + pks + `
  dimensions          = ` + dims
	}
	okDims := `[{ name = "code", type = "STRING" }]`
	for _, tc := range []struct{ body, want string }{
		{body("1regions", csv, `["code"]`, okDims), `must start with a letter`},
		{body("re-gions", csv, `["code"]`, okDims), `must start with a letter`},
		{body("regions", filepath.Join(dir, "missing.csv"), `["code"]`, okDims), `Lookup table file not found`},
		{body("regions", big, `["code"]`, okDims), `Lookup table file too large`},
		{body("regions", empty, `["code"]`, okDims), `Lookup table file is empty`},
		{body("regions", dir, `["code"]`, okDims), `is a directory`},
		{body("regions", csv, `["code"]`, `[{ name = "code", type = "string" }]`), `value must be one of`},
		{body("regions", csv, `["code"]`, `[{ name = "code", type = "VARCHAR" }]`), `value must be one of`},
		{body("regions", csv, `["code"]`, `[{ name = "code", type = "STRING" }, { name = "zone-count", type = "INT" }]`), `only letters, digits`},
		{body("regions", csv, `["code"]`, `[{ name = "code", type = "STRING" }, { name = "code", type = "INT" }]`), `Duplicate column`},
		{body("regions", csv, `["region"]`, okDims), `Unknown primary key column`},
		{body("regions", csv, `[]`, okDims), `at least 1`},
		{body("regions", csv, `["code"]`, okDims) + "\n  folder = \" f1\"", `Invalid folder`},
	} {
		resource.UnitTest(t, resource.TestCase{
			ProtoV6ProviderFactories: testProtoV6ProviderFactories,
			Steps:                    []resource.TestStep{{Config: lookupTableConfig(ums.URL(), tc.body), PlanOnly: true, ExpectError: regexp.MustCompile(tc.want)}},
		})
	}
	// Columns known only at apply (from another resource) plan; the
	// primary key is checked once they're known.
	unknown := `
resource "terraform_data" "cols" {
  input = {
    pks  = ["code"]
    dims = [{ name = "code", type = "STRING" }]
  }
}
`
	for _, b := range []string{
		body("regions", csv, `terraform_data.cols.output.pks`, okDims),
		body("regions", csv, `["code"]`, `terraform_data.cols.output.dims`),
	} {
		resource.UnitTest(t, resource.TestCase{
			ProtoV6ProviderFactories: testProtoV6ProviderFactories,
			Steps: []resource.TestStep{{
				Config:             lookupTableConfig(ums.URL(), b) + unknown,
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			}},
		})
	}
	// A primary key that resolves at apply to a column that isn't a
	// dimension is refused before anything is created.
	badUnknown := `
resource "terraform_data" "cols" {
  input = { pks = ["region"] }
}
`
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config:      lookupTableConfig(ums.URL(), body("regions", csv, `terraform_data.cols.output.pks`, okDims)) + badUnknown,
			ExpectError: regexp.MustCompile(`Unknown primary key column`),
		}},
	})
	// Terraform validates the config again at apply, once a deferred list
	// is known, so the schema's own checks still refuse it there: duplicate
	// primary key columns, and a bad column name or type.
	for _, tc := range []struct{ input, pks, dims, want string }{
		{`{ pks = ["code", "code"] }`, `terraform_data.cols.output.pks`, okDims, `Duplicate List Value`},
		{`{ dims = [{ name = "zone-count", type = "INT" }] }`, `["zone-count"]`, `terraform_data.cols.output.dims`, `only letters, digits`},
		{`{ dims = [{ name = "code", type = "VARCHAR" }] }`, `["code"]`, `terraform_data.cols.output.dims`, `value must be one of`},
	} {
		resource.UnitTest(t, resource.TestCase{
			ProtoV6ProviderFactories: testProtoV6ProviderFactories,
			Steps: []resource.TestStep{{
				Config:      lookupTableConfig(ums.URL(), body("regions", csv, tc.pks, tc.dims)) + "\nresource \"terraform_data\" \"cols\" {\n  input = " + tc.input + "\n}\n",
				ExpectError: regexp.MustCompile(tc.want),
			}},
		})
	}
	ums.withLookupTables(func(s *fakeLookupTables) {
		if s.writes != 0 {
			t.Errorf("%d writes from refused configurations", s.writes)
		}
	})
}

// A file removed after the table was created leaves the table as it is,
// with a warning (so destroying still works); pointing file at a missing
// file is an error.
func TestLookupTable_FileRemoved(t *testing.T) {
	ums := newFakeUMS(t)
	dir := t.TempDir()
	csv := writeCSV(t, dir, "regions.csv", regionsCSV)
	cfg := lookupTableConfig(ums.URL(), lookupTableBody(csv, ""))
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg},
			{
				PreConfig: func() {
					if err := os.Remove(csv); err != nil {
						t.Fatal(err)
					}
				},
				Config:   cfg,
				PlanOnly: true,
			},
			{
				Config:      lookupTableConfig(ums.URL(), lookupTableBody(filepath.Join(dir, "other.csv"), "")),
				PlanOnly:    true,
				ExpectError: regexp.MustCompile(`Lookup table file not found`),
			},
			{
				// Destroying doesn't need it.
				Config:  cfg,
				Destroy: true,
			},
		},
	})
}

func TestLookupTable_DeletedOutsideTerraform(t *testing.T) {
	ums := newFakeUMS(t)
	csv := writeCSV(t, t.TempDir(), "regions.csv", regionsCSV)
	cfg := lookupTableConfig(ums.URL(), lookupTableBody(csv, ""))
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg},
			{
				PreConfig: func() {
					ums.withLookupTables(func(s *fakeLookupTables) { s.tables = map[string]*fakeLookupTable{} })
				},
				// The marker is still set: kept in the state, not recreated.
				Config:      cfg,
				PlanOnly:    true,
				ExpectError: regexp.MustCompile(`(?s)didn't return lookup table.*marker is still`),
			},
			{
				PreConfig:          func() { ums.detachMarker(client.ManagedTypeLookupTable, "regions") },
				Config:             cfg,
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
			{Config: cfg, Check: checkLookupTable(ums, "regions", func(*fakeLookupTable, map[string]any) error { return nil })},
		},
	})
}

// getLookUpTables fails when it can't read Pinot (logs-query-service#1041):
// the table stays in the state (the refresh fails), marked or not, and the
// next apply doesn't try to create it again.
func TestLookupTable_PinotDownKeepsState(t *testing.T) {
	ums := newFakeUMS(t)
	csv := writeCSV(t, t.TempDir(), "regions.csv", regionsCSV)
	cfg := lookupTableConfig(ums.URL(), lookupTableBody(csv, ""))
	setDown := func(down bool) func() {
		return func() { ums.withLookupTables(func(s *fakeLookupTables) { s.pinotDown = down }) }
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg},
			{
				PreConfig:   setDown(true),
				Config:      cfg,
				ExpectError: regexp.MustCompile(`(?s)Failed to read lookup table.*Could not list the lookup tables`),
			},
			{
				// Unmarked (as after an import): still an error, not dropped.
				PreConfig: func() {
					ums.detachMarker(client.ManagedTypeLookupTable, "regions")
					setDown(true)()
				},
				Config:      cfg,
				PlanOnly:    true,
				ExpectError: regexp.MustCompile(`Could not list the lookup tables`),
			},
			{PreConfig: setDown(false), Config: cfg, Check: resource.TestCheckResourceAttr(lookupTableAddr, "managed", "true")},
			{Config: cfg, PlanOnly: true},
		},
	})
}

// A table in a folder the token can't see is left out of the list: while
// marked it stays in the state rather than being created over.
func TestLookupTable_HiddenFolderKeepsState(t *testing.T) {
	ums := newFakeUMS(t)
	csv := writeCSV(t, t.TempDir(), "regions.csv", regionsCSV)
	cfg := lookupTableConfig(ums.URL(), lookupTableBody(csv, "f1"))
	hide := func(hidden bool) func() {
		return func() {
			ums.withLookupTables(func(s *fakeLookupTables) { s.hiddenFolders = map[string]bool{"f1": hidden} })
		}
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg},
			{
				PreConfig:   hide(true),
				Config:      cfg,
				ExpectError: regexp.MustCompile(`(?s)didn't return lookup table "regions".*can't see\s+its folder`),
			},
			{PreConfig: hide(false), Config: cfg, PlanOnly: true},
		},
	})
}

// A create that fails, with the list failing too right after, can't tell
// whether the table was made: it says so and how to adopt it.
func TestLookupTable_CreateFailsAndListFails(t *testing.T) {
	ums := newFakeUMS(t)
	csv := writeCSV(t, t.TempDir(), "regions.csv", regionsCSV)
	cfg := lookupTableConfig(ums.URL(), lookupTableBody(csv, ""))
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				PreConfig: func() {
					ums.withLookupTables(func(s *fakeLookupTables) {
						s.failCreateAfterStore, s.pinotDownAfterFailedCreate = true, true
					})
				},
				Config:      cfg,
				ExpectError: regexp.MustCompile(`(?s)may have been created incompletely.*Could not list.*terraform import <address> regions`),
			},
			{
				// Not in the state; the table exists, so the next create
				// refuses it and points to import.
				PreConfig: func() {
					ums.withLookupTables(func(s *fakeLookupTables) {
						s.failCreateAfterStore, s.pinotDownAfterFailedCreate, s.pinotDown = false, false, false
					})
				},
				Config:      cfg,
				ExpectError: regexp.MustCompile(`Lookup table already exists`),
			},
			{
				// Imported, the next apply uploads the file again.
				Config:             cfg,
				ResourceName:       lookupTableAddr,
				ImportState:        true,
				ImportStateId:      "regions",
				ImportStatePersist: true,
			},
			{
				Config: cfg,
				Check: checkLookupTable(ums, "regions", func(tb *fakeLookupTable, _ map[string]any) error {
					if tb.uploads != 2 {
						return fmt.Errorf("uploads = %d, want 2 (the file uploaded again after the import)", tb.uploads)
					}
					return nil
				}),
			},
			{Config: cfg, PlanOnly: true},
		},
	})
}

// A create that fails after the table was made leaves it in the state,
// tainted: the next apply replaces it instead of refusing an existing name.
func TestLookupTable_CreateFailsAfterTableMade(t *testing.T) {
	ums := newFakeUMS(t)
	csv := writeCSV(t, t.TempDir(), "regions.csv", regionsCSV)
	cfg := lookupTableConfig(ums.URL(), lookupTableBody(csv, ""))
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				PreConfig: func() {
					ums.withLookupTables(func(s *fakeLookupTables) { s.failCreateAfterStore = true })
				},
				Config:      cfg,
				ExpectError: regexp.MustCompile(`(?s)failed to upload segment.*created incompletely`),
			},
			{
				PreConfig: func() {
					ums.withLookupTables(func(s *fakeLookupTables) { s.failCreateAfterStore = false })
				},
				Config:             cfg,
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
			{
				Config: cfg,
				Check: checkLookupTable(ums, "regions", func(tb *fakeLookupTable, _ map[string]any) error {
					if tb.uploads != 1 {
						return fmt.Errorf("uploads = %d, want 1 (a fresh create)", tb.uploads)
					}
					return nil
				}),
			},
			{Config: cfg, PlanOnly: true},
		},
	})
}

// A removed file is only a warning while the table is kept; a plan that
// replaces the table needs the file, so it fails before anything is deleted.
func TestLookupTable_FileRemovedReplaceFails(t *testing.T) {
	ums := newFakeUMS(t)
	csv := writeCSV(t, t.TempDir(), "regions.csv", regionsCSV)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: lookupTableConfig(ums.URL(), lookupTableBody(csv, ""))},
			{
				PreConfig: func() {
					if err := os.Remove(csv); err != nil {
						t.Fatal(err)
					}
				},
				Config: lookupTableConfig(ums.URL(),
					strings.Replace(lookupTableBody(csv, ""), `{ name = "zone_count", type = "INT" }`, `{ name = "zone_count", type = "LONG" }`, 1)),
				ExpectError: regexp.MustCompile(`Lookup table file not found`),
				Check:       checkLookupTable(ums, "regions", func(*fakeLookupTable, map[string]any) error { return nil }),
			},
			{
				// The table is still there.
				PreConfig: func() {
					var ok bool
					ums.withLookupTables(func(s *fakeLookupTables) { ok = s.tables["regions"] != nil })
					if !ok {
						t.Fatal("the table was deleted")
					}
				},
				Config:  lookupTableConfig(ums.URL(), lookupTableBody(csv, "")),
				Destroy: true,
			},
		},
	})
}

// rawLogsUpload sends a multipart editLookupTable to the fake as the UI
// would: without the managed-by header.
func rawLogsUpload(t *testing.T, ums *fakeUMS, table, content string) string {
	t.Helper()
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	_ = w.WriteField("operations", `{"query":"mutation($tableName: String!, $editInfo: EditLookupTableInput!) { editLookupTable(tableName: $tableName, editInfo: $editInfo) }","variables":{"tableName":"`+table+`","editInfo":{"overwrite":true,"file":null}}}`)
	_ = w.WriteField("map", `{"0":["variables.editInfo.file"]}`)
	part, _ := w.CreateFormFile("0", "ui.csv")
	_, _ = part.Write([]byte(content))
	_ = w.Close()
	req, err := http.NewRequest(http.MethodPost, ums.URL()+client.LogsGraphQLPath, &buf)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer test-token")
	req.Header.Set("Content-Type", w.FormDataContentType())
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out bytes.Buffer
	_, _ = out.ReadFrom(resp.Body)
	return out.String()
}

// A locked table refuses writes without the managed-by header (as from the
// UI), and accepts them once detached; a move shows as drift.
func TestLookupTable_LockRefusesRawWrites(t *testing.T) {
	ums := newFakeUMS(t)
	csv := writeCSV(t, t.TempDir(), "regions.csv", regionsCSV)
	cfg := lookupTableConfig(ums.URL(), lookupTableBody(csv, ""))
	edit := `mutation($tableName: String!, $editInfo: EditLookupTableInput!) { editLookupTable(tableName: $tableName, editInfo: $editInfo) }`
	editVars := map[string]any{"tableName": "regions", "editInfo": map[string]any{"newFolderUid": "ui-folder"}}
	del := `mutation($tableName: String!) { deleteDimensionTable(tableName: $tableName) }`
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: cfg,
				Check: func(*terraform.State) error {
					for _, resp := range []string{
						rawLogsGraph(t, ums, edit, editVars),
						rawLogsGraph(t, ums, del, editVars),
						rawLogsUpload(t, ums, "regions", "code\nx\n"),
					} {
						if !strings.Contains(resp, "Managed by Terraform") || !strings.Contains(resp, client.ConfigGraphQLCodeManagedByTerraform) {
							return fmt.Errorf("a write without the header: %s, want the lock's refusal", resp)
						}
					}
					return nil
				},
			},
			{
				PreConfig: func() {
					ums.detachMarker(client.ManagedTypeLookupTable, "regions")
					if resp := rawLogsGraph(t, ums, edit, editVars); strings.Contains(resp, "errors") {
						t.Fatalf("an edit after the detach: %s", resp)
					}
				},
				Config:             cfg,
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
			{
				Config: cfg,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(lookupTableAddr, "managed", "true"),
					resource.TestCheckResourceAttr(lookupTableAddr, "folder", ""),
					expectMarked(ums, client.ManagedTypeLookupTable, "regions"),
					checkLookupTable(ums, "regions", func(tb *fakeLookupTable, _ map[string]any) error {
						if lookupTableFolder(tb) != "" {
							return fmt.Errorf("folder = %q", lookupTableFolder(tb))
						}
						return nil
					}),
				),
			},
		},
	})
}

func TestLookupTable_Unavailable(t *testing.T) {
	ums := newFakeUMS(t)
	csv := writeCSV(t, t.TempDir(), "regions.csv", regionsCSV)
	ums.capsUnavailable = map[string]string{"kloudfuse_lookup_table": "logs-query-service disabled"}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config:      lookupTableConfig(ums.URL(), lookupTableBody(csv, "")),
			PlanOnly:    true,
			ExpectError: regexp.MustCompile(`logs-query-service\s+disabled`),
		}},
	})
}

// TestAccLookupTable runs against a real install: a table from a tiny CSV in
// a folder, the lock against writes without the Terraform header, an admin
// detach and a move from outside Terraform (drift), a new file uploaded in
// place, a move to the root folder, and import followed by an apply that
// uploads the file in place. Needs TF_ACC=1, an Admin token, and an install
// with logs-query-service's lock and the search engine (lookup tables).
func TestAccLookupTable(t *testing.T) {
	if os.Getenv("TF_ACC") == "" {
		t.Skip("acceptance test: set TF_ACC=1")
	}
	testAccPreCheck(t)
	testAccCapability(t, "kloudfuse_lookup_table")
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	name := "tf_acc_lookup_" + suffix
	dir := t.TempDir()
	// Columns and primary key out of alphabetical order: the empty plan
	// after the create shows Kloudfuse reports them in the order given.
	csv := writeCSV(t, dir, "rows.csv", "zone,code,label\nz1,a,Alpha\nz1,b,Beta\n")
	cfg := func(folder string) string {
		return `
resource "kloudfuse_folder" "a" {
  title = "tf-acc-lookup-` + suffix + `"
}

resource "kloudfuse_lookup_table" "test" {
  table_name          = "` + name + `"
  file                = "` + filepath.ToSlash(csv) + `"
  primary_key_columns = ["zone", "code"]
  dimensions = [
    { name = "zone", type = "STRING" },
    { name = "code", type = "STRING" },
    { name = "label", type = "STRING" },
  ]
  folder = ` + folder + `
}
`
	}
	edit := `mutation($tableName: String!, $editInfo: EditLookupTableInput!) { editLookupTable(tableName: $tableName, editInfo: $editInfo) }`
	del := `mutation($tableName: String!) { deleteDimensionTable(tableName: $tableName) }`
	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: cfg("kloudfuse_folder.a.uid"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(lookupTableAddr, "managed", "true"),
					resource.TestCheckResourceAttr(lookupTableAddr, "id", name),
					resource.TestCheckResourceAttrPair(lookupTableAddr, "folder", "kloudfuse_folder.a", "uid"),
					resource.TestCheckResourceAttr(lookupTableAddr, "dimensions.0.name", "zone"),
					resource.TestCheckResourceAttr(lookupTableAddr, "primary_key_columns.0", "zone"),
					func(*terraform.State) error {
						for _, q := range []string{edit, del} {
							resp := testAccLogsGraph(t, q, map[string]any{"tableName": name, "editInfo": map[string]any{"newFolderUid": ""}})
							if !strings.Contains(resp, "Managed by Terraform") {
								return fmt.Errorf("%s without the managed-by header: %s, want the lock's refusal", q, resp)
							}
						}
						return nil
					},
				),
			},
			// Read back from Kloudfuse, the columns and the primary key keep
			// their order: no change planned.
			{Config: cfg("kloudfuse_folder.a.uid"), PlanOnly: true},
			{
				PreConfig: func() {
					if code, body := rawRequest(t, "DELETE", "/rbac/managed-objects/"+client.ManagedTypeLookupTable+"/"+name, nil); code != 204 {
						t.Fatalf("detaching: %d %s", code, body)
					}
					if resp := testAccLogsGraph(t, edit, map[string]any{"tableName": name, "editInfo": map[string]any{"newFolderUid": ""}}); strings.Contains(resp, "errors") {
						t.Fatalf("moving after the detach: %s", resp)
					}
				},
				Config:             cfg("kloudfuse_folder.a.uid"),
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
			{
				Config: cfg("kloudfuse_folder.a.uid"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(lookupTableAddr, "managed", "true"),
					resource.TestCheckResourceAttrPair(lookupTableAddr, "folder", "kloudfuse_folder.a", "uid"),
				),
			},
			{
				PreConfig:        func() { writeCSV(t, dir, "rows.csv", "zone,code,label\nz1,a,Alpha\nz1,b,Beta\nz2,c,Gamma\n") },
				Config:           cfg("kloudfuse_folder.a.uid"),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(lookupTableAddr, plancheck.ResourceActionUpdate)}},
			},
			{
				Config:           cfg(`""`),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(lookupTableAddr, plancheck.ResourceActionUpdate)}},
				Check:            resource.TestCheckResourceAttr(lookupTableAddr, "folder", ""),
			},
			{Config: cfg(`""`), PlanOnly: true},
			{ResourceName: lookupTableAddr, ImportState: true, ImportStateVerify: true, ImportStateVerifyIgnore: []string{"file", "file_sha256"}},
		},
	})
}
