package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

const alertAddr = "kloudfuse_alert.test"

func alertConfig(url, body string) string {
	return providerConfig(url) + `
resource "kloudfuse_alert" "test" {
` + body + `
}
`
}

// ruleAnnotation returns an annotation of a stored rule.
func ruleAnnotation(r client.AlertRule, key string) string {
	s, _ := r.Annotations()[key].(string)
	return s
}

// ruleExpr returns query A's expr.
func ruleExpr(r client.AlertRule) string {
	data, _ := r["data"].([]any)
	for _, d := range data {
		q, _ := d.(map[string]any)
		if q["refId"] == "A" {
			m, _ := q["model"].(map[string]any)
			s, _ := m["expr"].(string)
			return s
		}
	}
	return ""
}

func ruleCondition(r client.AlertRule) string { s, _ := r["condition"].(string); return s }

func checkAlert(ums *fakeUMS, uid string, fn func(main, warning client.AlertRule) error) resource.TestCheckFunc {
	return func(*terraform.State) error {
		return fn(ums.alertRule(uid), ums.alertRule(uid+"-w"))
	}
}

// expectChange checks that the plan changes a top-level attribute of
// kloudfuse_alert.test from before to after.
func expectChange(attr string, before, after any) plancheck.PlanCheck {
	return attrChange{alertAddr, attr, before, after}
}

type attrChange struct {
	addr, attr    string
	before, after any
}

func (c attrChange) CheckPlan(_ context.Context, req plancheck.CheckPlanRequest, resp *plancheck.CheckPlanResponse) {
	for _, rc := range req.Plan.ResourceChanges {
		if rc.Address != c.addr {
			continue
		}
		b, _ := rc.Change.Before.(map[string]any)
		a, _ := rc.Change.After.(map[string]any)
		if b[c.attr] != c.before || a[c.attr] != c.after {
			resp.Error = fmt.Errorf("%s.%s: %v -> %v, want %v -> %v", c.addr, c.attr, b[c.attr], a[c.attr], c.before, c.after)
		}
		return
	}
	resp.Error = fmt.Errorf("%s not in the plan", c.addr)
}

func TestAlert_Lifecycle(t *testing.T) {
	ums := newFakeUMS(t)
	// Locked by the provider's own calls, not by the fake's UMS-side marking.
	ums.withNotif(func(n *fakeNotifications) { n.alerts().umsMarks = false })
	ums.addFolder("f1", "Team A")
	ums.addFolder("f2", "Team B")
	threshold := `
  uid    = "cpu"
  title  = "High CPU"
  folder = "f1"
  metrics { query = "avg(cpu_usage{env=\"prod\"})" }
  condition {
    operator           = "gt"
    threshold          = 90
    recovery_threshold = 80
  }
  warning {
    threshold      = 75
    contact_points = ["warn-cp"]
  }
  contact_points = ["oncall"]
  labels         = { team = "sre" }
  summary        = "CPU is high"
`
	var created string
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		CheckDestroy: func(*terraform.State) error {
			if ums.alertRule("cpu") != nil || ums.alertRule("cpu-w") != nil {
				return fmt.Errorf("rules not destroyed")
			}
			for _, f := range []string{"f1", "f2"} {
				if _, ok := ums.groupInterval(f, "cpu"); ok {
					return fmt.Errorf("group tf_cpu left in %s", f)
				}
			}
			return nil
		},
		Steps: []resource.TestStep{
			{
				Config: alertConfig(ums.URL(), threshold),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(alertAddr, "id", "cpu"),
					resource.TestCheckResourceAttr(alertAddr, "warning_uid", "cpu-w"),
					resource.TestCheckResourceAttr(alertAddr, "in_sync", "true"),
					resource.TestCheckResourceAttr(alertAddr, "managed", "true"),
					resource.TestCheckResourceAttr(alertAddr, "window", "5m"),
					checkAlert(ums, "cpu", func(main, warning client.AlertRule) error {
						if main == nil || warning == nil {
							return fmt.Errorf("main %v warning %v", main != nil, warning != nil)
						}
						if main["ruleGroup"] != "tf_cpu" || main["folderUID"] != "f1" || warning["ruleGroup"] != "tf_cpu" {
							return fmt.Errorf("groups: %v/%v, %v", main["folderUID"], main["ruleGroup"], warning["ruleGroup"])
						}
						if secs, _ := ums.groupInterval("f1", "cpu"); secs != 60 {
							return fmt.Errorf("interval = %d", secs)
						}
						if main.Labels()["oncall"] != "true" || main.Labels()["team"] != "sre" {
							return fmt.Errorf("main labels = %v", main.Labels())
						}
						if warning.Labels()["warn-cp"] != "true" || warning.Labels()["oncall"] != nil {
							return fmt.Errorf("warning labels = %v", warning.Labels())
						}
						if warning.Title() != "High CPU [Warning]" || ruleAnnotation(warning, "parentRuleUid") != "cpu" {
							return fmt.Errorf("warning = %q parent %q", warning.Title(), ruleAnnotation(warning, "parentRuleUid"))
						}
						if ruleAnnotation(main, "warningValue") != "75" || ruleAnnotation(main, "warningContacts") != `["warn-cp"]` {
							return fmt.Errorf("warning annotations = %v", main.Annotations())
						}
						if ruleAnnotation(main, "kfuseAlertVersion") != "2.0.4" || ruleAnnotation(main, "summary") != "CPU is high" {
							return fmt.Errorf("annotations = %v", main.Annotations())
						}
						created = ruleAnnotation(main, "created")
						if !regexp.MustCompile(`^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d\.\d{3}Z$`).MatchString(created) {
							return fmt.Errorf("created = %q", created)
						}
						for _, m := range [][2]string{{client.ManagedTypeAlertRuleGroup, "f1:tf_cpu"}, {client.ManagedTypeAlertRule, "cpu"}, {client.ManagedTypeAlertRule, "cpu-w"}} {
							if !ums.isMarked(m[0], m[1]) {
								return fmt.Errorf("%s %q not locked", m[0], m[1])
							}
						}
						var hdr, prov, ruler int
						ums.withNotif(func(n *fakeNotifications) {
							prov, ruler = n.writesWithoutDisableProvenance, n.alerts().rulerReadsWithoutEnrichHeader
						})
						ums.mu.Lock()
						hdr = ums.writesWithoutHeader
						ums.mu.Unlock()
						if hdr+prov+ruler != 0 {
							return fmt.Errorf("writes without managed-by %d, without disable-provenance %d, ruler reads without enrich=false %d", hdr, prov, ruler)
						}
						return nil
					}),
				),
			},
			// Import finds the warning rule by its parentRuleUid.
			{ResourceName: alertAddr, ImportState: true, ImportStateId: "cpu", ImportStateVerify: true},
			{
				// evaluate_every rewrites the group interval; the warning goes; created is kept.
				Config: alertConfig(ums.URL(), `
  uid            = "cpu"
  title          = "High CPU!"
  folder         = "f1"
  evaluate_every = "5m"
  window         = "10m"
  metrics { query = "avg(cpu_usage{env=\"prod\"})" }
  condition { threshold = 95 }
  contact_points = ["oncall"]
`),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(alertAddr, plancheck.ResourceActionUpdate),
				}},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckNoResourceAttr(alertAddr, "warning_uid"),
					checkAlert(ums, "cpu", func(main, warning client.AlertRule) error {
						if warning != nil {
							return fmt.Errorf("warning rule not deleted")
						}
						if secs, _ := ums.groupInterval("f1", "cpu"); secs != 300 {
							return fmt.Errorf("interval = %d", secs)
						}
						if main.Title() != "High CPU!" || ruleAnnotation(main, "forWindow") != "10m" || ruleAnnotation(main, "warningValue") != "" {
							return fmt.Errorf("main = %q %v", main.Title(), main.Annotations())
						}
						if got := ruleAnnotation(main, "created"); got != created {
							return fmt.Errorf("created %q, was %q", got, created)
						}
						return nil
					}),
				),
			},
			{
				// A folder move: same group name in the new folder, old group gone.
				Config: alertConfig(ums.URL(), `
  uid            = "cpu"
  title          = "High CPU!"
  folder         = "f2"
  evaluate_every = "5m"
  window         = "10m"
  metrics { query = "avg(cpu_usage{env=\"prod\"})" }
  condition { threshold = 95 }
  contact_points = ["oncall"]
  warning { threshold = 90 }
`),
				Check: checkAlert(ums, "cpu", func(main, warning client.AlertRule) error {
					if main["folderUID"] != "f2" || warning == nil || warning["folderUID"] != "f2" {
						return fmt.Errorf("not moved: %v", main["folderUID"])
					}
					if _, ok := ums.groupInterval("f1", "cpu"); ok {
						return fmt.Errorf("old group left behind")
					}
					if secs, _ := ums.groupInterval("f2", "cpu"); secs != 300 {
						return fmt.Errorf("interval = %d", secs)
					}
					if warning.Labels()["oncall"] != "true" {
						return fmt.Errorf("a warning without contact points routes like the alert: %v", warning.Labels())
					}
					if !ums.isMarked(client.ManagedTypeAlertRuleGroup, "f2:tf_cpu") {
						return fmt.Errorf("new group not locked")
					}
					return nil
				}),
			},
			{
				// Anomaly detection: the A/B/C/D chain.
				Config: alertConfig(ums.URL(), `
  uid    = "cpu"
  title  = "High CPU!"
  folder = "f2"
  metrics { query = "sum(rate(requests_total[$__rate_interval]))" }
  anomaly {
    algorithm   = "robust"
    seasonality = "daily"
    band        = "upper"
  }
  condition { threshold = 10 }
`),
				Check: checkAlert(ums, "cpu", func(main, warning client.AlertRule) error {
					want := "seasonal_decompose(sum(rate(requests_total[$__rate_interval])), 1440, 0, 300000, 1, 5)"
					if ruleExpr(main) != want || ruleCondition(main) != "D" || ruleAnnotation(main, "alertType") != "anomaly" {
						return fmt.Errorf("expr %q condition %q", ruleExpr(main), ruleCondition(main))
					}
					if warning != nil {
						return fmt.Errorf("warning not removed")
					}
					return nil
				}),
			},
			{ResourceName: alertAddr, ImportState: true, ImportStateId: "cpu", ImportStateVerify: true},
		},
	})
}

func TestAlert_DetectionTypes(t *testing.T) {
	ums := newFakeUMS(t)
	ums.addFolder("f1", "Team A")
	step := func(detection, condition, want string) resource.TestStep {
		return resource.TestStep{
			Config: alertConfig(ums.URL(), `
  uid    = "det"
  title  = "Detection"
  folder = "f1"
  metrics { query = "sum(rate(a[5m])) / sum(rate(b[5m]))" }
`+detection+`
  condition {
`+condition+`
  }
`),
			Check: resource.ComposeAggregateTestCheckFunc(
				resource.TestCheckResourceAttr(alertAddr, "in_sync", "true"),
				checkAlert(ums, "det", func(main, _ client.AlertRule) error {
					if ruleExpr(main) != want {
						return fmt.Errorf("expr = %q, want %q", ruleExpr(main), want)
					}
					return nil
				}),
			),
		}
	}
	importStep := resource.TestStep{ResourceName: alertAddr, ImportState: true, ImportStateId: "det", ImportStateVerify: true}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			step(`change {
    type       = "change_percent"
    compare_to = "1d"
  }`, ` threshold = 0.5 `,
				"((sum(rate(a[5m])) / sum(rate(b[5m]))) - (sum(rate(a[5m] offset 1d)) / sum(rate(b[5m] offset 1d)))) / (sum(rate(a[5m] offset 1d)) / sum(rate(b[5m] offset 1d)))"),
			importStep,
			step(`outliers { tolerance = "1.5" }`, ` reducer = "max" `, "dbscan(sum(rate(a[5m])) / sum(rate(b[5m])), 1.5, 1, 1)"),
			importStep,
			step(`forecast {
    algorithm = "linear"
    duration  = "3d"
  }`, ` threshold = 1 `, "predict_linear((sum(rate(a[5m])) / sum(rate(b[5m])))[2d:1h], 259200)"),
			importStep,
			step(`forecast {
    algorithm   = "seasonal"
    duration    = "1w"
    seasonality = "weekly"
    interval    = "30m"
  }`, `
    operator  = "lt"
    threshold = 1 `, "seasonal_forecast(sum(rate(a[5m])) / sum(rate(b[5m])), 2, 1, 604800)"),
			importStep,
			step(`anomaly {
    algorithm = "agile-robust"
    bound     = "2"
  }`, ` threshold = 20 `, "prophet(sum(rate(a[5m])) / sum(rate(b[5m])), 0, 2, 6)"),
			importStep,
			// reducer = "last" is the default that state holds for every alert, so
			// `terraform plan -generate-config-out` writes it for anomaly alerts too.
			step(`anomaly {
    algorithm = "agile-robust"
    bound     = "2"
  }`, `
    reducer   = "last"
    threshold = 20 `, "prophet(sum(rate(a[5m])) / sum(rate(b[5m])), 0, 2, 6)"),
			importStep,
		},
	})
}

func TestAlert_EvaluateAsZero(t *testing.T) {
	ums := newFakeUMS(t)
	ums.addFolder("f1", "Team A")
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: alertConfig(ums.URL(), `
  uid           = "zero"
  title         = "Errors"
  folder        = "f1"
  no_data_state = "EvaluateAsZero"
  metrics { query = "sum(rate(errors_total[5m]))" }
  condition {
    operator  = "lt"
    threshold = 5
  }
`),
				Check: checkAlert(ums, "zero", func(main, _ client.AlertRule) error {
					if ruleExpr(main) != "default_zero(sum(rate(errors_total[5m])))" || main["noDataState"] != "OK" || ruleAnnotation(main, "defaultZero") != "true" {
						return fmt.Errorf("expr %q noData %v defaultZero %q", ruleExpr(main), main["noDataState"], ruleAnnotation(main, "defaultZero"))
					}
					if secs, ok := ums.groupInterval("f1", "zero"); !ok || secs != 60 {
						return fmt.Errorf("group tf_zero interval %d (exists %v)", secs, ok)
					}
					return nil
				}),
			},
			{ResourceName: alertAddr, ImportState: true, ImportStateId: "zero", ImportStateVerify: true},
		},
	})
}

func TestAlert_DriftOnUIEdit(t *testing.T) {
	ums := newFakeUMS(t)
	ums.addFolder("f1", "Team A")
	cfg := alertConfig(ums.URL(), `
  uid    = "drift"
  title  = "Drift"
  folder = "f1"
  metrics { query = "up" }
  condition {
    operator  = "lt"
    threshold = 1
  }
  contact_points = ["oncall"]
  description    = "Service down"
`)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg},
			{
				// A title, label and annotation edit maps back to its attributes.
				PreConfig: func() {
					ums.editAlertRule("drift", func(r client.AlertRule) {
						r["title"] = "Renamed in UI"
						r.Labels()["slack"] = "true"
						r.Labels()["team"] = "web"
						r.Annotations()["description"] = "edited"
						r["isPaused"] = true
					})
				},
				Config: cfg,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(alertAddr, plancheck.ResourceActionUpdate),
					expectChange("title", "Renamed in UI", "Drift"),
				}},
				Check: checkAlert(ums, "drift", func(main, _ client.AlertRule) error {
					if main.Title() != "Drift" || main.Labels()["slack"] != nil || main.Labels()["team"] != nil ||
						ruleAnnotation(main, "description") != "Service down" || main["isPaused"] != false {
						return fmt.Errorf("not restored: %v %v %v", main.Title(), main.Labels(), main.Annotations())
					}
					return nil
				}),
			},
			{
				// A query or condition edit shows as in_sync = false.
				PreConfig: func() {
					ums.editAlertRule("drift", func(r client.AlertRule) {
						data, _ := r["data"].([]any)
						q, _ := data[0].(map[string]any)
						if m, ok := q["model"].(map[string]any); ok {
							m["expr"] = "up{job=\"x\"}"
						}
					})
				},
				Config: cfg,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(alertAddr, plancheck.ResourceActionUpdate),
					expectChange("in_sync", false, true),
				}},
				Check: checkAlert(ums, "drift", func(main, _ client.AlertRule) error {
					if ruleExpr(main) != "up" {
						return fmt.Errorf("expr not restored: %q", ruleExpr(main))
					}
					return nil
				}),
			},
			{
				// Moved to another group in the editor: written back into tf_drift.
				PreConfig: func() {
					ums.withNotif(func(n *fakeNotifications) {
						r := n.ruleByUID("drift")
						r["ruleGroup"] = "Team_A_1m"
						n.alerts().intervals[alertGroupKey{"f1", "Team_A_1m"}] = 60
						delete(n.alerts().intervals, alertGroupKey{"f1", "tf_drift"})
					})
				},
				Config: cfg,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					expectChange("in_sync", false, true),
				}},
				Check: func(*terraform.State) error {
					if got := ums.rulesInGroup("f1", "tf_drift"); len(got) != 1 {
						return fmt.Errorf("tf_drift = %v", got)
					}
					if got := ums.rulesInGroup("f1", "Team_A_1m"); len(got) != 0 {
						return fmt.Errorf("Team_A_1m = %v", got)
					}
					return nil
				},
			},
			{
				// An admin detached the group: managed plans false -> true and the apply relocks it.
				PreConfig: func() { ums.detachMarker(client.ManagedTypeAlertRuleGroup, "f1:tf_drift") },
				Config:    cfg,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					expectChange("managed", false, true),
				}},
				Check: func(*terraform.State) error {
					if !ums.isMarked(client.ManagedTypeAlertRuleGroup, "f1:tf_drift") {
						return fmt.Errorf("group not relocked")
					}
					return nil
				},
			},
			{
				// A detached rule marker counts too.
				PreConfig: func() { ums.detachMarker(client.ManagedTypeAlertRule, "drift") },
				Config:    cfg,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					expectChange("managed", false, true),
				}},
			},
			{
				// Deleted outside Terraform: recreated.
				PreConfig: func() {
					ums.withNotif(func(n *fakeNotifications) { n.rules = nil })
				},
				Config: cfg,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(alertAddr, plancheck.ResourceActionCreate),
				}},
			},
		},
	})
}

// The main rule deleted outside Terraform while its warning rule survives:
// recreating the alert takes the warning back instead of refusing its uid.
func TestAlert_RecreateTakesBackOrphanWarning(t *testing.T) {
	ums := newFakeUMS(t)
	ums.addFolder("f1", "Team A")
	cfg := func(warning string) string {
		return alertConfig(ums.URL(), `
  uid    = "orph"
  title  = "Orphan"
  folder = "f1"
  metrics { query = "up" }
  condition {
    reducer   = "last"
    operator  = "gt"
    threshold = 90
  }
  window         = "5m"
  evaluate_every = "1m"
`+warning)
	}
	withWarning := `
  warning { threshold = 75 }
`
	dropMain := func() {
		ums.withNotif(func(n *fakeNotifications) {
			kept := n.rules[:0]
			for _, r := range n.rules {
				if r.UID() != "orph" {
					kept = append(kept, r)
				}
			}
			n.rules = kept
		})
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg(withWarning)},
			{
				PreConfig: dropMain,
				Config:    cfg(withWarning),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(alertAddr, plancheck.ResourceActionCreate),
				}},
				Check: func(*terraform.State) error {
					if ums.alertRule("orph") == nil || ums.alertRule("orph-w") == nil {
						return fmt.Errorf("alert not recreated with its warning")
					}
					return nil
				},
			},
			{
				// Again, with the warning gone from the configuration: the
				// left-behind warning is removed before anything is saved, so
				// a failed delete fails the apply (and the next one retries).
				PreConfig: func() {
					dropMain()
					ums.withNotif(func(n *fakeNotifications) { n.alerts().failDeleteOnce = "orph-w" })
				},
				Config:      cfg(""),
				ExpectError: regexp.MustCompile(`left behind by the deleted alert`),
			},
			{
				Config: cfg(""),
				Check: func(*terraform.State) error {
					if ums.alertRule("orph") == nil || ums.alertRule("orph-w") != nil {
						return fmt.Errorf("main %v, warning %v", ums.alertRule("orph") != nil, ums.alertRule("orph-w") != nil)
					}
					return nil
				},
			},
		},
	})
}

// A new configuration naming the uid of a live alert is refused before
// anything is deleted: the live alert keeps its warning rule.
func TestAlert_CreateOnLiveUIDDeletesNothing(t *testing.T) {
	ums := newFakeUMS(t)
	ums.addFolder("f1", "Team A")
	base := `
  title  = "Live"
  folder = "f1"
  metrics { query = "up" }
  condition {
    reducer   = "last"
    operator  = "gt"
    threshold = 90
  }
  window         = "5m"
  evaluate_every = "1m"
`
	live := providerConfig(ums.URL()) + `
resource "kloudfuse_alert" "live" {
  uid = "live"` + base + `
  warning { threshold = 75 }
}
`
	warningKept := func(*terraform.State) error {
		if ums.alertRule("live") == nil || ums.alertRule("live-w") == nil {
			return fmt.Errorf("the live alert lost a rule: main %v, warning %v",
				ums.alertRule("live") != nil, ums.alertRule("live-w") != nil)
		}
		return nil
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			// The live alert, with a warning.
			{Config: live, Check: warningKept},
			{
				// A second resource claims its uid without a warning.
				Config: live + `
resource "kloudfuse_alert" "test" {
  uid = "live"` + base + `
}
`,
				ExpectError: regexp.MustCompile(`Alert rule uid already in use`),
			},
			{Config: live, Check: warningKept},
		},
	})
}

// References to resources created in the same apply (folder, contact point)
// are unknown during validation and planning; that must not break the plan.
func TestAlert_ReferencesToNewResources(t *testing.T) {
	ums := newFakeUMS(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config: providerConfig(ums.URL()) + `
resource "kloudfuse_folder" "f" {
  title = "Alerts"
}

resource "kloudfuse_contact_point" "c" {
  name = "oncall"
  integration { type = "email" }
}

resource "kloudfuse_alert" "test" {
  uid    = "refs"
  title  = "Refs"
  folder = kloudfuse_folder.f.uid
  metrics { query = "up" }
  condition {
    operator  = "gt"
    threshold = 1
  }
  warning {
    threshold      = 0.5
    contact_points = [kloudfuse_contact_point.c.name]
  }
  contact_points = [kloudfuse_contact_point.c.name]
  labels         = { folder = kloudfuse_folder.f.uid }
}
`,
			Check: resource.ComposeAggregateTestCheckFunc(
				resource.TestCheckResourceAttr(alertAddr, "contact_points.0", "oncall"),
				resource.TestCheckResourceAttr(alertAddr, "in_sync", "true"),
			),
		}},
	})
}

func TestAlert_Refusals(t *testing.T) {
	ums := newFakeUMS(t)
	ums.addFolder("f1", "Team A")
	ums.addForeignRule("tf_taken", "someone-else", "Hand made", map[string]any{})
	ums.addForeignRule("Team_A_1m", "exists", "Existing", map[string]any{"kfuseAlertVersion": "2.0.4"})
	ums.addForeignRule("Team_A_1m", "future", "Future", map[string]any{"kfuseAlertVersion": "3.0.0", "ruleType": "metrics"})
	ums.addForeignRule("Team_A_1m", "logs", "Logs", map[string]any{"kfuseAlertVersion": "2.0.4", "ruleType": "logs", "alertType": "threshold"})
	ums.addForeignRule("Team_A_1m", "synthetics", "Synthetics", map[string]any{"kfuseAlertVersion": "2.0.4", "ruleType": "synthetics", "alertType": "threshold"})
	body := func(uid string) string {
		return `
  uid    = "` + uid + `"
  title  = "T"
  folder = "f1"
  metrics { query = "up" }
  condition { threshold = 1 }
`
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: alertConfig(ums.URL(), body("taken")), ExpectError: regexp.MustCompile(`(?s)Rule group already in use.*"Hand made"`)},
			{Config: alertConfig(ums.URL(), body("exists")), ExpectError: regexp.MustCompile(`Alert rule uid already in use`)},
			{
				Config: alertConfig(ums.URL(), body("future")), ResourceName: alertAddr, ImportState: true, ImportStateId: "future",
				ExpectError: regexp.MustCompile(`(?s)kfuseAlertVersion "3.0.0".*newer\s+Kloudfuse\s+release`),
			},
			{
				// A logs rule on another datasource than KfuseQLDatasource is LogQL.
				Config: alertConfig(ums.URL(), body("logs")), ResourceName: alertAddr, ImportState: true, ImportStateId: "logs",
				ExpectError: regexp.MustCompile(`(?s)LogQL\s+alert`),
			},
			{
				Config: alertConfig(ums.URL(), body("synthetics")), ResourceName: alertAddr, ImportState: true, ImportStateId: "synthetics",
				ExpectError: regexp.MustCompile(`metrics,\s+logs,\s+APM,\s+events,\s+traces\s+and\s+RUM\s+alerts\s+only`),
			},
		},
	})
}

func TestAlert_ValidationErrors(t *testing.T) {
	ums := newFakeUMS(t)
	cases := []struct {
		body string
		want string
	}{
		{`metrics { query = "up" }
  anomaly { algorithm = "basic" }
  condition {
    operator  = "lt"
    threshold = 5
  }`, `anomaly detection only supports "gt"`},
		{`metrics { query = "up" }
  outliers {}
  condition { threshold = 5 }`, `outliers detection has no threshold`},
		{`metrics { query = "up" }
  change {}
  condition { threshold = 5 }
  warning { threshold = 3 }`, `warning tier is only available`},
		{`metrics { query = "up" }
  condition {
    operator  = "gte"
    threshold = 5
  }
  warning { threshold = 3 }`, `warning tier is only available`},
		{`metrics { query = "up" }
  change {}
  condition {
    threshold          = 5
    recovery_threshold = 3
  }`, `only threshold detection has a recovery threshold`},
		{`metrics { query = "up" }
  forecast { algorithm = "linear" }
  no_data_state = "EvaluateAsZero"
  condition { threshold = 5 }`, `"EvaluateAsZero" is only available`},
		{`metrics { query = "up" }
  change {}
  outliers {}
  condition { threshold = 5 }`, `At most one detection block`},
		{`condition { threshold = 5 }`, `Missing stream block`},
		{`metrics { query = "up" }
  condition { threshold = 5 }
  annotations = { summary = "x" }`, `"summary" is reserved[^;]*; use summary`},
		{`metrics { query = "sum(rate(m[5m])" }
  condition { threshold = 5 }`, `the query doesn't parse`},
		{`metrics { query = "m offset $o" }
  change {}
  condition { threshold = 5 }`, `can't add 1h to the offset \$o`},
		{`metrics { query = "up" }
  forecast {
    algorithm = "seasonal"
    duration  = "7d"
  }
  condition { threshold = 5 }`, `seasonal forecasts offer`},
		{`metrics { query = "up" }
  forecast {
    algorithm = "linear"
    interval  = "10m"
  }
  condition { threshold = 5 }`, `only seasonal forecasts have an interval`},
		{`metrics { query = "up" }
  anomaly {
    algorithm = "agile"
    window    = "1h"
  }
  condition { threshold = 5 }`, `only the basic and robust algorithms`},
		{`metrics { query = "up" }
  anomaly { algorithm = "basic" }
  condition {
    reducer   = "max"
    threshold = 5
  }`, `Reducer not used by anomaly detection`},
		{`metrics { query = "up" }
  condition {}`, `required for threshold detection`},
		{`metrics { query = "up" }
  condition { threshold = 1 }
  contact_points = ["oncall"]
  labels         = { oncall = "true" }`, `Label collides with a contact point`},
		{`metrics { query = "up" }
  condition { threshold = 1 }
  window = "2m"`, `value must be one of`},
	}
	var steps []resource.TestStep
	for _, c := range cases {
		steps = append(steps, resource.TestStep{
			Config: alertConfig(ums.URL(), `
  title  = "T"
  folder = "f1"
  `+c.body), PlanOnly: true, ExpectError: regexp.MustCompile(c.want),
		})
	}
	resource.UnitTest(t, resource.TestCase{ProtoV6ProviderFactories: testProtoV6ProviderFactories, Steps: steps})
}

// A rule the Kloudfuse UI wrote (a firebird fixture), in a UI-named group
// with a warning child under a random uid, imports and moves into tf_<uid>.
func TestAlert_ImportUIRule(t *testing.T) {
	ums := newFakeUMS(t)
	ums.addFolder("folder-1", "Team A")
	raw, err := os.ReadFile("../alerts/testdata/firebird/threshold_warning.json")
	if err != nil {
		t.Fatal(err)
	}
	var fx struct {
		Expected struct{ Main, Warning client.AlertRule } `json:"expected"`
	}
	if err := json.Unmarshal(raw, &fx); err != nil {
		t.Fatal(err)
	}
	const uid, wuid = "6f1c2b9e-0d7a-4c1e-9b8f-2a3d4e5f6a7b", "0a9b8c7d-6e5f-4a3b-2c1d-0e9f8a7b6c5d"
	main, warning := fx.Expected.Main, fx.Expected.Warning
	main["uid"], main["ruleGroup"] = uid, "Team_A_1m"
	warning["uid"], warning["ruleGroup"] = wuid, "Team_A_1m"
	warning.Annotations()["parentRuleUid"] = uid
	ums.withNotif(func(n *fakeNotifications) {
		n.rules = append(n.rules, main, warning)
		n.alerts().intervals[alertGroupKey{"folder-1", "Team_A_1m"}] = 60
	})
	cfg := alertConfig(ums.URL(), `
  uid    = "`+uid+`"
  title  = "High CPU"
  folder = "folder-1"
  metrics { query = "avg(cpu_usage{env=\"prod\"})" }
  condition {
    threshold          = 90
    recovery_threshold = 80
  }
  warning {
    threshold          = 75
    recovery_threshold = 70
    contact_points     = ["warn-cp"]
  }
  contact_points = ["oncall"]
  labels         = { team = "sre" }
`)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: cfg, ResourceName: alertAddr, ImportState: true, ImportStateId: uid, ImportStatePersist: true,
				ImportStateCheck: func(states []*terraform.InstanceState) error {
					a := states[0].Attributes
					want := map[string]string{
						"warning_uid": wuid, "title": "High CPU", "folder": "folder-1", "metrics.query": `avg(cpu_usage{env="prod"})`,
						"condition.threshold": "90", "condition.recovery_threshold": "80", "warning.threshold": "75",
						"warning.recovery_threshold": "70", "warning.contact_points.0": "warn-cp", "contact_points.0": "oncall",
						"labels.team": "sre", "evaluate_every": "1m", "window": "5m", "in_sync": "false", "managed": "false",
					}
					for k, v := range want {
						if a[k] != v {
							return fmt.Errorf("%s = %q, want %q", k, a[k], v)
						}
					}
					return nil
				},
			},
			{
				// Only the group differs: the apply moves both rules into tf_<uid>.
				Config: cfg,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(alertAddr, plancheck.ResourceActionUpdate),
				}},
				Check: func(*terraform.State) error {
					if got := ums.rulesInGroup("folder-1", "tf_"+uid); len(got) != 2 {
						return fmt.Errorf("tf group = %v", got)
					}
					if got := ums.rulesInGroup("folder-1", "Team_A_1m"); len(got) != 0 {
						return fmt.Errorf("old group = %v", got)
					}
					for _, m := range [][2]string{{client.ManagedTypeAlertRuleGroup, "folder-1:tf_" + uid}, {client.ManagedTypeAlertRule, uid}, {client.ManagedTypeAlertRule, wuid}} {
						if !ums.isMarked(m[0], m[1]) {
							return fmt.Errorf("%s %q not locked after the first apply", m[0], m[1])
						}
					}
					if c := ruleAnnotation(ums.alertRule(uid), "created"); c != ruleAnnotation(fx.Expected.Main, "created") {
						return fmt.Errorf("created changed to %q", c)
					}
					return nil
				},
			},
			{Config: cfg, PlanOnly: true},
			{
				// The main rule deleted outside Terraform: recreating takes back
				// the warning rule with its random (imported) uid.
				PreConfig: func() {
					ums.withNotif(func(n *fakeNotifications) {
						kept := n.rules[:0]
						for _, r := range n.rules {
							if r.UID() != uid {
								kept = append(kept, r)
							}
						}
						n.rules = kept
					})
				},
				Config: cfg,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(alertAddr, plancheck.ResourceActionCreate),
				}},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(alertAddr, "warning_uid", wuid),
					func(*terraform.State) error {
						if got := ums.rulesInGroup("folder-1", "tf_"+uid); len(got) != 2 {
							return fmt.Errorf("tf group = %v", got)
						}
						return nil
					},
				),
			},
		},
	})
}

// Create and update never write over rules the alert doesn't own: a rule
// already using the warning uid, or rules already in the destination group.
func TestAlert_RefusesForeignRules(t *testing.T) {
	ums := newFakeUMS(t)
	ums.addFolder("f1", "Team A")
	ums.addFolder("f2", "Team B")
	ums.addForeignRule("Team_A_1m", "gen-w", "Unrelated", map[string]any{})
	ums.addForeignRule("tf_own", "own-w", "Squatter", map[string]any{})
	cfg := func(uid, folder, extra string) string {
		return alertConfig(ums.URL(), `
  uid    = "`+uid+`"
  title  = "T"
  folder = "`+folder+`"
  metrics { query = "up" }
  condition { threshold = 1 }
`+extra)
	}
	warning := `  warning { threshold = 0.5 }`
	untouched := func(*terraform.State) error {
		for _, u := range []string{"gen-w", "own-w"} {
			if r := ums.alertRule(u); r == nil || r["ruleGroup"] == "tf_gen" || r["ruleGroup"] == "tf_mv" {
				return fmt.Errorf("foreign rule %s overwritten: %v", u, r)
			}
		}
		return nil
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			// The generated warning uid is someone else's rule.
			{Config: cfg("gen", "f1", warning), ExpectError: regexp.MustCompile(`(?s)uid "gen-w" already exists.*"Unrelated"`)},
			// A rule already in the target group is foreign, whatever its uid.
			{Config: cfg("own", "f1", warning), ExpectError: regexp.MustCompile(`Alert rule uid already in use|Rule group already in use`)},
			{
				Config: cfg("mv", "f1", ""),
				Check:  untouched,
			},
			{
				// Adding a warning whose uid another rule already uses.
				PreConfig: func() {
					ums.withNotif(func(n *fakeNotifications) {
						n.rules = append(n.rules, client.AlertRule{"uid": "mv-w", "title": "Taken", "folderUID": "f2", "ruleGroup": "other",
							"condition": "C", "data": []any{}, "labels": map[string]any{}, "annotations": map[string]any{}})
						n.alerts().intervals[alertGroupKey{"f2", "other"}] = 60
					})
				},
				Config:      cfg("mv", "f1", warning),
				ExpectError: regexp.MustCompile(`(?s)uid "mv-w" already exists.*"Taken"`),
			},
			{
				// A folder move into a folder whose tf_mv holds a foreign rule.
				PreConfig: func() {
					ums.withNotif(func(n *fakeNotifications) {
						n.rules = append(n.rules, client.AlertRule{"uid": "elsewhere-w", "title": "Hand made", "folderUID": "f2", "ruleGroup": "tf_mv",
							"condition": "C", "data": []any{}, "labels": map[string]any{}, "annotations": map[string]any{}})
						n.alerts().intervals[alertGroupKey{"f2", "tf_mv"}] = 60
					})
				},
				Config:      cfg("mv", "f2", ""),
				ExpectError: regexp.MustCompile(`(?s)Rule group already in use.*"Hand made"`),
			},
			{
				Config: cfg("mv", "f1", ""),
				Check: resource.ComposeAggregateTestCheckFunc(untouched, func(*terraform.State) error {
					if r := ums.alertRule("mv-w"); r == nil || r.Title() != "Taken" || r["ruleGroup"] != "other" {
						return fmt.Errorf("mv-w = %v", r)
					}
					if got := ums.rulesInGroup("f2", "tf_mv"); len(got) != 1 || got[0] != "elsewhere-w" {
						return fmt.Errorf("f2/tf_mv = %v", got)
					}
					return nil
				}),
			},
		},
	})
}

// A group interval changed outside Terraform drifts, even one evaluate_every can't name.
func TestAlert_GroupIntervalDrift(t *testing.T) {
	ums := newFakeUMS(t)
	ums.addFolder("f1", "Team A")
	cfg := alertConfig(ums.URL(), `
  uid    = "iv"
  title  = "T"
  folder = "f1"
  metrics { query = "up" }
  condition { threshold = 1 }
`)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg},
			{
				PreConfig: func() {
					ums.withNotif(func(n *fakeNotifications) { n.alerts().intervals[alertGroupKey{"f1", "tf_iv"}] = 120 })
				},
				Config: cfg,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					expectChange("in_sync", false, true),
				}},
				Check: func(*terraform.State) error {
					if secs, _ := ums.groupInterval("f1", "iv"); secs != 60 {
						return fmt.Errorf("interval = %d", secs)
					}
					return nil
				},
			},
		},
	})
}

// TestAccAlerts creates a metrics alert with a warning on a real install and
// checks it lands in its own Terraform group, carries the lock (writes
// without the Terraform header refused on the provisioning and ruler
// routes), then edits it, moves it to another folder, drops the warning,
// switches it to anomaly detection, imports it and destroys it. Needs
// TF_ACC=1 and an Admin token.
func TestAccAlerts(t *testing.T) {
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	uid := "tfacc" + suffix[len(suffix)-10:]
	group := "tf_" + uid
	cfg := func(folder, detection, warning, every string, threshold int) string {
		return `
resource "kloudfuse_folder" "a" {
  title = "tf-acc-alerts-a-` + suffix + `"
}

resource "kloudfuse_folder" "b" {
  title = "tf-acc-alerts-b-` + suffix + `"
}

resource "kloudfuse_contact_point" "c" {
  name = "tf-acc-alerts-cp-` + suffix + `"
  integration {
    type     = "email"
    settings = jsonencode({ addresses = "tf-acc@example.invalid" })
  }
}

resource "kloudfuse_alert" "test" {
  uid    = "` + uid + `"
  title  = "tf-acc alert ` + suffix + `"
  folder = kloudfuse_folder.` + folder + `.uid
  metrics { query = "sum(rate(kf_ingester_requests_total[5m]))" }
` + detection + `
  condition {
    operator  = "gt"
    threshold = ` + fmt.Sprint(threshold) + `
  }
  window         = "10m"
  evaluate_every = "` + every + `"
` + warning + `
  contact_points = [kloudfuse_contact_point.c.name]
  labels         = { team = "tf-acc" }
  summary        = "tf-acc test alert"
}
`
	}
	warn := `
  warning { threshold = 50 }
`
	reducer := `
`
	// The rules in a folder's group, read through the ruler API.
	groupRules := func(s *terraform.State, folderAddr string) ([]string, string, error) {
		folder := s.RootModule().Resources[folderAddr].Primary.Attributes["uid"]
		code, body := rawRequest(t, http.MethodGet, "/grafana/api/ruler/grafana/api/v1/rules/"+folder+"/"+group+"?subtype=cortex", nil)
		if code == http.StatusNotFound {
			return nil, folder, nil
		}
		if code < 200 || code > 299 { // Grafana's ruler answers this GET with 202
			return nil, folder, fmt.Errorf("reading group: %d %s", code, body)
		}
		var g struct {
			Interval string `json:"interval"`
			Rules    []struct {
				GrafanaAlert struct {
					UID string `json:"uid"`
				} `json:"grafana_alert"`
			} `json:"rules"`
		}
		if err := json.Unmarshal([]byte(body), &g); err != nil {
			return nil, folder, err
		}
		var uids []string
		for _, r := range g.Rules {
			uids = append(uids, r.GrafanaAlert.UID)
		}
		return uids, folder + " interval=" + g.Interval, nil
	}
	expectGroup := func(folderAddr string, want ...string) resource.TestCheckFunc {
		return func(s *terraform.State) error {
			got, where, err := groupRules(s, folderAddr)
			if err != nil {
				return err
			}
			sort.Strings(got)
			sort.Strings(want)
			if fmt.Sprint(got) != fmt.Sprint(want) {
				return fmt.Errorf("group %s in %s holds %v, want %v", group, where, got, want)
			}
			return nil
		}
	}
	locked := func(s *terraform.State) error {
		folder := s.RootModule().Resources["kloudfuse_folder.a"].Primary.Attributes["uid"]
		ruleBody := []byte(`{"title":"edited in UI","folderUID":"` + folder + `","ruleGroup":"` + group + `","condition":"C","data":[],"for":"0s","noDataState":"NoData","execErrState":"Error"}`)
		checks := []struct {
			what, method, path string
			body               []byte
		}{
			{"rule edit", http.MethodPut, "/grafana/api/v1/provisioning/alert-rules/" + uid, ruleBody},
			{"rule delete", http.MethodDelete, "/grafana/api/v1/provisioning/alert-rules/" + uid, nil},
			{"warning rule delete", http.MethodDelete, "/grafana/api/v1/provisioning/alert-rules/" + uid + "-w", nil},
			{"new rule in the group", http.MethodPost, "/grafana/api/v1/provisioning/alert-rules", ruleBody},
			{"group replace (pause, bulk delete)", http.MethodPut, "/grafana/api/v1/provisioning/folder/" + folder + "/rule-groups/" + group,
				[]byte(`{"title":"` + group + `","interval":60,"rules":[]}`)},
			{"ruler group write (Grafana UI)", http.MethodPost, "/grafana/api/ruler/grafana/api/v1/rules/" + folder,
				[]byte(`{"name":"` + group + `","interval":"1m","rules":[]}`)},
			{"ruler group delete", http.MethodDelete, "/grafana/api/ruler/grafana/api/v1/rules/" + folder + "/" + group, nil},
		}
		for _, c := range checks {
			if code, body := rawRequest(t, c.method, c.path, c.body); code != http.StatusConflict {
				return fmt.Errorf("%s without the Terraform header: got %d %s, want 409", c.what, code, body)
			}
		}
		return nil
	}
	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: cfg("a", reducer, warn, "1m", 100),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(alertAddr, "warning_uid", uid+"-w"),
					resource.TestCheckResourceAttr(alertAddr, "managed", "true"),
					resource.TestCheckResourceAttr(alertAddr, "in_sync", "true"),
					expectGroup("kloudfuse_folder.a", uid, uid+"-w"),
					locked,
				),
			},
			// Grafana's own additions aren't drift.
			{Config: cfg("a", reducer, warn, "1m", 100), PlanOnly: true},
			{
				// Edit in place: threshold and cadence (group interval).
				Config: cfg("a", reducer, warn, "5m", 200),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(alertAddr, plancheck.ResourceActionUpdate),
				}},
				Check: func(s *terraform.State) error {
					_, where, err := groupRules(s, "kloudfuse_folder.a")
					if err != nil {
						return err
					}
					if !strings.HasSuffix(where, "interval=5m") {
						return fmt.Errorf("group interval not updated: %s", where)
					}
					return nil
				},
			},
			{
				// Move to the other folder: the group goes with it.
				Config: cfg("b", reducer, warn, "5m", 200),
				Check: resource.ComposeAggregateTestCheckFunc(
					expectGroup("kloudfuse_folder.b", uid, uid+"-w"),
					expectGroup("kloudfuse_folder.a"),
					resource.TestCheckResourceAttr(alertAddr, "managed", "true"),
				),
			},
			{
				// Drop the warning.
				Config: cfg("b", reducer, "", "5m", 200),
				Check: resource.ComposeAggregateTestCheckFunc(
					expectGroup("kloudfuse_folder.b", uid),
					resource.TestCheckNoResourceAttr(alertAddr, "warning_uid"),
				),
			},
			{
				// Switch to anomaly detection.
				Config: cfg("b", `
  anomaly {
    algorithm = "basic"
    bound     = "2"
    band      = "both"
    window    = "1h"
  }
`, "", "5m", 20),
				Check: resource.TestCheckResourceAttr(alertAddr, "in_sync", "true"),
			},
			{ResourceName: alertAddr, ImportState: true, ImportStateId: uid, ImportStateVerify: true,
				ImportStateVerifyIgnore: []string{"managed", "in_sync"}},
		},
	})
}

// A warning rule added in the alert editor, with a uid of its own, is this
// alert's: the next apply replaces it instead of refusing the group.
func TestAlert_UIWarningChildIsOwned(t *testing.T) {
	ums := newFakeUMS(t)
	ums.addFolder("f1", "Team A")
	cfg := alertConfig(ums.URL(), `
  uid    = "kid"
  title  = "T"
  folder = "f1"
  metrics { query = "up" }
  condition { threshold = 1 }
`)
	addChild := func() {
		ums.withNotif(func(n *fakeNotifications) {
			w, _ := deepCopyJSON(n.ruleByUID("kid")).(map[string]any)
			w["uid"], w["title"] = "ui-made-w", "T [Warning]"
			ann, _ := w["annotations"].(map[string]any)
			ann["parentRuleUid"] = "kid"
			n.rules = append(n.rules, w)
		})
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg},
			{
				PreConfig: addChild,
				Config:    cfg,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					expectChange("in_sync", false, true),
				}},
				Check: func(*terraform.State) error {
					if got := ums.rulesInGroup("f1", "tf_kid"); len(got) != 1 || got[0] != "kid" {
						return fmt.Errorf("tf_kid = %v", got)
					}
					return nil
				},
			},
			{Config: cfg, PlanOnly: true},
		},
	})
}

// A warning added in the alert editor goes with the alert on destroy.
func TestAlert_UIWarningChildDeletedOnDestroy(t *testing.T) {
	ums := newFakeUMS(t)
	ums.addFolder("f1", "Team A")
	cfg := alertConfig(ums.URL(), `
  uid    = "kdel"
  title  = "T"
  folder = "f1"
  metrics { query = "up" }
  condition { threshold = 1 }
`)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		CheckDestroy: func(*terraform.State) error {
			if ums.alertRule("ui-made-w") != nil {
				return fmt.Errorf("UI-added warning rule left behind")
			}
			if got := ums.rulesInGroup("f1", "tf_kdel"); len(got) != 0 {
				return fmt.Errorf("tf_kdel = %v", got)
			}
			return nil
		},
		Steps: []resource.TestStep{
			{Config: cfg},
			{
				PreConfig: func() {
					ums.withNotif(func(n *fakeNotifications) {
						w, _ := deepCopyJSON(n.ruleByUID("kdel")).(map[string]any)
						w["uid"], w["title"] = "ui-made-w", "T [Warning]"
						ann, _ := w["annotations"].(map[string]any)
						ann["parentRuleUid"] = "kdel"
						n.rules = append(n.rules, w)
					})
				},
				RefreshState:       true,
				ExpectNonEmptyPlan: true,
			},
		},
	})
}

// A UI save that adds a warning and changes "Evaluate every" moves the
// alert to another group; the next apply brings the main rule back and
// removes the UI-added warning from the group it was left in.
func TestAlert_UIWarningChildInMovedGroupIsRemoved(t *testing.T) {
	ums := newFakeUMS(t)
	ums.addFolder("f1", "Team A")
	cfg := alertConfig(ums.URL(), `
  uid    = "kmv"
  title  = "T"
  folder = "f1"
  metrics { query = "up" }
  condition { threshold = 1 }
`)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg},
			{
				PreConfig: func() {
					ums.addForeignRule("Team_A_5m", "other", "Other", map[string]any{})
					ums.withNotif(func(n *fakeNotifications) {
						main := n.ruleByUID("kmv")
						main["ruleGroup"] = "Team_A_5m"
						w, _ := deepCopyJSON(main).(map[string]any)
						w["uid"], w["title"] = "ui-made-w", "T [Warning]"
						ann, _ := w["annotations"].(map[string]any)
						ann["parentRuleUid"] = "kmv"
						n.rules = append(n.rules, w)
						delete(n.alerts().intervals, alertGroupKey{"f1", "tf_kmv"})
					})
				},
				Config: cfg,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					expectChange("in_sync", false, true),
				}},
				Check: func(*terraform.State) error {
					if got := ums.rulesInGroup("f1", "tf_kmv"); len(got) != 1 || got[0] != "kmv" {
						return fmt.Errorf("tf_kmv = %v", got)
					}
					if got := ums.rulesInGroup("f1", "Team_A_5m"); len(got) != 1 || got[0] != "other" {
						return fmt.Errorf("Team_A_5m = %v", got)
					}
					return nil
				},
			},
			{Config: cfg, PlanOnly: true},
		},
	})
}

// An alert a newer editor saved reads as out of sync instead of failing
// the plan; the next apply writes it back.
func TestAlert_NewerEditorVersionOnManagedAlert(t *testing.T) {
	ums := newFakeUMS(t)
	ums.addFolder("f1", "Team A")
	cfg := alertConfig(ums.URL(), `
  uid    = "ver"
  title  = "T"
  folder = "f1"
  metrics { query = "up" }
  condition { threshold = 1 }
`)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg},
			{
				PreConfig: func() {
					ums.editAlertRule("ver", func(r client.AlertRule) { r.Annotations()["kfuseAlertVersion"] = "9.9.9" })
				},
				Config: cfg,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					expectChange("in_sync", false, true),
				}},
				Check: checkAlert(ums, "ver", func(main, _ client.AlertRule) error {
					if v := ruleAnnotation(main, "kfuseAlertVersion"); v != "2.0.4" {
						return fmt.Errorf("version %q", v)
					}
					return nil
				}),
			},
		},
	})
}

// Custom annotations import, are written to both rules, and are owned by
// the configuration; the editor's leftovers (the retired policy group, the
// warning's contact points on the warning rule) are neither custom nor drift.
func TestAlert_CustomAnnotations(t *testing.T) {
	ums := newFakeUMS(t)
	ums.addFolder("folder-1", "Team A")
	raw, err := os.ReadFile("../alerts/testdata/firebird/threshold_warning.json")
	if err != nil {
		t.Fatal(err)
	}
	var fx struct {
		Expected struct{ Main, Warning client.AlertRule } `json:"expected"`
	}
	if err := json.Unmarshal(raw, &fx); err != nil {
		t.Fatal(err)
	}
	const uid, wuid = "6f1c2b9e-0d7a-4c1e-9b8f-2a3d4e5f6a7b", "0a9b8c7d-6e5f-4a3b-2c1d-0e9f8a7b6c5d"
	main, warning := fx.Expected.Main, fx.Expected.Warning
	main["uid"], main["ruleGroup"] = uid, "Team_A_1m"
	warning["uid"], warning["ruleGroup"] = wuid, "Team_A_1m"
	for _, r := range []client.AlertRule{main, warning} {
		r.Annotations()["impact"] = "checkout is degraded"
		r.Annotations()["kube_namespace"] = "{{ .Labels.kube_namespace }}"
		r.Annotations()["kfuse_policy_group_id"] = "kfp_561e2b347d08aa64"
	}
	warning.Annotations()["parentRuleUid"] = uid
	warning.Annotations()["warningContacts"] = main.Annotations()["warningContacts"]
	ums.withNotif(func(n *fakeNotifications) {
		n.rules = append(n.rules, main, warning)
		n.alerts().intervals[alertGroupKey{"folder-1", "Team_A_1m"}] = 60
	})
	cfg := func(annotations string) string {
		return alertConfig(ums.URL(), `
  uid    = "`+uid+`"
  title  = "High CPU"
  folder = "folder-1"
  metrics { query = "avg(cpu_usage{env=\"prod\"})" }
  condition {
    threshold          = 90
    recovery_threshold = 80
  }
  warning {
    threshold          = 75
    recovery_threshold = 70
    contact_points     = ["warn-cp"]
  }
  contact_points = ["oncall"]
  labels         = { team = "sre" }
  annotations    = `+annotations+`
`)
	}
	both := `{ impact = "checkout is degraded", kube_namespace = "{{ .Labels.kube_namespace }}" }`
	annotations := func(want map[string]string) resource.TestCheckFunc {
		return func(*terraform.State) error {
			for _, id := range []string{uid, wuid} {
				r := ums.alertRule(id)
				for k, v := range want {
					if got := ruleAnnotation(r, k); got != v {
						return fmt.Errorf("rule %s: annotation %q = %q, want %q", id, k, got, v)
					}
				}
				for _, k := range []string{"kube_namespace", "kfuse_policy_group_id"} {
					if _, ok := want[k]; !ok {
						if _, has := r.Annotations()[k]; has {
							return fmt.Errorf("rule %s still has the annotation %q", id, k)
						}
					}
				}
			}
			return nil
		}
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: cfg(both), ResourceName: alertAddr, ImportState: true, ImportStateId: uid, ImportStatePersist: true,
				ImportStateCheck: func(states []*terraform.InstanceState) error {
					a := states[0].Attributes
					want := map[string]string{
						"annotations.%": "2", "annotations.impact": "checkout is degraded",
						"annotations.kube_namespace": "{{ .Labels.kube_namespace }}",
					}
					for k, v := range want {
						if a[k] != v {
							return fmt.Errorf("%s = %q, want %q", k, a[k], v)
						}
					}
					return nil
				},
			},
			{
				// Only the group differs: the retired annotation goes with the move.
				Config: cfg(both),
				Check: annotations(map[string]string{
					"impact": "checkout is degraded", "kube_namespace": "{{ .Labels.kube_namespace }}",
				}),
			},
			{Config: cfg(both), PlanOnly: true},
			{
				Config: cfg(`{ impact = "checkout is down" }`),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(alertAddr, plancheck.ResourceActionUpdate),
				}},
				Check: annotations(map[string]string{"impact": "checkout is down"}),
			},
			{
				// Added in the UI: the configuration takes it out again.
				PreConfig: func() {
					ums.withNotif(func(n *fakeNotifications) {
						for _, r := range n.rules {
							if r.UID() == uid {
								r.Annotations()["added"] = "in the UI"
							}
						}
					})
				},
				Config: cfg(`{ impact = "checkout is down" }`),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(alertAddr, plancheck.ResourceActionUpdate),
				}},
				Check: func(*terraform.State) error {
					if _, has := ums.alertRule(uid).Annotations()["added"]; has {
						return fmt.Errorf("the annotation added in the UI is still there")
					}
					return nil
				},
			},
		},
	})
}
