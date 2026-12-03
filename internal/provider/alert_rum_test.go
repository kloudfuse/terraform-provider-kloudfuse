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

func rumExtra(r client.AlertRule) map[string]any {
	var out map[string]any
	_ = json.Unmarshal([]byte(ruleAnnotation(r, "extraData")), &out)
	return out
}

func TestRumApplicationDataSource(t *testing.T) {
	ums := newFakeUMS(t)
	ds := func(name string) string {
		return providerConfig(ums.URL()) + `
data "kloudfuse_rum_application" "x" {
  name = "` + name + `"
}
`
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: ds("web"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("data.kloudfuse_rum_application.x", "id", "app-web-1"),
					resource.TestCheckResourceAttr("data.kloudfuse_rum_application.x", "type", "browser"),
				),
			},
			{Config: ds("mobile"), ExpectError: regexp.MustCompile(`(?s)2 RUM applications are named "mobile".*id app-android-1, type android.*id app-ios-1, type ios`)},
			{Config: ds("nope"), ExpectError: regexp.MustCompile(`(?s)No RUM application named "nope". Applications:.*"mobile".*"web" \(id app-web-1`)},
			{
				// rum-query-service answers [] when there are no applications.
				PreConfig:   func() { ums.withRum(func(r *fakeRum) { r.apps = nil }) },
				Config:      ds("web"),
				ExpectError: regexp.MustCompile(`this install has no RUM applications`),
			},
			{
				PreConfig:   func() { ums.withRum(func(r *fakeRum) { r.errorMessage = "Could not load the application list" }) },
				Config:      ds("web"),
				ExpectError: regexp.MustCompile(`(?s)Failed to list RUM applications.*Could not load the application list`),
			},
		},
	})
}

func TestAlertRum_Lifecycle(t *testing.T) {
	ums := newFakeUMS(t)
	ums.addFolder("f1", "Team A")
	cfg := func(body string) string {
		return providerConfig(ums.URL()) + `
data "kloudfuse_rum_application" "web" {
  name = "web"
}

resource "kloudfuse_alert" "test" {
  uid    = "rum"
  title  = "Slow pages"
  folder = "f1"
  rum {
    application = data.kloudfuse_rum_application.web.id
` + body + `
  }
  condition { threshold = 2500 }
  contact_points = ["oncall"]
}
`
	}
	importStep := resource.TestStep{ResourceName: alertAddr, ImportState: true, ImportStateId: "rum", ImportStateVerify: true}
	var stamp string
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: cfg(`    aggregate = "p75"
    measure   = "view.largest_contentful_paint"
    group_by  = ["view.url_path"]
    limit     = { direction = "bottom", count = 25 }
    roll_up   = "1m"`),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(alertAddr, "in_sync", "true"),
					checkAlert(ums, "rum", func(main, _ client.AlertRule) error {
						q := eventsQuery(main)
						for _, want := range []string{
							"timeSeries(", "eventType: VIEW,", `filter: {and: [{attributeFilter: {eq: {key: "application.id", value: "app-web-1"}}}]}`,
							"rollupSeconds: 60", `aggregate: { field: "view.largest_contentful_paint", aggregation: "percentile75" }`,
							`groupBy: [{ field: "view.url_path", limit: 25, sort: { order: "bottom", aggregation: "percentile75", field: "view.largest_contentful_paint" } }]`,
						} {
							if !strings.Contains(q, want) {
								return fmt.Errorf("query lacks %s:\n%s", want, q)
							}
						}
						a := ruleQueryA(main)
						model, _ := a["model"].(map[string]any)
						dsRef, _ := model["datasource"].(map[string]any)
						if a["datasourceUid"] != "kfuse-rum-ds" || dsRef["type"] != "rum" || ruleAnnotation(main, "ruleType") != "rum" {
							return fmt.Errorf("datasource %v %v, ruleType %s", a["datasourceUid"], dsRef, ruleAnnotation(main, "ruleType"))
						}
						scope, _ := rumExtra(main)["rumSpecificData"].(map[string]any)
						if scope["applicationFilter"] != "app-web-1" || scope["eventType"] != "VIEW" || scope["rumQueryType"] != "query" || scope["searches"] == nil {
							return fmt.Errorf("extraData = %s", ruleAnnotation(main, "extraData"))
						}
						stamp = alerts.QueryTimestamp(ruleExpr(main))
						return nil
					}),
				),
			},
			importStep,
			{
				// Every operator, on ERROR events, counted per source.
				PreConfig: func() { time.Sleep(10 * time.Millisecond) },
				Config: cfg(`    event_type = "ERROR"
    filter {
      attribute = "error.source"
      operator  = "="
      values    = ["network", "source"]
    }
    filter {
      attribute = "browser.name"
      operator  = "!="
      values    = ["Safari"]
    }
    filter {
      attribute = "view.url_path"
      operator  = "=~"
      values    = ["/checkout.*"]
    }
    filter {
      attribute = "os.name"
      operator  = "!~"
      values    = ["iOS.*"]
    }
    filter {
      attribute = "error.time_since_app_start"
      operator  = ">="
      values    = ["1000"]
    }
    filter {
      attribute = "error.time_since_app_start"
      operator  = "<="
      values    = ["1e5"]
    }
    group_by = ["error.source"]`),
				Check: checkAlert(ums, "rum", func(main, _ client.AlertRule) error {
					q := eventsQuery(main)
					want := `filter: {and: [{or: [{attributeFilter: {eq: {key: "error.source", value: "network"}}}{attributeFilter: {eq: {key: "error.source", value: "source"}}}]}` +
						`{attributeFilter: {neq: {key: "browser.name", value: "Safari"}}}` +
						`{rangeFilter: {key: "error.time_since_app_start", min: 1000, max: 100000}}` +
						`{attributeFilter: {eq: {key: "application.id", value: "app-web-1"}}}` +
						`{attributeFilter: {regex: {key: "view.url_path", value: "/checkout.*"}}}` +
						`{attributeFilter: {nregex: {key: "os.name", value: "iOS.*"}}}]}`
					if !strings.Contains(q, want) || !strings.Contains(q, "eventType: ERROR,") {
						return fmt.Errorf("query:\n%s", q)
					}
					if alerts.QueryTimestamp(ruleExpr(main)) == stamp {
						return fmt.Errorf("timestamp kept across a query change: %s", stamp)
					}
					return nil
				}),
			},
			importStep,
			{
				// An edit to the builder query in the editor is drift.
				PreConfig: func() {
					ums.editAlertRule("rum", func(r client.AlertRule) {
						r.Annotations()["extraData"] = strings.ReplaceAll(ruleAnnotation(r, "extraData"), `"Safari"`, `"Edge"`)
					})
				},
				Config: cfg(`    event_type = "ERROR"`),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					expectChange("in_sync", false, true),
				}},
			},
		},
	})
}

func TestAlertRum_ValidationErrors(t *testing.T) {
	ums := newFakeUMS(t)
	filter := func(attr, op, value string) string {
		return `filter {
      attribute = "` + attr + `"
      operator  = "` + op + `"
      values    = ["` + value + `"]
    }
`
	}
	cases := []struct{ body, want string }{
		{`rum {
    ` + filter("browser.name", ">=", "5") + ` }
  condition { threshold = 1 }`, `compares a numeric measure`},
		{`rum {
    ` + filter("view.loading_time", "<=", "12ms") + ` }
  condition { threshold = 1 }`, `"12ms" isn't a number`},
		{`rum {
    ` + filter("view.loading_time", ">=", "1") + filter("view.loading_time", ">=", "2") + ` }
  condition { threshold = 1 }`, `already has a >= bound`},
		{`rum {
    ` + filter("browser.name", "=", "Chrome") + filter("browser.name", "!=", "Safari") + ` }
  condition { threshold = 1 }`, `has both = and != filters`},
		{`rum {
    ` + filter("view.name", "!~", "a OR b") + ` }
  condition { threshold = 1 }`, `(?s)for !~\s+matches nearly everything`},
		{`rum { aggregate = "p95" }
  condition { threshold = 1 }`, `p95 aggregates a numeric measure, such as`},
		{`rum {
    aggregate = "avg"
    measure   = "browser.name"
  }
  condition { threshold = 1 }`, `browser.name is a string dimension`},
		{`rum { event_type = "PAGE" }
  condition { threshold = 1 }`, `value must be one of`},
		{`rum {
    ` + filter("x", "exists", "") + ` }
  condition { threshold = 1 }`, `value must be one of`},
		{`rum { group_by = ["a\"b"] }
  condition { threshold = 1 }`, `can't be a measure or group-by`},
		{`rum { limit = { direction = "top", count = 7 } }
  condition { threshold = 1 }`, `count must be one of`},
		{`rum {}
  outliers {}
  condition {}`, `RUM alerts offer threshold detection only`},
		{`rum {}
  traces {}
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

// A RUM rule the Kloudfuse UI wrote (a firebird fixture) imports from its
// extraData and moves into tf_<uid> without a rewrite; one started from a
// performance chart, one on another datasource, or one without extraData
// is refused.
func TestAlertRum_ImportUIRule(t *testing.T) {
	ums := newFakeUMS(t)
	ums.addFolder("folder-1", "Team A")
	fixture := func(name string) client.AlertRule {
		raw, err := os.ReadFile("../alerts/testdata/firebird/" + name + ".json")
		if err != nil {
			t.Fatal(err)
		}
		var fx struct {
			Expected struct{ Main client.AlertRule } `json:"expected"`
		}
		if err := json.Unmarshal(raw, &fx); err != nil {
			t.Fatal(err)
		}
		return fx.Expected.Main
	}
	const uid = "7c7c7c7c-0000-4000-8000-000000000002"
	main := fixture("rum_filters_all_ops")
	main["uid"], main["ruleGroup"] = uid, "Team_A_1m"
	series := fixture("rum_series_operation")
	series["uid"], series["ruleGroup"] = "series", "Team_A_1m"
	elsewhere, _ := deepCopyJSON(main).(map[string]any)
	elsewhere["uid"] = "elsewhere"
	elsewhere["data"].([]any)[0].(map[string]any)["datasourceUid"] = "rum-explorer-ds" //nolint:forcetypeassert // fixture shape
	bare, _ := deepCopyJSON(main).(map[string]any)
	bare["uid"] = "bare"
	delete(bare["annotations"].(map[string]any), "extraData") //nolint:forcetypeassert // fixture shape
	ums.withNotif(func(n *fakeNotifications) {
		n.rules = append(n.rules, main, series, elsewhere, bare)
		n.alerts().intervals[alertGroupKey{"folder-1", "Team_A_1m"}] = 60
	})
	cfg := func(id string) string {
		return alertConfig(ums.URL(), `
  uid    = "`+id+`"
  title  = "High CPU"
  folder = "folder-1"
  rum {
    application = "app-web-1"
    filter {
      attribute = "browser.name"
      operator  = "="
      values    = ["Chrome", "Firefox"]
    }
    filter {
      attribute = "geo.country"
      operator  = "!="
      values    = ["US", "CA"]
    }
    filter {
      attribute = "view.url_path"
      operator  = "=~"
      values    = ["/checkout.*"]
    }
    filter {
      attribute = "view.name"
      operator  = "=~"
      values    = ["a OR b"]
    }
    filter {
      attribute = "os.name"
      operator  = "!~"
      values    = ["iOS.*"]
    }
    filter {
      attribute = "view.loading_time"
      operator  = ">="
      values    = ["1500.50"]
    }
    filter {
      attribute = "view.loading_time"
      operator  = "<="
      values    = ["1e4"]
    }
    filter {
      attribute = "view.error.count"
      operator  = ">="
      values    = ["1"]
    }
  }
  condition { threshold = 3 }
  contact_points = ["oncall"]
  labels         = { team = "sre" }
`)
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg("bare"), ResourceName: alertAddr, ImportState: true, ImportStateId: "bare", ExpectError: regexp.MustCompile(`no readable RUM extraData`)},
			{Config: cfg("series"), ResourceName: alertAddr, ImportState: true, ImportStateId: "series", ExpectError: regexp.MustCompile(`(?s)created from a RUM performance\s+chart and watches the error\s+rate`)},
			{Config: cfg("elsewhere"), ResourceName: alertAddr, ImportState: true, ImportStateId: "elsewhere", ExpectError: regexp.MustCompile(`(?s)queries datasource "rum-explorer-ds"`)},
			{
				Config: cfg(uid), ResourceName: alertAddr, ImportState: true, ImportStateId: uid, ImportStatePersist: true,
				ImportStateCheck: func(states []*terraform.InstanceState) error {
					a := states[0].Attributes
					for k, v := range map[string]string{
						"rum.application": "app-web-1", "rum.filter.#": "8", "rum.filter.0.values.#": "2", "rum.filter.0.values.1": "Firefox",
						"rum.filter.5.operator": ">=", "rum.filter.5.values.0": "1500.50", "rum.event_type": "", "in_sync": "false",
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
					if alerts.QueryTimestamp(ruleExpr(r)) != alerts.QueryTimestamp(ruleExpr(main)) || ruleAnnotation(r, "extraData") != ruleAnnotation(main, "extraData") || r["ruleGroup"] != "tf_"+uid {
						return fmt.Errorf("rule rewritten:\n%s\n%s", ruleExpr(r), ruleAnnotation(r, "extraData"))
					}
					return nil
				},
			},
			{Config: cfg(uid), PlanOnly: true},
		},
	})
}

// TestAccAlertsRum picks the first RUM application with
// kloudfuse_rum_application and creates a p75 view loading time alert on
// it, reads it back in sync, edits it, imports it and destroys it. Skips
// when the install has no RUM application. Needs TF_ACC=1 and an Admin token.
func TestAccAlertsRum(t *testing.T) {
	if os.Getenv("TF_ACC") == "" {
		t.Skip("acceptance test: set TF_ACC=1")
	}
	testAccPreCheck(t)
	c, err := client.New(client.Config{URL: strings.TrimSpace(testAccURL()), Token: os.Getenv(envToken)})
	if err != nil {
		t.Fatal(err)
	}
	// The data source needs RUM on this install (config-mgmt-service's
	// capabilities report it unavailable when the RUM stream is off).
	caps, err := c.GetCapabilities(t.Context())
	if err != nil {
		t.Fatalf("reading capabilities: %v", err)
	}
	if rc := caps.Lookup("kloudfuse_rum_application", "data_source"); rc == nil || !rc.Available {
		reason := "not listed (config-mgmt-service predates it)"
		if rc != nil && rc.Reason != nil {
			reason = *rc.Reason
		}
		t.Skipf("kloudfuse_rum_application is unavailable on this install: %s", reason)
	}
	apps, err := c.ListRumApplications(t.Context())
	if err != nil {
		t.Fatalf("listing RUM applications: %v", err)
	}
	if len(apps) == 0 {
		t.Skip("this install has no RUM application, so there is nothing to alert on")
	}
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	uid := "tfaccrum" + suffix[len(suffix)-10:]
	cfg := func(extra string) string {
		return `
data "kloudfuse_rum_application" "app" {
  name = "` + apps[0].Name + `"
}

resource "kloudfuse_folder" "a" {
  title = "tf-acc-alerts-rum-` + suffix + `"
}

resource "kloudfuse_alert" "test" {
  uid    = "` + uid + `"
  title  = "tf-acc RUM alert ` + suffix + `"
  folder = kloudfuse_folder.a.uid
  rum {
    application = data.kloudfuse_rum_application.app.id
    aggregate   = "p75"
    measure     = "view.loading_time"
` + extra + `
  }
  condition { threshold = 100000000000 }
  window         = "10m"
  evaluate_every = "5m"
  labels         = { team = "tf-acc" }
}
`
	}
	if len(apps) > 1 && apps[0].Name == apps[1].Name {
		t.Skipf("the first RUM application's name, %q, is shared, so the data source can't pick it", apps[0].Name)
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
				Config: cfg(`    group_by = ["view.url_path"]
    filter {
      attribute = "view.loading_time"
      operator  = ">="
      values    = ["100000000"]
    }`),
				Check: resource.TestCheckResourceAttr(alertAddr, "in_sync", "true"),
			},
			{ResourceName: alertAddr, ImportState: true, ImportStateId: uid, ImportStateVerify: true},
		},
	})
}
