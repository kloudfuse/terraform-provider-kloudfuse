package provider

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

const rcAddr = "kloudfuse_rate_control_policy.test"

func rcConfig(url, body string) string {
	return providerConfig(url) + `
resource "kloudfuse_rate_control_policy" "test" {
` + body + `
}
`
}

// checkRC checks the fake's stored policy and rules for a stream.
func checkRC(ums *fakeUMS, stream string, fn func(p *client.RateControlPolicy, rules []client.RateControlLabelRule, hasRules bool) error) resource.TestCheckFunc {
	return func(*terraform.State) error {
		var p *client.RateControlPolicy
		var rules []client.RateControlLabelRule
		var has bool
		ums.withConfig(func() {
			s := ums.rateControl()
			p = s.policies[stream]
			rules, has = s.rules[stream]
		})
		return fn(p, rules, has)
	}
}

func rcRuleSummary(rules []client.RateControlLabelRule) string {
	parts := make([]string, 0, len(rules))
	for _, r := range rules {
		ls := make([]string, 0, len(r.Labels))
		for _, l := range r.Labels {
			ls = append(ls, l.Key+"="+l.Value)
		}
		parts = append(parts, r.ClassName+"{"+strings.Join(ls, ",")+"}")
	}
	return strings.Join(parts, " ")
}

const rcMetrics = `
  stream_type    = "METRICS"
  ingestion_rate = 1000000
  burst          = 200000
  default_class  = { rate = 600000 }
  custom_class = [
    {
      name = "batch"
      rate = 100000
      label_rule = [
        { labels = { namespace = "batch-.*", team = "data" } },
        { labels = { job = "backfill" } },
      ]
    },
    {
      name = "noisy"
      rate = 50000
      label_rule = [{ labels = { service = "chatty" } }]
    },
    {
      name = "spare"
      rate = 0
    },
  ]
`

func TestRateControlPolicy_Lifecycle(t *testing.T) {
	ums := newFakeUMS(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		CheckDestroy: func(*terraform.State) error {
			var n, m int
			ums.withConfig(func() { n, m = len(ums.rateControl().policies), len(ums.rateControl().rules) })
			if n != 0 || m != 0 {
				return fmt.Errorf("%d policies and %d rule sets left", n, m)
			}
			ums.mu.Lock()
			defer ums.mu.Unlock()
			for k, v := range ums.markers {
				if v && strings.HasPrefix(k, client.ManagedTypeRateControlPolicy+"/") {
					return fmt.Errorf("marker %s left", k)
				}
			}
			return nil
		},
		Steps: []resource.TestStep{
			{
				Config: rcConfig(ums.URL(), rcMetrics),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(rcAddr, "id", "METRICS"),
					resource.TestCheckResourceAttr(rcAddr, "managed", "true"),
					resource.TestCheckResourceAttr(rcAddr, "default_class.action", "DROP"),
					resource.TestCheckResourceAttr(rcAddr, "custom_class.0.action", "DROP"),
					resource.TestCheckResourceAttr(rcAddr, "evaluation_order.#", "3"),
					resource.TestCheckResourceAttr(rcAddr, "evaluation_order.2", "noisy"),
					expectMarked(ums, client.ManagedTypeRateControlPolicy, "METRICS"),
					checkRC(ums, "METRICS", func(p *client.RateControlPolicy, rules []client.RateControlLabelRule, _ bool) error {
						if p == nil || p.IngestionRate != 1000000 || p.Burst != 200000 || p.DefaultClass.Name != "default" || p.DefaultClass.Rate != 600000 {
							return fmt.Errorf("policy = %+v", p)
						}
						var names []string
						for _, c := range p.CustomClasses {
							names = append(names, fmt.Sprintf("%s:%d:%s", c.Name, c.Rate, c.Action))
						}
						if got := strings.Join(names, " "); got != "batch:100000:DROP noisy:50000:DROP spare:0:DROP" {
							return fmt.Errorf("classes = %s", got)
						}
						// Class order, then rule order; matchers by key.
						if got := rcRuleSummary(rules); got != "batch{namespace=batch-.*,team=data} batch{job=backfill} noisy{service=chatty}" {
							return fmt.Errorf("rules = %s", got)
						}
						return nil
					}),
					func(*terraform.State) error {
						var ops []string
						ums.withConfig(func() { ops = ums.rateControl().ops })
						want := []string{"addOrUpdateRateControlPolicy METRICS", "addOrUpdateRateControlClassLabelRules METRICS"}
						if !slices.Equal(ops, want) {
							return fmt.Errorf("writes = %v, want %v", ops, want)
						}
						return nil
					},
				),
			},
			{Config: rcConfig(ums.URL(), rcMetrics), PlanOnly: true},
			{ResourceName: rcAddr, ImportState: true, ImportStateVerify: true},
			{
				// In place: rates, a class dropped, a rule changed, classes reordered.
				Config: rcConfig(ums.URL(), `
  stream_type    = "METRICS"
  ingestion_rate = 2000000
  burst          = 0
  default_class  = { rate = 1500000, action = "DROP" }
  custom_class = [
    {
      name       = "noisy"
      rate       = 10000
      label_rule = [{ labels = { service = "chatty|loud" } }]
    },
    {
      name       = "batch"
      rate       = 200000
      label_rule = [{ labels = { namespace = "batch-.*" } }]
    },
  ]
`),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(rcAddr, plancheck.ResourceActionUpdate)}},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(rcAddr, "burst", "0"),
					resource.TestCheckResourceAttr(rcAddr, "evaluation_order.0", "noisy"),
					resource.TestCheckResourceAttr(rcAddr, "evaluation_order.1", "batch"),
					checkRC(ums, "METRICS", func(p *client.RateControlPolicy, rules []client.RateControlLabelRule, _ bool) error {
						if p.IngestionRate != 2000000 || len(p.CustomClasses) != 2 || p.CustomClasses[0].Name != "noisy" {
							return fmt.Errorf("policy = %+v", p)
						}
						if got := rcRuleSummary(rules); got != "noisy{service=chatty|loud} batch{namespace=batch-.*}" {
							return fmt.Errorf("rules = %s", got)
						}
						return nil
					}),
				),
			},
			{
				// Changed in the UI: the plan shows it.
				PreConfig: func() {
					ums.withConfig(func() { ums.rateControl().policies["METRICS"].CustomClasses[0].Rate = 99 })
				},
				Config: rcConfig(ums.URL(), `
  stream_type    = "METRICS"
  ingestion_rate = 2000000
  burst          = 0
  default_class  = { rate = 1500000, action = "DROP" }
  custom_class = [
    {
      name       = "noisy"
      rate       = 10000
      label_rule = [{ labels = { service = "chatty|loud" } }]
    },
    {
      name       = "batch"
      rate       = 200000
      label_rule = [{ labels = { namespace = "batch-.*" } }]
    },
  ]
`),
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
			{
				// No custom classes: the rules are saved empty, as the editor does.
				Config: rcConfig(ums.URL(), `
  stream_type    = "METRICS"
  ingestion_rate = 2000000
  burst          = 0
  default_class  = { rate = 1500000 }
`),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckNoResourceAttr(rcAddr, "custom_class"),
					resource.TestCheckResourceAttr(rcAddr, "evaluation_order.#", "0"),
					checkRC(ums, "METRICS", func(p *client.RateControlPolicy, rules []client.RateControlLabelRule, has bool) error {
						if len(p.CustomClasses) != 0 || len(rules) != 0 || !has {
							return fmt.Errorf("classes = %v, rules = %v (stored: %v)", p.CustomClasses, rules, has)
						}
						return nil
					}),
				),
			},
			{Config: rcConfig(ums.URL(), `
  stream_type    = "METRICS"
  ingestion_rate = 2000000
  burst          = 0
  default_class  = { rate = 1500000 }
`), PlanOnly: true},
			{
				// A new stream replaces the policy; the old one is deleted with its rules.
				Config: rcConfig(ums.URL(), `
  stream_type    = "EVENTS"
  ingestion_rate = 5000
  burst          = 500
  default_class  = { rate = 5000 }
  custom_class   = []
`),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(rcAddr, plancheck.ResourceActionDestroyBeforeCreate)}},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(rcAddr, "id", "EVENTS"),
					resource.TestCheckResourceAttr(rcAddr, "custom_class.#", "0"),
					checkRC(ums, "METRICS", func(p *client.RateControlPolicy, _ []client.RateControlLabelRule, has bool) error {
						if p != nil || has {
							return fmt.Errorf("METRICS policy %v / rules %v left", p, has)
						}
						if ums.isMarked(client.ManagedTypeRateControlPolicy, "METRICS") {
							return fmt.Errorf("METRICS still locked")
						}
						return nil
					}),
					expectMarked(ums, client.ManagedTypeRateControlPolicy, "EVENTS"),
				),
			},
			{Config: rcConfig(ums.URL(), `
  stream_type    = "EVENTS"
  ingestion_rate = 5000
  burst          = 500
  default_class  = { rate = 5000 }
  custom_class   = []
`), PlanOnly: true},
		},
	})
}

func TestRateControlPolicy_Validation(t *testing.T) {
	ums := newFakeUMS(t)
	head := "stream_type = \"METRICS\"\n ingestion_rate = 100\n burst = 0\n default_class = { rate = 10 }\n"
	for _, tc := range []struct{ body, want string }{
		{"stream_type = \"LLM\"\n ingestion_rate = 100\n burst = 0\n default_class = { rate = 10 }", `value must be one of`},
		{"stream_type = \"metrics\"\n ingestion_rate = 100\n burst = 0\n default_class = { rate = 10 }", `value must be one of`},
		{"stream_type = \"METRICS\"\n ingestion_rate = 0\n burst = 0\n default_class = { rate = 0 }", `ingestion_rate value must be between 1`},
		{"stream_type = \"METRICS\"\n ingestion_rate = 100\n burst = -1\n default_class = { rate = 0 }", `burst value must be between 0`},
		{"stream_type = \"METRICS\"\n ingestion_rate = 3000000000\n burst = 0\n default_class = { rate = 0 }", `2147483647`},
		{"stream_type = \"METRICS\"\n ingestion_rate = 100\n burst = 0\n default_class = { rate = 101 }", `Class rates exceed the ingestion rate`},
		{head + `custom_class = [{ name = "a", rate = 50 }, { name = "b", rate = 41 }]`, `default rate plus the custom class rates is 101`},
		{head + `custom_class = [{ name = "a", rate = 1 }, { name = "a", rate = 1 }]`, `Duplicate class name`},
		{head + `custom_class = [{ name = "default", rate = 1 }]`, `Reserved class name`},
		{head + `custom_class = [{ name = " ", rate = 1 }]`, `Missing class name`},
		{head + `custom_class = [{ name = "a", rate = 1, action = "THROTTLE" }]`, `value must be one of`},
		{"stream_type = \"METRICS\"\n ingestion_rate = 100\n burst = 0\n default_class = { rate = 1, action = \"ALLOW\" }", `value must be one of`},
		{head + `custom_class = [{ name = "a", rate = 1, label_rule = [{ labels = {} }] }]`, `at least 1`},
		{head + `custom_class = [{ name = "a", rate = 1, label_rule = [{ labels = { ns = "" } }] }]`, `Missing label value`},
		{head + `custom_class = [{ name = "a", rate = 1, label_rule = [{ labels = { "" = "x" } }] }]`, `Missing label key`},
	} {
		resource.UnitTest(t, resource.TestCase{
			ProtoV6ProviderFactories: testProtoV6ProviderFactories,
			Steps:                    []resource.TestStep{{Config: rcConfig(ums.URL(), tc.body), PlanOnly: true, ExpectError: regexp.MustCompile(tc.want)}},
		})
	}
	ums.mu.Lock()
	defer ums.mu.Unlock()
	if ums.configWrites != 0 {
		t.Errorf("%d writes from refused configurations", ums.configWrites)
	}
}

// A policy the UI saved: classes ordered by their rules, a class added by the
// ingest-key screen, a legacy policy's missing default class action.
func TestRateControlPolicy_ImportUIPolicy(t *testing.T) {
	ums := newFakeUMS(t)
	ums.withConfig(func() {
		s := ums.rateControl()
		s.policies["LOGS"] = &client.RateControlPolicy{StreamType: "LOGS", IngestionRate: 50000, Burst: 1000,
			DefaultClass: &client.RateControlClass{Name: "default", Rate: 40000, Action: "DROP"},
			CustomClasses: []*client.RateControlClass{
				{Name: "debug", Rate: 5000, Action: "DROP"},
				{Name: "key-ci", Rate: 0, Action: "DROP"},
			}}
		s.rules["LOGS"] = []client.RateControlLabelRule{
			{ClassName: "debug", Labels: []client.RateControlLabelSel{{Key: "level", Value: "debug|trace"}}},
			{ClassName: "key-ci", Labels: []client.RateControlLabelSel{{Key: "api_key", Value: "ci"}}},
		}
	})
	cfg := rcConfig(ums.URL(), `
  stream_type    = "LOGS"
  ingestion_rate = 50000
  burst          = 1000
  default_class  = { rate = 40000 }
  custom_class = [
    {
      name       = "debug"
      rate       = 5000
      label_rule = [{ labels = { level = "debug|trace" } }]
    },
    {
      name       = "key-ci"
      rate       = 0
      label_rule = [{ labels = { api_key = "ci" } }]
    },
  ]
`)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config:        cfg,
				ResourceName:  rcAddr,
				ImportState:   true,
				ImportStateId: "logs",
				ImportStateCheck: func(s []*terraform.InstanceState) error {
					a := s[0].Attributes
					want := map[string]string{"id": "LOGS", "stream_type": "LOGS", "ingestion_rate": "50000", "burst": "1000",
						"default_class.rate": "40000", "custom_class.#": "2", "custom_class.1.name": "key-ci",
						"custom_class.1.label_rule.0.labels.api_key": "ci", "evaluation_order.#": "2", "managed": "false"}
					for k, v := range want {
						if a[k] != v {
							return fmt.Errorf("%s = %q, want %q", k, a[k], v)
						}
					}
					return nil
				},
			},
			{
				// Imported, then the apply only locks it ("managed = false -> true").
				Config:             cfg,
				ResourceName:       rcAddr,
				ImportState:        true,
				ImportStateId:      "LOGS",
				ImportStatePersist: true,
			},
			{
				Config:           cfg,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(rcAddr, plancheck.ResourceActionUpdate)}},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(rcAddr, "managed", "true"),
					expectMarked(ums, client.ManagedTypeRateControlPolicy, "LOGS"),
				),
			},
			{Config: cfg, PlanOnly: true},
		},
	})
}

// Rules the editor can't represent: interleaved across classes, and for a
// class the policy lacks. Both show in evaluation_order and are rewritten.
func TestRateControlPolicy_InterleavedRules(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := rcConfig(ums.URL(), `
  stream_type    = "TRACES"
  ingestion_rate = 1000
  burst          = 0
  default_class  = { rate = 500 }
  custom_class = [
    {
      name = "a"
      rate = 100
      label_rule = [
        { labels = { service = "a1" } },
        { labels = { service = "a2" } },
      ]
    },
    {
      name       = "b"
      rate       = 100
      label_rule = [{ labels = { service = "b1" } }]
    },
  ]
`)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg},
			{
				// Interleaved from outside: [a, b, a]; same rules per class.
				PreConfig: func() {
					ums.withConfig(func() {
						r := ums.rateControl().rules["TRACES"]
						ums.rateControl().rules["TRACES"] = []client.RateControlLabelRule{r[0], r[2], r[1]}
					})
				},
				Config: cfg,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(rcAddr, plancheck.ResourceActionUpdate),
				}},
				Check: checkRC(ums, "TRACES", func(_ *client.RateControlPolicy, rules []client.RateControlLabelRule, _ bool) error {
					if got := rcRuleSummary(rules); got != "a{service=a1} a{service=a2} b{service=b1}" {
						return fmt.Errorf("rules = %s", got)
					}
					return nil
				}),
			},
			{
				// A rule for a class the policy doesn't have.
				PreConfig: func() {
					ums.withConfig(func() {
						s := ums.rateControl()
						s.rules["TRACES"] = append(s.rules["TRACES"], client.RateControlLabelRule{ClassName: "gone",
							Labels: []client.RateControlLabelSel{{Key: "service", Value: "x"}}})
					})
				},
				Config:             cfg,
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
			{Config: cfg, Check: resource.TestCheckResourceAttr(rcAddr, "evaluation_order.#", "3")},
			{Config: cfg, PlanOnly: true},
		},
	})
	if !rcInterleaved([]client.RateControlLabelRule{{ClassName: "a"}, {ClassName: "b"}, {ClassName: "a"}}) ||
		rcInterleaved([]client.RateControlLabelRule{{ClassName: "a"}, {ClassName: "a"}, {ClassName: "b"}}) {
		t.Error("rcInterleaved")
	}
}

func TestRateControlPolicy_ExistingPolicyRefused(t *testing.T) {
	ums := newFakeUMS(t)
	ums.withConfig(func() {
		ums.rateControl().policies["RUM"] = &client.RateControlPolicy{StreamType: "RUM", IngestionRate: 10, Burst: 0,
			DefaultClass: &client.RateControlClass{Name: "default", Rate: 10, Action: "DROP"}}
	})
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config:      rcConfig(ums.URL(), "stream_type = \"RUM\"\n ingestion_rate = 100\n burst = 0\n default_class = { rate = 100 }"),
			ExpectError: regexp.MustCompile(`(?s)already has a rate control policy.*terraform import\s+<address> RUM`),
		}},
	})
}

func TestRateControlPolicy_DeletedOutsideTerraform(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := rcConfig(ums.URL(), "stream_type = \"AGENT\"\n ingestion_rate = 100\n burst = 0\n default_class = { rate = 100 }")
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg},
			{
				PreConfig: func() {
					ums.withConfig(func() {
						delete(ums.rateControl().policies, "AGENT")
						delete(ums.rateControl().rules, "AGENT")
					})
				},
				Config:             cfg,
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
		},
	})
}

func TestRateControlPolicy_Lock(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := rcConfig(ums.URL(), `
  stream_type    = "EVENTS"
  ingestion_rate = 100
  burst          = 0
  default_class  = { rate = 50 }
  custom_class   = [{ name = "a", rate = 50, label_rule = [{ labels = { source = "k8s" } }] }]
`)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: cfg,
				Check: func(*terraform.State) error {
					// What the UI's save, ingest-key attach and delete send.
					for _, w := range []struct {
						q    string
						vars map[string]any
					}{
						{`mutation($p: RateControlPolicyInput!) { addOrUpdateRateControlPolicy(rateControlPolicy: $p) { streamType } }`,
							map[string]any{"p": map[string]any{"streamType": "EVENTS", "ingestionRate": 1, "burst": 0,
								"defaultClass": map[string]any{"name": "default", "rate": 0, "action": "DROP"}}}},
						{`mutation($r: RateControlClassLabelRulesInput!) { addOrUpdateRateControlClassLabelRules(rateControlClassLabelRules: $r) { streamType } }`,
							map[string]any{"r": map[string]any{"streamType": "EVENTS", "labelRules": []any{}}}},
						{`mutation($streamType: StreamType!) { deleteRateControlPolicy(streamType: $streamType) }`, map[string]any{"streamType": "EVENTS"}},
						{`mutation($streamType: StreamType!) { deleteRateControlClassLabelRules(streamType: $streamType) }`, map[string]any{"streamType": "EVENTS"}},
					} {
						if resp := rawConfigGraph(t, ums, w.q, w.vars); !strings.Contains(resp, client.ConfigGraphQLCodeManagedByTerraform) {
							return fmt.Errorf("a write without the managed-by header: %s, want the lock's refusal", resp)
						}
					}
					return nil
				},
			},
			// Nothing changed.
			{Config: cfg, PlanOnly: true},
			{
				// An admin detach: drift, and the apply locks it again.
				PreConfig: func() { ums.detachMarker(client.ManagedTypeRateControlPolicy, "EVENTS") },
				Config:    cfg,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(rcAddr, plancheck.ResourceActionUpdate),
				}},
				Check: expectMarked(ums, client.ManagedTypeRateControlPolicy, "EVENTS"),
			},
		},
	})
}

func TestRateControlPolicy_Unavailable(t *testing.T) {
	ums := newFakeUMS(t)
	ums.capsUnavailable = map[string]string{"kloudfuse_rate_control_policy": "user-mgmt-service unreachable"}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config:      rcConfig(ums.URL(), "stream_type = \"EVENTS\"\n ingestion_rate = 100\n burst = 0\n default_class = { rate = 100 }"),
			PlanOnly:    true,
			ExpectError: regexp.MustCompile(`user-mgmt-service unreachable`),
		}},
	})
}

func TestRateControlPolicy_ImportID(t *testing.T) {
	ums := newFakeUMS(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config:        rcConfig(ums.URL(), "stream_type = \"EVENTS\"\n ingestion_rate = 100\n burst = 0\n default_class = { rate = 100 }"),
			ResourceName:  rcAddr,
			ImportState:   true,
			ImportStateId: "LLM",
			ExpectError:   regexp.MustCompile(`Expected a stream type`),
		}},
	})
}

// TestAccRateControlPolicy runs against a real install: an EVENTS policy, the
// lock against writes without the Terraform header, an admin detach and an
// edit from outside Terraform (drift), and import. Needs TF_ACC=1, an Admin
// token, and an install with config-mgmt-service's lock and the
// rate_control_policy marker type.
//
// CAUTION: a rate-control policy drops ingest over its rates. The test skips
// unless the stream has no policy (so it never overwrites or deletes a real
// one), and uses rates far above any real events traffic, so nothing is
// dropped while it runs. Destroy deletes the policy and its rules.
func TestAccRateControlPolicy(t *testing.T) {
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
	if rc := caps.Lookup("kloudfuse_rate_control_policy", "resource"); rc == nil || !rc.Available {
		reason := "not listed (config-mgmt-service predates it)"
		if rc != nil && rc.Reason != nil {
			reason = *rc.Reason
		}
		t.Skipf("kloudfuse_rate_control_policy is unavailable on this install: %s", reason)
	}
	const stream = "EVENTS"
	if p, err := c.GetRateControlPolicy(t.Context(), stream); err != nil {
		t.Fatalf("reading the %s policy: %v", stream, err)
	} else if p != nil {
		t.Skipf("%s already has a rate control policy; not touching it", stream)
	}
	// Huge rates: two billion events a second, nothing is dropped.
	cfg := func(classRate string) string {
		return `
resource "kloudfuse_rate_control_policy" "test" {
  stream_type    = "` + stream + `"
  ingestion_rate = 2000000000
  burst          = 2000000000
  default_class  = { rate = 1000000000 }
  custom_class = [
    {
      name       = "tf_acc"
      rate       = ` + classRate + `
      label_rule = [{ labels = { tf_acc_never_set = "tf-acc-.*" } }]
    },
  ]
}
`
	}
	rawGraphQL := func(query string, vars map[string]any) string {
		body, _ := json.Marshal(map[string]any{"query": query, "variables": vars})
		code, resp := rawRequest(t, "POST", "/config/graph/api", body)
		if code != 200 {
			t.Fatalf("%s: %d %s", query, code, resp)
		}
		return resp
	}
	rawPut := func(classRate int) string {
		return rawGraphQL(`mutation($p: RateControlPolicyInput!) { addOrUpdateRateControlPolicy(rateControlPolicy: $p) { streamType } }`,
			map[string]any{"p": map[string]any{"streamType": stream, "ingestionRate": 2000000000, "burst": 2000000000,
				"defaultClass":  map[string]any{"name": "default", "rate": 1000000000, "action": "DROP"},
				"customClasses": []any{map[string]any{"name": "tf_acc", "rate": classRate, "action": "DROP"}}}})
	}
	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: cfg("500000000"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(rcAddr, "managed", "true"),
					resource.TestCheckResourceAttr(rcAddr, "evaluation_order.0", "tf_acc"),
					func(*terraform.State) error {
						if resp := rawPut(1); !strings.Contains(resp, client.ConfigGraphQLCodeManagedByTerraform) {
							return fmt.Errorf("a write without the managed-by header: %s, want the lock's refusal", resp)
						}
						if resp := rawGraphQL(`mutation($s: StreamType!) { deleteRateControlPolicy(streamType: $s) }`,
							map[string]any{"s": stream}); !strings.Contains(resp, client.ConfigGraphQLCodeManagedByTerraform) {
							return fmt.Errorf("a delete without the managed-by header: %s, want the lock's refusal", resp)
						}
						return nil
					},
				),
			},
			{Config: cfg("500000000"), PlanOnly: true},
			{
				PreConfig: func() {
					if code, body := rawRequest(t, "DELETE", "/rbac/managed-objects/"+client.ManagedTypeRateControlPolicy+"/"+stream, nil); code != 204 {
						t.Fatalf("detaching: %d %s", code, body)
					}
					if resp := rawPut(400000000); strings.Contains(resp, "errors") {
						t.Fatalf("editing after the detach: %s", resp)
					}
				},
				Config:             cfg("500000000"),
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
			{
				Config: cfg("500000000"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(rcAddr, "managed", "true"),
					resource.TestCheckResourceAttr(rcAddr, "custom_class.0.rate", "500000000"),
				),
			},
			{Config: cfg("600000000"), Check: resource.TestCheckResourceAttr(rcAddr, "custom_class.0.rate", "600000000")},
			{ResourceName: rcAddr, ImportState: true, ImportStateVerify: true},
		},
	})
}

// A rule written elsewhere with two matchers on one label (env=prod and
// env=staging) can't be held by labels, so it shows as a change to
// evaluation_order, and the apply rewrites it from the configuration.
func TestRateControlPolicy_DuplicateLabelMatcher(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := rcConfig(ums.URL(), `
  stream_type    = "TRACES"
  ingestion_rate = 1000
  burst          = 0
  default_class  = { rate = 500 }
  custom_class   = [{ name = "a", rate = 100, label_rule = [{ labels = { env = "staging" } }] }]
`)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg},
			{
				PreConfig: func() {
					ums.withConfig(func() {
						ums.rateControl().rules["TRACES"] = []client.RateControlLabelRule{{ClassName: "a",
							Labels: []client.RateControlLabelSel{{Key: "env", Value: "prod"}, {Key: "env", Value: "staging"}}}}
					})
				},
				Config: cfg,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(rcAddr, plancheck.ResourceActionUpdate),
				}},
				Check: checkRC(ums, "TRACES", func(_ *client.RateControlPolicy, rules []client.RateControlLabelRule, _ bool) error {
					if got := rcRuleSummary(rules); got != "a{env=staging}" {
						return fmt.Errorf("rules = %s", got)
					}
					return nil
				}),
			},
		},
	})
}

// Removing or renaming a class that has label rules removes those rules
// before the policy is saved: the ingester drops traffic routed to a class
// the policy lacks, so no write may leave such a rule.
func TestRateControlPolicy_RenameClassDropsNothing(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := func(second string) string {
		return rcConfig(ums.URL(), `
  stream_type    = "METRICS"
  ingestion_rate = 1000
  burst          = 100
  default_class  = { rate = 500 }
  custom_class = [
    {
      name       = "batch"
      rate       = 100
      label_rule = [{ labels = { namespace = "batch-.*" } }]
    },
    {
      name       = "`+second+`"
      rate       = 100
      label_rule = [{ labels = { service = "chatty" } }]
    },
  ]
`)
	}
	writes := func(want ...string) resource.TestCheckFunc {
		return func(*terraform.State) error {
			var ops, dropped []string
			ums.withConfig(func() {
				ops, dropped = ums.rateControl().ops, ums.rateControl().dropped
				ums.rateControl().ops = nil
			})
			if len(dropped) > 0 {
				return fmt.Errorf("traffic dropped: %v", dropped)
			}
			if !slices.Equal(ops, want) {
				return fmt.Errorf("writes = %v, want %v", ops, want)
			}
			return nil
		}
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				// Rules from the UI for a class no policy has yet: they are
				// removed before the policy is saved.
				PreConfig: func() {
					ums.withConfig(func() {
						ums.rateControl().rules["METRICS"] = []client.RateControlLabelRule{
							{ClassName: "old", Labels: []client.RateControlLabelSel{{Key: "team", Value: "x"}}},
							{ClassName: "batch", Labels: []client.RateControlLabelSel{{Key: "namespace", Value: "batch-.*"}}},
						}
					})
				},
				Config: cfg("noisy"),
				Check: writes("addOrUpdateRateControlClassLabelRules METRICS", "addOrUpdateRateControlPolicy METRICS",
					"addOrUpdateRateControlClassLabelRules METRICS"),
			},
			{
				// A rename: the old class's rules go first.
				Config: cfg("loud"),
				Check: resource.ComposeAggregateTestCheckFunc(
					writes("addOrUpdateRateControlClassLabelRules METRICS", "addOrUpdateRateControlPolicy METRICS",
						"addOrUpdateRateControlClassLabelRules METRICS"),
					checkRC(ums, "METRICS", func(_ *client.RateControlPolicy, rules []client.RateControlLabelRule, _ bool) error {
						if got := rcRuleSummary(rules); got != "batch{namespace=batch-.*} loud{service=chatty}" {
							return fmt.Errorf("rules = %s", got)
						}
						return nil
					}),
				),
			},
			{
				// No class removed: the policy, then the rules, as before.
				Config: rcConfig(ums.URL(), `
  stream_type    = "METRICS"
  ingestion_rate = 1000
  burst          = 100
  default_class  = { rate = 500 }
  custom_class = [
    {
      name       = "batch"
      rate       = 100
      label_rule = [{ labels = { namespace = "batch-.*" } }]
    },
    {
      name       = "loud"
      rate       = 100
      label_rule = [{ labels = { service = "chatty" } }]
    },
    {
      name       = "new"
      rate       = 100
      label_rule = [{ labels = { service = "fresh" } }]
    },
  ]
`),
				Check: writes("addOrUpdateRateControlPolicy METRICS", "addOrUpdateRateControlClassLabelRules METRICS"),
			},
		},
	})
}

// A failure at each write step: removing the dropped class's rules, saving
// the policy, saving the new rules. Each error says what was already
// changed, no state routes a rule to a missing class, and the next apply
// finishes the change.
func TestRateControlPolicy_WriteFailures(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := func(second string) string {
		return rcConfig(ums.URL(), `
  stream_type    = "METRICS"
  ingestion_rate = 1000
  burst          = 100
  default_class  = { rate = 500 }
  custom_class = [
    {
      name       = "batch"
      rate       = 100
      label_rule = [{ labels = { namespace = "batch-.*" } }]
    },
    {
      name       = "`+second+`"
      rate       = 100
      label_rule = [{ labels = { service = "chatty" } }]
    },
  ]
`)
	}
	rulesNoisy := []client.RateControlLabelRule{
		{ClassName: "batch", Labels: []client.RateControlLabelSel{{Key: "namespace", Value: "batch-.*"}}},
		{ClassName: "noisy", Labels: []client.RateControlLabelSel{{Key: "service", Value: "chatty"}}},
	}
	// expect checks the fake's policy classes and rules, and that no write
	// left a rule routing to a missing class.
	expect := func(classes, rules string) {
		t.Helper()
		ums.withConfig(func() {
			s := ums.rateControl()
			var names []string
			for _, c := range s.policies["METRICS"].CustomClasses {
				names = append(names, c.Name)
			}
			if got := strings.Join(names, " "); got != classes {
				t.Errorf("policy classes = %q, want %q", got, classes)
			}
			if got := rcRuleSummary(s.rules["METRICS"]); got != rules {
				t.Errorf("rules = %q, want %q", got, rules)
			}
			if len(s.dropped) > 0 {
				t.Errorf("traffic dropped: %v", s.dropped)
			}
		})
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg("noisy")},
			{
				// Step 1, removing the "noisy" rules, fails: nothing changes.
				PreConfig: func() {
					ums.withConfig(func() { ums.failConfigOps = map[string]int{"addOrUpdateRateControlClassLabelRules": 1} })
				},
				Config:      cfg("loud"),
				ExpectError: regexp.MustCompile(`(?s)Failed to save the rate control class label rules.*"noisy".*nothing\s+was\s+changed`),
			},
			{
				// Step 2, the policy, fails after the "noisy" rules are gone:
				// the error says so.
				PreConfig: func() {
					expect("batch noisy", "batch{namespace=batch-.*} noisy{service=chatty}")
					ums.withConfig(func() { ums.failConfigOps = map[string]int{"addOrUpdateRateControlPolicy": 1} })
				},
				Config: cfg("loud"),
				ExpectError: regexp.MustCompile(`(?s)Failed to save the rate control policy.*rules\s+for\s+"noisy"\s+had\s+already\s+been\s+removed.*` +
					`default\s+class`),
			},
			{
				// Step 3, the new rules, fails after the policy is saved.
				PreConfig: func() {
					expect("batch noisy", "batch{namespace=batch-.*}")
					ums.withConfig(func() {
						ums.rateControl().rules["METRICS"] = rulesNoisy
						ums.passConfigOps = map[string]int{"addOrUpdateRateControlClassLabelRules": 1}
						ums.failConfigOps = map[string]int{"addOrUpdateRateControlClassLabelRules": 1}
					})
				},
				Config: cfg("loud"),
				ExpectError: regexp.MustCompile(`(?s)policy\s+was\s+saved,\s+but\s+its\s+class\s+label\s+rules\s+weren't.*` +
					`rules\s+for\s+"noisy"\s+had\s+already\s+been\s+removed`),
			},
			{
				// The next apply finishes the change.
				PreConfig: func() { expect("batch loud", "batch{namespace=batch-.*}") },
				Config:    cfg("loud"),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(rcAddr, plancheck.ResourceActionUpdate),
				}},
				Check: func(*terraform.State) error {
					expect("batch loud", "batch{namespace=batch-.*} loud{service=chatty}")
					return nil
				},
			},
		},
	})
}

func TestRateControlPolicy_ZeroWarnings(t *testing.T) {
	rule := types.ListValueMust(rcRuleType, []attr.Value{types.ObjectValueMust(rcRuleAttrTypes, map[string]attr.Value{
		"labels": types.MapValueMust(types.StringType, map[string]attr.Value{"a": types.StringValue("b")}),
	})})
	class := func(name string, rate int64, rules types.List) rcClassModel {
		return rcClassModel{Name: types.StringValue(name), Rate: types.Int64Value(rate), Action: types.StringValue("DROP"), LabelRule: rules}
	}
	summaries := func(burst, def int64, classes ...rcClassModel) []string {
		var diags diag.Diagnostics
		m := RateControlPolicyResourceModel{Burst: types.Int64Value(burst)}
		rcWarnZeroRates(&m, rcDefaultModel{Rate: types.Int64Value(def)}, classes, &diags)
		if diags.HasError() {
			t.Fatalf("errors: %v", diags)
		}
		var out []string
		for _, d := range diags.Warnings() {
			out = append(out, d.Summary())
		}
		return out
	}
	if got := summaries(10, 5, class("a", 1, rule), class("spare", 0, types.ListNull(rcRuleType))); len(got) != 0 {
		t.Errorf("unexpected warnings %v", got)
	}
	got := summaries(0, 0, class("a", 0, rule))
	want := []string{"burst = 0 is a bucket of 1, not unlimited", "The default class's rate is 0", "A custom class's rate is 0"}
	if !slices.Equal(got, want) {
		t.Errorf("warnings = %v, want %v", got, want)
	}

	// Buckets of 1 from a nonzero burst: the class's whole percent of
	// ingestion_rate times burst, at least 1, on a single ingester.
	buckets := func(burst, def int64, classes ...rcClassModel) []string {
		var diags diag.Diagnostics
		m := RateControlPolicyResourceModel{Burst: types.Int64Value(burst), IngestionRate: types.Int64Value(1000)}
		rcWarnZeroRates(&m, rcDefaultModel{Rate: types.Int64Value(def)}, classes, &diags)
		var out []string
		for _, d := range diags.Warnings() {
			out = append(out, d.Summary()+": "+d.Detail())
		}
		return out
	}
	for _, tc := range []struct {
		name    string
		burst   int64
		def     int64
		classes []rcClassModel
		want    string // a substring of the only warning, "" for none
	}{
		{"shares above 1", 100, 500, []rcClassModel{class("a", 100, rule)}, ""},
		// 9 / 1000 is 0%: a bucket of 1 whatever burst is.
		{"class under 1%", 1000000, 500, []rcClassModel{class("a", 9, rule)}, `bucket of class "a" is 1`},
		// 10% of 15 is 1.5, truncated to 1.
		{"share of 1", 15, 500, []rcClassModel{class("a", 100, rule)}, `bucket of class "a" is 1`},
		{"default class", 5, 100, []rcClassModel{class("a", 800, rule)}, `bucket of class "default" is 1`},
		{"several", 1, 500, []rcClassModel{class("a", 400, rule)}, `buckets of classes "default", "a" are 1`},
		// A class without label rules gets no traffic.
		{"no rules", 15, 500, []rcClassModel{class("spare", 100, types.ListNull(rcRuleType))}, ""},
	} {
		got := buckets(tc.burst, tc.def, tc.classes...)
		switch {
		case tc.want == "" && len(got) != 0:
			t.Errorf("%s: unexpected warnings %v", tc.name, got)
		case tc.want != "" && (len(got) != 1 || !strings.Contains(got[0], "A class's burst bucket is 1") || !strings.Contains(got[0], tc.want)):
			t.Errorf("%s: warnings = %v, want one with %q", tc.name, got, tc.want)
		}
	}
}
