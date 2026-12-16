package provider

import (
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

const (
	tsPolicyAddr = "kloudfuse_tiered_storage_policy.test"
	tsCacheAddr  = "kloudfuse_tiered_storage_cache.test"
)

func tsPolicyConfig(url, body string) string {
	return providerConfig(url) + `
resource "kloudfuse_tiered_storage_policy" "test" {
` + body + `
}
`
}

// checkTieredStorage checks the fake's Tiered Storage state.
func checkTieredStorage(ums *fakeUMS, fn func(s *fakeTieredStorage) error) resource.TestCheckFunc {
	return func(*terraform.State) (err error) {
		ums.withConfig(func() { err = fn(ums.tieredStorage()) })
		return err
	}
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
				if p := ums.tieredStorage().stored["LOGS"]; p == nil || p.TargetMode == nil || *p.TargetMode != "OBJECTSTORE" {
					err = fmt.Errorf("destroy changed the policy: %+v", p)
				}
			})
			return err
		},
		Steps: []resource.TestStep{
			{
				Config: tsPolicyConfig(ums.URL(), `
  stream      = "LOGS"
  target_mode = "OBJECTSTORE"
  min_age     = "1d"`),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(tsPolicyAddr, "id", "LOGS"),
					resource.TestCheckResourceAttr(tsPolicyAddr, "min_age", "1d"),
					resource.TestCheckNoResourceAttr(tsPolicyAddr, "max_age"),
					resource.TestCheckResourceAttr(tsPolicyAddr, "max_tasks", "4"),
					resource.TestCheckResourceAttr(tsPolicyAddr, "paused", "false"),
					resource.TestCheckResourceAttr(tsPolicyAddr, "query_use_object_store", "true"),
					resource.TestCheckResourceAttr(tsPolicyAddr, "enabled", "true"),
					resource.TestCheckResourceAttr(tsPolicyAddr, "managed", "true"),
					checkTieredStorage(ums, func(s *fakeTieredStorage) error {
						if p := s.stored["LOGS"]; p == nil || *p.TargetMode != "OBJECTSTORE" || p.MinAge != "1d" {
							return fmt.Errorf("stored = %+v", p)
						}
						return nil
					}),
				),
			},
			{
				Config: tsPolicyConfig(ums.URL(), `
  stream                 = "LOGS"
  target_mode            = "BOTH"
  min_age                = "1d"
  max_age                = "30d"
  max_tasks              = 2
  paused                 = true
  query_use_object_store = false`),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(tsPolicyAddr, plancheck.ResourceActionUpdate),
				}},
				Check: checkTieredStorage(ums, func(s *fakeTieredStorage) error {
					p := s.stored["LOGS"]
					if *p.TargetMode != "BOTH" || p.MaxAge == nil || *p.MaxAge != "30d" || p.MaxTasks != 2 || !p.Paused || p.QueryUseObjectStore {
						return fmt.Errorf("stored = %+v", p)
					}
					return nil
				}),
			},
			{
				// Back to the first policy: unset attributes return to their defaults.
				Config: tsPolicyConfig(ums.URL(), `
  stream      = "LOGS"
  target_mode = "OBJECTSTORE"
  min_age     = "1d"`),
				Check: checkTieredStorage(ums, func(s *fakeTieredStorage) error {
					p := s.stored["LOGS"]
					if p.MaxAge != nil || p.MaxTasks != 4 || p.Paused || !p.QueryUseObjectStore {
						return fmt.Errorf("stored = %+v", p)
					}
					return nil
				}),
			},
			{ResourceName: tsPolicyAddr, ImportState: true, ImportStateId: "logs", ImportStateVerify: true},
		},
	})
}

// Ages compare by length: a stored 24h is the configured 1d, so no change
// plans and nothing is written.
func TestTieredStoragePolicy_PeriodsCompareByLength(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := tsPolicyConfig(ums.URL(), `
  stream      = "METRICS"
  target_mode = "OBJECTSTORE"
  min_age     = "1d"
  max_age     = "7d"`)
	var writes int
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg},
			{
				PreConfig: func() {
					ums.withConfig(func() {
						s := ums.tieredStorage()
						p := *s.stored["METRICS"]
						p.MinAge, p.MaxAge = "24h", strPtr("168h")
						s.stored["METRICS"] = &p
						writes = s.policyWrites
					})
				},
				Config:             cfg,
				PlanOnly:           true,
				ExpectNonEmptyPlan: false,
			},
			{
				Config: cfg,
				Check: checkTieredStorage(ums, func(s *fakeTieredStorage) error {
					if s.policyWrites != writes {
						return fmt.Errorf("an apply with no change wrote the policy")
					}
					return nil
				}),
			},
		},
	})
}

// A stream with a saved policy: create refuses to overwrite one that
// differs, and takes over one that already matches.
func TestTieredStoragePolicy_CreateOverSavedPolicy(t *testing.T) {
	ums := newFakeUMS(t)
	ums.withConfig(func() {
		ums.tieredStorage().save(client.ObjectStorePolicy{Stream: "TRACES", TargetMode: strPtr("BOTH"), MinAge: "2d",
			MaxTasks: 4, QueryUseObjectStore: true}, "admin@example.com")
	})
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: tsPolicyConfig(ums.URL(), `
  stream      = "TRACES"
  target_mode = "OBJECTSTORE"`),
				ExpectError: regexp.MustCompile(`(?s)already has a saved Tiered Storage policy.*saved by\s+admin@example.com.*terraform\s+import\s+<address>\s+TRACES`),
			},
			{
				Config: tsPolicyConfig(ums.URL(), `
  stream      = "TRACES"
  target_mode = "BOTH"
  min_age     = "48h"`),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(tsPolicyAddr, "managed", "true"),
					checkTieredStorage(ums, func(s *fakeTieredStorage) error {
						if s.policyWrites != 0 {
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
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config:      tsPolicyConfig(ums.URL(), `stream = "EVENTS"`),
				ExpectError: regexp.MustCompile(`(?s)already\s+locked\s+as\s+managed\s+by\s+Terraform.*terraform\s+import\s+<address>\s+"EVENTS"`),
			},
			{
				PreConfig: func() { ums.detachMarker(client.ManagedTypeObjectStorePolicy, "events") },
				Config:    tsPolicyConfig(ums.URL(), `stream = "EVENTS"`),
				Check: func(*terraform.State) error {
					out := rawConfigGraph(t, ums, `mutation($input: ObjectStorePolicyInput!) { setObjectStorePolicy(input: $input) { stream } }`,
						map[string]any{"input": map[string]any{"stream": "EVENTS", "minAge": "3d", "maxTasks": 4, "paused": false, "queryUseObjectStore": true}})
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
  stream      = "RUM"
  target_mode = "BOTH"`)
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
						p.TargetMode = strPtr("OBJECTSTORE")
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
						if *s.stored["RUM"].TargetMode != "BOTH" {
							return fmt.Errorf("drift not reverted: %+v", s.stored["RUM"])
						}
						return nil
					}),
				),
			},
		},
	})
}

// On a stream with object store off, only a policy that starts no work is
// accepted, and the plan says so.
func TestTieredStoragePolicy_DisabledStream(t *testing.T) {
	ums := newFakeUMS(t)
	ums.withConfig(func() { ums.tieredStorage().disabled["AGENTIC"] = true })
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: tsPolicyConfig(ums.URL(), `
  stream      = "AGENTIC"
  target_mode = "OBJECTSTORE"`),
				PlanOnly:    true,
				ExpectError: regexp.MustCompile(`(?s)Object store is off for this stream.*global.agentic.objectstore.enabled`),
			},
			{
				Config: tsPolicyConfig(ums.URL(), `
  stream      = "AGENTIC"
  target_mode = "OBJECTSTORE"
  paused      = true`),
				Check: resource.TestCheckResourceAttr(tsPolicyAddr, "enabled", "false"),
			},
		},
	})
}

func TestTieredStoragePolicy_Validation(t *testing.T) {
	ums := newFakeUMS(t)
	for _, tc := range []struct{ body, want string }{
		{`stream = "LOGS"
  max_age = "7d"`, `max_age "7d" isn't longer than min_age "7d"`},
		{`stream = "LOGS"
  min_age = "2d"
  max_age = "36h"`, `isn't longer than min_age`},
		{`stream = "LOGS"
  min_age = "0d"`, `"0d" isn't a period longer than zero`},
		{`stream = "LOGS"
  min_age = "1w"`, `"1w" isn't a period`},
		{`stream = "LOGS"
  max_tasks = 0`, `max_tasks`},
		{`stream = "logs"`, `stream`},
		{`stream = "LOGS"
  target_mode = "SERVER_DISK"`, `target_mode`},
	} {
		resource.UnitTest(t, resource.TestCase{
			ProtoV6ProviderFactories: testProtoV6ProviderFactories,
			Steps:                    []resource.TestStep{{Config: tsPolicyConfig(ums.URL(), tc.body), PlanOnly: true, ExpectError: regexp.MustCompile(tc.want)}},
		})
	}
}

func tsCacheConfig(url, body string) string {
	return providerConfig(url) + `
resource "kloudfuse_tiered_storage_cache" "test" {
` + body + `
}
`
}

func TestTieredStorageCache_Lifecycle(t *testing.T) {
	ums := newFakeUMS(t)
	checkPercent := func(want *float64) resource.TestCheckFunc {
		return checkTieredStorage(ums, func(s *fakeTieredStorage) error {
			if !samePercent(s.percent, want) {
				return fmt.Errorf("percent = %v, want %v", s.percent, want)
			}
			return nil
		})
	}
	p := func(f float64) *float64 { return &f }
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		CheckDestroy: func(*terraform.State) error {
			if ums.isMarked(client.ManagedTypeObjectStoreCache, "default") {
				return fmt.Errorf("destroy left the lock")
			}
			var err error
			ums.withConfig(func() {
				if s := ums.tieredStorage(); s.percent == nil || *s.percent != 15 {
					err = fmt.Errorf("destroy changed the cache size: %v", s.percent)
				}
			})
			return err
		},
		Steps: []resource.TestStep{
			{
				Config: tsCacheConfig(ums.URL(), `percent = 20`),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(tsCacheAddr, "id", "default"),
					resource.TestCheckResourceAttr(tsCacheAddr, "percent", "20"),
					resource.TestCheckResourceAttr(tsCacheAddr, "managed", "true"),
					checkPercent(p(20)),
				),
			},
			{Config: tsCacheConfig(ums.URL(), ``), Check: checkPercent(nil)},
			{Config: tsCacheConfig(ums.URL(), `percent = 12.5`), Check: checkPercent(p(12.5))},
			{Config: tsCacheConfig(ums.URL(), `percent = 15`), Check: checkPercent(p(15))},
			{ResourceName: tsCacheAddr, ImportState: true, ImportStateId: "default", ImportStateVerify: true},
			{
				// The page can't change it while it's managed.
				Config: tsCacheConfig(ums.URL(), `percent = 15`),
				Check: func(*terraform.State) error {
					out := rawConfigGraph(t, ums, `mutation($percent: Float) { setObjectStoreCachePercent(percent: $percent) { percent } }`,
						map[string]any{"percent": 30})
					if !strings.Contains(out, client.ConfigGraphQLCodeManagedByTerraform) {
						return fmt.Errorf("the page's save went through: %s", out)
					}
					return nil
				},
			},
		},
	})
}

// Create refuses to overwrite a size someone set, takes over a matching one,
// and the bounds are checked at plan time.
func TestTieredStorageCache_CreateAndBounds(t *testing.T) {
	ums := newFakeUMS(t)
	ums.withConfig(func() { v := 25.0; ums.tieredStorage().percent = &v })
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config:      tsCacheConfig(ums.URL(), `percent = 30`),
				ExpectError: regexp.MustCompile(`(?s)already\s+set\s+to\s+25%.*terraform\s+import\s+<address>\s+default`),
			},
			{
				Config:      tsCacheConfig(ums.URL(), `percent = 80`),
				PlanOnly:    true,
				ExpectError: regexp.MustCompile(`percent must be between 1 and 50`),
			},
			{
				Config: tsCacheConfig(ums.URL(), `percent = 25`),
				Check: checkTieredStorage(ums, func(s *fakeTieredStorage) error {
					if s.cacheWrites != 0 {
						return fmt.Errorf("taking over a matching size wrote it")
					}
					return nil
				}),
			},
		},
	})
}
