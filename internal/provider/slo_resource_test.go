package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	fwresource "github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/alerts"
	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

const sloAddr = "kloudfuse_slo.test"

func sloConfig(url, body string) string {
	return providerConfig(url) + `
resource "kloudfuse_slo" "test" {
` + body + `
}
`
}

func sloID(s *terraform.State) (string, error) {
	rs, ok := s.RootModule().Resources[sloAddr]
	if !ok {
		return "", fmt.Errorf("%s not in state", sloAddr)
	}
	return rs.Primary.ID, nil
}

// checkSLO checks the stored SLO, and the sloParams of the last write.
func checkSLO(ums *fakeUMS, fn func(slo *client.SLO, last map[string]any) error) resource.TestCheckFunc {
	return func(s *terraform.State) error {
		id, err := sloID(s)
		if err != nil {
			return err
		}
		var slo *client.SLO
		var last map[string]any
		ums.withSLO(func(f *fakeSLO) { slo, last = f.slos[id], f.lastInput })
		if slo == nil {
			return fmt.Errorf("SLO %s not stored", id)
		}
		return fn(slo, last)
	}
}

const sloAvailability = `
  name           = "checkout_availability"
  type           = "Availability"
  service        = { name = "checkout", labels = { namespace = "prod" }, hash = "h-checkout" }
  objective      = 99.9
  folder         = "f1"
  contact_points = ["oncall"]
  labels         = { team = "payments" }
  annotations    = { Runbook = "https://runbooks.example.com/checkout" }
`

func TestSLO_Lifecycle(t *testing.T) {
	ums := newFakeUMS(t)
	ums.addFolder("f1", "SRE")
	var firstID string
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		CheckDestroy: func(*terraform.State) error {
			var n int
			ums.withSLO(func(f *fakeSLO) { n = len(f.slos) })
			if n != 0 {
				return fmt.Errorf("%d SLOs left", n)
			}
			ums.mu.Lock()
			defer ums.mu.Unlock()
			for k, v := range ums.markers {
				if v && regexp.MustCompile(`^slo/`).MatchString(k) {
					return fmt.Errorf("marker %s left", k)
				}
			}
			return nil
		},
		Steps: []resource.TestStep{
			{
				Config: sloConfig(ums.URL(), sloAvailability),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(sloAddr, "managed", "true"),
					resource.TestCheckResourceAttr(sloAddr, "time_window", "7"),
					resource.TestCheckResourceAttr(sloAddr, "folder", "f1"),
					resource.TestCheckResourceAttrSet(sloAddr, "alert_folder_uid"),
					resource.TestCheckNoResourceAttr(sloAddr, "annotations.Kloudfuse_Source"),
					func(s *terraform.State) (err error) {
						firstID, err = sloID(s)
						ums.mu.Lock()
						defer ums.mu.Unlock()
						if err == nil && !ums.markers["slo/"+firstID] {
							err = fmt.Errorf("SLO %s not locked", firstID)
						}
						return err
					},
					checkSLO(ums, func(slo *client.SLO, last map[string]any) error {
						ann, _ := last["annotations"].(map[string]any)
						if ann["Kloudfuse_Source"] != alerts.KfSourceTemplate || ann["Runbook"] != "https://runbooks.example.com/checkout" {
							return fmt.Errorf("annotations = %v", ann)
						}
						svc, _ := last["service"].(map[string]any)
						if svc["name"] != "checkout" || svc["hash"] != "h-checkout" || last["type"] != "Availability" || last["folderUid"] != "f1" {
							return fmt.Errorf("sloParams = %v", last)
						}
						if _, sent := last["labels"].(map[string]any)["team"]; !sent {
							return fmt.Errorf("labels = %v", last["labels"])
						}
						return nil
					}),
				),
			},
			// The alert folder is a child of f1: no drift.
			{Config: sloConfig(ums.URL(), sloAvailability), PlanOnly: true},
			{
				ResourceName: sloAddr, ImportState: true, ImportStateVerify: true,
				// The data source's labels aren't stored by the SLO.
				ImportStateVerifyIgnore: []string{"service.labels", "service.labels.%", "service.labels.namespace"},
			},
			{
				// In place: objective, labels, contact points.
				Config: sloConfig(ums.URL(), `
  name           = "checkout_availability"
  type           = "Availability"
  service        = { name = "checkout", labels = { namespace = "prod" }, hash = "h-checkout" }
  objective      = 99.5
  folder         = "f1"
  contact_points = []
  labels         = { team = "payments", tier = "1" }
`),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(sloAddr, plancheck.ResourceActionUpdate)}},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(sloAddr, "objective", "99.5"),
					resource.TestCheckResourceAttr(sloAddr, "labels.tier", "1"),
					resource.TestCheckResourceAttr(sloAddr, "id", "slo-1"),
				),
			},
			{
				// Changed in the UI: the plan shows it.
				PreConfig: func() { ums.withSLO(func(f *fakeSLO) { f.slos["slo-1"].Objective = 95 }) },
				Config: sloConfig(ums.URL(), `
  name           = "checkout_availability"
  type           = "Availability"
  service        = { name = "checkout", labels = { namespace = "prod" }, hash = "h-checkout" }
  objective      = 99.5
  folder         = "f1"
  contact_points = []
  labels         = { team = "payments", tier = "1" }
`),
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
			{
				// A new name replaces the SLO.
				Config: sloConfig(ums.URL(), `
  name      = "checkout_availability_v2"
  type      = "Availability"
  service   = { name = "checkout", labels = {}, hash = "h-checkout" }
  objective = 99.5
`),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(sloAddr, plancheck.ResourceActionDestroyBeforeCreate)}},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(sloAddr, "id", "slo-2"),
					resource.TestCheckNoResourceAttr(sloAddr, "folder"),
				),
			},
		},
	})
}

func TestSLO_LatencyAndCustom(t *testing.T) {
	ums := newFakeUMS(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: sloConfig(ums.URL(), `
  name              = "checkout_latency"
  type              = "Latency"
  service           = { name = "checkout", labels = {}, hash = "h-checkout" }
  matchers          = "span_name=\"POST /checkout\""
  latency_threshold = 250
  objective         = 99
  time_window       = 30
`),
				Check: checkSLO(ums, func(slo *client.SLO, last map[string]any) error {
					if last["latencyThreshold"] != float64(250) || last["timeWindow"] != float64(30) || last["matchers"] != `span_name="POST /checkout"` {
						return fmt.Errorf("sloParams = %v", last)
					}
					return nil
				}),
			},
			{
				Config: sloConfig(ums.URL(), `
  name               = "ingest_success"
  type               = "Custom"
  good_events_query  = "sum(rate(kf_ingest_ok[{{.time_window}}]))"
  total_events_query = "sum(rate(kf_ingest_total[{{.time_window}}]))"
  objective          = 99.95
`),
				Check: checkSLO(ums, func(slo *client.SLO, last map[string]any) error {
					if _, has := last["service"]; has || last["goodEventsSLIQuery"] != "sum(rate(kf_ingest_ok[{{.time_window}}]))" {
						return fmt.Errorf("sloParams = %v", last)
					}
					return nil
				}),
			},
			{Config: sloConfig(ums.URL(), `
  name               = "ingest_success"
  type               = "Custom"
  good_events_query  = "sum(rate(kf_ingest_ok[{{.time_window}}]))"
  total_events_query = "sum(rate(kf_ingest_total[{{.time_window}}]))"
  objective          = 99.95
`), PlanOnly: true},
		},
	})
}

// The editor's Metrics type is good over total events, as Custom.
func TestSLO_Metrics(t *testing.T) {
	ums := newFakeUMS(t)
	config := sloConfig(ums.URL(), `
  name               = "ingest_metrics"
  type               = "Metrics"
  good_events_query  = "sum(rate(kf_ingest_ok[{{.time_window}}]))"
  total_events_query = "sum(rate(kf_ingest_total[{{.time_window}}]))"
  objective          = 99.9
`)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: config,
				Check: checkSLO(ums, func(slo *client.SLO, last map[string]any) error {
					if last["type"] != "Metrics" || last["totalEventsSLIQuery"] != "sum(rate(kf_ingest_total[{{.time_window}}]))" {
						return fmt.Errorf("sloParams = %v", last)
					}
					return nil
				}),
			},
			{Config: config, PlanOnly: true},
			{ResourceName: sloAddr, ImportState: true, ImportStateVerify: true},
		},
	})
}

func TestSLO_Validation(t *testing.T) {
	ums := newFakeUMS(t)
	svc := `service = { name = "checkout", labels = {}, hash = "h" }`
	for _, tc := range []struct{ body, want string }{
		{"name = \"x\"\n type = \"Availability\"\n objective = 99", `Missing service`},
		{"name = \"x\"\n type = \"Latency\"\n " + svc + "\n objective = 99", `Missing latency_threshold`},
		{"name = \"x\"\n type = \"Custom\"\n objective = 99", `Missing good_events_query`},
		{"name = \"x\"\n type = \"Custom\"\n good_events_query = \" \"\n total_events_query = \"\"\n objective = 99", `Missing total_events_query`},
		{"name = \"x\"\n type = \"Custom\"\n " + svc + "\n good_events_query = \"a\"\n total_events_query = \"b\"\n objective = 99", `Unexpected service`},
		{"name = \"x\"\n type = \"Availability\"\n " + svc + "\n latency_threshold = 5\n objective = 99", `Unexpected latency_threshold`},
		{"name = \"x\"\n type = \"Availability\"\n service = { name = \"checkout\", labels = {}, hash = \"\" }\n objective = 99", `Missing service hash`},
		{"name = \"x\"\n type = \"Availability\"\n " + svc + "\n objective = 99\n labels = { Team = \"a\" }", `Invalid label key`},
		{"name = \"x\"\n type = \"Availability\"\n " + svc + "\n objective = 99\n labels = { slo_id = \"a\" }", `Reserved label key`},
		{"name = \"x\"\n type = \"Availability\"\n " + svc + "\n objective = 99\n labels = { kf_x = \"a\" }", `Reserved label key`},
		{"name = \"x\"\n type = \"Availability\"\n " + svc + "\n objective = 99\n annotations = { \"run-book\" = \"a\" }", `Invalid annotation key`},
		{"name = \"x\"\n type = \"Availability\"\n " + svc + "\n objective = 99\n annotations = { Kloudfuse_Source = \"a\" }", `Reserved annotation key`},
		{"name = \"x\"\n type = \"Availability\"\n " + svc + "\n objective = 99\n time_window = 14", `value must be one of`},
		{"name = \"x\"\n type = \"Metrics\"\n objective = 99", `A Metrics SLO needs good and total event SLI queries`},
		{"name = \"x\"\n type = \"Ratio\"\n objective = 99", `value must be one of`},
		{"name = \"x\"\n type = \"Availability\"\n " + svc + "\n objective = 0", `Invalid objective`},
		{"name = \"x\"\n type = \"Availability\"\n " + svc + "\n objective = 100", `Invalid objective`},
		{"name = \"Checkout latency\"\n type = \"Availability\"\n " + svc + "\n objective = 99", `letters, digits and underscores`},
		{"name = \"x\"\n type = \"Custom\"\n good_events_query = \"sum(rate(m[{{ .time_window }}]))\"\n total_events_query = \"sum(rate(m[{{.time_window}}]))\"\n objective = 99", `{{ .time_window }}: Kloudfuse fills only`},
		{"name = \"x\"\n type = \"Custom\"\n good_events_query = \"sum(rate(m[{{.time_window}}]))\"\n total_events_query = \"sum(rate(m[{{.slo_window}}]))\"\n objective = 99", `Unknown placeholder`},
		{"name = \"x\"\n type = \"Custom\"\n good_events_query = \"sum(rate(m[{{\\n.time_window}}]))\"\n total_events_query = \"sum(rate(m[{{.time_window}}]))\"\n objective = 99", `Unknown placeholder`},
	} {
		resource.UnitTest(t, resource.TestCase{
			ProtoV6ProviderFactories: testProtoV6ProviderFactories,
			Steps:                    []resource.TestStep{{Config: sloConfig(ums.URL(), tc.body), PlanOnly: true, ExpectError: regexp.MustCompile(tc.want)}},
		})
	}
	ums.withSLO(func(f *fakeSLO) {
		if f.writes != 0 {
			t.Errorf("%d writes from refused configurations", f.writes)
		}
	})
}

func TestSLO_ImportUISLO(t *testing.T) {
	ums := newFakeUMS(t)
	ums.addFolder("f1", "SRE")
	// As the editor saves one: in a service folder inside f1, with its source annotation.
	ums.withSLO(func(f *fakeSLO) {
		ums.folders["svc-folder"] = &client.Folder{UID: "svc-folder", Title: "checkout-h", ParentUID: "f1"}
		desc := "Checkout requests"
		uid := "svc-folder"
		f.slos["ui-1"] = &client.SLO{ID: "ui-1", Name: "Checkout", Type: "Availability", Objective: 99.9, TimeWindow: 30,
			Service: &client.SLOService{Name: "checkout", Hash: "h"}, Description: &desc, FolderUID: &uid, AlertFolder: "checkout-h",
			Labels: map[string]any{"team": "payments"}, Annotations: map[string]any{"Kloudfuse_Source": alerts.KfSourceTemplate},
			ContactPoints: []string{"oncall"}}
	})
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config:        sloConfig(ums.URL(), `name = "Checkout"`+"\n type = \"Availability\"\n objective = 99.9"),
			ResourceName:  sloAddr,
			ImportState:   true,
			ImportStateId: "ui-1",
			ImportStateCheck: func(s []*terraform.InstanceState) error {
				a := s[0].Attributes
				want := map[string]string{"folder": "f1", "alert_folder_uid": "svc-folder", "time_window": "30", "service.hash": "h",
					"labels.team": "payments", "description": "Checkout requests", "managed": "false", "contact_points.#": "1"}
				for k, v := range want {
					if a[k] != v {
						return fmt.Errorf("%s = %q, want %q", k, a[k], v)
					}
				}
				if _, has := a["annotations.Kloudfuse_Source"]; has {
					return fmt.Errorf("the source annotation is in state")
				}
				return nil
			},
		}},
	})
}

// trace-query-service stores a 1-day window as 7 unless short windows are
// enabled: the provider refuses it there (and removes the SLO it created)
// instead of replacing the SLO on every apply.
func TestSLO_ShortWindow(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := sloConfig(ums.URL(), `
  name               = "short"
  type               = "Custom"
  good_events_query  = "a"
  total_events_query = "b"
  objective          = 99
  time_window        = 1
`)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg, ExpectError: regexp.MustCompile(`short \(1 day\) windows aren't enabled`)},
			{
				PreConfig: func() {
					ums.withSLO(func(f *fakeSLO) {
						if len(f.slos) != 0 {
							t.Errorf("the refused SLO wasn't deleted: %v", f.slos)
						}
						f.shortWindows = true
					})
				},
				Config: cfg,
				Check:  resource.TestCheckResourceAttr(sloAddr, "time_window", "1"),
			},
			{Config: cfg, PlanOnly: true},
		},
	})
}

// Short windows can't be checked at plan time, and the replacement deletes
// the old SLO first: a move to 1 warns, other window changes don't.
func TestSLO_ShortWindowReplaceWarns(t *testing.T) {
	ctx := context.Background()
	r := &SLOResource{}
	var sr fwresource.SchemaResponse
	r.Schema(ctx, fwresource.SchemaRequest{}, &sr)
	typ, _ := sr.Schema.Type().TerraformType(ctx).(tftypes.Object)
	val := func(window int) tftypes.Value {
		return objValue(typ, map[string]tftypes.Value{
			"id": tftypes.NewValue(tftypes.String, "slo-1"), "name": tftypes.NewValue(tftypes.String, "short"),
			"type": tftypes.NewValue(tftypes.String, "Custom"), "objective": tftypes.NewValue(tftypes.Number, 99),
			"time_window": tftypes.NewValue(tftypes.Number, window),
		})
	}
	warnings := func(from, to int) []string {
		req := fwresource.ModifyPlanRequest{
			State: tfsdk.State{Schema: sr.Schema, Raw: val(from)},
			Plan:  tfsdk.Plan{Schema: sr.Schema, Raw: val(to)},
		}
		resp := fwresource.ModifyPlanResponse{Plan: req.Plan}
		r.ModifyPlan(ctx, req, &resp)
		var out []string
		for _, d := range resp.Diagnostics {
			if d.Severity() == diag.SeverityError {
				t.Fatalf("unexpected error: %s: %s", d.Summary(), d.Detail())
			}
			out = append(out, d.Summary())
		}
		return out
	}
	if got := warnings(7, 1); len(got) != 1 || got[0] != "Short SLO window not checked" {
		t.Errorf("7 -> 1: warnings %q, want the short window warning", got)
	}
	for _, c := range [][2]int{{1, 1}, {7, 30}, {1, 7}} {
		if got := warnings(c[0], c[1]); len(got) != 0 {
			t.Errorf("%d -> %d: unexpected warnings %q", c[0], c[1], got)
		}
	}
}

// A refused create whose cleanup delete fails too saves the SLO in state,
// tainted, rather than leaving it and its alert rules untracked: the next
// apply replaces it.
func TestSLO_ShortWindowCleanupFails(t *testing.T) {
	ums := newFakeUMS(t)
	ums.withSLO(func(f *fakeSLO) { f.deleteErr = "delete refused" })
	cfg := sloConfig(ums.URL(), `
  name               = "short"
  type               = "Custom"
  good_events_query  = "a"
  total_events_query = "b"
  objective          = 99
  time_window        = 1
`)
	var firstID string
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg, ExpectError: regexp.MustCompile(`(?s)failed\s+too.*saved\s+in\s+state\s+as\s+it\s+is`)},
			{
				PreConfig: func() {
					ums.withSLO(func(f *fakeSLO) {
						if len(f.slos) != 1 {
							t.Fatalf("want the SLO the cleanup couldn't delete, got %v", f.slos)
						}
						for id := range f.slos {
							firstID = id
						}
						f.deleteErr = ""
						f.shortWindows = true
					})
				},
				Config: cfg,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(sloAddr, plancheck.ResourceActionDestroyBeforeCreate),
				}},
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr(sloAddr, "time_window", "1"),
					func(*terraform.State) error {
						var err error
						ums.withSLO(func(f *fakeSLO) {
							if len(f.slos) != 1 || f.slos[firstID] != nil {
								err = fmt.Errorf("the tainted SLO %s wasn't replaced: %v", firstID, f.slos)
							}
						})
						return err
					},
				),
			},
		},
	})
}

// The same for a folder that was ignored (folder mapping off).
func TestSLO_FolderMappingOffCleanupFails(t *testing.T) {
	ums := newFakeUMS(t)
	ums.addFolder("f1", "SRE")
	ums.withSLO(func(f *fakeSLO) { f.folderMappingOff, f.deleteErr = true, "delete refused" })
	body := func(folder string) string {
		return `
  name               = "ingest"
  type               = "Custom"
  good_events_query  = "a"
  total_events_query = "b"
  objective          = 99
` + folder
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config:      sloConfig(ums.URL(), body(`  folder = "f1"`)),
				ExpectError: regexp.MustCompile(`(?s)folder\s+mapping\s+is\s+off.*saved\s+in\s+state\s+as\s+it\s+is`),
			},
			{
				PreConfig: func() {
					ums.withSLO(func(f *fakeSLO) {
						if len(f.slos) != 1 {
							t.Fatalf("want the SLO the cleanup couldn't delete, got %v", f.slos)
						}
						f.deleteErr = ""
					})
				},
				Config: sloConfig(ums.URL(), body("")),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(sloAddr, plancheck.ResourceActionDestroyBeforeCreate),
				}},
			},
		},
	})
	ums.withSLO(func(f *fakeSLO) {
		if len(f.slos) != 0 {
			t.Errorf("SLOs left after destroy: %v", f.slos)
		}
	})
}

// createSLO and editSLO answer the alert folder's title: alert_folder_uid is
// the uid getSLO reports, from the apply that creates or moves the SLO.
func TestSLO_AlertFolderUID(t *testing.T) {
	ums := newFakeUMS(t)
	ums.addFolder("f1", "SRE")
	ums.addFolder("f2", "Platform")
	body := func(folder string) string {
		return `
  name               = "ingest"
  type               = "Custom"
  good_events_query  = "a"
  total_events_query = "b"
  objective          = 99
  folder             = "` + folder + `"
`
	}
	stored := func(s *terraform.State) error {
		id, err := sloID(s)
		if err != nil {
			return err
		}
		var uid string
		ums.withSLO(func(f *fakeSLO) { uid = *f.slos[id].FolderUID })
		if got := s.RootModule().Resources[sloAddr].Primary.Attributes["alert_folder_uid"]; got != uid || got == "customSLO" {
			return fmt.Errorf("alert_folder_uid = %q, want %q", got, uid)
		}
		return nil
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: sloConfig(ums.URL(), body("f1")), Check: stored},
			{Config: sloConfig(ums.URL(), body("f2")), Check: stored},
			{Config: sloConfig(ums.URL(), body("f2")), PlanOnly: true},
		},
	})
}

// With folder mapping off, Kloudfuse files the alert folder at the root
// whatever folder says: refused rather than a diff on every plan.
func TestSLO_FolderMappingOff(t *testing.T) {
	ums := newFakeUMS(t)
	ums.addFolder("f1", "SRE")
	ums.withSLO(func(f *fakeSLO) { f.folderMappingOff = true })
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config: sloConfig(ums.URL(), `
  name               = "ingest"
  type               = "Custom"
  good_events_query  = "a"
  total_events_query = "b"
  objective          = 99
  folder             = "f1"
`),
			ExpectError: regexp.MustCompile(`folder mapping is off`),
		}},
	})
	ums.withSLO(func(f *fakeSLO) {
		if len(f.slos) != 0 {
			t.Errorf("the refused SLO wasn't deleted: %v", f.slos)
		}
	})
}

// Empty strings aren't sent, so they read back as null: no diff for them.
func TestSLO_EmptyStrings(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := sloConfig(ums.URL(), `
  name        = "checkout"
  type        = "Availability"
  service     = { name = "checkout", labels = {}, hash = "h" }
  objective   = 99
  description = ""
  matchers    = ""
  folder      = ""
`)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg},
			{Config: cfg, PlanOnly: true},
		},
	})
}

// An SLO saved before windows existed has 0 stored, evaluated as 7: it reads
// as 7, and edits leave the window out (editSLO refuses a "change" from 0).
func TestSLO_LegacyWindow(t *testing.T) {
	ums := newFakeUMS(t)
	good, total := "a", "b"
	ums.withSLO(func(f *fakeSLO) {
		f.slos["old"] = &client.SLO{ID: "old", Name: "old", Type: "Custom", Objective: 99,
			GoodEventsSLIQuery: &good, TotalEventsSLIQuery: &total,
			Labels: map[string]any{}, Annotations: map[string]any{}, ContactPoints: []string{}}
	})
	body := func(obj string) string {
		return sloConfig(ums.URL(), `
  name               = "old"
  type               = "Custom"
  good_events_query  = "a"
  total_events_query = "b"
  objective          = `+obj)
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: body("99"), ResourceName: sloAddr, ImportState: true, ImportStateId: "old", ImportStatePersist: true},
			// In place (the lock, the objective), not a replacement for the window.
			{
				Config:           body("98"),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(sloAddr, plancheck.ResourceActionUpdate)}},
				Check:            resource.TestCheckResourceAttr(sloAddr, "time_window", "7"),
			},
		},
	})
}

// Only NOT_FOUND removes an SLO from state: another error, whatever its
// message, or the empty SLO a disabled install answers, fails the refresh.
func TestSLO_ReadErrorsKeepState(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := sloConfig(ums.URL(), `
  name               = "kept"
  type               = "Custom"
  good_events_query  = "a"
  total_events_query = "b"
  objective          = 99
`)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg},
			{
				PreConfig:   func() { ums.withSLO(func(f *fakeSLO) { f.getErr = "grafana datasource \"x\" not found" }) },
				Config:      cfg,
				PlanOnly:    true,
				ExpectError: regexp.MustCompile(`Failed to read SLO`),
			},
			{
				PreConfig:   func() { ums.withSLO(func(f *fakeSLO) { f.getErr, f.disabled = "", true }) },
				Config:      cfg,
				PlanOnly:    true,
				ExpectError: regexp.MustCompile(`SLOs may be disabled`),
			},
			{PreConfig: func() { ums.withSLO(func(f *fakeSLO) { f.disabled = false }) }, Config: cfg, PlanOnly: true},
		},
	})
}

func TestSLO_DeletedOutsideTerraform(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := sloConfig(ums.URL(), `
  name               = "Gone"
  type               = "Custom"
  good_events_query  = "a"
  total_events_query = "b"
  objective          = 99
`)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg},
			{PreConfig: func() { ums.withSLO(func(f *fakeSLO) { f.slos = map[string]*client.SLO{} }) }, Config: cfg, PlanOnly: true, ExpectNonEmptyPlan: true},
		},
	})
}

func TestSLO_Unavailable(t *testing.T) {
	ums := newFakeUMS(t)
	ums.capsUnavailable = map[string]string{"kloudfuse_slo": "traces (APM) stream disabled"}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config:      sloConfig(ums.URL(), "name = \"x\"\n type = \"Custom\"\n good_events_query = \"a\"\n total_events_query = \"b\"\n objective = 99"),
			PlanOnly:    true,
			ExpectError: regexp.MustCompile(`traces \(APM\) stream disabled`),
		}},
	})
}

// TestAccSLO runs against a real install: a Custom SLO in a folder, the lock
// against writes without the Terraform header, an admin detach and an edit
// from outside Terraform (drift), and import. Needs TF_ACC=1, an Admin token,
// and an install with trace-query-service's lock (trace-query-service#590) and
// the slo marker type (user-mgmt-service#403).
func TestAccSLO(t *testing.T) {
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
	if rc := caps.Lookup("kloudfuse_slo", "resource"); rc == nil || !rc.Available {
		reason := "not listed (config-mgmt-service predates it)"
		if rc != nil && rc.Reason != nil {
			reason = *rc.Reason
		}
		t.Skipf("kloudfuse_slo is unavailable on this install: %s", reason)
	}
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	cfg := func(objective string) string {
		return `
resource "kloudfuse_folder" "a" {
  title = "tf-acc-slos-` + suffix + `"
}

resource "kloudfuse_slo" "test" {
  name               = "tf_acc_slo_` + suffix + `"
  type               = "Custom"
  good_events_query  = "sum(rate(kf_ingester_requests_total{code=\"200\"}[{{.time_window}}]))"
  total_events_query = "sum(rate(kf_ingester_requests_total[{{.time_window}}]))"
  objective          = ` + objective + `
  folder             = kloudfuse_folder.a.uid
  labels             = { team = "tf-acc" }
}
`
	}
	var id string
	// rawGraphQL sends an SLO mutation as the UI would: without the managed-by header.
	rawGraphQL := func(query string) string {
		body, _ := json.Marshal(map[string]string{"query": query})
		code, resp := rawRequest(t, "POST", "/v1/trace/query", body)
		if code != 200 {
			t.Fatalf("%s: %d %s", query, code, resp)
		}
		return resp
	}
	rawEdit := func(objective string) string {
		return rawGraphQL(`mutation { editSLO(sloId: "` + id + `", sloParams: {name: "tf_acc_slo_` + suffix + `", objective: ` + objective +
			`, contactPoints: [], type: Custom, goodEventsSLIQuery: "sum(rate(kf_ingester_requests_total{code=\"200\"}[{{.time_window}}]))", ` +
			`totalEventsSLIQuery: "sum(rate(kf_ingester_requests_total[{{.time_window}}]))"}) { id objective } }`)
	}
	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: cfg("99.5"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(sloAddr, "managed", "true"),
					resource.TestCheckResourceAttrPair(sloAddr, "folder", "kloudfuse_folder.a", "uid"),
					func(s *terraform.State) (err error) {
						id, err = sloID(s)
						if err != nil {
							return err
						}
						if resp := rawEdit("90"); !strings.Contains(resp, "Managed by Terraform") {
							return fmt.Errorf("an edit without the managed-by header: %s, want the lock's refusal", resp)
						}
						if resp := rawGraphQL(`mutation { deleteSLO(sloId: "` + id + `") }`); !strings.Contains(resp, "Managed by Terraform") {
							return fmt.Errorf("a delete without the managed-by header: %s, want the lock's refusal", resp)
						}
						return nil
					},
				),
			},
			// The SLO's alert folder sits inside the configured folder: no drift.
			{Config: cfg("99.5"), PlanOnly: true},
			{
				PreConfig: func() {
					if code, body := rawRequest(t, "DELETE", "/rbac/managed-objects/slo/"+id, nil); code != 204 {
						t.Fatalf("detaching: %d %s", code, body)
					}
					if resp := rawEdit("90"); strings.Contains(resp, "errors") {
						t.Fatalf("editing after the detach: %s", resp)
					}
				},
				Config:             cfg("99.5"),
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
			{
				Config: cfg("99.5"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(sloAddr, "managed", "true"),
					resource.TestCheckResourceAttr(sloAddr, "objective", "99.5"),
				),
			},
			{Config: cfg("99.9"), Check: resource.TestCheckResourceAttr(sloAddr, "objective", "99.9")},
			{ResourceName: sloAddr, ImportState: true, ImportStateVerify: true},
		},
	})
}
