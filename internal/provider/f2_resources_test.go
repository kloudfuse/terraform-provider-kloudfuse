package provider

import (
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/knownvalue"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
	"github.com/hashicorp/terraform-plugin-testing/tfjsonpath"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

const (
	folderAddr = "kloudfuse_folder.test"
	dashAddr   = "kloudfuse_dashboard.test"
	permAddr   = "kloudfuse_folder_permission.test"
)

// --- folders ---

func TestFolderResource_Lifecycle(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := func(title, parent string) string {
		return providerConfig(ums.URL()) + `
resource "kloudfuse_folder" "parent" {
  title = "Platform"
}

resource "kloudfuse_folder" "test" {
  uid               = "sre-folder"
  title             = "` + title + `"
  parent_folder_uid = ` + parent + `
}
`
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		CheckDestroy: func(*terraform.State) error {
			if ums.folder("sre-folder") != nil {
				return fmt.Errorf("folder not destroyed")
			}
			return nil
		},
		Steps: []resource.TestStep{
			{
				Config: cfg("SRE", `""`),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(folderAddr, "uid", "sre-folder"),
					resource.TestCheckResourceAttr(folderAddr, "parent_folder_uid", ""),
					resource.TestCheckResourceAttrSet(folderAddr, "grafana_id"),
					resource.TestCheckResourceAttr(folderAddr, "url", "/grafana/dashboards/f/sre-folder/sre"),
				),
			},
			{
				// Rename and move under the parent, in place. The url ends in
				// the title's slug, so it's unknown until the apply.
				Config: cfg("Site Reliability", `kloudfuse_folder.parent.uid`),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(folderAddr, plancheck.ResourceActionUpdate),
					plancheck.ExpectUnknownValue(folderAddr, tfjsonpath.New("url")),
				}},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(folderAddr, "url", "/grafana/dashboards/f/sre-folder/site-reliability"),
					func(*terraform.State) error {
						f := ums.folder("sre-folder")
						if f.Title != "Site Reliability" || f.ParentUID == "" {
							return fmt.Errorf("folder = %+v", f)
						}
						return nil
					},
				),
			},
			{
				// A move alone keeps the url known in the plan.
				Config: cfg("Site Reliability", `""`),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(folderAddr, plancheck.ResourceActionUpdate),
					plancheck.ExpectKnownValue(folderAddr, tfjsonpath.New("url"),
						knownvalue.StringExact("/grafana/dashboards/f/sre-folder/site-reliability")),
				}},
			},
			{ResourceName: folderAddr, ImportState: true, ImportStateId: "sre-folder", ImportStateVerify: true},
		},
	})
}

// Changing a configured uid replaces the folder. Terraform plans the
// replacement as a create with no prior state, so the url is unknown without
// any help from its plan modifier; this checks that end to end, not the
// modifier.
func TestFolderResource_UIDChangeReplacesURL(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := func(uid string) string {
		return providerConfig(ums.URL()) + `
resource "kloudfuse_folder" "test" {
  uid   = "` + uid + `"
  title = "SRE"
}
`
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: cfg("sre-a"),
				Check:  resource.TestCheckResourceAttr(folderAddr, "url", "/grafana/dashboards/f/sre-a/sre"),
			},
			{
				Config: cfg("sre-b"),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(folderAddr, plancheck.ResourceActionDestroyBeforeCreate),
					plancheck.ExpectUnknownValue(folderAddr, tfjsonpath.New("url")),
				}},
				Check: resource.TestCheckResourceAttr(folderAddr, "url", "/grafana/dashboards/f/sre-b/sre"),
			},
		},
	})
}

func TestFolderResource_GeneratedUID(t *testing.T) {
	ums := newFakeUMS(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config: providerConfig(ums.URL()) + `
resource "kloudfuse_folder" "test" {
  title = "Generated"
}
`,
			Check: resource.TestMatchResourceAttr(folderAddr, "uid", regexp.MustCompile(`^[a-z0-9]{14}$`)),
		}},
	})
}

func TestFolderResource_DuplicateTitle(t *testing.T) {
	ums := newFakeUMS(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config: providerConfig(ums.URL()) + `
resource "kloudfuse_folder" "a" {
  title = "Ops"
}

resource "kloudfuse_folder" "b" {
  title      = "Ops"
  depends_on = [kloudfuse_folder.a]
}
`,
			ExpectError: regexp.MustCompile(`(?s)folder\s+titled\s+"Ops"\s+already\s+exists`),
		}},
	})
}

// A folder holding Kloudfuse objects can't be destroyed: clear error, and
// it works once they're gone.
func TestFolderResource_KloudfuseObjectsBlockDelete(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := providerConfig(ums.URL()) + `
resource "kloudfuse_folder" "test" {
  uid   = "busy"
  title = "Busy"
}
`
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg},
			{
				PreConfig:   func() { ums.set(func(f *fakeUMS) { f.folderKFObjects["busy"] = true }) },
				Config:      providerConfig(ums.URL()),
				ExpectError: regexp.MustCompile(`(?s)Folder still holds Kloudfuse objects.*Move or delete them`),
			},
			{
				PreConfig: func() { ums.set(func(f *fakeUMS) { delete(f.folderKFObjects, "busy") }) },
				Config:    providerConfig(ums.URL()),
				Check: func(*terraform.State) error {
					if ums.folder("busy") != nil {
						return fmt.Errorf("folder not deleted")
					}
					return nil
				},
			},
		},
	})
}

// Grafana creates the folder but the response is lost: the provider picked
// the uid, so it finds and adopts the folder instead of orphaning it.
func TestFolderResource_LostCreateResponseAdopted(t *testing.T) {
	ums := newFakeUMS(t)
	ums.loseFolderCreateResponse = true
	cfg := providerConfig(ums.URL()) + `
resource "kloudfuse_folder" "test" {
  title = "Adopted"
}
`
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: cfg,
				Check: func(s *terraform.State) error {
					uid := s.RootModule().Resources[folderAddr].Primary.Attributes["uid"]
					if f := ums.folder(uid); f == nil || f.Title != "Adopted" {
						return fmt.Errorf("folder %q not adopted", uid)
					}
					return nil
				},
			},
			{Config: cfg, PlanOnly: true},
		},
	})
}

// A configured uid that already exists is a conflict, not adopted, even
// when title and parent match: existing folders are imported explicitly.
func TestFolderResource_ExistingFolderNotAdopted(t *testing.T) {
	ums := newFakeUMS(t)
	ums.set(func(f *fakeUMS) {
		f.folders["pre"] = &client.Folder{UID: "pre", ID: 900, Title: "Pre", URL: fakeFolderURL("pre", "Pre"), Version: 1}
		// A failure that looks like a lost response must still not adopt it.
		f.failFolderCreate502 = true
	})
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config: providerConfig(ums.URL()) + `
resource "kloudfuse_folder" "test" {
  uid   = "pre"
  title = "Pre"
}
`,
			ExpectError: regexp.MustCompile(`(?s)Folder already exists.*terraform import`),
		}},
	})
	if ums.folder("pre") == nil {
		t.Error("pre-existing folder deleted")
	}
}

// Same with a configured uid.
func TestFolderResource_LostCreateResponseAdopted_ConfiguredUID(t *testing.T) {
	ums := newFakeUMS(t)
	ums.loseFolderCreateResponse = true
	cfg := providerConfig(ums.URL()) + `
resource "kloudfuse_folder" "test" {
  uid   = "fixed"
  title = "Adopted"
}
`
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg, Check: resource.TestCheckResourceAttr(folderAddr, "uid", "fixed")},
			{Config: cfg, PlanOnly: true},
		},
	})
}

// Moving and renaming at once where only one order works.
func TestFolderResource_MoveAndRenameOrder(t *testing.T) {
	cases := map[string]struct{ blocker, blockerParent string }{
		// New parent already has a folder with the OLD title: rename first.
		"rename first": {"Old", "dst"},
		// Old parent already has a folder with the NEW title: move first.
		"move first": {"New", ""},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ums := newFakeUMS(t)
			cfg := func(title, parent string) string {
				return providerConfig(ums.URL()) + `
resource "kloudfuse_folder" "dst" {
  uid   = "dst"
  title = "Destination"
}

resource "kloudfuse_folder" "blocker" {
  uid               = "blocker"
  title             = "` + tc.blocker + `"
  parent_folder_uid = "` + tc.blockerParent + `"
  depends_on        = [kloudfuse_folder.dst]
}

resource "kloudfuse_folder" "test" {
  uid               = "mover"
  title             = "` + title + `"
  parent_folder_uid = ` + parent + `
  depends_on        = [kloudfuse_folder.blocker]
}
`
			}
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: testProtoV6ProviderFactories,
				Steps: []resource.TestStep{
					{Config: cfg("Old", `""`)},
					{
						Config: cfg("New", `kloudfuse_folder.dst.uid`),
						Check: func(*terraform.State) error {
							if f := ums.folder("mover"); f.Title != "New" || f.ParentUID != "dst" {
								return fmt.Errorf("folder = %+v", f)
							}
							return nil
						},
					},
				},
			})
		})
	}
}

// --- dashboards ---

func dashCfg(url, model string) string {
	return providerConfig(url) + `
resource "kloudfuse_folder" "f" {
  uid   = "dash-folder"
  title = "Dashboards"
}

resource "kloudfuse_dashboard" "test" {
  folder      = kloudfuse_folder.f.uid
  config_json = ` + model + `
}
`
}

func TestDashboardResource_Lifecycle(t *testing.T) {
	ums := newFakeUMS(t)
	model := func(title string) string {
		return `jsonencode({
    uid    = "svc-overview"
    title  = "` + title + `"
    panels = [{ id = 1, type = "timeseries", title = "Requests",
      targets = [{ expr = "sum(rate(http_requests_total[5m]))", datasource = { type = "prometheus" } }] }]
  })`
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		CheckDestroy: func(*terraform.State) error {
			if ums.dashboard("svc-overview") != nil {
				return fmt.Errorf("dashboard not destroyed")
			}
			return nil
		},
		Steps: []resource.TestStep{
			{
				Config: dashCfg(ums.URL(), model("Service overview")),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(dashAddr, "uid", "svc-overview"),
					resource.TestCheckResourceAttr(dashAddr, "folder", "dash-folder"),
					resource.TestCheckResourceAttr(dashAddr, "version", "1"),
					func(*terraform.State) error {
						if d := ums.dashboard("svc-overview"); d["title"] != "Service overview" {
							return fmt.Errorf("stored title = %v", d["title"])
						}
						return nil
					},
				),
			},
			{
				Config: dashCfg(ums.URL(), model("Service overview v2")),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(dashAddr, plancheck.ResourceActionUpdate),
				}},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(dashAddr, "version", "2"),
					func(*terraform.State) error {
						if d := ums.dashboard("svc-overview"); d["title"] != "Service overview v2" {
							return fmt.Errorf("stored title = %v", d["title"])
						}
						return nil
					},
				),
			},
			{
				ResourceName: dashAddr, ImportState: true, ImportStateId: "svc-overview", ImportStateVerify: true,
				ImportStateVerifyIgnore: []string{"overwrite", "message"},
			},
		},
	})
	if ums.writesWithoutHeader != 0 {
		t.Errorf("%d writes were sent without %s", ums.writesWithoutHeader, client.HeaderManagedBy)
	}
}

// Grafana's own changes (id, version, key order) never show as drift: a
// hand-formatted JSON file applies and then refreshes clean (the framework
// checks an empty plan after each apply). Reformatting the configuration
// itself shows a harmless in-place update (Terraform labels it "whitespace
// changes"; the plugin framework can't suppress config-side diffs), which
// re-saves the same content and is clean again afterwards. It never
// replaces the dashboard.
func TestDashboardResource_FormattingIsNotDrift(t *testing.T) {
	ums := newFakeUMS(t)
	reformatted := dashCfg(ums.URL(), `<<-EOT
    {"uid":"hand","schemaVersion":39,"panels":[{"id":1,"title":"Notes","type":"text"}],"title":"Hand written"}
  EOT`)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: dashCfg(ums.URL(), `<<-EOT
    {
      "title":  "Hand written",
      "uid": "hand",
      "panels": [ { "type": "text", "id": 1,  "title": "Notes" } ],
      "schemaVersion": 39
    }
  EOT`),
			},
			{
				Config: reformatted,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(dashAddr, plancheck.ResourceActionUpdate),
				}},
				Check: func(*terraform.State) error {
					if d := ums.dashboard("hand"); d["title"] != "Hand written" {
						return fmt.Errorf("content changed: %v", d)
					}
					return nil
				},
			},
			{Config: reformatted, PlanOnly: true},
		},
	})
}

// Kloudfuse-only panels (FuseQL, events, RUM) go through as given.
func TestDashboardResource_KloudfusePanelsAsIs(t *testing.T) {
	ums := newFakeUMS(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config: dashCfg(ums.URL(), `jsonencode({
    uid   = "kf-panels"
    title = "Logs"
    panels = [
      { id = 1, type = "logs", targets = [{ expr = "service=\"web\" | count by level", datasource = { type = "kfuseql" } }],
        fieldConfig = { defaults = { custom = { kAnnotations = "{\"queryLangType\":\"kfuseql\"}" } } } },
      { id = 2, type = "events-table", targets = [{ expr = "source=k8s", datasource = { type = "event" } }] },
      { id = 3, type = "latency-distribution", formulas = [{ expression = "a/b" }] },
    ]
  })`),
			Check: func(*terraform.State) error {
				d := ums.dashboard("kf-panels")
				panels, _ := d["panels"].([]any)
				if len(panels) != 3 {
					return fmt.Errorf("panels = %v", d["panels"])
				}
				p0, ok := panels[0].(map[string]any)
				if !ok {
					return fmt.Errorf("panel 0 = %v", panels[0])
				}
				targets, _ := p0["targets"].([]any)
				var dsType any
				if len(targets) > 0 {
					if t0, ok := targets[0].(map[string]any); ok {
						if ds, ok := t0["datasource"].(map[string]any); ok {
							dsType = ds["type"]
						}
					}
				}
				if dsType != "kfuseql" || p0["fieldConfig"] == nil {
					return fmt.Errorf("FuseQL panel changed: %v", p0)
				}
				return nil
			},
		}},
	})
}

// An edit made outside Terraform (e.g. in the UI) is drift; the next apply
// restores the configured JSON.
func TestDashboardResource_OutsideEditIsDrift(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := dashCfg(ums.URL(), `jsonencode({ uid = "drifty", title = "Original", panels = [] })`)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg},
			{
				PreConfig:          func() { ums.editDashboard("drifty", "title", "Changed in the UI") },
				Config:             cfg,
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
			{
				Config: cfg,
				Check: func(*terraform.State) error {
					if d := ums.dashboard("drifty"); d["title"] != "Original" {
						return fmt.Errorf("title not restored: %v", d["title"])
					}
					return nil
				},
			},
		},
	})
}

// Without a uid in the JSON, the provider generates one; that isn't a diff.
func TestDashboardResource_GeneratedUID(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := dashCfg(ums.URL(), `jsonencode({ title = "No uid", panels = [] })`)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg, Check: resource.TestMatchResourceAttr(dashAddr, "uid", regexp.MustCompile(`^[a-z0-9]{14}$`))},
			{Config: cfg, PlanOnly: true},
		},
	})
}

// "uid": "" (or null) means "generate one", same as leaving it out: stable
// after apply, no replacement loop.
func TestDashboardResource_EmptyUIDIsGenerated(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := dashCfg(ums.URL(), `jsonencode({ uid = "", title = "Empty uid", panels = [] })`)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg, Check: resource.TestMatchResourceAttr(dashAddr, "uid", regexp.MustCompile(`^[a-z0-9]{14}$`))},
			{Config: cfg, PlanOnly: true},
		},
	})
}

// Adding a uid to a dashboard created without one: a different uid is a new
// dashboard.
func TestDashboardResource_AddedUIDReplaces(t *testing.T) {
	ums := newFakeUMS(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: dashCfg(ums.URL(), `jsonencode({ title = "T", panels = [] })`)},
			{
				Config: dashCfg(ums.URL(), `jsonencode({ uid = "chosen", title = "T", panels = [] })`),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(dashAddr, plancheck.ResourceActionDestroyBeforeCreate),
				}},
				Check: resource.TestCheckResourceAttr(dashAddr, "uid", "chosen"),
			},
		},
	})
}

func TestDashboardJSONEquivalent_LargeIntegers(t *testing.T) {
	a := `{"uid":"x","panels":[{"id":9007199254740992}]}`
	b := `{"uid":"x","panels":[{"id":9007199254740993}]}`
	if dashboardJSONEquivalent(a, b) {
		t.Error("distinct large integers compared equal")
	}
	if !dashboardJSONEquivalent(a, `{ "panels": [ {"id": 9007199254740992} ], "uid": "x" }`) {
		t.Error("same content compared different")
	}
	m, err := parseDashboard(b)
	if err != nil {
		t.Fatal(err)
	}
	out, err := client.NormalizeDashboardJSON(m, true)
	if err != nil || !strings.Contains(out, "9007199254740993") {
		t.Errorf("large integer not preserved: %s (%v)", out, err)
	}
}

// Numbers spelled in a non-canonical way (10.0, 0.50, 1e3) or beyond
// float64's exact range come back from Grafana as written; they compare by
// value, so apply is consistent and the next plan is empty.
func TestDashboardResource_NumberSpellingRoundTrip(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := dashCfg(ums.URL(), `<<-EOT
    {"uid":"nums","title":"Numbers","schemaVersion":39,
     "panels":[{"id":9007199254740993,"type":"timeseries",
       "fieldConfig":{"defaults":{"min":10.0,"max":1e3,"thresholds":{"steps":[{"value":0.50}]}}}}]}
  EOT`)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: cfg,
				Check: func(*terraform.State) error {
					b, err := json.Marshal(ums.dashboard("nums"))
					if err != nil {
						return err
					}
					for _, lit := range []string{"9007199254740993", "10.0", "1e3", "0.50"} {
						if !strings.Contains(string(b), lit) {
							return fmt.Errorf("stored dashboard lost %s: %s", lit, b)
						}
					}
					return nil
				},
			},
			{Config: cfg, PlanOnly: true},
			// An outside change to one of those numbers is still drift.
			{
				PreConfig:          func() { ums.editDashboard("nums", "schemaVersion", json.Number("39.5")) },
				Config:             cfg,
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
		},
	})
}

func TestDashboardJSONEquivalent_NumberSpelling(t *testing.T) {
	a := `{"uid":"x","a":10.0,"b":0.50,"c":1e3,"d":9007199254740993,"e":-0.0,"f":[1.5E+2]}`
	b := `{"uid":"x","a":10,"b":0.5,"c":1000,"d":9007199254740993,"e":0,"f":[150]}`
	if !dashboardJSONEquivalent(a, b) {
		t.Error("same numbers spelled differently compared different")
	}
	if dashboardJSONEquivalent(a, `{"uid":"x","a":10.01,"b":0.5,"c":1000,"d":9007199254740993,"e":0,"f":[150]}`) {
		t.Error("different numbers compared equal")
	}
}

// Grafana changes the dashboard on save (here: migrates schemaVersion). The
// apply is consistent, the next plan is empty, and a later edit in the UI
// is still drift.
func TestDashboardResource_ServerRewriteOnSaveIsNotDrift(t *testing.T) {
	ums := newFakeUMS(t)
	ums.set(func(f *fakeUMS) {
		f.rewriteDashboardOnSave = func(m map[string]any) { m["schemaVersion"] = 41 }
	})
	cfg := dashCfg(ums.URL(), `jsonencode({ uid = "old", title = "Old export", schemaVersion = 16, panels = [] })`)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg},
			{Config: cfg, PlanOnly: true},
			{
				PreConfig:          func() { ums.editDashboard("old", "title", "Changed in the UI") },
				Config:             cfg,
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
			{
				Config: cfg,
				Check: func(*terraform.State) error {
					if d := ums.dashboard("old"); d["title"] != "Old export" {
						return fmt.Errorf("title not restored: %v", d["title"])
					}
					return nil
				},
			},
			{Config: cfg, PlanOnly: true},
		},
	})
}

// Grafana saves the dashboard but the response is lost: the provider picked
// the uid, so it adopts the dashboard instead of leaving an untracked copy
// (and creating a second one on the next apply).
func TestDashboardResource_LostCreateResponseAdopted(t *testing.T) {
	ums := newFakeUMS(t)
	ums.set(func(f *fakeUMS) { f.loseDashboardSaveResponse = true })
	cfg := dashCfg(ums.URL(), `jsonencode({ title = "No uid", panels = [] })`)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: cfg,
				Check: func(s *terraform.State) error {
					uid := s.RootModule().Resources[dashAddr].Primary.Attributes["uid"]
					if ums.dashboard(uid) == nil || ums.dashboardCount() != 1 {
						return fmt.Errorf("dashboard %q not adopted (%d stored)", uid, ums.dashboardCount())
					}
					return nil
				},
			},
			{Config: cfg, PlanOnly: true},
		},
	})
}

// As above, but Grafana also rewrites the dashboard on save, so the stored
// copy no longer equals what was sent. The uid was generated for this create,
// so the dashboard under it is still adopted.
func TestDashboardResource_LostCreateResponseAdoptedAfterRewrite(t *testing.T) {
	ums := newFakeUMS(t)
	ums.set(func(f *fakeUMS) {
		f.loseDashboardSaveResponse = true
		f.rewriteDashboardOnSave = func(m map[string]any) { m["schemaVersion"] = 41 }
	})
	cfg := dashCfg(ums.URL(), `jsonencode({ title = "No uid", schemaVersion = 16, panels = [] })`)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: cfg,
				Check: func(s *terraform.State) error {
					uid := s.RootModule().Resources[dashAddr].Primary.Attributes["uid"]
					if ums.dashboard(uid) == nil || ums.dashboardCount() != 1 {
						return fmt.Errorf("dashboard %q not adopted (%d stored)", uid, ums.dashboardCount())
					}
					return nil
				},
			},
			{Config: cfg, PlanOnly: true},
		},
	})
}

// The response is lost and the follow-up read fails too, so the provider
// can't tell whether the dashboard was saved. The generated uid is kept in
// (tainted) state, and the next apply replaces that dashboard instead of
// leaving it behind and creating a second one.
func TestDashboardResource_LostCreateResponseUnverifiedKeepsUID(t *testing.T) {
	ums := newFakeUMS(t)
	ums.set(func(f *fakeUMS) {
		f.loseDashboardSaveResponse = true
		f.failDashboardGets = 100
	})
	cfg := dashCfg(ums.URL(), `jsonencode({ title = "No uid", panels = [] })`)
	var firstUID string
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config:      cfg,
				ExpectError: regexp.MustCompile(`Failed to create dashboard`),
			},
			{
				PreConfig: func() {
					ums.set(func(f *fakeUMS) {
						f.failDashboardGets = 0
						for uid := range f.dashboards {
							firstUID = uid
						}
					})
				},
				Config: cfg,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(dashAddr, plancheck.ResourceActionDestroyBeforeCreate),
				}},
				Check: func(s *terraform.State) error {
					uid := s.RootModule().Resources[dashAddr].Primary.Attributes["uid"]
					if ums.dashboardCount() != 1 || ums.dashboard(uid) == nil {
						return fmt.Errorf("want only the tracked dashboard %q, have %d stored", uid, ums.dashboardCount())
					}
					if firstUID == "" || ums.dashboard(firstUID) != nil {
						return fmt.Errorf("the unverified dashboard %q wasn't replaced", firstUID)
					}
					return nil
				},
			},
			{Config: cfg, PlanOnly: true},
		},
	})
}

// Changing the uid inside the JSON creates a new dashboard.
func TestDashboardResource_UIDChangeReplaces(t *testing.T) {
	ums := newFakeUMS(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: dashCfg(ums.URL(), `jsonencode({ uid = "old-uid", title = "T", panels = [] })`)},
			{
				Config: dashCfg(ums.URL(), `jsonencode({ uid = "new-uid", title = "T", panels = [] })`),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(dashAddr, plancheck.ResourceActionDestroyBeforeCreate),
				}},
				Check: func(*terraform.State) error {
					if ums.dashboard("old-uid") != nil || ums.dashboard("new-uid") == nil {
						return fmt.Errorf("not replaced")
					}
					return nil
				},
			},
		},
	})
}

// Moving a dashboard between folders is an in-place update.
func TestDashboardResource_MoveFolder(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := func(folder string) string {
		return providerConfig(ums.URL()) + `
resource "kloudfuse_folder" "a" {
  uid   = "fa"
  title = "A"
}

resource "kloudfuse_folder" "b" {
  uid   = "fb"
  title = "B"
}

resource "kloudfuse_dashboard" "test" {
  folder      = kloudfuse_folder.` + folder + `.uid
  config_json = jsonencode({ uid = "mover", title = "Mover", panels = [] })
}
`
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg("a")},
			{
				Config: cfg("b"),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(dashAddr, plancheck.ResourceActionUpdate),
				}},
				Check: func(*terraform.State) error {
					if f := ums.dashboardFolder("mover"); f != "fb" {
						return fmt.Errorf("folder = %q", f)
					}
					return nil
				},
			},
		},
	})
}

// A dashboard that already exists: refused with an import hint, unless
// overwrite = true.
func TestDashboardResource_ExistingUID(t *testing.T) {
	ums := newFakeUMS(t)
	existing := providerConfig(ums.URL()) + `
resource "kloudfuse_dashboard" "first" {
  config_json = jsonencode({ uid = "taken", title = "First", panels = [] })
}
`
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: existing},
			{
				Config: existing + `
resource "kloudfuse_dashboard" "test" {
  config_json = jsonencode({ uid = "taken", title = "Second", panels = [] })
  depends_on  = [kloudfuse_dashboard.first]
}
`,
				ExpectError: regexp.MustCompile(`(?s)already\s+exists.*overwrite\s+=\s+true`),
			},
		},
	})
}

// Same title in the same folder, no uid: refused without overwrite.
func TestDashboardResource_ExistingTitleInFolder(t *testing.T) {
	ums := newFakeUMS(t)
	base := dashCfg(ums.URL(), `jsonencode({ uid = "orig", title = "Same", panels = [] })`)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: base},
			{
				Config: base + `
resource "kloudfuse_dashboard" "dup" {
  folder      = kloudfuse_folder.f.uid
  config_json = jsonencode({ title = "Same", panels = [] })
  depends_on  = [kloudfuse_dashboard.test]
}
`,
				ExpectError: regexp.MustCompile(`(?s)already\s+exists.*overwrite\s+=\s+true`),
			},
		},
	})
}

func TestDashboardResource_InvalidJSON(t *testing.T) {
	for name, model := range map[string]string{
		"not json": `"{ not json"`,
		"array":    `jsonencode([1, 2])`,
		"null":     `"null"`,
		"trailing": `"{\"title\":\"x\"}}"`,
		"two":      `"{} {}"`,
	} {
		t.Run(name, func(t *testing.T) {
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: testProtoV6ProviderFactories,
				Steps: []resource.TestStep{{
					Config: providerConfig("https://kfuse.example.com") + `
resource "kloudfuse_dashboard" "test" {
  config_json = ` + model + `
}
`,
					PlanOnly:    true,
					ExpectError: regexp.MustCompile(`must be a JSON object`),
				}},
			})
		})
	}
}

// --- folder permissions ---

func TestFolderPermissionResource_Lifecycle(t *testing.T) {
	ums := newFakeUMS(t)
	ums.addUser("alice@example.com")
	cfg := func(perms string) string {
		return providerConfig(ums.URL()) + `
resource "kloudfuse_folder" "f" {
  uid   = "perm-folder"
  title = "Restricted"
}

resource "kloudfuse_team" "sre" {
  name = "sre"
}

resource "kloudfuse_folder_permission" "test" {
  folder_uid  = kloudfuse_folder.f.uid
  permissions = [` + perms + `]
}
`
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: cfg(`
    { team = kloudfuse_team.sre.name, permission = "Admin" },
    { user = "alice@example.com", permission = "Edit" },
    { role = "Viewer", permission = "View" },`),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(permAddr, "permissions.#", "3"),
					resource.TestCheckTypeSetElemNestedAttrs(permAddr, "permissions.*", map[string]string{"team": "sre", "permission": "Admin"}),
					resource.TestCheckTypeSetElemNestedAttrs(permAddr, "permissions.*", map[string]string{"user": "alice@example.com", "permission": "Edit"}),
					func(*terraform.State) error {
						// Grafana's default Editor grant was replaced, and the team
						// and user were resolved to Grafana ids.
						for _, it := range ums.perms("perm-folder") {
							if it.Role == "Editor" {
								return fmt.Errorf("default Editor grant still there: %+v", ums.perms("perm-folder"))
							}
							if it.TeamID == 0 && it.UserID == 0 && it.Role == "" {
								return fmt.Errorf("unresolved grant: %+v", it)
							}
						}
						return nil
					},
				),
			},
			{
				Config: cfg(`{ team = kloudfuse_team.sre.name, permission = "Edit" },`),
				Check:  resource.TestCheckResourceAttr(permAddr, "permissions.#", "1"),
			},
			{ResourceName: permAddr, ImportState: true, ImportStateId: "perm-folder", ImportStateVerify: true},
			{
				// Destroying the permissions (folder kept) restores Grafana's defaults.
				Config: providerConfig(ums.URL()) + `
resource "kloudfuse_folder" "f" {
  uid   = "perm-folder"
  title = "Restricted"
}

resource "kloudfuse_team" "sre" {
  name = "sre"
}
`,
				Check: func(*terraform.State) error {
					got := ums.perms("perm-folder")
					if len(got) != 2 || got[0].Role != "Editor" || got[1].Role != "Viewer" {
						return fmt.Errorf("defaults not restored: %+v", got)
					}
					ums.mu.Lock()
					detached := append([]string(nil), ums.detached...)
					ums.mu.Unlock()
					if len(detached) != 1 || detached[0] != "folder_permission/perm-folder" {
						return fmt.Errorf("lock not detached: %v", detached)
					}
					return nil
				},
			},
		},
	})
}

// A nested folder starts with no role grants (it inherits its parent's).
// Destroying its permissions restores that, not the top-level Editor/Viewer
// grants, which would open a child of a restricted folder to everyone.
func TestFolderPermissionResource_NestedFolderDestroyInherits(t *testing.T) {
	ums := newFakeUMS(t)
	folders := providerConfig(ums.URL()) + `
resource "kloudfuse_folder" "parent" {
  uid   = "restricted"
  title = "Restricted"
}

resource "kloudfuse_folder" "child" {
  uid               = "child"
  title             = "Child"
  parent_folder_uid = kloudfuse_folder.parent.uid
}
`
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: folders,
				Check: func(*terraform.State) error {
					if got := ums.perms("child"); len(got) != 0 {
						return fmt.Errorf("new nested folder has direct grants: %+v", got)
					}
					return nil
				},
			},
			{
				Config: folders + `
resource "kloudfuse_folder_permission" "test" {
  folder_uid  = kloudfuse_folder.child.uid
  permissions = [{ role = "Editor", permission = "Admin" }]
}
`,
				// Inherited grants (the parent's Editor/Viewer) aren't read back.
				Check: resource.TestCheckResourceAttr(permAddr, "permissions.#", "1"),
			},
			{
				Config: folders,
				Check: func(*terraform.State) error {
					if got := ums.perms("child"); len(got) != 0 {
						return fmt.Errorf("destroy granted roles on a nested folder: %+v", got)
					}
					if got := ums.perms("restricted"); len(got) != 2 {
						return fmt.Errorf("parent grants changed: %+v", got)
					}
					return nil
				},
			},
		},
	})
}

// A user named by login (a local user like "admin", whose email is
// admin@localhost) reads back as written, so apply is consistent and the
// next plan is empty.
func TestFolderPermissionResource_UserByLogin(t *testing.T) {
	ums := newFakeUMS(t)
	ums.addUser("admin@localhost")
	ums.addUser("alice@example.com")
	cfg := providerConfig(ums.URL()) + `
resource "kloudfuse_folder" "f" {
  uid   = "login-folder"
  title = "Login"
}

resource "kloudfuse_folder_permission" "test" {
  folder_uid  = kloudfuse_folder.f.uid
  permissions = [
    { user = "admin", permission = "Admin" },
    { user = "alice@example.com", permission = "View" },
  ]
}
`
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: cfg,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckTypeSetElemNestedAttrs(permAddr, "permissions.*", map[string]string{"user": "admin", "permission": "Admin"}),
					resource.TestCheckTypeSetElemNestedAttrs(permAddr, "permissions.*", map[string]string{"user": "alice@example.com", "permission": "View"}),
				),
			},
			{Config: cfg, PlanOnly: true},
		},
	})
}

// A grant to the Admin role, which the API accepts and the UI shows locked,
// isn't read: it changes no one's access, so it's no drift.
func TestFolderPermissionResource_AdminRoleGrantIgnored(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := providerConfig(ums.URL()) + `
resource "kloudfuse_folder" "f" {
  uid   = "admin-role-folder"
  title = "Admin role"
}

resource "kloudfuse_folder_permission" "test" {
  folder_uid  = kloudfuse_folder.f.uid
  permissions = [{ role = "Viewer", permission = "View" }]
}
`
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg},
			{
				PreConfig: func() {
					ums.mu.Lock()
					ums.folderPerms["admin-role-folder"] = append(ums.folderPerms["admin-role-folder"],
						client.FolderPermissionItem{Role: "Admin", Permission: client.PermissionAdmin})
					ums.mu.Unlock()
				},
				Config:   cfg,
				PlanOnly: true,
			},
		},
	})
}

func TestFolderPermissionResource_Validation(t *testing.T) {
	cases := map[string]struct{ perms, want string }{
		"two subjects": {`{ role = "Viewer", team = "sre", permission = "View" }`, `exactly\s+one\s+of`},
		"no subject":   {`{ permission = "View" }`, `exactly\s+one\s+of`},
		"duplicate":    {`{ team = "sre", permission = "View" }, { team = "sre", permission = "Edit" }`, `more\s+than\s+once`},
		"bad level":    {`{ role = "Viewer", permission = "Owner" }`, `value must be one of`},
		"admin role":   {`{ role = "Admin", permission = "View" }`, `value must be one of`},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: testProtoV6ProviderFactories,
				Steps: []resource.TestStep{{
					Config: providerConfig("https://kfuse.example.com") + `
resource "kloudfuse_folder_permission" "test" {
  folder_uid  = "f"
  permissions = [` + tc.perms + `]
}
`,
					PlanOnly:    true,
					ExpectError: regexp.MustCompile(tc.want),
				}},
			})
		})
	}
}

func TestFolderPermissionResource_UnknownTeam(t *testing.T) {
	ums := newFakeUMS(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config: providerConfig(ums.URL()) + `
resource "kloudfuse_folder" "f" {
  uid   = "x"
  title = "X"
}

resource "kloudfuse_folder_permission" "test" {
  folder_uid  = kloudfuse_folder.f.uid
  permissions = [{ team = "nobody", permission = "View" }]
}
`,
			ExpectError: regexp.MustCompile(`No team named "nobody"`),
		}},
	})
}

// TestAccDashboards creates a folder, a dashboard in it with a FuseQL panel,
// and folder permissions on a real install; updates and imports them. The
// dashboard is an old export (schemaVersion 16), so
// any rewrite Grafana makes on save shows up here: the framework's empty-plan
// check after each apply fails if it's reported as drift.
func TestAccDashboards(t *testing.T) {
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	cfg := func(title string) string {
		return `
resource "kloudfuse_team" "t" {
  name = "tf-acc-dash-` + suffix + `"
}

resource "kloudfuse_folder" "f" {
  title = "tf-acc-` + suffix + `"
}

resource "kloudfuse_dashboard" "d" {
  folder = kloudfuse_folder.f.uid
  config_json = jsonencode({
    uid    = "tfacc` + suffix[len(suffix)-8:] + `"
    title  = "` + title + `"
    schemaVersion = 16
    panels = [
      { id = 1, type = "timeseries", title = "Up", targets = [{ expr = "up", datasource = { type = "prometheus" } }] },
      { id = 2, type = "logs", title = "Errors", targets = [{ expr = "level=\"error\"", datasource = { type = "kfuseql" } }] },
    ]
  })
}

resource "kloudfuse_folder_permission" "p" {
  folder_uid  = kloudfuse_folder.f.uid
  permissions = [
    { team = kloudfuse_team.t.name, permission = "Edit" },
    { role = "Viewer", permission = "View" },
  ]
}
`
	}
	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: cfg("tf-acc dashboard"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttrSet("kloudfuse_dashboard.d", "version"),
					resource.TestCheckResourceAttr("kloudfuse_folder_permission.p", "permissions.#", "2"),
					// The UI (no Terraform header) can't change managed objects.
					func(s *terraform.State) error {
						folder := s.RootModule().Resources["kloudfuse_folder.f"].Primary.Attributes["uid"]
						dash := s.RootModule().Resources["kloudfuse_dashboard.d"].Primary.Attributes["uid"]
						checks := []struct {
							what, method, path string
							body               []byte
						}{
							{"folder permissions", http.MethodPost, "/grafana/api/folders/" + folder + "/permissions",
								[]byte(`{"items":[{"role":"Viewer","permission":1}]}`)},
							{"folder rename", http.MethodPut, "/grafana/api/folders/" + folder,
								[]byte(`{"title":"renamed in UI","overwrite":true}`)},
							{"dashboard save", http.MethodPost, "/grafana/api/dashboards/db",
								[]byte(`{"dashboard":{"uid":"` + dash + `","title":"edited in UI"},"overwrite":true}`)},
							{"dashboard delete", http.MethodDelete, "/grafana/api/dashboards/uid/" + dash, nil},
						}
						for _, c := range checks {
							if code, body := rawRequest(t, c.method, c.path, c.body); code != http.StatusConflict {
								return fmt.Errorf("%s without the Terraform header: got %d %s, want 409", c.what, code, body)
							}
						}
						return nil
					},
				),
			},
			{Config: cfg("tf-acc dashboard v2")},
			{
				ResourceName: "kloudfuse_dashboard.d", ImportState: true, ImportStateIdFunc: func(s *terraform.State) (string, error) {
					return s.RootModule().Resources["kloudfuse_dashboard.d"].Primary.Attributes["uid"], nil
				},
				// config_json is Grafana's copy after an import: it differs from the
				// configured text if Grafana rewrote the dashboard on save.
				ImportStateVerify: true, ImportStateVerifyIgnore: []string{"overwrite", "message", "config_json"},
			},
		},
	})
}
