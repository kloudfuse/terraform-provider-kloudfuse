package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"sort"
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

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

const apmProdSelector = `kf_source="apm", service_name="checkout", cluster="east", namespace="prod"`

func apmExtra(r client.AlertRule) map[string]any {
	var out map[string]any
	_ = json.Unmarshal([]byte(ruleAnnotation(r, "extraData")), &out)
	return out
}

func TestAlertAPM_Lifecycle(t *testing.T) {
	ums := newFakeUMS(t)
	ums.addFolder("f1", "Team A")
	cfg := func(apm, detection, condition string) string {
		return providerConfig(ums.URL()) + `
data "kloudfuse_apm_service" "checkout" {
  name         = "checkout"
  match_labels = { namespace = "prod" }
}

resource "kloudfuse_alert" "test" {
  uid    = "apm"
  title  = "Checkout"
  folder = "f1"
  apm {
    service = data.kloudfuse_apm_service.checkout
` + apm + `
  }
` + detection + `
  condition {
` + condition + `
  }
  contact_points = ["oncall"]
}
`
	}
	importStep := resource.TestStep{ResourceName: alertAddr, ImportState: true, ImportStateId: "apm", ImportStateVerify: true}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				// The whole data source object converts to apm.service (its id and match_labels dropped).
				Config: cfg(`    kpi     = "latency-p99"
    filters = { span_name = "GET /api/orders", http_status = "" }`, "", `    threshold = 500`),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("data.kloudfuse_apm_service.checkout", "hash", "h-checkout-prod"),
					resource.TestCheckResourceAttr("data.kloudfuse_apm_service.checkout", "labels.cluster", "east"),
					resource.TestCheckResourceAttr(alertAddr, "apm.service.hash", "h-checkout-prod"),
					resource.TestCheckResourceAttr(alertAddr, "apm.service.labels.namespace", "prod"),
					resource.TestCheckResourceAttr(alertAddr, "condition.reducer", "min"),
					resource.TestCheckResourceAttr(alertAddr, "in_sync", "true"),
					checkAlert(ums, "apm", func(main, _ client.AlertRule) error {
						want := `histogram_quantile(0.99, sum(rate(edge_latency_bucket{` + apmProdSelector + `, span_name="GET /api/orders"}[120s])) by (service_name, cluster, namespace, le))`
						if got := ruleExpr(main); got != want {
							return fmt.Errorf("expr = %q\nwant   %q", got, want)
						}
						if ruleAnnotation(main, "ruleType") != "apm" || main.Annotations()["defaultZero"] != nil {
							return fmt.Errorf("annotations = %v", main.Annotations())
						}
						wantExtra := `{"apmTriggerType":"p99","additionalLabels":["http_status=\"\"","span_name=\"GET /api/orders\""],"serviceName":"checkout","uniqueLabels":{"cluster":"east","namespace":"prod"},"serviceHash":"h-checkout-prod"}`
						if got := ruleAnnotation(main, "extraData"); got != wantExtra {
							return fmt.Errorf("extraData = %s", got)
						}
						return nil
					}),
				),
			},
			importStep,
			{
				// The install's native histograms: apdex reads histogram_fraction; lt picks max.
				PreConfig: func() { ums.withAPM(func(a *fakeAPM) { a.nativeHistogram = true }) },
				Config:    cfg(`    kpi = "apdex"`, "", "    operator  = \"lt\"\n    threshold = 0.8"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(alertAddr, "condition.reducer", "max"),
					resource.TestCheckNoResourceAttr(alertAddr, "apm.native_histogram"),
					checkAlert(ums, "apm", func(main, _ client.AlertRule) error {
						if got := ruleExpr(main); !regexp.MustCompile(`^\(\(histogram_fraction\(0, 500, sum by \(service_name, cluster, namespace\) \(increase\(edge_latency\{error!="true", `).MatchString(got) {
							return fmt.Errorf("expr = %q", got)
						}
						return nil
					}),
				),
			},
			importStep,
			{
				// An explicit family overrides the install's.
				Config: cfg(`    kpi = "latency-p50"
    native_histogram = false`, "", `    threshold = 100`),
				Check: checkAlert(ums, "apm", func(main, _ client.AlertRule) error {
					if got := ruleExpr(main); !regexp.MustCompile(`edge_latency_bucket\{`).MatchString(got) {
						return fmt.Errorf("expr = %q", got)
					}
					return nil
				}),
			},
			importStep,
			{
				Config: cfg(`    kpi = "requests-per-second"`, `  anomaly {
    algorithm   = "robust"
    seasonality = "daily"
  }`, `    threshold = 10`),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(alertAddr, "condition.reducer", "last"),
					checkAlert(ums, "apm", func(main, _ client.AlertRule) error {
						want := `seasonal_decompose(sum by (service_name, cluster, namespace) (rate(edge_latency_count{` + apmProdSelector + `}[120s])), 1440, 0, 300000, 1, 6)`
						if got := ruleExpr(main); got != want || ruleCondition(main) != "D" {
							return fmt.Errorf("expr = %q", got)
						}
						return nil
					}),
				),
			},
			importStep,
			// The stored default written out, as terraform plan -generate-config-out
			// does: accepted, and no change.
			{
				Config: cfg(`    kpi = "requests-per-second"`, `  anomaly {
    algorithm   = "robust"
    seasonality = "daily"
  }`, `    reducer   = "last"
    threshold = 10`),
				PlanOnly: true,
			},
			{
				// errors/s: written without extraData, as the editor does, with a plan-time warning.
				Config: cfg(`    kpi = "errors-per-second"`, "", `    threshold = 1`),
				Check: checkAlert(ums, "apm", func(main, _ client.AlertRule) error {
					if main.Annotations()["extraData"] != nil {
						return fmt.Errorf("extraData written for errors/s")
					}
					return nil
				}),
			},
			{
				ResourceName: alertAddr, ImportState: true, ImportStateId: "apm",
				ExpectError: regexp.MustCompile(`no readable APM extraData`),
			},
			// A literal service object works without the data source.
			{
				Config: providerConfig(ums.URL()) + `
resource "kloudfuse_alert" "test" {
  uid    = "apm"
  title  = "Checkout"
  folder = "f1"
  apm {
    service = { name = "payments", labels = {}, hash = "h-payments" }
    kpi     = "error-percent"
  }
  condition { threshold = 5 }
}
`,
				Check: checkAlert(ums, "apm", func(main, _ client.AlertRule) error {
					if got := apmExtra(main); got["serviceName"] != "payments" || got["serviceHash"] != "h-payments" {
						return fmt.Errorf("extraData = %v", got)
					}
					return nil
				}),
			},
		},
	})
}

// With no APM data at all, trace-query-service answers "No services found"
// as an error; the data source reports the service as not found.
func TestAPMServiceDataSource_NoServices(t *testing.T) {
	ums := newFakeUMS(t)
	ums.withAPM(func(a *fakeAPM) { a.services = nil })
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config: providerConfig(ums.URL()) + `
data "kloudfuse_apm_service" "x" {
  name = "checkout"
}
`,
			ExpectError: regexp.MustCompile(`(?s)No APM service named "checkout" reported in the last\s+1h`),
		}},
	})
}

func TestAPMServiceDataSource_Errors(t *testing.T) {
	ums := newFakeUMS(t)
	ds := func(body string) string {
		return providerConfig(ums.URL()) + `
data "kloudfuse_apm_service" "x" {
` + body + `
}
`
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: ds(`name = "nope"`), ExpectError: regexp.MustCompile(`(?s)No APM service named "nope" reported in the last\s+1h`)},
			{Config: ds(`name = "checkout"`), ExpectError: regexp.MustCompile(`(?s)2 APM services named "checkout" match.*cluster="east", namespace="dev".*namespace="prod"`)},
			{Config: ds(`
  name         = "checkout"
  match_labels = { namespace = "staging" }`), ExpectError: regexp.MustCompile(`(?s)with labels \{namespace="staging"\}.*namespace="dev"`)},
			{
				Config: ds(`name = "payments"`),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("data.kloudfuse_apm_service.x", "id", "h-payments"),
					resource.TestCheckResourceAttr("data.kloudfuse_apm_service.x", "labels.%", "0"),
				),
			},
		},
	})
}

// Traced databases aren't services: a database named like a service doesn't
// make it ambiguous. lookback widens the window the lookup covers.
func TestAPMServiceDataSource_DatabasesAndLookback(t *testing.T) {
	ums := newFakeUMS(t)
	ums.withAPM(func(a *fakeAPM) {
		a.services = append(a.services,
			client.APMService{Name: "redis", Hash: "h-redis-svc", KfType: "service", Labels: map[string]string{}},
			client.APMService{Name: "redis", Hash: "h-redis-db", KfType: "database", Labels: map[string]string{}})
	})
	ds := func(body string) string {
		return providerConfig(ums.URL()) + `
data "kloudfuse_apm_service" "x" {
` + body + `
}
`
	}
	duration := func(want int) resource.TestCheckFunc {
		return func(*terraform.State) error {
			var got int
			ums.withAPM(func(a *fakeAPM) { got = a.lastDurationSecs })
			if got != want {
				return fmt.Errorf("durationSecs = %d, want %d", got, want)
			}
			return nil
		}
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: ds(`name = "redis"`),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("data.kloudfuse_apm_service.x", "hash", "h-redis-svc"),
					duration(3600),
				),
			},
			{
				Config: ds(`
  name     = "redis"
  lookback = "7d"`),
				Check: duration(7 * 86400),
			},
			{Config: ds(`
  name     = "redis"
  lookback = "30s"`), ExpectError: regexp.MustCompile(`isn't a duration of at least 1m`)},
			{Config: ds(`
  name     = "nope"
  lookback = "24h"`), ExpectError: regexp.MustCompile(`(?s)No APM service named "nope" reported in the last\s+1d`)},
		},
	})
}

func TestAlertAPM_ValidationErrors(t *testing.T) {
	ums := newFakeUMS(t)
	svc := `service = { name = "checkout", labels = { namespace = "prod" }, hash = "h" }`
	cases := []struct{ body, want string }{
		{`apm {
    ` + svc + `
    kpi = "latency-p99"
  }
  condition {
    reducer   = "last"
    threshold = 1
  }`, `"last" never fires on APM data`},
		{`apm {
    ` + svc + `
    kpi = "apdex"
  }
  condition { threshold = 2 }`, `apdex threshold must be between 0 and 1`},
		{`apm {
    ` + svc + `
    kpi = "apdex"
  }
  condition { threshold = 0.5 }
  warning { threshold = 1.5 }`, `warning.threshold|apdex threshold must be between 0 and 1`},
		{`apm {
    ` + svc + `
    kpi = "requests-per-second"
  }
  change {}
  condition { threshold = 1 }`, `APM alerts offer threshold and anomaly detection`},
		{`apm {
    ` + svc + `
    kpi     = "requests-per-second"
    filters = { "bad-name" = "x" }
  }
  condition { threshold = 1 }`, `isn't a valid label name`},
		{`apm { kpi = "requests-per-second" }
  condition { threshold = 1 }`, `Missing service`},
		{`apm { ` + svc + ` }
  condition { threshold = 1 }`, `Missing KPI`},
		{`apm {
    ` + svc + `
    kpi = "requests"
  }
  condition { threshold = 1 }`, `value must be one of`},
		{`apm {
    ` + svc + `
    kpi = "requests-per-second"
  }
  metrics { query = "up" }
  condition { threshold = 1 }`, `Conflicting stream blocks`},
		{`apm {
    ` + svc + `
    kpi = "requests-per-second"
  }
  no_data_state = "EvaluateAsZero"
  condition { threshold = 1 }`, `only available for metrics threshold and outliers`},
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

func TestAlertAPM_NativeHistogramSetting(t *testing.T) {
	ums := newFakeUMS(t)
	ums.addFolder("f1", "Team A")
	ums.withAPM(func(a *fakeAPM) { a.configMissing = true })
	cfg := func(native string) string {
		return alertConfig(ums.URL(), `
  uid    = "nh"
  title  = "T"
  folder = "f1"
  apm {
    service = { name = "payments", labels = {}, hash = "h-payments" }
    kpi     = "latency-p90"
`+native+`
  }
  condition { threshold = 1 }
`)
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg(""), ExpectError: regexp.MustCompile(`(?s)Set apm.native_histogram`)},
			{
				Config: cfg("    native_histogram = true"),
				Check: checkAlert(ums, "nh", func(main, _ client.AlertRule) error {
					if got := ruleExpr(main); !regexp.MustCompile(`rate\(edge_latency\{`).MatchString(got) {
						return fmt.Errorf("expr = %q", got)
					}
					return nil
				}),
			},
		},
	})
}

// An APM rule the Kloudfuse UI wrote (a firebird fixture, with a warning
// child under a random uid) imports with a literal service object and
// moves into tf_<uid>.
func TestAlertAPM_ImportUIRule(t *testing.T) {
	ums := newFakeUMS(t)
	ums.addFolder("folder-1", "Team A")
	raw, err := os.ReadFile("../alerts/testdata/firebird/apm_warning.json")
	if err != nil {
		t.Fatal(err)
	}
	var fx struct {
		Expected struct{ Main, Warning client.AlertRule } `json:"expected"`
	}
	if err := json.Unmarshal(raw, &fx); err != nil {
		t.Fatal(err)
	}
	const uid, wuid = "c0ffee00-0000-4000-8000-000000000001", "c0ffee00-0000-4000-8000-000000000002"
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
  window = "15m"
  apm {
    service = { name = "checkout", labels = { cluster = "east", namespace = "prod" }, hash = "h-checkout-prod" }
    kpi     = "latency-p95"
  }
  condition {
    threshold          = 800
    recovery_threshold = 700
  }
  warning {
    threshold          = 600
    recovery_threshold = 500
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
					for k, v := range map[string]string{
						"apm.service.name": "checkout", "apm.service.hash": "h-checkout-prod", "apm.service.labels.namespace": "prod",
						"apm.kpi": "latency-p95", "condition.reducer": "min", "warning_uid": wuid, "in_sync": "false",
					} {
						if a[k] != v {
							return fmt.Errorf("%s = %q, want %q", k, a[k], v)
						}
					}
					return nil
				},
			},
			{
				Config: cfg,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(alertAddr, plancheck.ResourceActionUpdate),
				}},
				Check: func(*terraform.State) error {
					if got := ums.rulesInGroup("folder-1", "tf_"+uid); len(got) != 2 {
						return fmt.Errorf("tf group = %v", got)
					}
					if got, want := ruleExpr(ums.alertRule(uid)), ruleExpr(fx.Expected.Main); got != want {
						return fmt.Errorf("expr changed: %q, firebird wrote %q", got, want)
					}
					return nil
				},
			},
			{Config: cfg, PlanOnly: true},
		},
	})
}

// TestAccAlertsApm picks a real APM service with kloudfuse_apm_service (a
// Kloudfuse service if the cluster traces itself, else the first one that
// reported in the last hour), creates a p99 latency alert on it, reads it
// back in sync, switches it to an anomaly on its request rate, imports it
// and destroys it. Skips when no APM service reported in the last hour.
// Needs TF_ACC=1 and an Admin token.
func TestAccAlertsApm(t *testing.T) {
	if os.Getenv("TF_ACC") == "" {
		t.Skip("acceptance test: set TF_ACC=1")
	}
	testAccPreCheck(t)
	c, err := client.New(client.Config{URL: strings.TrimSpace(testAccURL()), Token: os.Getenv(envToken)})
	if err != nil {
		t.Fatal(err)
	}
	services, err := c.ListAPMServices(context.Background(), time.Now(), client.APMServicesWindow)
	if err != nil {
		t.Fatalf("listing APM services: %v", err)
	}
	if len(services) == 0 {
		t.Skip("no APM service reported in the last hour on this install, so there is nothing to alert on")
	}
	svc := services[0]
	for _, s := range services {
		if strings.HasPrefix(s.Name, "kf") || strings.Contains(s.Name, "kloudfuse") {
			svc = s
			break
		}
	}
	matchLabels := "{"
	for _, k := range sortedFilterKeysForTest(svc.Labels) {
		matchLabels += fmt.Sprintf(" %q = %q,", k, svc.Labels[k])
	}
	matchLabels += " }"
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	uid := "tfaccapm" + suffix[len(suffix)-10:]
	cfg := func(kpi, detection, condition string) string {
		return `
data "kloudfuse_apm_service" "svc" {
  name         = "` + svc.Name + `"
  match_labels = ` + matchLabels + `
}

resource "kloudfuse_folder" "a" {
  title = "tf-acc-alerts-apm-` + suffix + `"
}

resource "kloudfuse_alert" "test" {
  uid    = "` + uid + `"
  title  = "tf-acc apm alert ` + suffix + `"
  folder = kloudfuse_folder.a.uid
  apm {
    service = data.kloudfuse_apm_service.svc
    kpi     = "` + kpi + `"
  }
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
				Config: cfg("latency-p99", "", "    threshold = 100000"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("data.kloudfuse_apm_service.svc", "hash", svc.Hash),
					resource.TestCheckResourceAttr(alertAddr, "in_sync", "true"),
					resource.TestCheckResourceAttr(alertAddr, "managed", "true"),
				),
			},
			{Config: cfg("latency-p99", "", "    threshold = 100000"), PlanOnly: true},
			{
				Config: cfg("requests-per-second", `  anomaly { algorithm = "agile" }`, "    threshold = 50"),
				Check:  resource.TestCheckResourceAttr(alertAddr, "in_sync", "true"),
			},
			{Config: cfg("requests-per-second", `  anomaly { algorithm = "agile" }`, "    threshold = 50"), PlanOnly: true},
			{ResourceName: alertAddr, ImportState: true, ImportStateId: uid, ImportStateVerify: true},
		},
	})
}

func sortedFilterKeysForTest(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// A service object whose fields reference resources created in the same
// apply is unknown at plan, and decoded only once known.
func TestAlertAPM_ReferencesToNewResources(t *testing.T) {
	ums := newFakeUMS(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config: providerConfig(ums.URL()) + `
resource "kloudfuse_folder" "f" {
  title = "Alerts"
}

resource "kloudfuse_alert" "test" {
  uid    = "refs"
  title  = "Refs"
  folder = kloudfuse_folder.f.uid
  apm {
    service = { name = kloudfuse_folder.f.uid, labels = { folder = kloudfuse_folder.f.uid }, hash = kloudfuse_folder.f.uid }
    kpi     = "requests-per-second"
  }
  condition { threshold = 1 }
}
`,
			Check: resource.ComposeAggregateTestCheckFunc(
				resource.TestCheckResourceAttr(alertAddr, "in_sync", "true"),
				resource.TestCheckResourceAttrPair(alertAddr, "apm.service.name", "kloudfuse_folder.f", "uid"),
			),
		}},
	})
}

// Only KPIs whose query depends on the histogram family read the install's
// setting: a request-rate alert works with conf/config.json unreachable.
func TestAlertAPM_NoConfigReadForFamilyFreeKPIs(t *testing.T) {
	ums := newFakeUMS(t)
	ums.addFolder("f1", "Team A")
	ums.withAPM(func(a *fakeAPM) { a.configMissing = true })
	cfg := alertConfig(ums.URL(), `
  uid    = "rps"
  title  = "T"
  folder = "f1"
  apm {
    service = { name = "payments", labels = {}, hash = "h-payments" }
    kpi     = "requests-per-second"
  }
  condition { threshold = 1 }
`)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg, Check: resource.TestCheckResourceAttr(alertAddr, "in_sync", "true")},
			{Config: cfg, PlanOnly: true},
			{ResourceName: alertAddr, ImportState: true, ImportStateId: "rps", ImportStateVerify: true},
		},
	})
}

// objValue is an object of typ with the given attributes set, the rest null.
func objValue(typ tftypes.Object, set map[string]tftypes.Value) tftypes.Value {
	vals := map[string]tftypes.Value{}
	for name, at := range typ.AttributeTypes {
		if v, ok := set[name]; ok {
			vals[name] = v
		} else {
			vals[name] = tftypes.NewValue(at, nil)
		}
	}
	return tftypes.NewValue(typ, vals)
}

// alertConfigWarnings runs ValidateConfig on an APM alert with the given
// service hash and returns its warnings.
func alertConfigWarnings(t *testing.T, hash string) []string {
	t.Helper()
	ctx := context.Background()
	r := &AlertResource{}
	var sr fwresource.SchemaResponse
	r.Schema(ctx, fwresource.SchemaRequest{}, &sr)
	typ, _ := sr.Schema.Type().TerraformType(ctx).(tftypes.Object)
	str := func(s string) tftypes.Value { return tftypes.NewValue(tftypes.String, s) }
	apmType, _ := typ.AttributeTypes["apm"].(tftypes.Object)
	svcType, _ := apmType.AttributeTypes["service"].(tftypes.Object)
	labelsType := svcType.AttributeTypes["labels"]
	condType, _ := typ.AttributeTypes["condition"].(tftypes.Object)
	raw := objValue(typ, map[string]tftypes.Value{
		"title": str("T"), "folder": str("f1"),
		"apm": objValue(apmType, map[string]tftypes.Value{
			"service": tftypes.NewValue(svcType, map[string]tftypes.Value{
				"name": str("checkout"), "hash": str(hash),
				"labels": tftypes.NewValue(labelsType, map[string]tftypes.Value{"namespace": str("prod")}),
			}),
			"kpi": str("requests-per-second"),
		}),
		"condition": objValue(condType, map[string]tftypes.Value{"threshold": tftypes.NewValue(tftypes.Number, 1)}),
	})
	var resp fwresource.ValidateConfigResponse
	r.ValidateConfig(ctx, fwresource.ValidateConfigRequest{Config: tfsdk.Config{Schema: sr.Schema, Raw: raw}}, &resp)
	var out []string
	for _, d := range resp.Diagnostics {
		if d.Severity() == diag.SeverityError {
			t.Fatalf("unexpected error: %s: %s", d.Summary(), d.Detail())
		}
		out = append(out, d.Summary())
	}
	return out
}

// A service without a hash is allowed, with a warning: the editor finds it
// by name only when the name is unique.
func TestAlertAPM_ServiceWithoutHashWarns(t *testing.T) {
	if got := alertConfigWarnings(t, ""); len(got) != 1 || got[0] != "APM service without a hash" {
		t.Errorf("warnings without a hash = %q", got)
	}
	if got := alertConfigWarnings(t, "h-checkout-prod"); len(got) != 0 {
		t.Errorf("warnings with a hash = %q", got)
	}
}
