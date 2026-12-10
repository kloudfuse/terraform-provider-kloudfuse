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

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/alerts"
	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

// eventsQuery is the GraphQL document in an events rule's query A.
func eventsQuery(r client.AlertRule) string {
	var env struct {
		Query string `json:"query"`
	}
	_ = json.Unmarshal([]byte(ruleExpr(r)), &env)
	return env.Query
}

func eventsExtraQuery(r client.AlertRule) map[string]any {
	var extra struct {
		Queries []map[string]any `json:"queries"`
	}
	_ = json.Unmarshal([]byte(ruleAnnotation(r, "extraData")), &extra)
	if len(extra.Queries) == 0 {
		return nil
	}
	return extra.Queries[0]
}

func TestAlertEvents_Lifecycle(t *testing.T) {
	ums := newFakeUMS(t)
	ums.addFolder("f1", "Team A")
	cfg := func(title, filters, extra string) string {
		return alertConfig(ums.URL(), `
  uid    = "ev"
  title  = "`+title+`"
  folder = "f1"
  events {
`+filters+`
`+extra+`
  }
  condition { threshold = 5 }
  contact_points = ["oncall"]
`)
	}
	k8s := `    filter {
      attribute = "source"
      operator  = "="
      values    = ["kubernetes"]
    }
    filter {
      attribute = "reason"
      operator  = "!="
      values    = ["Pulled", "Created"]
    }
    filter {
      operator = "search"
      values   = ["BackOff"]
    }`
	var stamp string
	importStep := resource.TestStep{ResourceName: alertAddr, ImportState: true, ImportStateId: "ev", ImportStateVerify: true}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: cfg("Back-offs", k8s, `    group_by = ["host"]`),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(alertAddr, "in_sync", "true"),
					checkAlert(ums, "ev", func(main, _ client.AlertRule) error {
						q := eventsQuery(main)
						for _, want := range []string{
							`filter: {and: [{eq: {name: "@source", value: "kubernetes"}}, {and: [{neq: {name: "reason", value: "Pulled"}}, {neq: {name: "reason", value: "Created"}}]}, {or: [{contains: {name: "@text", value: "BackOff"}}, {contains: {name: "@title", value: "BackOff"}}]}]}`,
							`groupBys: ["@host"],`, `countUnique: null,`, `durationSecs: 300,`, `topOrBottomK: { type: Top, k: 5 }`,
						} {
							if !strings.Contains(q, want) {
								return fmt.Errorf("query lacks %s:\n%s", want, q)
							}
						}
						a := ruleQueryA(main)
						ds, _ := a["model"].(map[string]any)["datasource"].(map[string]any)
						if a["datasourceUid"] != "kfuse-events-ds" || ds["type"] != "prometheus" || ruleAnnotation(main, "ruleType") != "events" {
							return fmt.Errorf("datasource %v, annotations %v", a["datasourceUid"], main.Annotations())
						}
						if eq := eventsExtraQuery(main); eq == nil || eq["operation"] != "count" {
							return fmt.Errorf("extraData = %s", ruleAnnotation(main, "extraData"))
						}
						stamp = alerts.QueryTimestamp(ruleExpr(main))
						if _, err := time.Parse("2006-01-02T15:04:05.000Z", stamp); err != nil {
							return fmt.Errorf("baked timestamp %q: %v", stamp, err)
						}
						return nil
					}),
				),
			},
			importStep,
			{
				// A change outside the query keeps the baked timestamp.
				PreConfig: func() { time.Sleep(10 * time.Millisecond) },
				Config:    cfg("Back-offs!", k8s, `    group_by = ["host"]`),
				Check: checkAlert(ums, "ev", func(main, _ client.AlertRule) error {
					if got := alerts.QueryTimestamp(ruleExpr(main)); got != stamp || main.Title() != "Back-offs!" {
						return fmt.Errorf("timestamp %q, was %q", got, stamp)
					}
					return nil
				}),
			},
			{
				// A query change takes the time of the write.
				PreConfig: func() { time.Sleep(10 * time.Millisecond) },
				Config: cfg("Back-offs!", k8s, `    group_by     = ["host", "reason"]
    count_unique = "involvedObject"
    limit        = { direction = "bottom", count = 10 }
    roll_up      = "5m"`),
				Check: checkAlert(ums, "ev", func(main, _ client.AlertRule) error {
					q := eventsQuery(main)
					if !strings.Contains(q, `countUnique: "involvedObject",`) || !strings.Contains(q, `topOrBottomK: { type: Bottom, k: 10 }`) {
						return fmt.Errorf("query:\n%s", q)
					}
					if got := alerts.QueryTimestamp(ruleExpr(main)); got == stamp {
						return fmt.Errorf("timestamp unchanged after a query change")
					}
					if eq := eventsExtraQuery(main); eq["rollup"] != "5m" || eq["operation"] != "distinctcount" {
						return fmt.Errorf("extraData = %s", ruleAnnotation(main, "extraData"))
					}
					return nil
				}),
			},
			importStep,
			{
				// An edit of the builder's query in the editor (extraData and query A) is drift.
				PreConfig: func() {
					ums.editAlertRule("ev", func(r client.AlertRule) {
						r.Annotations()["extraData"] = strings.Replace(ruleAnnotation(r, "extraData"), `"kubernetes"`, `"docker"`, 1)
					})
				},
				Config: cfg("Back-offs!", k8s, `    group_by     = ["host", "reason"]
    count_unique = "involvedObject"
    limit        = { direction = "bottom", count = 10 }
    roll_up      = "5m"`),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					expectChange("in_sync", false, true),
				}},
			},
		},
	})
}

func TestAlertEvents_ValidationErrors(t *testing.T) {
	ums := newFakeUMS(t)
	cases := []struct{ body, want string }{
		{`events {
    filter {
      attribute = "source"
      operator  = "="
    }
  }
  condition { threshold = 1 }`, `at least one value is required`},
		{`events {
    filter {
      attribute = "source"
      operator  = "exists"
      values    = ["x"]
    }
  }
  condition { threshold = 1 }`, `takes no values`},
		{`events {
    filter {
      attribute = "text"
      operator  = "search"
      values    = ["x"]
    }
  }
  condition { threshold = 1 }`, `names no attribute`},
		{`events {
    filter {
      operator = "="
      values   = ["x"]
    }
  }
  condition { threshold = 1 }`, `attribute is required`},
		{`events {
    filter {
      attribute = "duration"
      operator  = ">="
      values    = ["5"]
    }
  }
  condition { threshold = 1 }`, `value must be one of`},
		{`events { limit = { direction = "top", count = 7 } }
  condition { threshold = 1 }`, `count must be one of`},
		{`events { group_by = ["*"] }
  condition { threshold = 1 }`, `isn't a field to group by`},
		{`events {}
  anomaly { algorithm = "basic" }
  condition { threshold = 1 }`, `events alerts offer threshold detection only`},
		{`events {}
  metrics { query = "up" }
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

// An events rule the Kloudfuse UI wrote (a firebird fixture) imports from
// its extraData and moves into tf_<uid>, keeping its baked timestamp; one
// without extraData is refused.
func TestAlertEvents_ImportUIRule(t *testing.T) {
	ums := newFakeUMS(t)
	ums.addFolder("folder-1", "Team A")
	raw, err := os.ReadFile("../alerts/testdata/firebird/events_group_count_unique.json")
	if err != nil {
		t.Fatal(err)
	}
	var fx struct {
		Expected struct{ Main client.AlertRule } `json:"expected"`
	}
	if err := json.Unmarshal(raw, &fx); err != nil {
		t.Fatal(err)
	}
	const uid = "e0e0e0e0-0000-4000-8000-000000000001"
	main := fx.Expected.Main
	main["uid"], main["ruleGroup"] = uid, "Team_A_5m"
	bare, _ := deepCopyJSON(main).(map[string]any)
	bare["uid"] = "bare"
	delete(bare["annotations"].(map[string]any), "extraData") //nolint:forcetypeassert // fixture shape
	ums.withNotif(func(n *fakeNotifications) {
		n.rules = append(n.rules, main, bare)
		n.alerts().intervals[alertGroupKey{"folder-1", "Team_A_5m"}] = 300
	})
	stamp := alerts.QueryTimestamp(ruleExpr(main))
	cfg := func(id string) string {
		return alertConfig(ums.URL(), `
  uid            = "`+id+`"
  title          = "High CPU"
  folder         = "folder-1"
  window         = "1h"
  evaluate_every = "5m"
  events {
    filter {
      attribute = "event_type"
      operator  = "="
      values    = ["change"]
    }
    group_by     = ["source", "involvedObject"]
    count_unique = "host"
    limit        = { direction = "bottom", count = 25 }
    roll_up      = "5m"
  }
  condition {
    reducer            = "max"
    operator           = "lt"
    threshold          = 2
    recovery_threshold = 3
  }
  contact_points = ["oncall"]
  labels         = { team = "sre" }
`)
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: cfg("bare"), ResourceName: alertAddr, ImportState: true, ImportStateId: "bare",
				ExpectError: regexp.MustCompile(`no readable events extraData`),
			},
			{
				Config: cfg(uid), ResourceName: alertAddr, ImportState: true, ImportStateId: uid, ImportStatePersist: true,
				ImportStateCheck: func(states []*terraform.InstanceState) error {
					a := states[0].Attributes
					for k, v := range map[string]string{
						"events.filter.0.attribute": "event_type", "events.filter.0.values.0": "change", "events.group_by.1": "involvedObject",
						"events.count_unique": "host", "events.limit.direction": "bottom", "events.limit.count": "25", "events.roll_up": "5m",
						"in_sync": "false",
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
					if got := ums.rulesInGroup("folder-1", "tf_"+uid); len(got) != 1 {
						return fmt.Errorf("tf group = %v", got)
					}
					r := ums.alertRule(uid)
					if ruleExpr(r) != ruleExpr(fx.Expected.Main) || alerts.QueryTimestamp(ruleExpr(r)) != stamp {
						return fmt.Errorf("query A rewritten:\n%s\nfirebird wrote\n%s", ruleExpr(r), ruleExpr(fx.Expected.Main))
					}
					return nil
				},
			},
			{Config: cfg(uid), PlanOnly: true},
		},
	})
}

// TestAccAlertsEvents creates an events alert on a real install's Kubernetes
// events (any cluster Kloudfuse runs on reports its own), reads it back in
// sync, edits it, imports it and destroys it. Skips when the install has
// no Kubernetes events in the last hour. Needs TF_ACC=1 and an Admin token.
func TestAccAlertsEvents(t *testing.T) {
	if os.Getenv("TF_ACC") == "" {
		t.Skip("acceptance test: set TF_ACC=1")
	}
	testAccPreCheck(t)
	ts := time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
	body, _ := json.Marshal(map[string]any{"operationName": nil, "variables": map[string]any{}, "query": `{ eventCounts(countUnique: null, durationSecs: 3600, filter: {and: [{eq: {name: "@source", value: "kubernetes"}}]}, timestamp: "` + ts + `", topOrBottomK: { type: Top, k: 5 }) { count } }`})
	code, resp := rawRequest(t, "POST", "/events-query", body)
	if code != 200 {
		t.Fatalf("counting Kubernetes events: %d %s", code, resp)
	}
	var counts struct {
		Data struct {
			EventCounts []struct {
				Count float64 `json:"count"`
			} `json:"eventCounts"`
		} `json:"data"`
	}
	_ = json.Unmarshal([]byte(resp), &counts)
	total := 0.0
	for _, c := range counts.Data.EventCounts {
		total += c.Count
	}
	if total == 0 {
		t.Skip("no Kubernetes events in the last hour on this install, so there is nothing to alert on")
	}
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	uid := "tfaccev" + suffix[len(suffix)-10:]
	cfg := func(extra string) string {
		return `
resource "kloudfuse_folder" "a" {
  title = "tf-acc-alerts-events-` + suffix + `"
}

resource "kloudfuse_alert" "test" {
  uid    = "` + uid + `"
  title  = "tf-acc events alert ` + suffix + `"
  folder = kloudfuse_folder.a.uid
  events {
    filter {
      attribute = "source"
      operator  = "="
      values    = ["kubernetes"]
    }
` + extra + `
  }
  condition { threshold = 100000 }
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
				Config: cfg(`    group_by = ["reason"]
    filter {
      attribute = "severity"
      operator  = "!="
      values    = ["info"]
    }`),
				Check: resource.TestCheckResourceAttr(alertAddr, "in_sync", "true"),
			},
			{ResourceName: alertAddr, ImportState: true, ImportStateId: uid, ImportStateVerify: true},
		},
	})
}

// An update whose rule was deleted since the plan read it writes the time
// of this write into the query, not an empty timestamp; an unchanged query
// keeps its time, a changed one takes the write's.
func TestAlertEvents_UpdateQueryTimestamp(t *testing.T) {
	ums := newFakeUMS(t)
	c, err := client.New(client.Config{URL: ums.URL(), Token: "test-token"})
	if err != nil {
		t.Fatal(err)
	}
	r := &AlertResource{client: c}
	f := 1.0
	s := alerts.Spec{UID: "u", Title: "t", FolderUID: "f1", Window: "5m", EvaluateEvery: "1m", Stream: alerts.Events{},
		Condition: alerts.Condition{Threshold: &f}}
	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	stamp := client.AlertCreatedStamp(now)
	ctx := context.Background()
	gone, err := r.buildKeepingQueryTime(ctx, s, nil, now)
	if err != nil {
		t.Fatal(err)
	}
	if got := alerts.QueryTimestamp(queryExpr(&gone.main)); got != stamp {
		t.Errorf("rule gone: timestamp %q, want %q", got, stamp)
	}
	later := now.Add(time.Hour)
	kept, _ := r.buildKeepingQueryTime(ctx, s, &gone.main, later)
	if got := alerts.QueryTimestamp(queryExpr(&kept.main)); got != stamp {
		t.Errorf("unchanged query: timestamp %q, want %q", got, stamp)
	}
	s.Stream = alerts.Events{GroupBy: []string{"host"}}
	changed, _ := r.buildKeepingQueryTime(ctx, s, &gone.main, later)
	if got := alerts.QueryTimestamp(queryExpr(&changed.main)); got != client.AlertCreatedStamp(later) {
		t.Errorf("changed query: timestamp %q", got)
	}
}
