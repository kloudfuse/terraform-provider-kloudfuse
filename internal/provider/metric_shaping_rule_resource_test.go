package provider

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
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

const shapingAddr = "kloudfuse_metric_shaping_rule.test"

func shapingConfig(url, body string) string {
	return providerConfig(url) + `
resource "kloudfuse_metric_shaping_rule" "test" {
` + body + `
}
`
}

func shapingID(s *terraform.State) (string, error) {
	rs, ok := s.RootModule().Resources[shapingAddr]
	if !ok {
		return "", fmt.Errorf("%s not in state", shapingAddr)
	}
	return rs.Primary.ID, nil
}

// checkShaping checks the stored rule, and the input of the last write.
func checkShaping(ums *fakeUMS, fn func(r *client.MetricShapingRule, last map[string]any) error) resource.TestCheckFunc {
	return func(s *terraform.State) error {
		id, err := shapingID(s)
		if err != nil {
			return err
		}
		var r *client.MetricShapingRule
		var last map[string]any
		ums.withConfig(func() {
			st := shapingState(ums)
			if st.rules[id] != nil {
				r = copyRule(st.rules[id])
			}
			last = st.lastInput
		})
		if r == nil {
			return fmt.Errorf("rule %s not stored", id)
		}
		return fn(r, last)
	}
}

// rawShapingWrite posts a mutation to the fake as the UI would: without the
// managed-by header.
func rawShapingWrite(t *testing.T, url, query string, vars map[string]any) string {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"query": query, "variables": vars})
	req, _ := http.NewRequest(http.MethodPost, url+"/config/graph/api", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer test-token")
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return string(b)
}

const shapingGaugeRule = `
  destination_metric_name = "http_inflight"
  source_metric_name      = "http_inflight_requests"
  source_metric_type      = "GAUGE"
  aggregations            = ["MAX", "AVG"]
  label_operation         = "BY"
  labels                  = ["service", "namespace"]
  folder                  = "f1"
  filters = [
    { label = "env", op = "EQUALS", value = "prod" },
    { label = "pod", op = "REGEX", value = "api-.+" },
  ]
`

func TestMetricShapingRule_Lifecycle(t *testing.T) {
	ums := newFakeUMS(t)
	var firstID string
	updated := `
  destination_metric_name = "http_inflight"
  source_metric_name      = "http_inflight_requests"
  source_metric_type      = "GAUGE"
  aggregations            = ["SUM"]
  label_operation         = "WITHOUT"
  labels                  = ["pod"]
  folder                  = "f2"
  interval                = "5m"
`
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		CheckDestroy: func(*terraform.State) error {
			var n int
			ums.withConfig(func() { n = len(shapingState(ums).rules) })
			if n != 0 {
				return fmt.Errorf("%d rules left", n)
			}
			ums.mu.Lock()
			defer ums.mu.Unlock()
			for k, v := range ums.markers {
				if v && strings.HasPrefix(k, client.ManagedTypeMetricShapingRule+"/") {
					return fmt.Errorf("marker %s left", k)
				}
			}
			return nil
		},
		Steps: []resource.TestStep{
			{
				Config: shapingConfig(ums.URL(), shapingGaugeRule),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(shapingAddr, "managed", "true"),
					resource.TestCheckResourceAttr(shapingAddr, "interval", "1m"),
					resource.TestCheckResourceAttr(shapingAddr, "keep_original", "false"),
					resource.TestCheckResourceAttr(shapingAddr, "enabled", "true"),
					resource.TestCheckResourceAttr(shapingAddr, "filters.#", "2"),
					resource.TestCheckResourceAttr(shapingAddr, "labels.0", "service"),
					func(s *terraform.State) (err error) {
						firstID, err = shapingID(s)
						if err == nil && !ums.isMarked(client.ManagedTypeMetricShapingRule, firstID) {
							err = fmt.Errorf("rule %s not locked", firstID)
						}
						return err
					},
					checkShaping(ums, func(r *client.MetricShapingRule, last map[string]any) error {
						if r.DestinationMetricName != "http_inflight" || r.SourceMetricType != "GAUGE" || r.FolderID != "f1" || !r.Enabled {
							return fmt.Errorf("rule = %+v", r)
						}
						if fmt.Sprint(last["aggregations"]) != "[AVG MAX]" || last["interval"] != "1m" || last["keepOriginal"] != false {
							return fmt.Errorf("input = %v", last)
						}
						if fmt.Sprint(r.Filters) != "[{env EQUALS prod} {pod REGEX api-.+}]" || fmt.Sprint(r.Labels) != "[service namespace]" {
							return fmt.Errorf("rule = %+v", r)
						}
						return nil
					}),
				),
			},
			{Config: shapingConfig(ums.URL(), shapingGaugeRule), PlanOnly: true},
			{ResourceName: shapingAddr, ImportState: true, ImportStateVerify: true},
			{
				// In place: filters removed (sent as [], which clears them),
				// aggregations, labels, folder, interval.
				Config:           shapingConfig(ums.URL(), updated),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(shapingAddr, plancheck.ResourceActionUpdate)}},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(shapingAddr, "filters.#", "0"),
					resource.TestCheckResourceAttr(shapingAddr, "interval", "5m"),
					func(s *terraform.State) error {
						id, err := shapingID(s)
						if err == nil && id != firstID {
							err = fmt.Errorf("id %s, want %s (an update in place)", id, firstID)
						}
						return err
					},
					checkShaping(ums, func(r *client.MetricShapingRule, last map[string]any) error {
						if f, ok := last["filters"].([]any); !ok || len(f) != 0 {
							return fmt.Errorf("filters sent = %#v, want []", last["filters"])
						}
						if len(r.Filters) != 0 || r.Interval != "5m" || r.FolderID != "f2" || r.LabelOperation != "WITHOUT" || fmt.Sprint(r.Aggregations) != "[SUM]" {
							return fmt.Errorf("rule = %+v", r)
						}
						return nil
					}),
				),
			},
			{
				// Paused.
				Config: shapingConfig(ums.URL(), updated+"  enabled = false\n"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(shapingAddr, "enabled", "false"),
					checkShaping(ums, func(r *client.MetricShapingRule, _ map[string]any) error {
						if r.Enabled {
							return fmt.Errorf("rule not paused")
						}
						return nil
					}),
				),
			},
			{Config: shapingConfig(ums.URL(), updated+"  enabled = false\n"), PlanOnly: true},
			{
				// Resumed, keeping the original series.
				Config: shapingConfig(ums.URL(), updated+"  keep_original = true\n"),
				Check: checkShaping(ums, func(r *client.MetricShapingRule, _ map[string]any) error {
					if !r.Enabled || !r.KeepOriginal {
						return fmt.Errorf("rule = %+v", r)
					}
					return nil
				}),
			},
			{
				// Changed in the UI: the plan shows it.
				PreConfig: func() {
					ums.withConfig(func() { shapingState(ums).rules[firstID].Aggregations = []string{"SUM", "MIN"} })
				},
				Config:             shapingConfig(ums.URL(), updated+"  keep_original = true\n"),
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
			{
				// A new destination replaces the rule.
				Config:           shapingConfig(ums.URL(), strings.Replace(updated, `"http_inflight"`, `"http_inflight_v2"`, 1)),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(shapingAddr, plancheck.ResourceActionDestroyBeforeCreate)}},
				Check: func(s *terraform.State) error {
					id, err := shapingID(s)
					if err == nil && id == firstID {
						err = fmt.Errorf("the rule wasn't replaced")
					}
					if err == nil && ums.isMarked(client.ManagedTypeMetricShapingRule, firstID) {
						err = fmt.Errorf("the replaced rule's marker is left")
					}
					return err
				},
			},
		},
	})
}

func TestMetricShapingRule_CreatePausedHistogram(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := shapingConfig(ums.URL(), `
  destination_metric_name = "http_latency"
  source_metric_name      = "http_request_duration_seconds_bucket"
  source_metric_type      = "CLASSIC_HISTOGRAM"
  aggregations            = ["P99", "P50"]
  label_operation         = "WITHOUT"
  labels                  = ["pod", "instance"]
  folder                  = "f1"
  interval                = "30s"
  enabled                 = false
`)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: cfg,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(shapingAddr, "enabled", "false"),
					resource.TestCheckResourceAttr(shapingAddr, "managed", "true"),
					checkShaping(ums, func(r *client.MetricShapingRule, _ map[string]any) error {
						if r.Enabled || r.Interval != "30s" {
							return fmt.Errorf("rule = %+v", r)
						}
						return nil
					}),
				),
			},
			{Config: cfg, PlanOnly: true},
		},
	})
}

// Pausing a rule and changing its keep_original in one apply works even when
// the change is valid only while the rule is paused: the provider pauses first.
func TestMetricShapingRule_PauseBeforeUpdate(t *testing.T) {
	ums := newFakeUMS(t)
	ums.withConfig(func() {
		shapingState(ums).add(client.MetricShapingRule{DestinationMetricName: "other", SourceMetricName: "jobs_total",
			SourceMetricType: "COUNTER", Aggregations: []string{"SUM"}, LabelOperation: "BY", Interval: "1m", Enabled: true, FolderID: "f1"})
	})
	body := `
  destination_metric_name = "jobs"
  source_metric_name      = "jobs_total"
  source_metric_type      = "COUNTER"
  aggregations            = ["SUM"]
  label_operation         = "BY"
  folder                  = "f1"
`
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: shapingConfig(ums.URL(), body)},
			{
				// Enabled with keep_original = true would disagree with "other".
				Config:      shapingConfig(ums.URL(), body+"  keep_original = true\n"),
				ExpectError: regexp.MustCompile(`already has an enabled rule`),
			},
			{
				Config: shapingConfig(ums.URL(), body+"  keep_original = true\n  enabled = false\n"),
				Check: checkShaping(ums, func(r *client.MetricShapingRule, _ map[string]any) error {
					if r.Enabled || !r.KeepOriginal {
						return fmt.Errorf("rule = %+v", r)
					}
					return nil
				}),
			},
		},
	})
}

func TestMetricShapingRule_Validation(t *testing.T) {
	ums := newFakeUMS(t)
	base := func(typ, aggs, op string) string {
		return `destination_metric_name = "out"
 source_metric_name = "src"
 source_metric_type = "` + typ + `"
 aggregations = [` + aggs + `]
 label_operation = "` + op + `"
 folder = "f1"
`
	}
	gauge := base("GAUGE", `"SUM"`, "BY")
	for _, tc := range []struct{ body, want string }{
		{strings.Replace(gauge, `"out"`, `"1out"`, 1), `Prometheus metric name`},
		{strings.Replace(gauge, `"src"`, `"my-metric"`, 1), `Prometheus metric name`},
		{base("SUMMARY", `"SUM"`, "BY"), `value must be one of`},
		{base("GAUGE", ``, "BY"), `at least 1`},
		{base("GAUGE", `"MEDIAN"`, "BY"), `value must be one of`},
		{base("GAUGE", `"SUM"`, "by"), `value must be one of`},
		{base("GAUGE", `"P99"`, "BY"), `P99 is a percentile, which only histograms have`},
		{base("COUNTER", `"SUM", "P50"`, "BY"), `Aggregation not valid for COUNTER`},
		{base("NATIVE_HISTOGRAM", `"SUM"`, "BY"), `only percentile aggregations`},
		{base("CLASSIC_HISTOGRAM", `"AVG"`, "BY"), `classic histogram has SUM and the percentiles`},
		{base("CLASSIC_HISTOGRAM", `"SUM"`, "WITHOUT"), `WITHOUT needs a percentile`},
		{base("CLASSIC_HISTOGRAM", `"SUM", "P99"`, "WITHOUT"), `SUM of a classic histogram needs BY`},
		{base("NATIVE_HISTOGRAM", `"P99"`, "BY") + ` interval = "5s"`, `between 10s and 1h`},
		{gauge + ` interval = "2h"`, `between 10s and 1h`},
		{gauge + ` interval = "1 minute"`, `isn't a Prometheus duration`},
		{gauge + ` labels = ["pod", "pod"]`, `duplicate values`},
		{gauge + ` labels = ["pod-name"]`, `Prometheus label name`},
		{gauge + ` filters = [{ label = "le", op = "EQUALS", value = "1" }]`, `value must be none of`},
		{gauge + ` filters = [{ label = "__name__", op = "EQUALS", value = "x" }]`, `reserved`},
		{gauge + ` filters = [{ label = "env", op = "=", value = "x" }]`, `value must be one of`},
		{gauge + ` filters = [{ label = "env", op = "REGEX", value = "prod|" }]`, `matches the empty string`},
		{gauge + ` filters = [{ label = "env", op = "NOT_REGEX", value = ".*" }]`, `matches the empty string`},
		{gauge + ` filters = [{ label = "env", op = "REGEX", value = "(prod" }]`, `isn't a valid regex`},
		{gauge + ` filters = [{ label = "env", op = "EQUALS", value = "a" }, { label = "env", op = "EQUALS", value = "a" }]`, `duplicate values`},
		{strings.Replace(gauge, `folder = "f1"`, `folder = ""`, 1), `at least 1`},
	} {
		resource.UnitTest(t, resource.TestCase{
			ProtoV6ProviderFactories: testProtoV6ProviderFactories,
			Steps:                    []resource.TestStep{{Config: shapingConfig(ums.URL(), tc.body), PlanOnly: true, ExpectError: regexp.MustCompile(tc.want)}},
		})
	}
	// Accepted: REGEX .*, a single-underscore label, and the boundaries.
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config: shapingConfig(ums.URL(), base("CLASSIC_HISTOGRAM", `"SUM", "P95"`, "BY")+
				` interval = "1h"
 filters = [{ label = "_", op = "REGEX", value = ".*" }, { label = "env", op = "NOT_EQUALS", value = "" }]`),
			PlanOnly: true, ExpectNonEmptyPlan: true,
		}},
	})
	ums.withConfig(func() {
		if ums.configWrites != 0 {
			t.Errorf("%d writes from refused configurations", ums.configWrites)
		}
	})
}

func TestMetricShapingRule_ImportUIRule(t *testing.T) {
	ums := newFakeUMS(t)
	var id string
	ums.withConfig(func() {
		id = shapingState(ums).add(client.MetricShapingRule{DestinationMetricName: "api_requests", SourceMetricName: "api_requests_total",
			SourceMetricType: "COUNTER", Aggregations: []string{"SUM"}, Labels: []string{"service"}, LabelOperation: "BY",
			Filters: []client.MetricShapingFilter{{Label: "env", Op: "EQUALS", Value: "prod"}}, Interval: "1m", Enabled: false, FolderID: "metrics"})
	})
	check := func(s []*terraform.InstanceState) error {
		a := s[0].Attributes
		want := map[string]string{"id": id, "destination_metric_name": "api_requests", "source_metric_type": "COUNTER", "folder": "metrics",
			"labels.0": "service", "filters.0.label": "env", "filters.0.op": "EQUALS", "enabled": "false", "keep_original": "false",
			"interval": "1m", "managed": "false", "aggregations.#": "1"}
		for k, v := range want {
			if a[k] != v {
				return fmt.Errorf("%s = %q, want %q", k, a[k], v)
			}
		}
		return nil
	}
	cfg := shapingConfig(ums.URL(), `
  destination_metric_name = "api_requests"
  source_metric_name      = "api_requests_total"
  source_metric_type      = "COUNTER"
  aggregations            = ["SUM"]
  label_operation         = "BY"
  labels                  = ["service"]
  folder                  = "metrics"
  enabled                 = false
  filters                 = [{ label = "env", op = "EQUALS", value = "prod" }]
`)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg, ResourceName: shapingAddr, ImportState: true, ImportStateId: id, ImportStateCheck: check},
			{Config: cfg, ResourceName: shapingAddr, ImportState: true, ImportStateId: "api_requests", ImportStateCheck: check},
			{Config: cfg, ResourceName: shapingAddr, ImportState: true, ImportStateId: "no_such_rule", ExpectError: regexp.MustCompile(`Cannot import non-existent remote object`)},
			{Config: cfg, ResourceName: shapingAddr, ImportState: true, ImportStateId: "not a rule", ExpectError: regexp.MustCompile(`Invalid import ID`)},
			{
				// Imported, then applied: only the lock changes.
				Config:             cfg,
				ImportState:        true,
				ImportStateId:      id,
				ResourceName:       shapingAddr,
				ImportStatePersist: true,
			},
			{
				Config:           cfg,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(shapingAddr, plancheck.ResourceActionUpdate)}},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(shapingAddr, "managed", "true"),
					expectMarked(ums, client.ManagedTypeMetricShapingRule, id),
				),
			},
		},
	})
}

// Many rules: an import by id pages through the list.
func TestMetricShapingRule_ImportByIDPages(t *testing.T) {
	ums := newFakeUMS(t)
	var id string
	ums.withConfig(func() {
		s := shapingState(ums)
		for i := 0; i < 450; i++ {
			name := fmt.Sprintf("m%03d", i)
			rid := s.add(client.MetricShapingRule{DestinationMetricName: name, SourceMetricName: "src_" + name, SourceMetricType: "GAUGE",
				Aggregations: []string{"AVG"}, LabelOperation: "BY", Interval: "1m", Enabled: true, FolderID: "f1"})
			if i == 420 {
				id = rid
			}
		}
	})
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config:        shapingConfig(ums.URL(), `destination_metric_name = "m420"`+"\n source_metric_name = \"src_m420\"\n source_metric_type = \"GAUGE\"\n aggregations = [\"AVG\"]\n label_operation = \"BY\"\n folder = \"f1\""),
			ResourceName:  shapingAddr,
			ImportState:   true,
			ImportStateId: id,
			ImportStateCheck: func(s []*terraform.InstanceState) error {
				if got := s[0].Attributes["destination_metric_name"]; got != "m420" {
					return fmt.Errorf("destination_metric_name = %q", got)
				}
				return nil
			},
		}},
	})
}

func TestMetricShapingRule_DeletedOutsideTerraform(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := shapingConfig(ums.URL(), shapingGaugeRule)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg},
			{
				PreConfig: func() {
					ums.withConfig(func() { shapingState(ums).rules = map[string]*client.MetricShapingRule{} })
				},
				Config:             cfg,
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
			{
				// Deleted and made again in the UI under the same name: not
				// this rule, so the plan creates one (which the name clash
				// then refuses).
				PreConfig: func() {
					ums.withConfig(func() {
						shapingState(ums).add(client.MetricShapingRule{DestinationMetricName: "http_inflight", SourceMetricName: "http_inflight_requests",
							SourceMetricType: "GAUGE", Aggregations: []string{"MAX"}, LabelOperation: "BY", Interval: "1m", Enabled: true, FolderID: "f1"})
					})
				},
				Config:      cfg,
				ExpectError: regexp.MustCompile(`already exists`),
			},
		},
	})
}

func TestMetricShapingRule_Lock(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := shapingConfig(ums.URL(), shapingGaugeRule)
	var id string
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: cfg,
				Check: func(s *terraform.State) (err error) {
					if id, err = shapingID(s); err != nil {
						return err
					}
					// The UI's writes are refused...
					for _, q := range []string{
						`mutation($id: ID!) { pauseMetricShapingRule(id: $id) { id } }`,
						`mutation($id: ID!) { deleteMetricShapingRule(id: $id) }`,
						`mutation($id: ID!, $input: UpdateMetricShapingRuleInput!) { updateMetricShapingRule(id: $id, input: $input) { id } }`,
					} {
						vars := map[string]any{"id": id, "input": map[string]any{"aggregations": []string{"SUM"}, "labels": []string{}, "labelOperation": "BY", "folderId": "f1"}}
						if resp := rawShapingWrite(t, ums.URL(), q, vars); !strings.Contains(resp, "Managed by Terraform") || !strings.Contains(resp, client.ConfigGraphQLCodeManagedByTerraform) {
							return fmt.Errorf("%s without the managed-by header: %s, want the lock's refusal", q, resp)
						}
					}
					return nil
				},
			},
			{
				// ... until an admin detaches the rule: then an edit is drift,
				// and the apply restores it and locks it again.
				PreConfig: func() {
					ums.detachMarker(client.ManagedTypeMetricShapingRule, id)
					if resp := rawShapingWrite(t, ums.URL(), `mutation($id: ID!) { pauseMetricShapingRule(id: $id) { id } }`, map[string]any{"id": id}); strings.Contains(resp, "errors") {
						t.Fatalf("pausing after the detach: %s", resp)
					}
				},
				Config:           cfg,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(shapingAddr, plancheck.ResourceActionUpdate)}},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(shapingAddr, "managed", "true"),
					resource.TestCheckResourceAttr(shapingAddr, "enabled", "true"),
					func(*terraform.State) error {
						if !ums.isMarked(client.ManagedTypeMetricShapingRule, id) {
							return fmt.Errorf("rule not locked again")
						}
						return nil
					},
				),
			},
		},
	})
}

func TestMetricShapingRule_Unavailable(t *testing.T) {
	ums := newFakeUMS(t)
	ums.capsUnavailable = map[string]string{"kloudfuse_metric_shaping_rule": "metrics stream disabled"}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config:      shapingConfig(ums.URL(), shapingGaugeRule),
			PlanOnly:    true,
			ExpectError: regexp.MustCompile(`metrics\s+stream\s+disabled`),
		}},
	})
}

// TestAccMetricShapingRule runs against a real install: a rule in a folder,
// the lock against writes without the Terraform header, an admin detach and
// a pause from outside Terraform (drift), an update, and import by id and by
// destination name. Needs TF_ACC=1, an Admin token, and an install with
// config-mgmt-service's lock and the metric_shaping_rule marker type.
func TestAccMetricShapingRule(t *testing.T) {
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
	if rc := caps.Lookup("kloudfuse_metric_shaping_rule", "resource"); rc == nil || !rc.Available {
		reason := "not listed (config-mgmt-service predates it)"
		if rc != nil && rc.Reason != nil {
			reason = *rc.Reason
		}
		t.Skipf("kloudfuse_metric_shaping_rule is unavailable on this install: %s", reason)
	}
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	dest := "tf_acc_shaping_" + suffix
	// A source metric nothing emits, so the rule drops no real series.
	cfg := func(aggs string) string {
		return `
resource "kloudfuse_folder" "a" {
  title = "tf-acc-shaping-` + suffix + `"
}

resource "kloudfuse_metric_shaping_rule" "test" {
  destination_metric_name = "` + dest + `"
  source_metric_name      = "tf_acc_shaping_source_` + suffix + `"
  source_metric_type      = "GAUGE"
  aggregations            = [` + aggs + `]
  label_operation         = "BY"
  labels                  = ["service"]
  folder                  = kloudfuse_folder.a.uid
  filters                 = [{ label = "env", op = "EQUALS", value = "tf-acc" }]
}
`
	}
	var id string
	// rawGraphQL sends a mutation as the UI would: without the managed-by header.
	rawGraphQL := func(query string, vars map[string]any) string {
		body, _ := json.Marshal(map[string]any{"query": query, "variables": vars})
		code, resp := rawRequest(t, "POST", "/config/graph/api", body)
		if code != 200 {
			t.Fatalf("%s: %d %s", query, code, resp)
		}
		return resp
	}
	pause := func() string {
		return rawGraphQL(`mutation($id: ID!) { pauseMetricShapingRule(id: $id) { id enabled } }`, map[string]any{"id": id})
	}
	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: cfg(`"AVG"`),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(shapingAddr, "managed", "true"),
					resource.TestCheckResourceAttr(shapingAddr, "enabled", "true"),
					resource.TestCheckResourceAttrPair(shapingAddr, "folder", "kloudfuse_folder.a", "uid"),
					func(s *terraform.State) (err error) {
						if id, err = shapingID(s); err != nil {
							return err
						}
						if resp := pause(); !strings.Contains(resp, "Managed by Terraform") {
							return fmt.Errorf("a pause without the managed-by header: %s, want the lock's refusal", resp)
						}
						if resp := rawGraphQL(`mutation($id: ID!) { deleteMetricShapingRule(id: $id) }`, map[string]any{"id": id}); !strings.Contains(resp, "Managed by Terraform") {
							return fmt.Errorf("a delete without the managed-by header: %s, want the lock's refusal", resp)
						}
						return nil
					},
				),
			},
			{Config: cfg(`"AVG"`), PlanOnly: true},
			{
				PreConfig: func() {
					if code, body := rawRequest(t, "DELETE", "/rbac/managed-objects/"+client.ManagedTypeMetricShapingRule+"/"+id, nil); code != 204 {
						t.Fatalf("detaching: %d %s", code, body)
					}
					if resp := pause(); strings.Contains(resp, "errors") {
						t.Fatalf("pausing after the detach: %s", resp)
					}
				},
				Config:             cfg(`"AVG"`),
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
			{
				Config: cfg(`"AVG"`),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(shapingAddr, "managed", "true"),
					resource.TestCheckResourceAttr(shapingAddr, "enabled", "true"),
				),
			},
			{Config: cfg(`"AVG", "MAX"`), Check: resource.TestCheckResourceAttr(shapingAddr, "aggregations.#", "2")},
			{ResourceName: shapingAddr, ImportState: true, ImportStateVerify: true},
			{ResourceName: shapingAddr, ImportState: true, ImportStateId: dest, ImportStateVerify: true},
		},
	})
}

// A paused rule whose keep_original differs from the source's enabled rule
// is created with theirs (the server creates rules enabled), paused, then
// given its own.
func TestMetricShapingRule_CreatePausedWithOtherKeepOriginal(t *testing.T) {
	ums := newFakeUMS(t)
	ums.withConfig(func() {
		shapingState(ums).add(client.MetricShapingRule{DestinationMetricName: "other", SourceMetricName: "jobs_total",
			SourceMetricType: "COUNTER", Aggregations: []string{"SUM"}, LabelOperation: "BY", Interval: "1m", Enabled: true, FolderID: "f1"})
	})
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config: shapingConfig(ums.URL(), `
  destination_metric_name = "jobs"
  source_metric_name      = "jobs_total"
  source_metric_type      = "COUNTER"
  aggregations            = ["SUM"]
  label_operation         = "BY"
  folder                  = "f1"
  keep_original           = true
  enabled                 = false
`),
			Check: checkShaping(ums, func(r *client.MetricShapingRule, _ map[string]any) error {
				if r.Enabled || !r.KeepOriginal {
					return fmt.Errorf("rule = %+v", r)
				}
				return nil
			}),
		}},
	})
}

const shapingPausedDestructive = `
  destination_metric_name = "jobs"
  source_metric_name      = "jobs_total"
  source_metric_type      = "COUNTER"
  aggregations            = ["SUM"]
  label_operation         = "BY"
  folder                  = "f1"
  keep_original           = false
  enabled                 = false
`

// A paused rule that drops the originals is created keeping them (the
// server creates rules enabled), paused, then given keep_original = false:
// it never drops the source's series.
func TestMetricShapingRule_CreatePausedNeverDropsOriginals(t *testing.T) {
	ums := newFakeUMS(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: shapingConfig(ums.URL(), shapingPausedDestructive),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(shapingAddr, "enabled", "false"),
					resource.TestCheckResourceAttr(shapingAddr, "keep_original", "false"),
					checkShaping(ums, func(r *client.MetricShapingRule, _ map[string]any) error {
						if r.Enabled || r.KeepOriginal {
							return fmt.Errorf("rule = %+v", r)
						}
						if d := shapingState(ums).destructive; len(d) > 0 {
							return fmt.Errorf("enabled with keep_original = false: %v", d)
						}
						return nil
					}),
				),
			},
			{Config: shapingConfig(ums.URL(), shapingPausedDestructive), PlanOnly: true},
		},
	})
}

// A failed pause is an error, and the rule, live against a plan that paused
// it, is deleted again; the next apply creates it. If the delete fails too,
// the rule is saved tainted, and the next apply replaces it.
func TestMetricShapingRule_CreatePauseFails(t *testing.T) {
	ums := newFakeUMS(t)
	count := func(want int) resource.TestCheckFunc {
		return func(*terraform.State) error {
			var n int
			ums.withConfig(func() { n = len(shapingState(ums).rules) })
			if n != want {
				return fmt.Errorf("%d rules, want %d", n, want)
			}
			return nil
		}
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				PreConfig:   func() { ums.withConfig(func() { ums.failConfigOps = map[string]int{"pauseMetricShapingRule": 1} }) },
				Config:      shapingConfig(ums.URL(), shapingPausedDestructive),
				ExpectError: regexp.MustCompile(`(?s)Failed to pause the new metric shaping rule.*deleted again`),
			},
			{
				Config: shapingConfig(ums.URL(), shapingPausedDestructive),
				Check:  resource.ComposeAggregateTestCheckFunc(count(1), resource.TestCheckResourceAttr(shapingAddr, "enabled", "false")),
			},
		},
	})

	ums2 := newFakeUMS(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				PreConfig: func() {
					ums2.withConfig(func() {
						ums2.failConfigOps = map[string]int{"pauseMetricShapingRule": 1, "deleteMetricShapingRule": 1}
					})
				},
				Config:      shapingConfig(ums2.URL(), shapingPausedDestructive),
				ExpectError: regexp.MustCompile(`(?s)Failed to pause the new metric shaping rule.*saved in\s+state as it is`),
			},
			{
				Config: shapingConfig(ums2.URL(), shapingPausedDestructive),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(shapingAddr, plancheck.ResourceActionDestroyBeforeCreate),
				}},
				Check: func(*terraform.State) error {
					var n int
					var d []string
					ums2.withConfig(func() { n, d = len(shapingState(ums2).rules), shapingState(ums2).destructive })
					if n != 1 || len(d) > 0 {
						return fmt.Errorf("%d rules (want 1), destructive %v", n, d)
					}
					return nil
				},
			},
		},
	})
}

// The keep_original write after the pause fails: the rule is deleted again
// (or, if that fails too, saved tainted), and never drops the originals.
func TestMetricShapingRule_CreateKeepOriginalFails(t *testing.T) {
	for _, tc := range []struct {
		name   string
		fail   map[string]int
		errRE  string
		action plancheck.ResourceActionType
	}{
		{"deleted again", map[string]int{"updateMetricShapingRule": 1},
			`(?s)Failed to set the new metric shaping rule's keep_original.*deleted again`, plancheck.ResourceActionCreate},
		{"tainted", map[string]int{"updateMetricShapingRule": 1, "deleteMetricShapingRule": 1},
			`(?s)Failed to set the new metric shaping rule's keep_original.*saved in\s+state as it is`, plancheck.ResourceActionDestroyBeforeCreate},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ums := newFakeUMS(t)
			check := func(want int) func() error {
				return func() error {
					var n int
					var d []string
					ums.withConfig(func() { n, d = len(shapingState(ums).rules), shapingState(ums).destructive })
					if n != want || len(d) > 0 {
						return fmt.Errorf("%d rules (want %d), enabled with keep_original = false: %v", n, want, d)
					}
					return nil
				}
			}
			wantAfterFail := 0
			if tc.action == plancheck.ResourceActionDestroyBeforeCreate {
				wantAfterFail = 1
			}
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: testProtoV6ProviderFactories,
				Steps: []resource.TestStep{
					{
						PreConfig:   func() { ums.withConfig(func() { ums.failConfigOps = tc.fail }) },
						Config:      shapingConfig(ums.URL(), shapingPausedDestructive),
						ExpectError: regexp.MustCompile(tc.errRE),
					},
					{
						PreConfig: func() {
							if err := check(wantAfterFail)(); err != nil {
								t.Error(err)
							}
						},
						Config: shapingConfig(ums.URL(), shapingPausedDestructive),
						ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
							plancheck.ExpectResourceAction(shapingAddr, tc.action),
						}},
						Check: resource.ComposeAggregateTestCheckFunc(
							func(*terraform.State) error { return check(1)() },
							resource.TestCheckResourceAttr(shapingAddr, "enabled", "false"),
							resource.TestCheckResourceAttr(shapingAddr, "keep_original", "false"),
						),
					},
				},
			})
		})
	}
}
