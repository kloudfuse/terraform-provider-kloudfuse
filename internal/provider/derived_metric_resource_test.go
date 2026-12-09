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

const derivedMetricAddr = "kloudfuse_derived_metric.test"

func derivedMetricConfig(url, body string) string {
	return providerConfig(url) + `
resource "kloudfuse_derived_metric" "test" {
` + body + `
}
`
}

// checkDerivedMetric checks the stored derived metric, and the input of the
// last create or update.
func checkDerivedMetric(ums *fakeUMS, name string, fn func(dm *client.DerivedMetric, last map[string]any) error) resource.TestCheckFunc {
	return func(*terraform.State) error {
		var dm client.DerivedMetric
		var found bool
		var last map[string]any
		ums.withDerivedMetrics(func(s *fakeDerivedMetrics) {
			if p := s.metrics[name]; p != nil {
				dm, found = *p, true
			}
			last = s.lastInput
		})
		if !found {
			return fmt.Errorf("derived metric %s not stored", name)
		}
		return fn(&dm, last)
	}
}

// fakeRawConfigGraphQL posts to the fake's config-mgmt-service without the
// managed-by header, as the UI would, and returns the response body.
func fakeRawConfigGraphQL(t *testing.T, ums *fakeUMS, query string, vars map[string]any) string {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"query": query, "variables": vars})
	req, err := http.NewRequest(http.MethodPost, ums.URL()+"/config/graph/api", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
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

const derivedMetricBody = `
  output_metric_name = "service:http_requests:rate5m"
  expression         = "sum by (service) (rate(http_requests_total[5m]))"
  folder             = "f1"
`

func TestDerivedMetric_Lifecycle(t *testing.T) {
	ums := newFakeUMS(t)
	const name = "service:http_requests:rate5m"
	updated := `
  output_metric_name = "service:http_requests:rate5m"
  expression         = "sum by (service) (rate(http_requests_total[10m]))"
  interval           = "5m"
  folder             = "f2"
`
	paused := updated + "  enabled = false\n"
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		CheckDestroy: func(*terraform.State) error {
			var n int
			ums.withDerivedMetrics(func(s *fakeDerivedMetrics) { n = len(s.metrics) })
			if n != 0 {
				return fmt.Errorf("%d derived metrics left", n)
			}
			ums.mu.Lock()
			defer ums.mu.Unlock()
			for k, v := range ums.markers {
				if v && strings.HasPrefix(k, client.ManagedTypeDerivedMetric+"/") {
					return fmt.Errorf("marker %s left", k)
				}
			}
			return nil
		},
		Steps: []resource.TestStep{
			{
				Config: derivedMetricConfig(ums.URL(), derivedMetricBody),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(derivedMetricAddr, "id", name),
					resource.TestCheckResourceAttr(derivedMetricAddr, "interval", "1m"),
					resource.TestCheckResourceAttr(derivedMetricAddr, "enabled", "true"),
					resource.TestCheckResourceAttr(derivedMetricAddr, "managed", "true"),
					expectMarked(ums, client.ManagedTypeDerivedMetric, name),
					checkDerivedMetric(ums, name, func(dm *client.DerivedMetric, last map[string]any) error {
						if last["folderId"] != "f1" || last["interval"] != "1m" || last["expression"] != dm.Expression || !dm.Enabled {
							return fmt.Errorf("input = %v, stored = %+v", last, dm)
						}
						return nil
					}),
				),
			},
			{Config: derivedMetricConfig(ums.URL(), derivedMetricBody), PlanOnly: true},
			{ResourceName: derivedMetricAddr, ImportState: true, ImportStateVerify: true},
			{
				// In place: expression, interval, folder.
				Config:           derivedMetricConfig(ums.URL(), updated),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(derivedMetricAddr, plancheck.ResourceActionUpdate)}},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(derivedMetricAddr, "interval", "5m"),
					resource.TestCheckResourceAttr(derivedMetricAddr, "folder", "f2"),
					checkDerivedMetric(ums, name, func(dm *client.DerivedMetric, last map[string]any) error {
						if dm.Interval != "5m" || dm.FolderID != "f2" || dm.Expression != "sum by (service) (rate(http_requests_total[10m]))" {
							return fmt.Errorf("stored = %+v", dm)
						}
						return nil
					}),
				),
			},
			{
				// Paused.
				Config:           derivedMetricConfig(ums.URL(), paused),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(derivedMetricAddr, plancheck.ResourceActionUpdate)}},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(derivedMetricAddr, "enabled", "false"),
					checkDerivedMetric(ums, name, func(dm *client.DerivedMetric, _ map[string]any) error {
						if dm.Enabled {
							return fmt.Errorf("not paused")
						}
						return nil
					}),
				),
			},
			{Config: derivedMetricConfig(ums.URL(), paused), PlanOnly: true},
			{
				// Resumed in the UI (after a detach): the plan shows it.
				PreConfig: func() {
					ums.detachMarker(client.ManagedTypeDerivedMetric, name)
					ums.withDerivedMetrics(func(s *fakeDerivedMetrics) { s.metrics[name].Enabled = true })
				},
				Config:             derivedMetricConfig(ums.URL(), paused),
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
			{
				Config: derivedMetricConfig(ums.URL(), paused),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(derivedMetricAddr, "enabled", "false"),
					resource.TestCheckResourceAttr(derivedMetricAddr, "managed", "true"),
					expectMarked(ums, client.ManagedTypeDerivedMetric, name),
				),
			},
			{
				// Resumed.
				Config: derivedMetricConfig(ums.URL(), updated),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(derivedMetricAddr, "enabled", "true"),
					checkDerivedMetric(ums, name, func(dm *client.DerivedMetric, _ map[string]any) error {
						if !dm.Enabled {
							return fmt.Errorf("still paused")
						}
						return nil
					}),
				),
			},
			{
				// A new name replaces it; the root folder is "".
				Config: derivedMetricConfig(ums.URL(), `
  output_metric_name = "service:http_requests:rate10m"
  expression         = "sum by (service) (rate(http_requests_total[10m]))"
  folder             = ""
`),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(derivedMetricAddr, plancheck.ResourceActionDestroyBeforeCreate)}},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(derivedMetricAddr, "id", "service:http_requests:rate10m"),
					resource.TestCheckResourceAttr(derivedMetricAddr, "folder", ""),
					func(*terraform.State) error {
						var old bool
						ums.withDerivedMetrics(func(s *fakeDerivedMetrics) { old = s.metrics[name] != nil })
						if old || ums.isMarked(client.ManagedTypeDerivedMetric, name) {
							return fmt.Errorf("the replaced metric or its marker is left")
						}
						return nil
					},
					checkDerivedMetric(ums, "service:http_requests:rate10m", func(dm *client.DerivedMetric, last map[string]any) error {
						if f, sent := last["folderId"]; !sent || f != "" || dm.FolderID != "" {
							return fmt.Errorf("input = %v, stored = %+v", last, dm)
						}
						return nil
					}),
				),
			},
		},
	})
}

// Created paused: the create is followed by a pause.
func TestDerivedMetric_CreatePaused(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := derivedMetricConfig(ums.URL(), derivedMetricBody+"  enabled = false\n  interval = \"60s\"\n")
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: cfg,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(derivedMetricAddr, "enabled", "false"),
					resource.TestCheckResourceAttr(derivedMetricAddr, "interval", "60s"),
					checkDerivedMetric(ums, "service:http_requests:rate5m", func(dm *client.DerivedMetric, _ map[string]any) error {
						if dm.Enabled {
							return fmt.Errorf("not paused")
						}
						return nil
					}),
				),
			},
			{
				// The server writing 60s as 1m isn't drift.
				PreConfig: func() {
					ums.withDerivedMetrics(func(s *fakeDerivedMetrics) { s.metrics["service:http_requests:rate5m"].Interval = "1m" })
				},
				Config:   cfg,
				PlanOnly: true,
			},
		},
	})
}

func TestDerivedMetric_Validation(t *testing.T) {
	ums := newFakeUMS(t)
	for _, tc := range []struct{ body, want string }{
		{`output_metric_name = "1abc"` + "\n expression = \"up\"\n folder = \"\"", `Prometheus metric name`},
		{`output_metric_name = "http-requests"` + "\n expression = \"up\"\n folder = \"\"", `Prometheus metric name`},
		{`output_metric_name = "x"` + "\n expression = \"  \"\n folder = \"\"", `Missing expression`},
		{`output_metric_name = "x"` + "\n expression = \"up\"\n folder = \"\"\n interval = \"30s\"", `from 1m to 1h`},
		{`output_metric_name = "x"` + "\n expression = \"up\"\n folder = \"\"\n interval = \"2h\"", `from 1m to 1h`},
		{`output_metric_name = "x"` + "\n expression = \"up\"\n folder = \"\"\n interval = \"5 minutes\"", `isn't a Prometheus duration`},
		{`output_metric_name = "x"` + "\n expression = \"up\"\n folder = \"\"\n interval = \"\"", `isn't a Prometheus duration`},
		{`output_metric_name = "x"` + "\n expression = \"up\"", `The argument "folder" is required`},
	} {
		resource.UnitTest(t, resource.TestCase{
			ProtoV6ProviderFactories: testProtoV6ProviderFactories,
			Steps:                    []resource.TestStep{{Config: derivedMetricConfig(ums.URL(), tc.body), PlanOnly: true, ExpectError: regexp.MustCompile(tc.want)}},
		})
	}
	// The bounds themselves are accepted.
	for _, iv := range []string{"1m", "1h", "1h0m", "90s"} {
		resource.UnitTest(t, resource.TestCase{
			ProtoV6ProviderFactories: testProtoV6ProviderFactories,
			Steps: []resource.TestStep{{
				Config:             derivedMetricConfig(ums.URL(), `output_metric_name = "x"`+"\n expression = \"up\"\n folder = \"\"\n interval = \""+iv+"\""),
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			}},
		})
	}
	ums.withDerivedMetrics(func(s *fakeDerivedMetrics) {
		if s.writes != 0 {
			t.Errorf("%d writes from refused configurations", s.writes)
		}
	})
}

func TestDerivedMetric_ImportUIMetric(t *testing.T) {
	ums := newFakeUMS(t)
	// As the UI saves one: in the root folder, paused.
	ums.withDerivedMetrics(func(s *fakeDerivedMetrics) {
		s.metrics["job:up:sum"] = &client.DerivedMetric{OutputMetricName: "job:up:sum", Expression: "sum by (job) (up)", Interval: "5m", FolderID: "", Enabled: false}
	})
	cfg := derivedMetricConfig(ums.URL(), `
  output_metric_name = "job:up:sum"
  expression         = "sum by (job) (up)"
  interval           = "5m"
  folder             = ""
  enabled            = false
`)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config:        cfg,
				ResourceName:  derivedMetricAddr,
				ImportState:   true,
				ImportStateId: "job:up:sum",
				ImportStateCheck: func(s []*terraform.InstanceState) error {
					a := s[0].Attributes
					want := map[string]string{"id": "job:up:sum", "output_metric_name": "job:up:sum", "expression": "sum by (job) (up)",
						"interval": "5m", "folder": "", "enabled": "false", "managed": "false"}
					for k, v := range want {
						if got, ok := a[k]; !ok || got != v {
							return fmt.Errorf("%s = %q, want %q", k, got, v)
						}
					}
					return nil
				},
				ImportStatePersist: true,
			},
			{
				// Only the lock is planned, and applying it writes nothing to the metric.
				Config:           cfg,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(derivedMetricAddr, plancheck.ResourceActionUpdate)}},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(derivedMetricAddr, "managed", "true"),
					expectMarked(ums, client.ManagedTypeDerivedMetric, "job:up:sum"),
				),
			},
		},
	})
}

func TestDerivedMetric_ImportInvalidID(t *testing.T) {
	ums := newFakeUMS(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config:        derivedMetricConfig(ums.URL(), derivedMetricBody),
			ResourceName:  derivedMetricAddr,
			ImportState:   true,
			ImportStateId: "not/a/metric",
			ExpectError:   regexp.MustCompile(`Invalid import ID`),
		}},
	})
}

func TestDerivedMetric_DeletedOutsideTerraform(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := derivedMetricConfig(ums.URL(), derivedMetricBody)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg},
			{
				PreConfig: func() {
					ums.withDerivedMetrics(func(s *fakeDerivedMetrics) { s.metrics = map[string]*client.DerivedMetric{} })
				},
				Config:             cfg,
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
			// Applying recreates it.
			{Config: cfg, Check: checkDerivedMetric(ums, "service:http_requests:rate5m", func(*client.DerivedMetric, map[string]any) error { return nil })},
		},
	})
}

// A locked derived metric refuses writes without the managed-by header (as
// from the UI), and accepts them once detached.
func TestDerivedMetric_LockRefusesRawWrites(t *testing.T) {
	ums := newFakeUMS(t)
	const name = "service:http_requests:rate5m"
	vars := map[string]any{"outputMetricName": name}
	update := `mutation($outputMetricName: String!, $input: UpdateDerivedMetricInput!) { updateDerivedMetric(outputMetricName: $outputMetricName, input: $input) { outputMetricName } }`
	updateVars := map[string]any{"outputMetricName": name, "input": map[string]any{"expression": "up", "interval": "1m", "folderId": "f1"}}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: derivedMetricConfig(ums.URL(), derivedMetricBody),
				Check: func(*terraform.State) error {
					for _, q := range []struct {
						query string
						vars  map[string]any
					}{
						{update, updateVars},
						{`mutation($outputMetricName: String!) { pauseDerivedMetric(outputMetricName: $outputMetricName) { enabled } }`, vars},
						{`mutation($outputMetricName: String!) { resumeDerivedMetric(outputMetricName: $outputMetricName) { enabled } }`, vars},
						{`mutation($outputMetricName: String!) { deleteDerivedMetric(outputMetricName: $outputMetricName) }`, vars},
					} {
						resp := fakeRawConfigGraphQL(t, ums, q.query, q.vars)
						if !strings.Contains(resp, "Managed by Terraform") || !strings.Contains(resp, client.ConfigGraphQLCodeManagedByTerraform) {
							return fmt.Errorf("%s without the header: %s, want the lock's refusal", q.query, resp)
						}
					}
					return nil
				},
			},
			{
				PreConfig: func() {
					ums.detachMarker(client.ManagedTypeDerivedMetric, name)
					if resp := fakeRawConfigGraphQL(t, ums, update, updateVars); strings.Contains(resp, "errors") {
						t.Fatalf("an update after the detach: %s", resp)
					}
				},
				Config:             derivedMetricConfig(ums.URL(), derivedMetricBody),
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
			{
				Config: derivedMetricConfig(ums.URL(), derivedMetricBody),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(derivedMetricAddr, "managed", "true"),
					resource.TestCheckResourceAttr(derivedMetricAddr, "expression", "sum by (service) (rate(http_requests_total[5m]))"),
					expectMarked(ums, client.ManagedTypeDerivedMetric, name),
				),
			},
		},
	})
}

func TestDerivedMetric_Unavailable(t *testing.T) {
	ums := newFakeUMS(t)
	ums.capsUnavailable = map[string]string{"kloudfuse_derived_metric": "config-mgmt-service disabled"}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config:      derivedMetricConfig(ums.URL(), derivedMetricBody),
			PlanOnly:    true,
			ExpectError: regexp.MustCompile(`config-mgmt-service\s+disabled`),
		}},
	})
}

// TestAccDerivedMetric runs against a real install: a derived metric in a
// folder, the lock against writes without the Terraform header, an admin
// detach and an edit from outside Terraform (drift), pause, and import. Needs
// TF_ACC=1, an Admin token, and an install with config-mgmt-service's lock
// and the derived_metric marker type.
func TestAccDerivedMetric(t *testing.T) {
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
	if rc := caps.Lookup("kloudfuse_derived_metric", "resource"); rc == nil || !rc.Available {
		reason := "not listed (config-mgmt-service predates it)"
		if rc != nil && rc.Reason != nil {
			reason = *rc.Reason
		}
		t.Skipf("kloudfuse_derived_metric is unavailable on this install: %s", reason)
	}
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	name := "tf_acc_derived_" + suffix
	cfg := func(interval, enabled string) string {
		return `
resource "kloudfuse_folder" "a" {
  title = "tf-acc-derived-metrics-` + suffix + `"
}

resource "kloudfuse_derived_metric" "test" {
  output_metric_name = "` + name + `"
  expression         = "sum(rate(kf_ingester_requests_total[5m]))"
  interval           = "` + interval + `"
  folder             = kloudfuse_folder.a.uid
  enabled            = ` + enabled + `
}
`
	}
	var folder string
	// rawGraphQL sends a config-mgmt-service request as the UI would: without the managed-by header.
	rawGraphQL := func(query string, vars map[string]any) string {
		body, _ := json.Marshal(map[string]any{"query": query, "variables": vars})
		code, resp := rawRequest(t, "POST", "/config/graph/api", body)
		if code != 200 {
			t.Fatalf("%s: %d %s", query, code, resp)
		}
		return resp
	}
	rawUpdate := func(interval string) string {
		return rawGraphQL(`mutation($outputMetricName: String!, $input: UpdateDerivedMetricInput!) { updateDerivedMetric(outputMetricName: $outputMetricName, input: $input) { outputMetricName interval } }`,
			map[string]any{"outputMetricName": name, "input": map[string]any{
				"expression": "sum(rate(kf_ingester_requests_total[5m]))", "interval": interval, "folderId": folder,
			}})
	}
	nameVars := map[string]any{"outputMetricName": name}
	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: cfg("1m", "true"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(derivedMetricAddr, "managed", "true"),
					resource.TestCheckResourceAttr(derivedMetricAddr, "id", name),
					resource.TestCheckResourceAttrPair(derivedMetricAddr, "folder", "kloudfuse_folder.a", "uid"),
					func(s *terraform.State) error {
						folder = s.RootModule().Resources[derivedMetricAddr].Primary.Attributes["folder"]
						if resp := rawUpdate("5m"); !strings.Contains(resp, "Managed by Terraform") {
							return fmt.Errorf("an update without the managed-by header: %s, want the lock's refusal", resp)
						}
						if resp := rawGraphQL(`mutation($outputMetricName: String!) { pauseDerivedMetric(outputMetricName: $outputMetricName) { enabled } }`, nameVars); !strings.Contains(resp, "Managed by Terraform") {
							return fmt.Errorf("a pause without the managed-by header: %s, want the lock's refusal", resp)
						}
						if resp := rawGraphQL(`mutation($outputMetricName: String!) { deleteDerivedMetric(outputMetricName: $outputMetricName) }`, nameVars); !strings.Contains(resp, "Managed by Terraform") {
							return fmt.Errorf("a delete without the managed-by header: %s, want the lock's refusal", resp)
						}
						return nil
					},
				),
			},
			{Config: cfg("1m", "true"), PlanOnly: true},
			{
				PreConfig: func() {
					if code, body := rawRequest(t, "DELETE", "/rbac/managed-objects/"+client.ManagedTypeDerivedMetric+"/"+name, nil); code != 204 {
						t.Fatalf("detaching: %d %s", code, body)
					}
					if resp := rawUpdate("5m"); strings.Contains(resp, "errors") {
						t.Fatalf("updating after the detach: %s", resp)
					}
				},
				Config:             cfg("1m", "true"),
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
			{
				Config: cfg("1m", "true"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(derivedMetricAddr, "managed", "true"),
					resource.TestCheckResourceAttr(derivedMetricAddr, "interval", "1m"),
				),
			},
			{
				Config: cfg("10m", "false"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(derivedMetricAddr, "interval", "10m"),
					resource.TestCheckResourceAttr(derivedMetricAddr, "enabled", "false"),
				),
			},
			{ResourceName: derivedMetricAddr, ImportState: true, ImportStateVerify: true},
		},
	})
}

// A failed pause at create is an error, and the metric, evaluated against a
// plan that paused it, is deleted again; the next apply creates it. If the
// delete fails too, the metric is saved tainted and the next apply replaces it.
func TestDerivedMetric_CreatePauseFails(t *testing.T) {
	for _, tc := range []struct {
		fail   map[string]int
		want   string
		action plancheck.ResourceActionType
	}{
		{map[string]int{"pauseDerivedMetric": 1}, `(?s)Failed to pause the new derived metric.*deleted again`, plancheck.ResourceActionCreate},
		{map[string]int{"pauseDerivedMetric": 1, "deleteDerivedMetric": 1}, `(?s)Failed to pause the new derived metric.*saved in\s+state as it is`, plancheck.ResourceActionDestroyBeforeCreate},
	} {
		ums := newFakeUMS(t)
		cfg := derivedMetricConfig(ums.URL(), derivedMetricBody+"  enabled = false\n")
		resource.UnitTest(t, resource.TestCase{
			ProtoV6ProviderFactories: testProtoV6ProviderFactories,
			Steps: []resource.TestStep{
				{
					PreConfig:   func() { ums.withConfig(func() { ums.failConfigOps = tc.fail }) },
					Config:      cfg,
					ExpectError: regexp.MustCompile(tc.want),
				},
				{
					Config:           cfg,
					ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(derivedMetricAddr, tc.action)}},
					Check: checkDerivedMetric(ums, "service:http_requests:rate5m", func(dm *client.DerivedMetric, _ map[string]any) error {
						if dm.Enabled {
							return fmt.Errorf("not paused")
						}
						return nil
					}),
				},
			},
		})
	}
}
