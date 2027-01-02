package provider

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	fwresource "github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

const rpAddr = "kloudfuse_retention_policy.test"

func rpConfig(url, body string) string {
	return providerConfig(url) + `
resource "kloudfuse_retention_policy" "test" {
` + body + `
}
`
}

// rpRule is a rules element in HCL; class "" is the default class.
func rpRule(class string, value int, unit string, resolution ...string) string {
	if class == "" {
		class = client.ObjectStoreDefaultClass
	}
	res := ""
	if len(resolution) > 0 {
		res = fmt.Sprintf(", resolution = %q", resolution[0])
	}
	return fmt.Sprintf(`{ class = %q%s, value = %d, unit = %q }`, class, res, value, unit)
}

func checkRetention(ums *fakeUMS, fn func(s *fakeRetention) error) resource.TestCheckFunc {
	return func(*terraform.State) (err error) {
		ums.withConfig(func() { err = fn(ums.retention()) })
		return err
	}
}

func wantStored(stream, want string) func(s *fakeRetention) error {
	return func(s *fakeRetention) error {
		if got := s.stored(stream); got != want {
			return fmt.Errorf("stored %s = %s, want %s", stream, got, want)
		}
		return nil
	}
}

func TestRetentionPolicy_Lifecycle(t *testing.T) {
	ums := newFakeUMS(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		CheckDestroy: func(*terraform.State) error {
			if ums.isMarked(client.ManagedTypeRetentionPolicy, "logs") {
				return fmt.Errorf("destroy left the lock")
			}
			var err error
			// Destroy leaves the values as they are.
			ums.withConfig(func() { err = wantStored("LOGS", "__kf_default/=14 DAYS")(ums.retention()) })
			return err
		},
		Steps: []resource.TestStep{
			{
				Config: rpConfig(ums.URL(), `
  stream = "LOGS"
  rules  = [`+rpRule("", 7, "DAYS")+`]`),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(rpAddr, "id", "LOGS"),
					resource.TestCheckResourceAttr(rpAddr, "rules.#", "1"),
					resource.TestCheckTypeSetElemNestedAttrs(rpAddr, "rules.*", map[string]string{
						"class": client.ObjectStoreDefaultClass, "value": "7", "unit": "DAYS"}),
					resource.TestCheckResourceAttr(rpAddr, "confirm", "false"),
					resource.TestCheckResourceAttr(rpAddr, "managed", "true"),
					checkRetention(ums, func(s *fakeRetention) error {
						if err := wantStored("LOGS", "__kf_default/=7 DAYS")(s); err != nil {
							return err
						}
						// The create sent the row bound to the version it read, unconfirmed.
						if len(s.lastRules) != 1 || s.lastRules[0].ExpectedUpdatedAt == nil || s.lastConfirm {
							return fmt.Errorf("create sent %+v confirm=%v", s.lastRules, s.lastConfirm)
						}
						return nil
					}),
				),
			},
			{
				Config: rpConfig(ums.URL(), `
  stream = "LOGS"
  rules  = [`+rpRule("", 14, "DAYS")+`]`),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(rpAddr, plancheck.ResourceActionUpdate),
				}},
				Check: checkRetention(ums, func(s *fakeRetention) error {
					if err := wantStored("LOGS", "__kf_default/=14 DAYS")(s); err != nil {
						return err
					}
					if len(s.lastRules) != 1 || s.lastRules[0].ExpectedUpdatedAt == nil {
						return fmt.Errorf("update sent %+v", s.lastRules)
					}
					return nil
				}),
			},
			{ResourceName: rpAddr, ImportState: true, ImportStateId: "logs", ImportStateVerify: true},
		},
	})
}

// A stream's classes from the chart, metrics resolutions included; a class
// not listed keeps its value, and removing a rule leaves its value.
func TestRetentionPolicy_MetricsAndUnlistedClasses(t *testing.T) {
	ums := newFakeUMS(t)
	ums.withConfig(func() {
		s := ums.retention()
		s.add("METRICS", client.ObjectStoreDefaultClass, "1800", 180)
		s.add("METRICS", "gold", "", 60)
	})
	all := "__kf_default/=30 DAYS, __kf_default/1800=180 DAYS, __kf_default/rollup=90 DAYS, gold/=60 DAYS"
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: rpConfig(ums.URL(), `
  stream = "METRICS"
  rules = [
    `+rpRule("", 15, "DAYS")+`,
    `+rpRule("", 1, "YEARS", "rollup")+`,
  ]`),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(rpAddr, "rules.#", "2"),
					resource.TestCheckTypeSetElemNestedAttrs(rpAddr, "rules.*", map[string]string{
						"resolution": "rollup", "value": "1", "unit": "YEARS"}),
					checkRetention(ums, wantStored("METRICS",
						"__kf_default/=15 DAYS, __kf_default/1800=180 DAYS, __kf_default/rollup=1 YEARS, gold/=60 DAYS")),
				),
			},
			{
				// Drop the rollup rule, add gold and the 1800 s resolution. gold is
				// listed for the first time with the value it has: nothing is sent for it.
				Config: rpConfig(ums.URL(), `
  stream = "METRICS"
  rules = [
    `+rpRule("", 15, "DAYS")+`,
    `+rpRule("", 2, "WEEKS", "1800")+`,
    `+rpRule("gold", 60, "DAYS")+`,
  ]`),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(rpAddr, "rules.#", "3"),
					checkRetention(ums, func(s *fakeRetention) error {
						if err := wantStored("METRICS",
							"__kf_default/=15 DAYS, __kf_default/1800=2 WEEKS, __kf_default/rollup=1 YEARS, gold/=60 DAYS")(s); err != nil {
							return err
						}
						var sent []string
						for _, r := range s.lastRules {
							sent = append(sent, r.Class+"/"+r.Resolution)
						}
						if strings.Join(sent, ",") != "__kf_default/1800" {
							return fmt.Errorf("update sent %v", sent)
						}
						return nil
					}),
				),
			},
			{
				// The import takes every class of the stream.
				PreConfig: func() {
					ums.withConfig(func() {
						ums.retention().saveAs("METRICS", client.ObjectStoreDefaultClass, "rollup", 90, "DAYS", "admin@example.com")
					})
				},
				ResourceName:       rpAddr,
				ImportState:        true,
				ImportStateId:      "METRICS",
				ImportStatePersist: false,
				ImportStateCheck: func(states []*terraform.InstanceState) error {
					if got := states[0].Attributes["rules.#"]; got != "4" {
						return fmt.Errorf("imported %s rules, want 4 (%s)", got, all)
					}
					return nil
				},
			},
		},
	})
}

// A configuration that matches what's stored sends nothing; a confirm change
// alone sends nothing either.
func TestRetentionPolicy_NoChangeWritesNothing(t *testing.T) {
	ums := newFakeUMS(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: rpConfig(ums.URL(), `
  stream = "TRACES"
  rules  = [`+rpRule("", 30, "DAYS")+`]`)},
			{Config: rpConfig(ums.URL(), `
  stream  = "TRACES"
  confirm = true
  rules   = [`+rpRule("", 30, "DAYS")+`]`)},
			{Config: rpConfig(ums.URL(), `
  stream = "TRACES"
  rules  = []`),
				Check: checkRetention(ums, func(s *fakeRetention) error {
					if s.calls != 0 {
						return fmt.Errorf("%d setRetentionPolicies calls, want none", s.calls)
					}
					return wantStored("TRACES", "__kf_default/=30 DAYS")(s)
				}),
			},
		},
	})
}

// Listing a row for the first time with the value it already has sends
// nothing: not without confirm while the controller can't compute a preview
// (which would fail PREVIEW_UNAVAILABLE for a no-op), and not with
// confirm = true (which would confirm a row nobody changed).
func TestRetentionPolicy_NewlyListedUnchangedRowNotSent(t *testing.T) {
	ums := newFakeUMS(t)
	ums.withConfig(func() { ums.retention().add("LOGS", "gold", "", 60) })
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: rpConfig(ums.URL(), `
  stream = "LOGS"
  rules  = [`+rpRule("", 7, "DAYS")+`]`)},
			{
				PreConfig: func() { ums.withConfig(func() { ums.retention().previewDown = true }) },
				Config: rpConfig(ums.URL(), `
  stream = "LOGS"
  rules  = [`+rpRule("", 7, "DAYS")+`, `+rpRule("gold", 60, "DAYS")+`]`),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(rpAddr, plancheck.ResourceActionUpdate),
				}},
				Check: checkRetention(ums, func(s *fakeRetention) error {
					if s.calls != 1 {
						return fmt.Errorf("%d setRetentionPolicies calls, want only the create's", s.calls)
					}
					return wantStored("LOGS", "__kf_default/=7 DAYS, gold/=60 DAYS")(s)
				}),
			},
			{
				// Drop gold, then list it again with confirm = true: still nothing sent, nothing confirmed.
				Config: rpConfig(ums.URL(), `
  stream = "LOGS"
  rules  = [`+rpRule("", 7, "DAYS")+`]`),
			},
			{
				Config: rpConfig(ums.URL(), `
  stream  = "LOGS"
  confirm = true
  rules   = [`+rpRule("", 7, "DAYS")+`, `+rpRule("gold", 60, "DAYS")+`]`),
				Check: checkRetention(ums, func(s *fakeRetention) error {
					if s.calls != 1 {
						return fmt.Errorf("%d setRetentionPolicies calls, want only the create's", s.calls)
					}
					return wantStored("LOGS", "__kf_default/=7 DAYS, gold/=60 DAYS")(s)
				}),
			},
		},
	})
}

// A rule naming a class the chart doesn't define fails the plan; so does a
// change to a retired one. A retired class whose value isn't changed plans.
func TestRetentionPolicy_UnknownAndRetiredClasses(t *testing.T) {
	ums := newFakeUMS(t)
	ums.withConfig(func() { ums.retention().add("EVENTS", "bronze", "", 10) })
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: rpConfig(ums.URL(), `
  stream = "EVENTS"
  rules  = [`+rpRule("silver", 7, "DAYS")+`]`),
				PlanOnly:    true,
				ExpectError: regexp.MustCompile(`(?s)Unknown retention class.*no retention class silver.*classes:\s+class\s+__kf_default.*class\s+bronze`),
			},
			{
				Config: rpConfig(ums.URL(), `
  stream = "EVENTS"
  rules  = [`+rpRule("", 7, "DAYS", "rollup")+`]`),
				PlanOnly:    true,
				ExpectError: regexp.MustCompile(`Only metrics rules take a resolution`),
			},
			{Config: rpConfig(ums.URL(), `
  stream = "EVENTS"
  rules  = [`+rpRule("bronze", 10, "DAYS")+`, `+rpRule("", 7, "DAYS")+`]`)},
			{
				PreConfig: func() { ums.withConfig(func() { ums.retention().row("EVENTS", "bronze", "").Retired = true }) },
				Config: rpConfig(ums.URL(), `
  stream = "EVENTS"
  rules  = [`+rpRule("bronze", 5, "DAYS")+`, `+rpRule("", 7, "DAYS")+`]`),
				ExpectError: regexp.MustCompile(`(?s)Retired retention class.*class bronze.*is retired`),
			},
			{
				// Unchanged, it plans (with a warning): only the default class changes.
				Config: rpConfig(ums.URL(), `
  stream = "EVENTS"
  rules  = [`+rpRule("bronze", 10, "DAYS")+`, `+rpRule("", 8, "DAYS")+`]`),
				Check: checkRetention(ums, wantStored("EVENTS", "__kf_default/=8 DAYS, bronze/=10 DAYS")),
			},
		},
	})
}

// A change below the floor fails with a diagnostic that says why, shows the
// preview and asks for confirm = true; with it, the change saves confirmed.
func TestRetentionPolicy_ConfirmationNeeded(t *testing.T) {
	ums := newFakeUMS(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: rpConfig(ums.URL(), `
  stream = "RUM"
  rules  = [`+rpRule("", 12, "HOURS")+`]`),
				ExpectError: regexp.MustCompile(`(?s)Retention change needs a confirmation.*rum/__kf_default/\s+is\s+below\s+the\s+retention\s+floor.*deletes\s+42\s+segments\s+\(3\.0\s+GiB\).*over\s+3\s+runs.*set\s+confirm\s+=\s+true`),
			},
			{
				// The failed create saved nothing and took no lock.
				Config: rpConfig(ums.URL(), `
  stream  = "RUM"
  confirm = true
  rules   = [`+rpRule("", 12, "HOURS")+`]`),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(rpAddr, "confirm", "true"),
					checkRetention(ums, func(s *fakeRetention) error {
						if !s.lastConfirm {
							return fmt.Errorf("the save wasn't confirmed")
						}
						return wantStored("RUM", "__kf_default/=12 HOURS*")(s)
					}),
				),
			},
			{
				// Confirm back to false changes nothing; the next change is checked again.
				Config: rpConfig(ums.URL(), `
  stream = "RUM"
  rules  = [`+rpRule("", 12, "HOURS")+`]`),
				Check: checkRetention(ums, wantStored("RUM", "__kf_default/=12 HOURS*")),
			},
			{
				Config: rpConfig(ums.URL(), `
  stream = "RUM"
  rules  = [`+rpRule("", 6, "HOURS")+`]`),
				ExpectError: regexp.MustCompile(`Retention change needs a confirmation`),
			},
		},
	})
}

// A large cut needs a confirmation too; a controller that can't say fails
// with PREVIEW_UNAVAILABLE's own diagnostic.
func TestRetentionPolicy_LargeCutAndPreviewUnavailable(t *testing.T) {
	ums := newFakeUMS(t)
	ums.withConfig(func() { ums.retention().largeCut = true })
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: rpConfig(ums.URL(), `
  stream = "LOGS"
  rules  = [`+rpRule("", 3, "DAYS")+`]`),
				ExpectError: regexp.MustCompile(`(?s)needs a confirmation.*deletes\s+a\s+large\s+part\s+of\s+kf_logs_REALTIME`),
			},
			{
				PreConfig: func() { ums.withConfig(func() { ums.retention().previewDown = true }) },
				Config: rpConfig(ums.URL(), `
  stream = "LOGS"
  rules  = [`+rpRule("", 3, "DAYS")+`]`),
				ExpectError: regexp.MustCompile(`(?s)Couldn't check whether the retention change needs a\s+confirmation.*controller down`),
			},
		},
	})
}

// A save elsewhere between the refresh and the apply fails the apply with
// CONFLICT instead of overwriting it.
func TestRetentionPolicy_ConflictOnUpdate(t *testing.T) {
	ums := newFakeUMS(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: rpConfig(ums.URL(), `
  stream = "LOGS_VIEWS"
  rules  = [`+rpRule("", 7, "DAYS")+`]`)},
			{
				Config: rpConfig(ums.URL(), `
  stream = "LOGS_VIEWS"
  rules  = [`+rpRule("", 5, "DAYS")+`]`),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{saveBeforeApply(func() {
					ums.withConfig(func() {
						ums.retention().saveAs("LOGS_VIEWS", client.ObjectStoreDefaultClass, "", 9, "DAYS", "admin@example.com")
					})
				})}},
				ExpectError: regexp.MustCompile(`(?s)Retention policy changed since the plan.*changed by admin@example.com`),
			},
		},
	})
}

// Another configuration's lock refuses the create; the page can't change a
// managed stream's retention.
func TestRetentionPolicy_Lock(t *testing.T) {
	ums := newFakeUMS(t)
	ums.withConfig(func() { ums.markers = map[string]bool{client.ManagedTypeRetentionPolicy + "/agent": true} })
	cfg := rpConfig(ums.URL(), `
  stream = "AGENT"
  rules  = []`)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config:      cfg,
				ExpectError: regexp.MustCompile(`(?s)already\s+locked\s+as\s+managed\s+by\s+Terraform.*terraform\s+import\s+<address>\s+"AGENT"`),
			},
			{
				PreConfig: func() { ums.detachMarker(client.ManagedTypeRetentionPolicy, "agent") },
				Config:    cfg,
				Check: func(*terraform.State) error {
					out := rawConfigGraph(t, ums, `mutation($rules: [RetentionPolicyUpdateInput!]!) { setRetentionPolicies(rules: $rules) { stream } }`,
						map[string]any{"rules": []any{map[string]any{"stream": "AGENT", "class": client.ObjectStoreDefaultClass,
							"value": 3, "unit": "DAYS"}}})
					if !strings.Contains(out, client.ConfigGraphQLCodeManagedByTerraform) {
						return fmt.Errorf("the page's save went through: %s", out)
					}
					return nil
				},
			},
		},
	})
}

// A save on the page while the lock was detached shows as drift, and the
// apply puts the configuration back.
func TestRetentionPolicy_DriftReverted(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := rpConfig(ums.URL(), `
  stream = "AGENT_EVALUATIONS"
  rules  = [`+rpRule("", 60, "DAYS")+`]`)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg},
			{
				PreConfig: func() {
					ums.detachMarker(client.ManagedTypeRetentionPolicy, "agent_evaluations")
					ums.withConfig(func() {
						ums.retention().saveAs("AGENT_EVALUATIONS", client.ObjectStoreDefaultClass, "", 2, "DAYS", "admin@example.com")
					})
				},
				Config: cfg,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(rpAddr, plancheck.ResourceActionUpdate),
				}},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(rpAddr, "managed", "true"),
					checkRetention(ums, wantStored("AGENT_EVALUATIONS", "__kf_default/=60 DAYS")),
				),
			},
		},
	})
}

func TestRetentionPolicy_Validation(t *testing.T) {
	ums := newFakeUMS(t)
	for _, tc := range []struct{ body, want string }{
		{`stream = "LOGS"
  rules = [` + rpRule("", 1, "DAYS") + `, ` + rpRule("", 2, "DAYS") + `]`, `Two rules for one class and resolution`},
		{`stream = "METRICS"
  rules = [` + rpRule("", 1, "DAYS", "hourly") + `]`, `must be rollup or a resolution in seconds`},
		{`stream = "LOGS"
  rules = [` + rpRule("", 1, "days") + `]`, `unit`},
		{`stream = "LOGS"
  rules = [` + rpRule("", 0, "DAYS") + `]`, `value`},
		{`stream = "LOGS"
  rules = [` + rpRule("", 2147483648, "DAYS") + `]`, `value`},
		{`stream = "LOGS"
  rules = [{ class = "", value = 1, unit = "DAYS" }]`, `class`},
		{`stream = "logs"
  rules = []`, `stream`},
		{`stream = "LOGS"`, `(?i)rules.*required|required.*rules`},
	} {
		resource.UnitTest(t, resource.TestCase{
			ProtoV6ProviderFactories: testProtoV6ProviderFactories,
			Steps:                    []resource.TestStep{{Config: rpConfig(ums.URL(), tc.body), PlanOnly: true, ExpectError: regexp.MustCompile(tc.want)}},
		})
	}
}

// The install must list the resource: one without it is refused before
// anything is sent.
func TestRetentionPolicy_NotOffered(t *testing.T) {
	ums := newFakeUMS(t)
	ums.set(func(f *fakeUMS) { f.capsOmit = map[string]bool{"kloudfuse_retention_policy": true} })
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config: rpConfig(ums.URL(), `
  stream = "LOGS"
  rules  = [`+rpRule("", 7, "DAYS")+`]`),
			ExpectError: regexp.MustCompile(`kloudfuse_retention_policy isn't supported by this Kloudfuse release`),
		}},
	})
}

// rpPlanner calls the resource's ModifyPlan directly, against ums.
type rpPlanner struct {
	r         *RetentionPolicyResource
	sr        fwresource.SchemaResponse
	typ       tftypes.Object
	rulesType tftypes.Set
}

func newRPPlanner(t *testing.T, ums *fakeUMS) *rpPlanner {
	t.Helper()
	c, err := client.New(client.Config{URL: ums.URL(), Token: "test-token"})
	if err != nil {
		t.Fatal(err)
	}
	p := &rpPlanner{r: &RetentionPolicyResource{client: c}}
	p.r.Schema(context.Background(), fwresource.SchemaRequest{}, &p.sr)
	p.typ, _ = p.sr.Schema.Type().TerraformType(context.Background()).(tftypes.Object)
	p.rulesType, _ = p.typ.AttributeTypes["rules"].(tftypes.Set)
	return p
}

func (p *rpPlanner) rule(class string, value int, unit string) tftypes.Value {
	return tftypes.NewValue(p.rulesType.ElementType, map[string]tftypes.Value{
		"class": tftypes.NewValue(tftypes.String, class), "resolution": tftypes.NewValue(tftypes.String, nil),
		"value": tftypes.NewValue(tftypes.Number, value), "unit": tftypes.NewValue(tftypes.String, unit)})
}

// value is stream LOGS with every value known.
func (p *rpPlanner) value(confirm bool, rules ...tftypes.Value) tftypes.Value {
	const stream = "LOGS"
	str := func(s string) tftypes.Value { return tftypes.NewValue(tftypes.String, s) }
	return objValue(p.typ, map[string]tftypes.Value{
		"id": str(stream), "stream": str(stream), "confirm": tftypes.NewValue(tftypes.Bool, confirm),
		"managed": tftypes.NewValue(tftypes.Bool, true), "rules": tftypes.NewValue(p.rulesType, rules),
	})
}

func (p *rpPlanner) plan(state, plan tftypes.Value) diag.Diagnostics {
	req := fwresource.ModifyPlanRequest{
		State: tfsdk.State{Schema: p.sr.Schema, Raw: state},
		Plan:  tfsdk.Plan{Schema: p.sr.Schema, Raw: plan},
	}
	resp := fwresource.ModifyPlanResponse{Plan: req.Plan}
	p.r.ModifyPlan(context.Background(), req, &resp)
	return resp.Diagnostics
}

// warnings are diags' warnings as "summary: detail".
func warnings(t *testing.T, diags diag.Diagnostics) []string {
	t.Helper()
	var out []string
	for _, d := range diags {
		if d.Severity() == diag.SeverityError {
			t.Errorf("error %s: %s", d.Summary(), d.Detail())
			continue
		}
		out = append(out, d.Summary()+": "+d.Detail())
	}
	return out
}

// A create warns which stored values it changes; confirm = true warns what
// it confirms; a retired class kept unchanged warns to remove it.
func TestRetentionPolicy_PlanWarnings(t *testing.T) {
	ums := newFakeUMS(t)
	ums.withConfig(func() { ums.retention().add("LOGS", "bronze", "", 10).Retired = true })
	p := newRPPlanner(t, ums)
	null := tftypes.NewValue(p.typ, nil)

	got := warnings(t, p.plan(null, p.value(false, p.rule(client.ObjectStoreDefaultClass, 7, "DAYS"))))
	if len(got) != 1 || !strings.Contains(got[0], "Creating this resource changes retention") ||
		!strings.Contains(got[0], "class __kf_default (the stream's data): 30 DAYS -> 7 DAYS") {
		t.Errorf("create warnings = %q", got)
	}
	// A create that changes nothing doesn't warn.
	if got := warnings(t, p.plan(null, p.value(false, p.rule(client.ObjectStoreDefaultClass, 30, "DAYS")))); len(got) != 0 {
		t.Errorf("no-change create warnings = %q", got)
	}

	state := p.value(false, p.rule(client.ObjectStoreDefaultClass, 30, "DAYS"), p.rule("bronze", 10, "DAYS"))
	got = warnings(t, p.plan(state, p.value(true, p.rule(client.ObjectStoreDefaultClass, 12, "HOURS"), p.rule("bronze", 10, "DAYS"))))
	joined := strings.Join(got, "\n")
	if len(got) != 2 || !strings.Contains(joined, "Retention changes saved as confirmed: confirm = true saves stream LOGS's changes (class __kf_default (the stream's data): 30 DAYS -> 12 HOURS)") ||
		!strings.Contains(joined, "Retired retention class: Stream LOGS's retention class bronze (the stream's data) is retired") {
		t.Errorf("update warnings = %q", got)
	}
}
