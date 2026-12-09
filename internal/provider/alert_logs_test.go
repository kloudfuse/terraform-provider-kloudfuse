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

// ruleQueryA returns query A of a stored rule.
func ruleQueryA(r client.AlertRule) map[string]any {
	data, _ := r["data"].([]any)
	for _, d := range data {
		if q, _ := d.(map[string]any); q["refId"] == "A" {
			return q
		}
	}
	return nil
}

// logsExtraExpr is the query extraData keeps for the editors.
func logsExtraExpr(r client.AlertRule) string {
	var extra struct {
		QueryLangType string `json:"queryLangType"`
		Queries       []struct {
			Expr string `json:"expr"`
		} `json:"queries"`
	}
	if json.Unmarshal([]byte(ruleAnnotation(r, "extraData")), &extra) != nil || len(extra.Queries) != 1 || extra.QueryLangType != "advanced_kfuseql_search" {
		return "<bad extraData: " + ruleAnnotation(r, "extraData") + ">"
	}
	return extra.Queries[0].Expr
}

const logsBase = `level=\"error\" | timeslice auto | count by (_timeslice)`

func TestAlertLogs_Lifecycle(t *testing.T) {
	ums := newFakeUMS(t)
	ums.addFolder("f1", "Team A")
	cfg := func(detection, condition, extra string) string {
		return alertConfig(ums.URL(), `
  uid    = "lg"
  title  = "Errors"
  folder = "f1"
  logs { query = "`+logsBase+`" }
`+detection+`
  condition {
`+condition+`
  }
`+extra)
	}
	check := func(wantExpr string, extra func(main, warning client.AlertRule) error) resource.TestCheckFunc {
		return resource.ComposeAggregateTestCheckFunc(
			resource.TestCheckResourceAttr(alertAddr, "in_sync", "true"),
			resource.TestCheckResourceAttr(alertAddr, "logs.query", strings.ReplaceAll(logsBase, `\"`, `"`)),
			checkAlert(ums, "lg", func(main, warning client.AlertRule) error {
				a := ruleQueryA(main)
				if got := ruleExpr(main); got != wantExpr {
					return fmt.Errorf("expr = %q, want %q", got, wantExpr)
				}
				ds, _ := a["model"].(map[string]any)["datasource"].(map[string]any)
				if a["datasourceUid"] != "kfuseql-ds" || ds["type"] != "loki" || ds["uid"] != "kfuseql-ds" {
					return fmt.Errorf("datasource = %v %v", a["datasourceUid"], ds)
				}
				if ruleAnnotation(main, "ruleType") != "logs" || main.Annotations()["defaultZero"] != nil {
					return fmt.Errorf("annotations = %v", main.Annotations())
				}
				if got := logsExtraExpr(main); got != strings.ReplaceAll(logsBase, `\"`, `"`) {
					return fmt.Errorf("extraData query = %q", got)
				}
				if extra != nil {
					return extra(main, warning)
				}
				return nil
			}),
		)
	}
	importStep := resource.TestStep{ResourceName: alertAddr, ImportState: true, ImportStateId: "lg", ImportStateVerify: true}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		CheckDestroy: func(*terraform.State) error {
			if ums.alertRule("lg") != nil || ums.alertRule("lg-w") != nil {
				return fmt.Errorf("not destroyed")
			}
			return nil
		},
		Steps: []resource.TestStep{
			{
				// Threshold with a warning; window 1h bakes `timeslice auto` to 1m.
				Config: cfg("", `    threshold          = 100
    recovery_threshold = 80`, `
  window = "1h"
  warning {
    threshold      = 50
    contact_points = ["warn-cp"]
  }
  contact_points = ["oncall"]
`),
				Check: check(`level="error" | timeslice 1m | count by (_timeslice)`, func(main, warning client.AlertRule) error {
					if warning == nil || ruleExpr(warning) != ruleExpr(main) || logsExtraExpr(warning) != logsExtraExpr(main) {
						return fmt.Errorf("warning = %v", warning)
					}
					if warning.Labels()["warn-cp"] != "true" || ruleAnnotation(main, "warningValue") != "50" {
						return fmt.Errorf("warning labels %v, annotations %v", warning.Labels(), main.Annotations())
					}
					return nil
				}),
			},
			importStep,
			{
				// Outliers: the stage's step is the evaluation cadence.
				Config: cfg(`  outliers { tolerance = "1.5" }`, `    reducer = "max"`, `
  evaluate_every = "5m"
`),
				Check: check(`level="error" | timeslice 20s | count by (_timeslice) | outlier (_count) by 300s, model=dbscan, eps=1.5, band=3`, nil),
			},
			importStep,
			{
				Config: cfg(`  anomaly {
    algorithm = "basic"
    bound     = "2"
    window    = "1h"
  }`, `    threshold = 20`, ""),
				Check: check(`level="error" | timeslice 20s | count by (_timeslice) | anomaly (_count) by 60s, model=basic, bounds=2, window=1h, band=3`,
					func(main, _ client.AlertRule) error {
						if ruleCondition(main) != "D" {
							return fmt.Errorf("condition = %q", ruleCondition(main))
						}
						return nil
					}),
			},
			importStep,
			{
				Config: cfg(`  anomaly { algorithm = "agile" }`, `    threshold = 5`, ""),
				Check:  check(`level="error" | timeslice 20s | count by (_timeslice) | anomaly (_count) by 60s, model=agile, bounds=1, band=3`, nil),
			},
			importStep,
			{
				// Linear forecast: the step follows the horizon.
				Config: cfg(`  forecast {
    algorithm = "linear"
    duration  = "7d"
  }`, `    operator  = "lt"
    threshold = 1`, ""),
				Check: check(`level="error" | timeslice 20s | count by (_timeslice) | predict (_count) by 3600s, model=linear, forecast=7d, band=5`, nil),
			},
			importStep,
			{
				Config: cfg(`  forecast {
    algorithm   = "seasonal"
    duration    = "1w"
    seasonality = "weekly"
    interval    = "30m"
  }`, `    threshold = 10`, ""),
				Check: check(`level="error" | timeslice 20s | count by (_timeslice) | predict (_count) by 1800s, model=seasonal, seasonality=weekly, forecast=1w, band=4`, nil),
			},
			importStep,
		},
	})
}

func TestAlertLogs_DriftAndSwitchStream(t *testing.T) {
	ums := newFakeUMS(t)
	ums.addFolder("f1", "Team A")
	logs := alertConfig(ums.URL(), `
  uid    = "sw"
  title  = "Switch"
  folder = "f1"
  logs { query = "level=\"error\" | timeslice 1m | count by (_timeslice)" }
  condition { threshold = 1 }
`)
	metrics := alertConfig(ums.URL(), `
  uid    = "sw"
  title  = "Switch"
  folder = "f1"
  metrics { query = "up" }
  condition { threshold = 1 }
`)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: logs},
			{
				// A query edit in the editor (stored query and extraData) shows as in_sync = false.
				PreConfig: func() {
					ums.editAlertRule("sw", func(r client.AlertRule) {
						if m, ok := ruleQueryA(r)["model"].(map[string]any); ok {
							m["expr"] = `level="warn" | timeslice 1m | count by (_timeslice)`
						}
					})
				},
				Config: logs,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					expectChange("in_sync", false, true),
				}},
				Check: checkAlert(ums, "sw", func(main, _ client.AlertRule) error {
					if ruleExpr(main) != `level="error" | timeslice 1m | count by (_timeslice)` {
						return fmt.Errorf("expr = %q", ruleExpr(main))
					}
					return nil
				}),
			},
			{
				// Logs to metrics: a different datasource and no extraData.
				Config: metrics,
				Check: checkAlert(ums, "sw", func(main, _ client.AlertRule) error {
					if ruleQueryA(main)["datasourceUid"] != "kfuse-ds" || ruleAnnotation(main, "ruleType") != "metrics" || main.Annotations()["extraData"] != nil {
						return fmt.Errorf("rule = %v", main)
					}
					return nil
				}),
			},
		},
	})
}

// A logs rule the Kloudfuse UI wrote (a firebird fixture), with `timeslice
// auto` kept in extraData, imports and moves into tf_<uid>; a LogQL one
// is refused.
func TestAlertLogs_ImportUIRule(t *testing.T) {
	ums := newFakeUMS(t)
	ums.addFolder("folder-1", "Team A")
	raw, err := os.ReadFile("../alerts/testdata/firebird/logs_anomaly_agile_auto.json")
	if err != nil {
		t.Fatal(err)
	}
	var fx struct {
		Expected struct{ Main client.AlertRule } `json:"expected"`
	}
	if err := json.Unmarshal(raw, &fx); err != nil {
		t.Fatal(err)
	}
	const uid = "b1c2d3e4-0000-4000-8000-000000000001"
	main := fx.Expected.Main
	main["uid"], main["ruleGroup"] = uid, "Team_A_10m"
	if q := ruleQueryA(main); q != nil {
		q["datasourceUid"] = "kfuseql-ds"
		q["model"].(map[string]any)["datasource"] = map[string]any{"type": "loki", "uid": "kfuseql-ds"} //nolint:forcetypeassert // fixture shape
	}
	logql := client.AlertRule{"uid": "logql", "title": "LogQL", "folderUID": "folder-1", "ruleGroup": "Team_A_10m", "condition": "C",
		"labels": map[string]any{}, "data": []any{map[string]any{"refId": "A", "datasourceUid": "kfuseql-ds", "model": map[string]any{"expr": `sum(count_over_time({app="api"}[5m]))`}}},
		"annotations": map[string]any{"kfuseAlertVersion": "2.0.4", "ruleType": "logs", "alertType": "threshold",
			"extraData": `{"queryLangType":"logql","queries":[{"expr":"sum(count_over_time({app=\"api\"}[5m]))"}]}`}}
	ums.withNotif(func(n *fakeNotifications) {
		n.rules = append(n.rules, main, logql)
		n.alerts().intervals[alertGroupKey{"folder-1", "Team_A_10m"}] = 600
	})
	cfg := func(id string) string {
		return alertConfig(ums.URL(), `
  uid            = "`+id+`"
  title          = "High CPU"
  folder         = "folder-1"
  window         = "10m"
  evaluate_every = "10m"
  logs { query = "level=\"error\" | timeslice auto | count by (_timeslice)" }
  anomaly {
    algorithm = "agile"
    bound     = "3"
  }
  condition { threshold = 5 }
  contact_points = ["oncall"]
  labels         = { team = "sre" }
`)
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: cfg("logql"), ResourceName: alertAddr, ImportState: true, ImportStateId: "logql",
				ExpectError: regexp.MustCompile(`LogQL\s+alert`),
			},
			{
				Config: cfg(uid), ResourceName: alertAddr, ImportState: true, ImportStateId: uid, ImportStatePersist: true,
				ImportStateCheck: func(states []*terraform.InstanceState) error {
					a := states[0].Attributes
					for k, v := range map[string]string{
						"logs.query": `level="error" | timeslice auto | count by (_timeslice)`, "anomaly.algorithm": "agile",
						"anomaly.bound": "3", "condition.threshold": "5", "window": "10m", "evaluate_every": "10m", "in_sync": "false",
					} {
						if a[k] != v {
							return fmt.Errorf("%s = %q, want %q", k, a[k], v)
						}
					}
					if a["metrics.%"] != "" && a["metrics.%"] != "0" {
						return fmt.Errorf("metrics block set: %v", a)
					}
					return nil
				},
			},
			{
				Config: cfg(uid),
				Check: func(*terraform.State) error {
					if got := ums.rulesInGroup("folder-1", "tf_"+uid); len(got) != 1 {
						return fmt.Errorf("tf group = %v", got)
					}
					if got, want := ruleExpr(ums.alertRule(uid)), ruleExpr(fx.Expected.Main); got != want {
						return fmt.Errorf("expr changed: %q, firebird wrote %q", got, want)
					}
					return nil
				},
			},
			{Config: cfg(uid), PlanOnly: true},
		},
	})
}

func TestAlertLogs_ValidationErrors(t *testing.T) {
	ums := newFakeUMS(t)
	cases := []struct{ body, want string }{
		{`logs { query = "x | count" }
  change {}
  condition { threshold = 1 }`, `logs alerts offer threshold, outliers, forecast and anomaly`},
		{`logs { query = "x | timeslice 1m | count by (_timeslice)" }
  anomaly { algorithm = "robust" }
  condition { threshold = 1 }`, `logs alerts offer the basic and agile algorithms`},
		{`logs { query = "x | timeslice 1m | count by (_timeslice)" }
  anomaly {
    algorithm = "basic"
    band      = "upper"
  }
  condition { threshold = 1 }`, `Band not used by logs anomaly detection`},
		{`logs { query = "x | count" }
  no_data_state = "EvaluateAsZero"
  condition { threshold = 1 }`, `only available for metrics threshold and outliers`},
		{`logs { query = "x | timeslice 1m | count by (_timeslice) | outlier (_count) by 60s" }
  outliers {}
  condition {}`, `holds a detection stage`},
		{`logs { query = "x | timeslice 1m | count by (_timeslice) | outlier (_count) by 60s" }
  condition { threshold = 1 }`, `holds a detection stage`},
		{`logs { query = "  " }
  condition { threshold = 1 }`, `the query is empty`},
		{`logs { query = "a=\\\"x\\\" | count" }
  condition { threshold = 1 }`, `escaped form older Kloudfuse UIs stored`},
		{`logs { query = "x | count" }
  metrics { query = "up" }
  condition { threshold = 1 }`, `Conflicting stream blocks`},
		{`logs {}
  condition { threshold = 1 }`, `Set the logs query`},
		{`logs { query = "x | timeslice 1m | count by (_timeslice) # prod" }
  outliers {}
  condition {}`, `ends in a comment`},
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
	// The default band, which import puts in state, is accepted.
	steps = append(steps, resource.TestStep{
		Config: alertConfig(ums.URL(), `
  title  = "T"
  folder = "f1"
  logs { query = "x | timeslice 1m | count by (_timeslice)" }
  anomaly {
    algorithm = "basic"
    band      = "both"
  }
  condition { threshold = 1 }`), PlanOnly: true, ExpectNonEmptyPlan: true,
	})
	resource.UnitTest(t, resource.TestCase{ProtoV6ProviderFactories: testProtoV6ProviderFactories, Steps: steps})
}

// TestAccAlertsLogs creates a FuseQL logs alert on a real install (with
// `timeslice auto`, which the install never sees: the provider bakes it),
// checks Grafana's copy reads back in sync, switches it to outlier and then
// forecast detection, imports it and destroys it. The query only filters
// and counts, so it is valid on any install whatever its log sources.
// Needs TF_ACC=1 and an Admin token.
func TestAccAlertsLogs(t *testing.T) {
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	uid := "tfacclogs" + suffix[len(suffix)-10:]
	cfg := func(detection, condition string) string {
		return `
resource "kloudfuse_folder" "a" {
  title = "tf-acc-alerts-logs-` + suffix + `"
}

resource "kloudfuse_alert" "test" {
  uid    = "` + uid + `"
  title  = "tf-acc logs alert ` + suffix + `"
  folder = kloudfuse_folder.a.uid
  logs { query = "level=\"error\" | timeslice auto | count by (_timeslice)" }
` + detection + `
  condition {
` + condition + `
  }
  window         = "10m"
  evaluate_every = "5m"
  labels         = { team = "tf-acc" }
}
`
	}
	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: cfg("", "    threshold = 1000"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(alertAddr, "in_sync", "true"),
					resource.TestCheckResourceAttr(alertAddr, "managed", "true"),
				),
			},
			// What Grafana stores reads back as written.
			{Config: cfg("", "    threshold = 1000"), PlanOnly: true},
			{
				Config: cfg(`  outliers { tolerance = "1.5" }`, `    reducer = "max"`),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(alertAddr, plancheck.ResourceActionUpdate),
				}},
				Check: resource.TestCheckResourceAttr(alertAddr, "in_sync", "true"),
			},
			{
				Config: cfg(`  forecast {
    algorithm = "linear"
    duration  = "4h"
  }`, "    threshold = 1000"),
				Check: resource.TestCheckResourceAttr(alertAddr, "in_sync", "true"),
			},
			{Config: cfg(`  forecast {
    algorithm = "linear"
    duration  = "4h"
  }`, "    threshold = 1000"), PlanOnly: true},
			{ResourceName: alertAddr, ImportState: true, ImportStateId: uid, ImportStateVerify: true},
		},
	})
}
