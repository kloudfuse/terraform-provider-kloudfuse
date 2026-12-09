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

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/alerts"
	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

// tracesQuery is the GraphQL document in a traces rule's query A.
func tracesQuery(r client.AlertRule) string { return eventsQuery(r) }

func tracesExtra(r client.AlertRule) map[string]any {
	var out map[string]any
	_ = json.Unmarshal([]byte(ruleAnnotation(r, "extraData")), &out)
	return out
}

func TestAlertTraces_Lifecycle(t *testing.T) {
	ums := newFakeUMS(t)
	ums.addFolder("f1", "Team A")
	cfg := func(body string) string {
		return providerConfig(ums.URL()) + `
data "kloudfuse_apm_service" "checkout" {
  name         = "checkout"
  match_labels = { namespace = "prod" }
}

resource "kloudfuse_alert" "test" {
  uid    = "tr"
  title  = "Slow checkout"
  folder = "f1"
  traces {
    filter {
      attribute = "service_name"
      operator  = "="
      values    = [data.kloudfuse_apm_service.checkout.name]
    }
` + body + `
  }
  condition { threshold = 2000000000 }
  contact_points = ["oncall"]
}
`
	}
	importStep := resource.TestStep{ResourceName: alertAddr, ImportState: true, ImportStateId: "tr", ImportStateVerify: true}
	var stamp string
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: cfg(`    filter {
      attribute = "duration_ns"
      operator  = ">="
      values    = ["500ms"]
    }
    span_filter = "service_entry_span"
    aggregate   = "p99"
    measure     = "duration_ns"
    group_by    = ["span_name"]
    limit       = { direction = "top", count = 10 }`),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(alertAddr, "in_sync", "true"),
					checkAlert(ums, "tr", func(main, _ client.AlertRule) error {
						q := tracesQuery(main)
						for _, want := range []string{
							`aggregateTimeSeries(`, `aggregation: "p99"`, `aggregationField: "duration_ns"`,
							`filter: { and: [{attributeFilter: {eq: {key: "span_service_entry", value: "true"}}},{attributeFilter: {eq: {key: "service_name", value: "checkout"}}},{durationFilter: {lowerBound: 500000000}}] }`,
							`groupBy: ["span_name"]`, `rollUpSeconds: 20`, `durationSecs: 300`,
						} {
							if !strings.Contains(q, want) {
								return fmt.Errorf("query lacks %s:\n%s", want, q)
							}
						}
						a := ruleQueryA(main)
						if a["datasourceUid"] != "kfuse-trace-ds" || ruleAnnotation(main, "ruleType") != "traces" {
							return fmt.Errorf("datasource %v, annotations %v", a["datasourceUid"], main.Annotations())
						}
						extra := tracesExtra(main)
						if extra["spanFilter"] != "service_entry_span" || extra["_seriesLimit"] == nil {
							return fmt.Errorf("extraData = %s", ruleAnnotation(main, "extraData"))
						}
						stamp = alerts.QueryTimestamp(ruleExpr(main))
						return nil
					}),
				),
			},
			importStep,
			{
				// errors_only: the APM Errors chart's query, with its own GraphQL field.
				PreConfig: func() { time.Sleep(10 * time.Millisecond) },
				Config: cfg(`    filter {
      attribute = "error.type"
      operator  = "!~"
      values    = ["Timeout.*"]
    }
    errors_only = true`),
				Check: checkAlert(ums, "tr", func(main, _ client.AlertRule) error {
					q := tracesQuery(main)
					if !strings.Contains(q, "aggregateTraceErrors(") || !strings.Contains(q, `{attributeFilter: {nregex: {key: "error.type", value: "Timeout.*"}}}`) {
						return fmt.Errorf("query:\n%s", q)
					}
					if tracesExtra(main)["_errorsOnly"] != true || alerts.QueryTimestamp(ruleExpr(main)) == stamp {
						return fmt.Errorf("extraData %s, timestamp %q", ruleAnnotation(main, "extraData"), stamp)
					}
					return nil
				}),
			},
			importStep,
			{
				// Legacy filter state: `=` merged per facet, regexes kept apart, exists in its own shape.
				Config: cfg(`    filter {
      attribute = "service_name"
      operator  = "="
      values    = ["payments"]
    }
    filter {
      attribute = "http.route"
      operator  = "=~"
      values    = ["/api/.*", "/v2/.*"]
    }
    filter {
      attribute = "db.statement"
      operator  = "not_exists"
    }
    roll_up = "1m"`),
				Check: checkAlert(ums, "tr", func(main, _ client.AlertRule) error {
					extra := ruleAnnotation(main, "extraData")
					for _, want := range []string{
						`{"disabled":false,"type":"selectedFacetValue","value":{"facet":"service_name","operator":"=","values":{"checkout":1,"payments":1}}}`,
						`{"disabled":false,"type":"keyExists","value":{"facet":"db.statement","operator":"!="}}`,
						`"rollup":"1m"`,
						// One chip, one pattern: separate regex chips would AND.
						`{"facet":"http.route","operator":"=~","values":{"(/api/.*)|(/v2/.*)":1}}`,
					} {
						if !strings.Contains(extra, want) {
							return fmt.Errorf("extraData lacks %s:\n%s", want, extra)
						}
					}
					if !strings.Contains(tracesQuery(main), `{regex: {key: "http.route", value: "(/api/.*)|(/v2/.*)"}}`) {
						return fmt.Errorf("query:\n%s", tracesQuery(main))
					}
					if !strings.Contains(tracesQuery(main), "rollUpSeconds: 60") {
						return fmt.Errorf("query:\n%s", tracesQuery(main))
					}
					return nil
				}),
			},
			{
				// Import reads each `=` value back as a filter of its own (legacy
				// stores one entry per value), which writes the same rule; the
				// regex alternation reads back as its values.
				ResourceName: alertAddr, ImportState: true, ImportStateId: "tr",
				ImportStateCheck: func(states []*terraform.InstanceState) error {
					a := states[0].Attributes
					for k, v := range map[string]string{
						"traces.filter.#": "4", "traces.filter.0.values.0": "checkout", "traces.filter.1.values.0": "payments",
						"traces.filter.2.values.0": "/api/.*", "traces.filter.2.values.1": "/v2/.*",
						"traces.filter.3.operator": "not_exists", "traces.roll_up": "1m", "in_sync": "true",
					} {
						if a[k] != v {
							return fmt.Errorf("%s = %q, want %q", k, a[k], v)
						}
					}
					return nil
				},
			},
			{
				// An edit to the builder query in the editor is drift.
				PreConfig: func() {
					ums.editAlertRule("tr", func(r client.AlertRule) {
						r.Annotations()["extraData"] = strings.Replace(ruleAnnotation(r, "extraData"), `"payments":1`, `"orders":1`, 1)
					})
				},
				Config: cfg(`    filter {
      attribute = "service_name"
      operator  = "="
      values    = ["payments"]
    }
    filter {
      attribute = "http.route"
      operator  = "=~"
      values    = ["/api/.*", "/v2/.*"]
    }
    filter {
      attribute = "db.statement"
      operator  = "not_exists"
    }
    roll_up = "1m"`),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					expectChange("in_sync", false, true),
				}},
			},
		},
	})
}

func TestAlertTraces_ValidationErrors(t *testing.T) {
	ums := newFakeUMS(t)
	cases := []struct{ body, want string }{
		{`traces {
    filter {
      attribute = "span_name"
      operator  = ">="
      values    = ["5"]
    }
  }
  condition { threshold = 1 }`, `compares span durations only`},
		{`traces {
    filter {
      attribute = "duration_ns"
      operator  = "<="
      values    = ["fast"]
    }
  }
  condition { threshold = 1 }`, `isn't a duration`},
		{`traces {
    filter {
      attribute = "env"
      operator  = "="
      values    = ["prod"]
    }
    filter {
      attribute = "env"
      operator  = "!="
      values    = ["prod"]
    }
  }
  condition { threshold = 1 }`, `both included and excluded for every value`},
		{`traces { aggregate = "p95" }
  condition { threshold = 1 }`, `the only one traces have is duration_ns`},
		{`traces {
    filter {
      operator = "search"
      values   = ["x"]
    }
  }
  condition { threshold = 1 }`, `value must be one of`},
		{`traces {
    errors_only = true
    group_by    = ["span_name"]
  }
  condition { threshold = 1 }`, `errors-only alert is the APM Errors chart's query`},
		{`traces { group_by = ["a\"b"] }
  condition { threshold = 1 }`, `can't be a measure or group-by`},
		{`traces { limit = { direction = "up", count = 5 } }
  condition { threshold = 1 }`, `direction must be`},
		{`traces {}
  outliers {}
  condition {}`, `traces alerts offer threshold detection only`},
		{`traces {}
  events {}
  condition { threshold = 1 }`, `Conflicting stream blocks`},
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

// A traces rule the Kloudfuse UI wrote (a firebird fixture) imports from
// its legacy-shaped extraData and moves into tf_<uid>; one on another
// datasource, or without extraData, is refused.
func TestAlertTraces_ImportUIRule(t *testing.T) {
	ums := newFakeUMS(t)
	ums.addFolder("folder-1", "Team A")
	raw, err := os.ReadFile("../alerts/testdata/firebird/traces_filters_all_ops.json")
	if err != nil {
		t.Fatal(err)
	}
	var fx struct {
		Expected struct{ Main client.AlertRule } `json:"expected"`
	}
	if err := json.Unmarshal(raw, &fx); err != nil {
		t.Fatal(err)
	}
	const uid = "7c7c7c7c-0000-4000-8000-000000000001"
	main := fx.Expected.Main
	main["uid"], main["ruleGroup"] = uid, "Team_A_1m"
	elsewhere, _ := deepCopyJSON(main).(map[string]any)
	elsewhere["uid"] = "elsewhere"
	elsewhere["data"].([]any)[0].(map[string]any)["datasourceUid"] = "tempo-ds" //nolint:forcetypeassert // fixture shape
	bare, _ := deepCopyJSON(main).(map[string]any)
	bare["uid"] = "bare"
	delete(bare["annotations"].(map[string]any), "extraData") //nolint:forcetypeassert // fixture shape
	ums.withNotif(func(n *fakeNotifications) {
		n.rules = append(n.rules, main, elsewhere, bare)
		n.alerts().intervals[alertGroupKey{"folder-1", "Team_A_1m"}] = 60
	})
	cfg := func(id string) string {
		return alertConfig(ums.URL(), `
  uid    = "`+id+`"
  title  = "High CPU"
  folder = "folder-1"
  traces {
    filter {
      attribute = "service_name"
      operator  = "="
      values    = ["checkout"]
    }
    filter {
      attribute = "service_name"
      operator  = "="
      values    = ["payments"]
    }
    filter {
      attribute = "span_name"
      operator  = "!="
      values    = ["GET /health"]
    }
    filter {
      attribute = "http.route"
      operator  = "=~"
      values    = ["/api/.*"]
    }
    filter {
      attribute = "k8s.namespace"
      operator  = "!~"
      values    = ["kube-.*"]
    }
    filter {
      attribute = "k8s.namespace"
      operator  = "!~"
      values    = ["test-.*"]
    }
    filter {
      attribute = "error"
      operator  = "exists"
    }
    filter {
      attribute = "db.statement"
      operator  = "not_exists"
    }
    filter {
      attribute = "duration_ns"
      operator  = ">="
      values    = ["500ms"]
    }
    filter {
      attribute = "duration_ms"
      operator  = "<="
      values    = ["2500ms"]
    }
    filter {
      attribute = "$.http.status_code"
      operator  = "="
      values    = ["500"]
    }
    filter {
      attribute = "trace_id"
      operator  = "="
      values    = ["4bf92f3577b34da6a3ce929d0e0e4736"]
    }
    filter {
      attribute = "parentSpanId"
      operator  = "="
      values    = [""]
    }
  }
  condition { threshold = 1 }
  contact_points = ["oncall"]
  labels         = { team = "sre" }
`)
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg("bare"), ResourceName: alertAddr, ImportState: true, ImportStateId: "bare", ExpectError: regexp.MustCompile(`no readable traces extraData`)},
			{Config: cfg("elsewhere"), ResourceName: alertAddr, ImportState: true, ImportStateId: "elsewhere", ExpectError: regexp.MustCompile(`(?s)queries datasource "tempo-ds"`)},
			{
				Config: cfg(uid), ResourceName: alertAddr, ImportState: true, ImportStateId: uid, ImportStatePersist: true,
				ImportStateCheck: func(states []*terraform.InstanceState) error {
					a := states[0].Attributes
					for k, v := range map[string]string{
						"traces.filter.#": "13", "traces.filter.8.operator": ">=", "traces.filter.8.values.0": "500ms",
						"traces.filter.10.attribute": "$.http.status_code", "in_sync": "false",
					} {
						if a[k] != v {
							return fmt.Errorf("%s = %q, want %q", k, a[k], v)
						}
					}
					return nil
				},
			},
			{
				Config: cfg(uid),
				Check: func(*terraform.State) error {
					r := ums.alertRule(uid)
					if ruleExpr(r) != ruleExpr(fx.Expected.Main) || ruleAnnotation(r, "extraData") != ruleAnnotation(fx.Expected.Main, "extraData") {
						return fmt.Errorf("rule rewritten:\n%s\n%s", ruleExpr(r), ruleAnnotation(r, "extraData"))
					}
					return nil
				},
			},
			{Config: cfg(uid), PlanOnly: true},
		},
	})
}

// TestAccAlertsTraces picks a real APM service with kloudfuse_apm_service
// and creates a p99-duration traces alert on its service-entry spans, reads
// it back in sync, edits it, imports it and destroys it. Skips when no
// service reported traces in the last hour. Needs TF_ACC=1 and an Admin token.
func TestAccAlertsTraces(t *testing.T) {
	if os.Getenv("TF_ACC") == "" {
		t.Skip("acceptance test: set TF_ACC=1")
	}
	testAccPreCheck(t)
	c, err := client.New(client.Config{URL: strings.TrimSpace(testAccURL()), Token: os.Getenv(envToken)})
	if err != nil {
		t.Fatal(err)
	}
	services, err := c.ListAPMServices(t.Context(), time.Now(), client.APMServicesWindow)
	if err != nil {
		t.Fatalf("listing APM services: %v", err)
	}
	if len(services) == 0 {
		t.Skip("no service reported traces in the last hour on this install, so there is nothing to alert on")
	}
	svc := services[0]
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	uid := "tfacctr" + suffix[len(suffix)-10:]
	cfg := func(extra string) string {
		return `
resource "kloudfuse_folder" "a" {
  title = "tf-acc-alerts-traces-` + suffix + `"
}

resource "kloudfuse_alert" "test" {
  uid    = "` + uid + `"
  title  = "tf-acc traces alert ` + suffix + `"
  folder = kloudfuse_folder.a.uid
  traces {
    filter {
      attribute = "service_hash"
      operator  = "="
      values    = ["` + svc.Hash + `"]
    }
    span_filter = "service_entry_span"
    aggregate   = "p99"
    measure     = "duration_ns"
` + extra + `
  }
  condition { threshold = 100000000000 }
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
				Config: cfg(""),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(alertAddr, "in_sync", "true"),
					resource.TestCheckResourceAttr(alertAddr, "managed", "true"),
				),
			},
			{Config: cfg(""), PlanOnly: true},
			{
				Config: cfg(`    group_by = ["span_name"]
    filter {
      attribute = "duration_ns"
      operator  = ">="
      values    = ["100ms"]
    }`),
				Check: resource.TestCheckResourceAttr(alertAddr, "in_sync", "true"),
			},
			{ResourceName: alertAddr, ImportState: true, ImportStateId: uid, ImportStateVerify: true},
		},
	})
}
