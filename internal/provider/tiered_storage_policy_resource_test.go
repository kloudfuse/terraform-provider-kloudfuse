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
	"github.com/hashicorp/terraform-plugin-testing/knownvalue"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
	"github.com/hashicorp/terraform-plugin-testing/tfjsonpath"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

// tsRule is a rules element in HCL.
func tsRule(after string, resolution ...string) string {
	res := ""
	if len(resolution) > 0 {
		res = fmt.Sprintf(", resolution = %q", resolution[0])
	}
	return fmt.Sprintf(`{ class = %q%s, object_store_after = %q }`, client.ObjectStoreDefaultClass, res, after)
}

// storedRules is a stream's stored rules as "class/resolution=value unit"
// (never for nil), in stored order.
func storedRules(s *fakeTieredStorage, stream string) string {
	t := s.stored[stream]
	if t == nil {
		return "(none stored)"
	}
	var out []string
	for _, r := range t.Rules {
		v := "never"
		if r.ObjectStoreAfter != nil {
			v = fmt.Sprintf("%d %s", r.ObjectStoreAfter.Value, r.ObjectStoreAfter.Unit)
		}
		out = append(out, r.Class+"/"+r.Resolution+"="+v)
	}
	return strings.Join(out, ", ")
}

func TestTieredStoragePolicy_Lifecycle(t *testing.T) {
	ums := newFakeUMS(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		CheckDestroy: func(*terraform.State) error {
			if ums.isMarked(client.ManagedTypeObjectStorePolicy, "logs") {
				return fmt.Errorf("destroy left the lock")
			}
			var err error
			ums.withConfig(func() {
				// Destroy leaves the policy as it is.
				if got := storedRules(ums.tieredStorage(), "LOGS"); got != "__kf_default/=1 DAYS" {
					err = fmt.Errorf("destroy changed the policy: %s", got)
				}
			})
			return err
		},
		Steps: []resource.TestStep{
			{
				Config: tsPolicyConfig(ums.URL(), `
  stream = "LOGS"
  rules  = [`+tsRule("1d")+`]`),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(tsPolicyAddr, "id", "LOGS"),
					resource.TestCheckResourceAttr(tsPolicyAddr, "rules.#", "1"),
					resource.TestCheckTypeSetElemNestedAttrs(tsPolicyAddr, "rules.*", map[string]string{
						"class": client.ObjectStoreDefaultClass, "object_store_after": "1d"}),
					resource.TestCheckNoResourceAttr(tsPolicyAddr, "rules.0.resolution"),
					resource.TestCheckResourceAttr(tsPolicyAddr, "max_tasks", "4"),
					resource.TestCheckResourceAttr(tsPolicyAddr, "paused", "false"),
					resource.TestCheckResourceAttr(tsPolicyAddr, "enabled", "true"),
					resource.TestCheckResourceAttr(tsPolicyAddr, "managed", "true"),
					checkTieredStorage(ums, func(s *fakeTieredStorage) error {
						if got := storedRules(s, "LOGS"); got != "__kf_default/=1 DAYS" {
							return fmt.Errorf("stored = %s", got)
						}
						// The create sent expectNew, and no expectedUpdatedAt.
						if s.lastInput.ExpectNew == nil || !*s.lastInput.ExpectNew || s.lastInput.ExpectedUpdatedAt != nil {
							return fmt.Errorf("create's concurrency check = %+v", s.lastInput)
						}
						return nil
					}),
				),
			},
			{
				Config: tsPolicyConfig(ums.URL(), `
  stream    = "LOGS"
  max_tasks = 2
  paused    = true
  rules     = [`+tsRule("never")+`]`),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(tsPolicyAddr, plancheck.ResourceActionUpdate),
				}},
				Check: checkTieredStorage(ums, func(s *fakeTieredStorage) error {
					p := s.stored["LOGS"]
					if got := storedRules(s, "LOGS"); got != "__kf_default/=never" || p.MaxTasks != 2 || !p.Paused {
						return fmt.Errorf("stored = %+v, rules %s", p, got)
					}
					// The update sent the updatedAt it last read.
					if s.lastInput.ExpectedUpdatedAt == nil || s.lastInput.ExpectNew != nil {
						return fmt.Errorf("update's concurrency check = %+v", s.lastInput)
					}
					return nil
				}),
			},
			{
				// No rules: nothing moves; unset attributes return to their defaults.
				Config: tsPolicyConfig(ums.URL(), `
  stream = "LOGS"
  rules  = []`),
				Check: checkTieredStorage(ums, func(s *fakeTieredStorage) error {
					if p := s.stored["LOGS"]; len(p.Rules) != 0 || p.MaxTasks != 4 || p.Paused {
						return fmt.Errorf("stored = %+v", p)
					}
					return nil
				}),
			},
			{
				Config: tsPolicyConfig(ums.URL(), `
  stream = "LOGS"
  rules  = [`+tsRule("1d")+`]`),
			},
			{ResourceName: tsPolicyAddr, ImportState: true, ImportStateId: "logs", ImportStateVerify: true},
		},
	})
}

// Metrics rules per rollup resolution: the stream's data, every rollup, and
// one resolution, each its own rule.
func TestTieredStoragePolicy_MetricsResolutions(t *testing.T) {
	ums := newFakeUMS(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: tsPolicyConfig(ums.URL(), `
  stream = "METRICS"
  rules = [
    `+tsRule("7d")+`,
    `+tsRule("30d", "rollup")+`,
    `+tsRule("never", "1800")+`,
  ]`),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(tsPolicyAddr, "rules.#", "3"),
					resource.TestCheckTypeSetElemNestedAttrs(tsPolicyAddr, "rules.*", map[string]string{
						"resolution": "1800", "object_store_after": "never"}),
					checkTieredStorage(ums, func(s *fakeTieredStorage) error {
						want := "__kf_default/=7 DAYS, __kf_default/1800=never, __kf_default/rollup=30 DAYS"
						if got := storedRules(s, "METRICS"); got != want {
							return fmt.Errorf("stored = %s, want %s", got, want)
						}
						return nil
					}),
				),
			},
			{ResourceName: tsPolicyAddr, ImportState: true, ImportStateId: "METRICS", ImportStateVerify: true},
		},
	})
}

// Ages compare by length: a stored 24 HOURS (or 1 WEEKS) is the configured
// 1d (or 7d), so no change plans and nothing is written; the state keeps the
// configuration's spelling.
func TestTieredStoragePolicy_AgesCompareByLength(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := tsPolicyConfig(ums.URL(), `
  stream = "METRICS"
  rules  = [`+tsRule("1d")+`, `+tsRule("7d", "rollup")+`]`)
	var writes int
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg},
			{
				PreConfig: func() {
					ums.withConfig(func() {
						s := ums.tieredStorage()
						p := s.stored["METRICS"]
						p.Rules[0].ObjectStoreAfter = age(24, "HOURS")
						p.Rules[1].ObjectStoreAfter = age(1, "WEEKS")
						writes = s.tieringWrites
					})
				},
				Config:             cfg,
				PlanOnly:           true,
				ExpectNonEmptyPlan: false,
			},
			{
				Config: cfg,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckTypeSetElemNestedAttrs(tsPolicyAddr, "rules.*", map[string]string{
						"resolution": "rollup", "object_store_after": "7d"}),
					checkTieredStorage(ums, func(s *fakeTieredStorage) error {
						if s.tieringWrites != writes {
							return fmt.Errorf("an apply with no change wrote the policy")
						}
						return nil
					}),
				),
			},
		},
	})
}

// An imported policy whose stored ages are spelled differently from the
// configuration (1 MONTHS, 36 HOURS under 720h, 1d12h) plans only the
// re-lock, and the apply writes nothing.
func TestTieredStoragePolicy_ImportKeepsStoredSpelling(t *testing.T) {
	ums := newFakeUMS(t)
	ums.withConfig(func() {
		ums.tieredStorage().save(client.ObjectStoreTiering{Stream: "METRICS", MaxTasks: 4, Rules: []client.ObjectStoreTierRule{
			{Class: client.ObjectStoreDefaultClass, ObjectStoreAfter: age(36, "HOURS")},
			{Class: client.ObjectStoreDefaultClass, Resolution: "rollup", ObjectStoreAfter: age(1, "MONTHS")},
		}}, "admin@example.com")
	})
	cfg := tsPolicyConfig(ums.URL(), `
  stream = "METRICS"
  rules  = [`+tsRule("1d12h")+`, `+tsRule("720h", "rollup")+`]`)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg, ResourceName: tsPolicyAddr, ImportState: true, ImportStateId: "METRICS", ImportStatePersist: true},
			{
				Config: cfg,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(tsPolicyAddr, plancheck.ResourceActionUpdate),
					plancheck.ExpectKnownValue(tsPolicyAddr, tfjsonpath.New("rules"), knownvalue.SetExact([]knownvalue.Check{
						knownvalue.ObjectExact(map[string]knownvalue.Check{"class": knownvalue.StringExact(client.ObjectStoreDefaultClass),
							"resolution": knownvalue.Null(), "object_store_after": knownvalue.StringExact("1d12h")}),
						knownvalue.ObjectExact(map[string]knownvalue.Check{"class": knownvalue.StringExact(client.ObjectStoreDefaultClass),
							"resolution": knownvalue.StringExact("rollup"), "object_store_after": knownvalue.StringExact("30d")}),
					})),
				}},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(tsPolicyAddr, "managed", "true"),
					checkTieredStorage(ums, func(s *fakeTieredStorage) error {
						if s.tieringWrites != 0 {
							return fmt.Errorf("the re-lock wrote the policy")
						}
						return nil
					}),
				),
			},
		},
	})
}

// A stream with a saved policy (on the page, or carried over from its
// earlier policy on upgrade): create refuses to overwrite one that differs,
// and takes over one that already matches.
func TestTieredStoragePolicy_CreateOverSavedPolicy(t *testing.T) {
	ums := newFakeUMS(t)
	ums.withConfig(func() {
		ums.tieredStorage().save(client.ObjectStoreTiering{Stream: "TRACES", MaxTasks: 4, Rules: []client.ObjectStoreTierRule{
			{Class: client.ObjectStoreDefaultClass, ObjectStoreAfter: age(2, "DAYS")}}}, "admin@example.com")
	})
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: tsPolicyConfig(ums.URL(), `
  stream = "TRACES"
  rules  = [`+tsRule("3d")+`]`),
				ExpectError: regexp.MustCompile(`(?s)already has a saved Tiered Storage policy.*saved by\s+admin@example.com.*terraform\s+import\s+<address>\s+TRACES`),
			},
			{
				Config: tsPolicyConfig(ums.URL(), `
  stream = "TRACES"
  rules  = [`+tsRule("48h")+`]`),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(tsPolicyAddr, "managed", "true"),
					resource.TestCheckTypeSetElemNestedAttrs(tsPolicyAddr, "rules.*", map[string]string{"object_store_after": "48h"}),
					checkTieredStorage(ums, func(s *fakeTieredStorage) error {
						if s.tieringWrites != 0 {
							return fmt.Errorf("taking over a matching policy wrote it")
						}
						return nil
					}),
				),
			},
		},
	})
}

// Another configuration's lock refuses the create; the page can't change a
// managed policy.
func TestTieredStoragePolicy_Lock(t *testing.T) {
	ums := newFakeUMS(t)
	ums.withConfig(func() { ums.markers = map[string]bool{client.ManagedTypeObjectStorePolicy + "/events": true} })
	cfg := tsPolicyConfig(ums.URL(), `
  stream = "EVENTS"
  rules  = []`)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config:      cfg,
				ExpectError: regexp.MustCompile(`(?s)already\s+locked\s+as\s+managed\s+by\s+Terraform.*terraform\s+import\s+<address>\s+"EVENTS"`),
			},
			{
				PreConfig: func() { ums.detachMarker(client.ManagedTypeObjectStorePolicy, "events") },
				Config:    cfg,
				Check: func(*terraform.State) error {
					out := rawConfigGraph(t, ums, `mutation($input: ObjectStoreTieringInput!) { setObjectStoreTiering(input: $input) { stream } }`,
						map[string]any{"input": map[string]any{"stream": "EVENTS", "maxTasks": 4, "paused": false,
							"rules": []any{map[string]any{"class": client.ObjectStoreDefaultClass, "objectStoreAfter": map[string]any{"value": 3, "unit": "DAYS"}}}}})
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
// apply puts the configuration back (its updatedAt read in the refresh).
func TestTieredStoragePolicy_DriftReverted(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := tsPolicyConfig(ums.URL(), `
  stream = "RUM"
  rules  = [`+tsRule("14d")+`]`)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg},
			{
				PreConfig: func() {
					ums.detachMarker(client.ManagedTypeObjectStorePolicy, "rum")
					ums.withConfig(func() {
						s := ums.tieredStorage()
						p := *s.stored["RUM"]
						p.Rules = []client.ObjectStoreTierRule{{Class: client.ObjectStoreDefaultClass, ObjectStoreAfter: age(1, "DAYS")}}
						s.save(p, "admin@example.com")
					})
				},
				Config: cfg,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(tsPolicyAddr, plancheck.ResourceActionUpdate),
				}},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(tsPolicyAddr, "managed", "true"),
					checkTieredStorage(ums, func(s *fakeTieredStorage) error {
						if got := storedRules(s, "RUM"); got != "__kf_default/=14 DAYS" {
							return fmt.Errorf("drift not reverted: %s", got)
						}
						return nil
					}),
				),
			},
		},
	})
}

// A save elsewhere between the refresh and the apply fails the apply with
// CONFLICT instead of overwriting it.
func TestTieredStoragePolicy_ConflictOnUpdate(t *testing.T) {
	ums := newFakeUMS(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: tsPolicyConfig(ums.URL(), `
  stream = "LOGS_VIEWS"
  rules  = [`+tsRule("7d")+`]`)},
			{
				Config: tsPolicyConfig(ums.URL(), `
  stream = "LOGS_VIEWS"
  rules  = [`+tsRule("3d")+`]`),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{saveBeforeApply(func() {
					ums.withConfig(func() {
						s := ums.tieredStorage()
						p := *s.stored["LOGS_VIEWS"]
						p.MaxTasks = 8
						s.save(p, "admin@example.com")
					})
				})}},
				ExpectError: regexp.MustCompile(`(?s)Tiered Storage policy changed since the plan.*saved by someone else`),
			},
		},
	})
}

// saveBeforeApply runs fn after the plan, before the apply.
type saveBeforeApplyCheck struct{ fn func() }

func saveBeforeApply(fn func()) plancheck.PlanCheck { return saveBeforeApplyCheck{fn} }

func (c saveBeforeApplyCheck) CheckPlan(context.Context, plancheck.CheckPlanRequest, *plancheck.CheckPlanResponse) {
	c.fn()
}

// On a stream with object store off, only a policy that moves nothing is
// accepted, and the plan says so.
func TestTieredStoragePolicy_DisabledStream(t *testing.T) {
	ums := newFakeUMS(t)
	ums.withConfig(func() { ums.tieredStorage().disabled["AGENTIC"] = true })
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: tsPolicyConfig(ums.URL(), `
  stream = "AGENTIC"
  rules  = [`+tsRule("7d")+`]`),
				PlanOnly:    true,
				ExpectError: regexp.MustCompile(`(?s)Object store is off for this stream.*global.agentic.objectstore.enabled`),
			},
			{
				Config: tsPolicyConfig(ums.URL(), `
  stream = "AGENTIC"
  rules  = [`+tsRule("never")+`]`),
				Check: resource.TestCheckResourceAttr(tsPolicyAddr, "enabled", "false"),
			},
			{
				Config: tsPolicyConfig(ums.URL(), `
  stream = "AGENTIC"
  paused = true
  rules  = [`+tsRule("7d")+`]`),
				Check: resource.TestCheckResourceAttr(tsPolicyAddr, "paused", "true"),
			},
		},
	})
}

// A stream whose object store was turned off after its policy was saved:
// re-locking it after a detach plans and applies, since the policy itself
// doesn't change.
func TestTieredStoragePolicy_RelockOnDisabledStream(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := tsPolicyConfig(ums.URL(), `
  stream = "LOGS_VIEWS"
  rules  = [`+tsRule("7d")+`]`)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg},
			{
				PreConfig: func() {
					ums.withConfig(func() { ums.tieredStorage().disabled["LOGS_VIEWS"] = true })
					ums.detachMarker(client.ManagedTypeObjectStorePolicy, "logs_views")
				},
				Config: cfg,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(tsPolicyAddr, "managed", "true"),
					resource.TestCheckResourceAttr(tsPolicyAddr, "enabled", "false"),
				),
			},
		},
	})
}

// The install must offer the resource at schema version 2: an install at 1
// (or without it) is refused, as is one at a version this provider predates.
func TestTieredStoragePolicy_SchemaVersionGate(t *testing.T) {
	for _, tc := range []struct {
		version int
		want    string
	}{
		{1, `(?s)isn't supported by this Kloudfuse release.*schema\s+version\s+1;\s+this\s+provider\s+needs\s+version\s+2`},
		{3, `(?s)Provider too old.*schema\s+version\s+3;\s+this\s+provider\s+implements\s+version\s+2`},
	} {
		ums := newFakeUMS(t)
		ums.set(func(f *fakeUMS) { f.capsSchema = map[string]int{"kloudfuse_tiered_storage_policy": tc.version} })
		resource.UnitTest(t, resource.TestCase{
			ProtoV6ProviderFactories: testProtoV6ProviderFactories,
			Steps: []resource.TestStep{{
				Config: tsPolicyConfig(ums.URL(), `
  stream = "LOGS"
  rules  = [`+tsRule("1d")+`]`),
				PlanOnly:    true,
				ExpectError: regexp.MustCompile(tc.want),
			}},
		})
		ums.withConfig(func() {
			if n := ums.tieredStorage().tieringWrites; n != 0 {
				t.Errorf("version %d: %d writes", tc.version, n)
			}
		})
	}
	ums := newFakeUMS(t)
	ums.set(func(f *fakeUMS) { f.capsOmit = map[string]bool{"kloudfuse_tiered_storage_policy": true} })
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config:      tsPolicyConfig(ums.URL(), `stream = "LOGS"`+"\n  rules = []"),
			PlanOnly:    true,
			ExpectError: regexp.MustCompile(`isn't supported by this Kloudfuse release`),
		}},
	})
}

func TestTieredStoragePolicy_Validation(t *testing.T) {
	ums := newFakeUMS(t)
	for _, tc := range []struct{ body, want string }{
		{`stream = "LOGS"
  rules = [` + tsRule("1d") + `, ` + tsRule("2d") + `]`, `Two rules for one class and resolution`},
		{`stream = "LOGS"
  rules = [` + tsRule("1d", "rollup") + `]`, `Only metrics rules take a resolution`},
		{`stream = "METRICS"
  rules = [` + tsRule("1d", "hourly") + `]`, `must be rollup or a resolution in seconds`},
		{`stream = "METRICS"
  rules = [` + tsRule("1d", "") + `]`, `must be rollup or a resolution in seconds`},
		{`stream = "LOGS"
  rules = [` + tsRule("1w") + `]`, `"1w" isn't a period or "never"`},
		{`stream = "LOGS"
  rules = [` + tsRule("Never") + `]`, `isn't a period or "never"`},
		{`stream = "LOGS"
  rules = [{ class = "", object_store_after = "1d" }]`, `class`},
		{`stream = "LOGS"
  max_tasks = 0
  rules = []`, `max_tasks`},
		{`stream = "logs"
  rules = []`, `stream`},
		{`stream = "LOGS"`, `(?i)rules.*required|required.*rules`},
		{`stream = "LOGS"
  target_mode = "OBJECTSTORE"
  rules = []`, `target_mode`},
	} {
		resource.UnitTest(t, resource.TestCase{
			ProtoV6ProviderFactories: testProtoV6ProviderFactories,
			Steps:                    []resource.TestStep{{Config: tsPolicyConfig(ums.URL(), tc.body), PlanOnly: true, ExpectError: regexp.MustCompile(tc.want)}},
		})
	}
	// The server refuses a class it doesn't know.
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config: tsPolicyConfig(ums.URL(), `stream = "LOGS"
  rules = [{ class = "gold", object_store_after = "1d" }]`),
			ExpectError: regexp.MustCompile(`unknown class "gold"`),
		}},
	})
}

func TestTieredStoragePolicy_AgeConversion(t *testing.T) {
	for _, tc := range []struct {
		period string
		value  int64
		unit   string
	}{
		{"7d", 7, "DAYS"}, {"0d", 0, "DAYS"}, {"36h", 36, "HOURS"}, {"1d12h", 36, "HOURS"},
		{"90m", 90, "MINUTES"}, {"1d1s", 86401, "SECONDS"},
	} {
		a, ok := ageFromPeriod(tc.period)
		if !ok || a.Value != tc.value || a.Unit != tc.unit {
			t.Errorf("ageFromPeriod(%q) = %+v, %v; want %d %s", tc.period, a, ok, tc.value, tc.unit)
		}
	}
	if _, ok := ageFromPeriod("30000d1s"); ok {
		t.Error("an age past a GraphQL Int was accepted")
	}
	for _, tc := range []struct {
		age  *client.ObjectStoreAge
		want string
	}{
		{nil, "never"}, {age(7, "DAYS"), "7d"}, {age(36, "HOURS"), "1d12h"}, {age(2, "WEEKS"), "14d"},
		{age(1, "MONTHS"), "30d"}, {age(1, "YEARS"), "365d"}, {age(0, "SECONDS"), "0d"}, {age(3, "EONS"), "3 EONS"},
	} {
		if got := afterFromAge(tc.age); got != tc.want {
			t.Errorf("afterFromAge(%+v) = %q, want %q", tc.age, got, tc.want)
		}
	}
	if !sameAfter("168h", "7d") || sameAfter("7d", "never") || !sameAfter("never", "never") {
		t.Error("sameAfter")
	}
}

// movesBack names the rules a plan removes, sets to never or lengthens.
func TestTieredStoragePolicy_MovesBack(t *testing.T) {
	stored := &client.ObjectStoreTiering{Stream: "METRICS", Rules: []client.ObjectStoreTierRule{
		{Class: client.ObjectStoreDefaultClass, ObjectStoreAfter: age(7, "DAYS")},
		{Class: client.ObjectStoreDefaultClass, Resolution: "rollup", ObjectStoreAfter: age(30, "DAYS")},
		{Class: client.ObjectStoreDefaultClass, Resolution: "1800", ObjectStoreAfter: age(1, "DAYS")},
		{Class: client.ObjectStoreDefaultClass, Resolution: "3600"},
	}}
	in := client.ObjectStoreTieringInput{Stream: "METRICS", Rules: []client.ObjectStoreTierRule{
		{Class: client.ObjectStoreDefaultClass, ObjectStoreAfter: age(168, "HOURS")},                  // same
		{Class: client.ObjectStoreDefaultClass, Resolution: "rollup"},                                 // never
		{Class: client.ObjectStoreDefaultClass, Resolution: "3600", ObjectStoreAfter: age(1, "DAYS")}, // moves out
	}} // 1800 removed
	got := strings.Join(movesBack(stored, in), "; ")
	want := `class __kf_default resolution "rollup"; class __kf_default resolution "1800"`
	if got != want {
		t.Errorf("movesBack = %s, want %s", got, want)
	}
	in.Rules[0].ObjectStoreAfter = age(8, "DAYS")
	if got := movesBack(stored, in); len(got) != 3 {
		t.Errorf("a longer age isn't a move back: %v", got)
	}
}

// Values known only at apply (terraform_data's id): the checks can't run
// when the configuration is first validated, and nothing invalid is sent
// once the values are known. (Terraform validates and plans again at apply;
// TestTieredStoragePolicy_ModifyPlanChecksRules covers ModifyPlan's check
// on its own.)
func TestTieredStoragePolicy_RulesCheckedOnceKnown(t *testing.T) {
	ums := newFakeUMS(t)
	for _, tc := range []struct{ body, want string }{
		// The stream is unknown at validate time: the resolution isn't checked there.
		{`stream = trimsuffix("LOGS${terraform_data.x.id}", terraform_data.x.id)
  rules  = [` + tsRule("1d", "rollup") + `]`, `Only metrics rules take a\s+resolution`},
		// A resolution unknown at validate time makes the two rules one key.
		{`stream = "METRICS"
  rules  = [` + tsRule("1d", "rollup") + `,
    { class = "__kf_default", resolution = trimsuffix("rollup${terraform_data.x.id}", terraform_data.x.id), object_store_after = "2d" }]`,
			`Two rules for one class and\s+resolution`},
	} {
		resource.UnitTest(t, resource.TestCase{
			ProtoV6ProviderFactories: testProtoV6ProviderFactories,
			Steps: []resource.TestStep{{
				Config:      tsPolicyConfig(ums.URL(), tc.body) + "\nresource \"terraform_data\" \"x\" {}\n",
				ExpectError: regexp.MustCompile(tc.want),
			}},
		})
		ums.withConfig(func() {
			s := ums.tieredStorage()
			if s.lastInput != nil {
				t.Errorf("an invalid rule was sent: %+v", *s.lastInput)
			}
		})
	}
}

// tsPolicyPlanner calls the resource's ModifyPlan directly, against ums.
type tsPolicyPlanner struct {
	r         *TieredStoragePolicyResource
	sr        fwresource.SchemaResponse
	typ       tftypes.Object
	rulesType tftypes.Set
}

func newTSPolicyPlanner(t *testing.T, ums *fakeUMS) *tsPolicyPlanner {
	t.Helper()
	c, err := client.New(client.Config{URL: ums.URL(), Token: "test-token"})
	if err != nil {
		t.Fatal(err)
	}
	p := &tsPolicyPlanner{r: &TieredStoragePolicyResource{client: c}}
	p.r.Schema(context.Background(), fwresource.SchemaRequest{}, &p.sr)
	p.typ, _ = p.sr.Schema.Type().TerraformType(context.Background()).(tftypes.Object)
	p.rulesType, _ = p.typ.AttributeTypes["rules"].(tftypes.Set)
	return p
}

// rule is a rules element; resolution "" is null.
func (p *tsPolicyPlanner) rule(resolution, after string) tftypes.Value {
	res := tftypes.NewValue(tftypes.String, nil)
	if resolution != "" {
		res = tftypes.NewValue(tftypes.String, resolution)
	}
	return tftypes.NewValue(p.rulesType.ElementType, map[string]tftypes.Value{
		"class": tftypes.NewValue(tftypes.String, client.ObjectStoreDefaultClass), "resolution": res,
		"object_store_after": tftypes.NewValue(tftypes.String, after)})
}

// value is the resource with every value known.
func (p *tsPolicyPlanner) value(stream string, paused bool, rules ...tftypes.Value) tftypes.Value {
	str := func(s string) tftypes.Value { return tftypes.NewValue(tftypes.String, s) }
	return objValue(p.typ, map[string]tftypes.Value{
		"id": str(stream), "stream": str(stream), "max_tasks": tftypes.NewValue(tftypes.Number, 4),
		"paused": tftypes.NewValue(tftypes.Bool, paused), "enabled": tftypes.NewValue(tftypes.Bool, true),
		"managed": tftypes.NewValue(tftypes.Bool, true), "rules": tftypes.NewValue(p.rulesType, rules),
	})
}

// plan runs ModifyPlan from state to plan.
func (p *tsPolicyPlanner) plan(state, plan tftypes.Value) diag.Diagnostics {
	req := fwresource.ModifyPlanRequest{
		State: tfsdk.State{Schema: p.sr.Schema, Raw: state},
		Plan:  tfsdk.Plan{Schema: p.sr.Schema, Raw: plan},
	}
	resp := fwresource.ModifyPlanResponse{Plan: req.Plan}
	p.r.ModifyPlan(context.Background(), req, &resp)
	return resp.Diagnostics
}

// ModifyPlan checks the rules itself, whatever ValidateConfig could see, and
// refuses before reading or writing the tiering.
func TestTieredStoragePolicy_ModifyPlanChecksRules(t *testing.T) {
	ums := newFakeUMS(t)
	p := newTSPolicyPlanner(t, ums)
	for _, tc := range []struct {
		name string
		plan tftypes.Value
		want string
	}{
		{"resolution off metrics", p.value("LOGS", false, p.rule("rollup", "1d")), "Only metrics rules take a resolution"},
		{"duplicate", p.value("METRICS", false, p.rule("1800", "1d"), p.rule("1800", "2d")), "Two rules for one class and resolution"},
	} {
		diags := p.plan(tftypes.NewValue(p.typ, nil), tc.plan)
		var got []string
		for _, d := range diags {
			if d.Severity() == diag.SeverityError {
				got = append(got, d.Summary())
			}
		}
		if len(got) != 1 || got[0] != tc.want {
			t.Errorf("%s: errors %v, want %q", tc.name, got, tc.want)
		}
	}
	// A valid metrics plan passes.
	if diags := p.plan(tftypes.NewValue(p.typ, nil), p.value("METRICS", false, p.rule("", "7d"), p.rule("rollup", "30d"))); diags.HasError() {
		t.Errorf("valid plan refused: %v", diags)
	}
}

// Setting an age to never while pausing still warns, saying when the
// download starts: the plan that unpauses has no stored age left to warn of.
func TestTieredStoragePolicy_MovesBackWarnsWhenPaused(t *testing.T) {
	ums := newFakeUMS(t)
	ums.withConfig(func() {
		ums.tieredStorage().save(client.ObjectStoreTiering{Stream: "LOGS", MaxTasks: 4, Rules: []client.ObjectStoreTierRule{
			{Class: client.ObjectStoreDefaultClass, ObjectStoreAfter: age(7, "DAYS")}}}, "admin@example.com")
	})
	p := newTSPolicyPlanner(t, ums)
	for _, tc := range []struct {
		paused bool
		want   string
	}{
		{false, "are downloaded back to"},
		{true, "once the policy is unpaused"},
	} {
		diags := p.plan(p.value("LOGS", false, p.rule("", "7d")), p.value("LOGS", tc.paused, p.rule("", "never")))
		var warned bool
		for _, d := range diags {
			if d.Severity() == diag.SeverityError {
				t.Errorf("paused=%v: error %s: %s", tc.paused, d.Summary(), d.Detail())
			}
			warned = warned || (d.Summary() == "Data may move back to Server disk" && strings.Contains(d.Detail(), tc.want))
		}
		if !warned {
			t.Errorf("paused=%v: no move-back warning saying %q: %v", tc.paused, tc.want, diags)
		}
	}
}

// Ages reach the signed 32-bit limit of a period's components and of the
// server's age values, past what a time.Duration holds (~292 years).
func TestTieredStoragePolicy_AgesAt32BitLimit(t *testing.T) {
	for _, p := range []string{"106752d", "2147483647d", "2147483647h", "2147483647s"} {
		a, ok := ageFromPeriod(p)
		if !ok {
			t.Errorf("ageFromPeriod(%q) refused", p)
			continue
		}
		back := afterFromAge(&a)
		if !sameAfter(back, p) {
			t.Errorf("%q -> %+v -> %q: not the same length", p, a, back)
		}
		if a2, ok := ageFromPeriod(back); !ok || !sameAge(&a, &a2) {
			t.Errorf("%q -> %q isn't configurable again (%+v, %v)", p, back, a2, ok)
		}
	}
	if got := afterFromAge(age(106752, "DAYS")); got != "106752d" {
		t.Errorf("a UI-saved 106752 DAYS reads %q", got)
	}
	if got := afterFromAge(age(2147483647, "DAYS")); got != "2147483647d" {
		t.Errorf("2147483647 DAYS reads %q", got)
	}
	for _, p := range []string{"2147483648d", "2147483647d1s"} {
		if a, ok := ageFromPeriod(p); ok {
			t.Errorf("ageFromPeriod(%q) = %+v: past a GraphQL Int", p, a)
		}
	}
	if !sameAge(age(1, "YEARS"), age(365, "DAYS")) || !sameAfter("106752d", "2562048h") {
		t.Error("lengths past time.Duration don't compare")
	}
	if _, ok := ageLength(client.ObjectStoreAge{Value: 2147483647, Unit: "YEARS"}); !ok {
		t.Error("2147483647 YEARS has no length")
	}
}
