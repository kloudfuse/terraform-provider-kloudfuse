package provider

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

const savedQueryAddr = "kloudfuse_saved_query.test"

func savedQueryConfig(url, body string) string {
	return providerConfig(url) + `
resource "kloudfuse_saved_query" "test" {
` + body + `
}
`
}

// savedQueryID is the id of the saved query in state.
func savedQueryID(s *terraform.State) (string, error) {
	rs, ok := s.RootModule().Resources[savedQueryAddr]
	if !ok {
		return "", fmt.Errorf("%s not in state", savedQueryAddr)
	}
	return rs.Primary.ID, nil
}

// checkWorkbook checks the stored workbook of the saved query in state.
func checkWorkbook(ums *fakeUMS, fn func(wb *client.SavedQuery) error) resource.TestCheckFunc {
	return func(s *terraform.State) error {
		id, err := savedQueryID(s)
		if err != nil {
			return err
		}
		wb := ums.workbook(id)
		if wb == nil {
			return fmt.Errorf("workbook %s not stored", id)
		}
		return fn(wb)
	}
}

func wantLogsState(want string) func(wb *client.SavedQuery) error {
	return func(wb *client.SavedQuery) error {
		if wb.LogsState != want {
			return fmt.Errorf("logsState =\n%s\nwant\n%s", wb.LogsState, want)
		}
		return nil
	}
}

func TestSavedQuery_Lifecycle(t *testing.T) {
	ums := newFakeUMS(t)
	importStep := resource.TestStep{ResourceName: savedQueryAddr, ImportState: true, ImportStateVerify: true}
	var id string
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		CheckDestroy: func(*terraform.State) error {
			if ums.workbook(id) != nil {
				return fmt.Errorf("workbook %s left", id)
			}
			ums.mu.Lock()
			defer ums.mu.Unlock()
			if ums.markers[client.ManagedTypeSavedQuery+"/"+id] {
				return fmt.Errorf("marker of %s left", id)
			}
			return nil
		},
		Steps: []resource.TestStep{
			{
				Config: savedQueryConfig(ums.URL(), `
  name   = "Checkout errors"
  folder = "f1"
  query  = "level=\"error\" service=\"checkout\""
`),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(savedQueryAddr, "mode", "editor"),
					resource.TestCheckResourceAttr(savedQueryAddr, "view", "logs"),
					resource.TestCheckResourceAttr(savedQueryAddr, "managed", "true"),
					resource.TestCheckNoResourceAttr(savedQueryAddr, "analytics_limit"),
					func(s *terraform.State) (err error) {
						id, err = savedQueryID(s)
						ums.mu.Lock()
						locked := ums.markers[client.ManagedTypeSavedQuery+"/"+id]
						ums.mu.Unlock()
						if err == nil && !locked {
							err = fmt.Errorf("saved query %s not locked", id)
						}
						return err
					},
					checkWorkbook(ums, wantLogsState(`{"aggregation":"","baseFilter":"level=\"error\" service=\"checkout\"","columns":[],"filters":[],"mode":"editor","sort":null,"version":"v2"}`)),
					checkWorkbook(ums, func(wb *client.SavedQuery) error {
						if wb.Name != "Checkout errors" || wb.FolderUID == nil || *wb.FolderUID != "f1" || wb.IsFreeText == nil || !*wb.IsFreeText {
							return fmt.Errorf("workbook = %+v", wb)
						}
						return nil
					}),
				),
			},
			importStep,
			{
				// An analytics view with a limit, renamed, out of its folder.
				Config: savedQueryConfig(ums.URL(), `
  name            = "Errors by service"
  query           = "level=\"error\" | timeslice 1m | count by (_timeslice, service)"
  view            = "timeseries"
  analytics_limit = 10
`),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(savedQueryAddr, "analytics_limit", "10"),
					resource.TestCheckNoResourceAttr(savedQueryAddr, "folder"),
					checkWorkbook(ums, wantLogsState(`{"aggregation":"","baseFilter":"level=\"error\" | timeslice 1m | count by (_timeslice, service)","columns":[],"filters":[],"mode":"editor","sort":null,"version":"v2","analyticsLimit":10,"tab":"timeseries"}`)),
					checkWorkbook(ums, func(wb *client.SavedQuery) error {
						if wb.Name != "Errors by service" || wb.FolderUID != nil {
							return fmt.Errorf("workbook = %+v", wb)
						}
						return nil
					}),
				),
			},
			importStep,
			{
				// The builder on fingerprints: isFreeText follows the mode.
				Config: savedQueryConfig(ums.URL(), `
  name  = "Errors by service"
  query = "level=\"error\""
  mode  = "builder"
  view  = "fingerprints"
`),
				Check: resource.ComposeAggregateTestCheckFunc(
					checkWorkbook(ums, wantLogsState(`{"aggregation":"","baseFilter":"level=\"error\"","columns":[],"filters":[],"mode":"builder","sort":null,"version":"v2","tab":"fingerprints"}`)),
					checkWorkbook(ums, func(wb *client.SavedQuery) error {
						if wb.IsFreeText == nil || *wb.IsFreeText {
							return fmt.Errorf("isFreeText = %v, want false", wb.IsFreeText)
						}
						return nil
					}),
				),
			},
			{
				// Changed in the UI: the plan shows it, and the apply writes it back.
				PreConfig: func() {
					ums.withBeffe(func(b *fakeBeffe) {
						for _, wb := range b.workbooks {
							wb.LogsState = `{"aggregation":"","baseFilter":"level=\"warn\"","columns":[],"filters":[],"mode":"builder","sort":null,"version":"v2","tab":"fingerprints"}`
						}
					})
				},
				Config: savedQueryConfig(ums.URL(), `
  name  = "Errors by service"
  query = "level=\"error\""
  mode  = "builder"
  view  = "fingerprints"
`),
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
			{
				Config: savedQueryConfig(ums.URL(), `
  name  = "Errors by service"
  query = "level=\"error\""
  mode  = "builder"
  view  = "fingerprints"
`),
				Check: checkWorkbook(ums, wantLogsState(`{"aggregation":"","baseFilter":"level=\"error\"","columns":[],"filters":[],"mode":"builder","sort":null,"version":"v2","tab":"fingerprints"}`)),
			},
		},
	})
}

// A heredoc adds a trailing newline, which isn't a change.
func TestSavedQuery_HeredocQuery(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := savedQueryConfig(ums.URL(), `
  name  = "Heredoc"
  query = <<-EOT
    level="error"
  EOT
`)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg, Check: checkWorkbook(ums, wantLogsState(`{"aggregation":"","baseFilter":"level=\"error\"","columns":[],"filters":[],"mode":"editor","sort":null,"version":"v2"}`))},
			{Config: cfg, PlanOnly: true},
		},
	})
}

func TestSavedQuery_Validation(t *testing.T) {
	ums := newFakeUMS(t)
	for _, tc := range []struct{ body, want string }{
		{`  name  = "x"
  query = "level=\"error\" | timeslice auto | count by (_timeslice)"
  view  = "timeseries"`, `timeslice auto isn't allowed`},
		{`  name  = "x"
  query = "level=\"error\" | timeslice(@ts) auto | count by (_timeslice)"
  view  = "timeseries"`, `timeslice auto isn't allowed`},
		{`  name  = "x"
  query = "* | count"
  view  = "table"
  mode  = "builder"`, `Analytics views open in the code editor`},
		{`  name            = "x"
  query           = "level=\"error\""
  analytics_limit = 5`, `analytics_limit needs an analytics view`},
		{`  name  = "x"
  query = "   "`, `must not be blank`},
		{`  name  = "x"
  query = "*"
  view  = "dashboard"`, `value must be one of`},
	} {
		resource.UnitTest(t, resource.TestCase{
			ProtoV6ProviderFactories: testProtoV6ProviderFactories,
			Steps: []resource.TestStep{{
				Config:      savedQueryConfig(ums.URL(), tc.body),
				PlanOnly:    true,
				ExpectError: regexp.MustCompile(tc.want),
			}},
		})
	}
	ums.withBeffe(func(b *fakeBeffe) {
		if b.writes != 0 {
			t.Errorf("%d writes from refused configurations", b.writes)
		}
	})
}

// `timeslice auto` inside a quoted string or a comment is text, not a bucket.
func TestSavedQuery_TimesliceAutoInText(t *testing.T) {
	ums := newFakeUMS(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config: savedQueryConfig(ums.URL(), `
  name  = "Quoted"
  query = <<-EOT
    message="timeslice auto" // not a timeslice auto bucket
    | timeslice 1m | count by (_timeslice)
  EOT
  view  = "timeseries"
`),
			Check: resource.TestCheckResourceAttr(savedQueryAddr, "view", "timeseries"),
		}},
	})
}

// Saved queries the UI wrote import as the UI reads them; the older UI's
// rows are refused.
func TestSavedQuery_ImportUIRows(t *testing.T) {
	ums := newFakeUMS(t)
	yes := true
	// As the explorer saves from an analytics tab, with the older UI's extra
	// fields that the reader ignores.
	analytics := ums.addWorkbook(client.SavedQuery{Name: "Top services", IsFreeText: &yes,
		LogsState: `[{"aggregation":"count","analyticsLimit":5,"baseFilter":"* | count by (service)","columns":["service"],"filters":[],"mode":"editor","sort":null,"tab":"toplist","version":"v2"}]`})
	// No mode: the isFreeText flag decides.
	noMode := ums.addWorkbook(client.SavedQuery{Name: "No mode", IsFreeText: &yes, LogsState: `{"baseFilter":"level=\"error\"","tab":"nonsense"}`})
	legacy := ums.addWorkbook(client.SavedQuery{Name: "Legacy", LogsState: `{"freeText":"error","filters":[{"key":"service","value":"checkout"}]}`})
	legacyMatchAll := ums.addWorkbook(client.SavedQuery{Name: "Legacy all", LogsState: `{"baseFilter":"*","filtersState":{"state":[{"key":"service"}]}}`})
	broken := ums.addWorkbook(client.SavedQuery{Name: "Broken", LogsState: `not json`})

	importCfg := savedQueryConfig(ums.URL(), `
  name  = "imported"
  query = "*"
`)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: importCfg, ResourceName: savedQueryAddr, ImportState: true, ImportStateId: analytics,
				ImportStateCheck: func(s []*terraform.InstanceState) error {
					a := s[0].Attributes
					want := map[string]string{"name": "Top services", "query": "* | count by (service)", "mode": "editor",
						"view": "toplist", "analytics_limit": "5", "managed": "false"}
					for k, v := range want {
						if a[k] != v {
							return fmt.Errorf("%s = %q, want %q", k, a[k], v)
						}
					}
					return nil
				},
			},
			{
				Config: importCfg, ResourceName: savedQueryAddr, ImportState: true, ImportStateId: noMode,
				ImportStateCheck: func(s []*terraform.InstanceState) error {
					a := s[0].Attributes
					if a["mode"] != "editor" || a["view"] != "logs" || a["query"] != `level="error"` {
						return fmt.Errorf("attributes = %v", a)
					}
					return nil
				},
			},
			{Config: importCfg, ResourceName: savedQueryAddr, ImportState: true, ImportStateId: legacy,
				ExpectError: regexp.MustCompile(`older Kloudfuse UI`)},
			{Config: importCfg, ResourceName: savedQueryAddr, ImportState: true, ImportStateId: legacyMatchAll,
				ExpectError: regexp.MustCompile(`older Kloudfuse UI`)},
			{Config: importCfg, ResourceName: savedQueryAddr, ImportState: true, ImportStateId: broken,
				ExpectError: regexp.MustCompile(`isn't valid JSON`)},
			{Config: importCfg, ResourceName: savedQueryAddr, ImportState: true, ImportStateId: "a/b",
				ExpectError: regexp.MustCompile(`Invalid import ID`)},
		},
	})
}

// Adopting a UI saved query: after the import, a configuration that matches
// plans only the lock, and the apply locks it.
func TestSavedQuery_AdoptLocksIt(t *testing.T) {
	ums := newFakeUMS(t)
	no := false
	id := ums.addWorkbook(client.SavedQuery{Name: "Errors", IsFreeText: &no,
		LogsState: `{"aggregation":"","baseFilter":"level=\"error\"","columns":[],"filters":[],"mode":"builder","sort":null,"version":"v2"}`})
	cfg := providerConfig(ums.URL()) + `
import {
  to = kloudfuse_saved_query.test
  id = "` + id + `"
}
resource "kloudfuse_saved_query" "test" {
  name  = "Errors"
  query = "level=\"error\""
  mode  = "builder"
}
`
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config: cfg,
			Check: resource.ComposeAggregateTestCheckFunc(
				resource.TestCheckResourceAttr(savedQueryAddr, "id", id),
				resource.TestCheckResourceAttr(savedQueryAddr, "managed", "true"),
			),
		}},
	})
}

func TestSavedQuery_DeletedOutsideTerraform(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := savedQueryConfig(ums.URL(), `
  name  = "Gone"
  query = "*"
`)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg},
			{
				// An admin detached it, then deleted it in the UI.
				PreConfig: func() {
					ums.withBeffe(func(b *fakeBeffe) { b.workbooks = map[string]*client.SavedQuery{} })
					ums.mu.Lock()
					defer ums.mu.Unlock()
					for k := range ums.markers {
						if strings.HasPrefix(k, client.ManagedTypeSavedQuery+"/") {
							delete(ums.markers, k)
						}
					}
				},
				Config:             cfg,
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
		},
	})
}

// beffe answers 404 for a workbook in a folder the token can no longer see:
// while it's still marked it wasn't deleted, so it stays in state (no
// duplicate created on the next apply).
func TestSavedQuery_FolderAccessLost(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := savedQueryConfig(ums.URL(), `
  name   = "Hidden"
  query  = "*"
  folder = "f1"
`)
	var id string
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg, Check: func(s *terraform.State) (err error) { id, err = savedQueryID(s); return err }},
			{
				PreConfig:   func() { ums.withBeffe(func(b *fakeBeffe) { b.hidden = map[string]bool{id: true} }) },
				Config:      cfg,
				PlanOnly:    true,
				ExpectError: regexp.MustCompile(`still marked Managed by Terraform`),
			},
			{PreConfig: func() { ums.withBeffe(func(b *fakeBeffe) { b.hidden = nil }) }, Config: cfg, PlanOnly: true},
		},
	})
}

// With folder mapping or RBAC off, beffe ignores folderUid: refused (and the
// created saved query removed) rather than a diff on every plan.
func TestSavedQuery_FolderMappingOff(t *testing.T) {
	ums := newFakeUMS(t)
	ums.withBeffe(func(b *fakeBeffe) { b.folderMappingOff = true })
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: savedQueryConfig(ums.URL(), `
  name   = "Filed"
  query  = "*"
  folder = "f1"
`),
				ExpectError: regexp.MustCompile(`Saved query folder not supported`),
			},
			{
				// Without folder it works; adding one later is refused too.
				Config: savedQueryConfig(ums.URL(), `
  name  = "Filed"
  query = "*"
`),
				Check: func(*terraform.State) (err error) {
					ums.withBeffe(func(b *fakeBeffe) {
						if len(b.workbooks) != 1 {
							err = fmt.Errorf("%d workbooks stored, want 1 (the refused create removed)", len(b.workbooks))
						}
					})
					return err
				},
			},
			{
				Config: savedQueryConfig(ums.URL(), `
  name   = "Filed"
  query  = "*"
  folder = "f1"
`),
				ExpectError: regexp.MustCompile(`Saved query folder not supported`),
			},
		},
	})
}

// A refused create whose cleanup delete fails too saves the saved query in
// state, tainted, rather than leaving it untracked: the next apply replaces it.
func TestSavedQuery_FolderMappingOffCleanupFails(t *testing.T) {
	ums := newFakeUMS(t)
	ums.withBeffe(func(b *fakeBeffe) { b.folderMappingOff, b.deleteFails = true, true })
	var firstID string
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: savedQueryConfig(ums.URL(), `
  name   = "Filed"
  query  = "*"
  folder = "f1"
`),
				ExpectError: regexp.MustCompile(`(?s)failed\s+too.*saved\s+in\s+state\s+as\s+it\s+is`),
			},
			{
				PreConfig: func() {
					ums.withBeffe(func(b *fakeBeffe) {
						if len(b.workbooks) != 1 {
							t.Fatalf("want the saved query the cleanup couldn't delete, got %d", len(b.workbooks))
						}
						for id := range b.workbooks {
							firstID = id
						}
						b.deleteFails = false
					})
				},
				Config: savedQueryConfig(ums.URL(), `
  name  = "Filed"
  query = "*"
`),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(savedQueryAddr, plancheck.ResourceActionDestroyBeforeCreate),
				}},
				Check: func(*terraform.State) (err error) {
					ums.withBeffe(func(b *fakeBeffe) {
						if len(b.workbooks) != 1 || b.workbooks[firstID] != nil {
							err = fmt.Errorf("the tainted saved query %s wasn't replaced: %d stored", firstID, len(b.workbooks))
						}
					})
					return err
				},
			},
		},
	})
}

func TestSavedQuery_Unavailable(t *testing.T) {
	ums := newFakeUMS(t)
	ums.capsUnavailable = map[string]string{"kloudfuse_saved_query": "beffe too old"}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config:      savedQueryConfig(ums.URL(), "  name  = \"x\"\n  query = \"*\""),
			PlanOnly:    true,
			ExpectError: regexp.MustCompile(`beffe too old`),
		}},
	})
}

func TestDecodeLogsState(t *testing.T) {
	yes, no := true, false
	for _, tc := range []struct {
		name, state string
		freeText    *bool
		want        savedQuerySpec
		wantErr     string
	}{
		{name: "v2 logs", state: `{"baseFilter":" a=1 ","mode":"editor","version":"v2"}`,
			want: savedQuerySpec{Query: "a=1", Mode: "editor", View: "logs"}},
		{name: "limit only on analytics views", state: `{"baseFilter":"a","mode":"editor","analyticsLimit":3}`,
			want: savedQuerySpec{Query: "a", Mode: "editor", View: "logs"}},
		{name: "fractional limit dropped", state: `{"baseFilter":"a","mode":"editor","tab":"table","analyticsLimit":2.5}`,
			want: savedQuerySpec{Query: "a", Mode: "editor", View: "table"}},
		{name: "mode from isFreeText", state: `{"baseFilter":"a"}`, freeText: &no,
			want: savedQuerySpec{Query: "a", Mode: "builder", View: "logs"}},
		{name: "mode from isFreeText true", state: `{"baseFilter":"a"}`, freeText: &yes,
			want: savedQuerySpec{Query: "a", Mode: "editor", View: "logs"}},
		{name: "match-all without legacy fields", state: `{"baseFilter":"*","filters":[],"columns":["x"]}`,
			want: savedQuerySpec{Query: "*", Mode: "builder", View: "logs"}},
		{name: "empty", state: `{"baseFilter":""}`, wantErr: "older Kloudfuse UI"},
		{name: "customer filter only", state: `{"baseFilter":"*","customerFilter":{"key":"app","value":"x"}}`, wantErr: "older Kloudfuse UI"},
		{name: "empty array", state: `[]`, wantErr: "isn't valid JSON"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := decodeLogsState(tc.state, tc.freeText)
			if tc.wantErr != "" {
				if err == nil || !regexp.MustCompile(tc.wantErr).MatchString(err.Error()) {
					t.Fatalf("err = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("got %+v, %v; want %+v", got, err, tc.want)
			}
		})
	}
}

// What the provider writes, the decoder reads back unchanged.
func TestLogsStateRoundTrip(t *testing.T) {
	for _, spec := range []savedQuerySpec{
		{Query: "a", Mode: "editor", View: "logs"},
		{Query: "a | count", Mode: "editor", View: "stat", AnalyticsLimit: 7},
		{Query: "a", Mode: "builder", View: "fingerprints"},
	} {
		s, err := encodeLogsState(spec)
		if err != nil {
			t.Fatal(err)
		}
		got, err := decodeLogsState(s, nil)
		if err != nil || got != spec {
			t.Fatalf("%s: got %+v, %v; want %+v", s, got, err, spec)
		}
	}
}

// TestAccSavedQuery runs against a real install: create, the lock against
// writes from outside Terraform, an admin detach and a UI edit (drift), an
// update, import and destroy. Needs TF_ACC=1, an Admin token, and an install
// with beffe's lock (beffe#114) and the saved_logs_query marker type
// (user-mgmt-service#402).
func TestAccSavedQuery(t *testing.T) {
	if os.Getenv("TF_ACC") == "" {
		t.Skip("acceptance test: set TF_ACC=1")
	}
	testAccPreCheck(t)
	c, err := client.New(client.Config{URL: strings.TrimSpace(testAccURL()), Token: os.Getenv(envToken)})
	if err != nil {
		t.Fatal(err)
	}
	caps, err := c.GetCapabilities(t.Context())
	if err != nil {
		t.Fatalf("reading capabilities: %v", err)
	}
	if rc := caps.Lookup("kloudfuse_saved_query", "resource"); rc == nil || !rc.Available {
		reason := "not listed (config-mgmt-service predates it)"
		if rc != nil && rc.Reason != nil {
			reason = *rc.Reason
		}
		t.Skipf("kloudfuse_saved_query is unavailable on this install: %s", reason)
	}
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	cfg := func(body string) string {
		return `
resource "kloudfuse_folder" "a" {
  title = "tf-acc-saved-queries-` + suffix + `"
}

resource "kloudfuse_saved_query" "test" {
  name   = "tf-acc saved query ` + suffix + `"
  folder = kloudfuse_folder.a.uid
` + body + `
}
`
	}
	logs := cfg(`  query = "level=\"error\""`)
	var id string
	captureID := func(s *terraform.State) (err error) {
		id, err = savedQueryID(s)
		return err
	}
	// rawEdit writes the saved query as the UI would: without the managed-by header.
	rawEdit := func(query string) (int, string) {
		state, _ := encodeLogsState(savedQuerySpec{Query: query, Mode: "editor", View: "logs"})
		body, _ := json.Marshal(map[string]any{"id": id, "name": "edited in the UI", "logsState": state, "isFreeText": true})
		return rawRequest(t, "PUT", "/beffe/workbooks", body)
	}
	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: logs,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(savedQueryAddr, "managed", "true"),
					resource.TestCheckResourceAttrPair(savedQueryAddr, "folder", "kloudfuse_folder.a", "uid"),
					captureID,
					// Writes from outside Terraform are refused while it's managed.
					func(*terraform.State) error {
						if code, body := rawEdit("level=\"warn\""); code != 409 || !strings.Contains(body, "managed_by_terraform") {
							return fmt.Errorf("an edit without the managed-by header: %d %s, want 409 managed_by_terraform", code, body)
						}
						if code, body := rawRequest(t, "DELETE", "/beffe/workbooks/"+id, nil); code != 409 {
							return fmt.Errorf("a delete without the managed-by header: %d %s, want 409", code, body)
						}
						return nil
					},
				),
			},
			{Config: logs, PlanOnly: true},
			{
				// An admin detaches it, and it's edited in the UI: the plan shows
				// both, and the apply writes it back and locks it again.
				PreConfig: func() {
					if code, body := rawRequest(t, "DELETE", "/rbac/managed-objects/saved_logs_query/"+id, nil); code != 204 {
						t.Fatalf("detaching: %d %s", code, body)
					}
					if code, body := rawEdit("level=\"warn\""); code != 200 {
						t.Fatalf("editing after the detach: %d %s", code, body)
					}
				},
				Config:             logs,
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
			{
				Config: logs,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(savedQueryAddr, "managed", "true"),
					resource.TestCheckResourceAttr(savedQueryAddr, "query", `level="error"`),
				),
			},
			{
				Config: cfg(`  query           = "level=\"error\" | timeslice 1m | count by (_timeslice, service)"
  view            = "timeseries"
  analytics_limit = 10`),
				Check: resource.TestCheckResourceAttr(savedQueryAddr, "view", "timeseries"),
			},
			{ResourceName: savedQueryAddr, ImportState: true, ImportStateVerify: true},
		},
	})
}
