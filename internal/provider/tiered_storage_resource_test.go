package provider

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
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
				PreConfig: func() {
					// The refused create took its lock back off.
					if ums.isMarked(client.ManagedTypeObjectStoreCache, "default") {
						t.Error("a refused create left the cache locked")
					}
				},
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

// Create locks the cache before reading it, so the page can't set the size
// between the read and the write.
func TestTieredStorageCache_CreateLocksFirst(t *testing.T) {
	ums := newFakeUMS(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config: tsCacheConfig(ums.URL(), `percent = 20`),
			Check: checkTieredStorage(ums, func(s *fakeTieredStorage) error {
				if s.percent == nil || *s.percent != 20 {
					return fmt.Errorf("percent = %v", s.percent)
				}
				if !s.lockedAtReadBeforeWrite {
					return fmt.Errorf("the create read the cache size before locking it")
				}
				return nil
			}),
		}},
	})
}

// A stream whose object store was turned off after its policy was saved:
// re-locking it after a detach plans and applies, since the policy itself
// doesn't change.
func TestTieredStoragePolicy_RelockOnDisabledStream(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := tsPolicyConfig(ums.URL(), `
  stream      = "LOGS_VIEWS"
  target_mode = "OBJECTSTORE"`)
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

// When the install stops offering the types, a plan that changes nothing, or
// only re-locks, doesn't read the Tiered Storage API (which may be gone) and
// doesn't block the workspace. Called directly: a test step refreshes, which
// reads the API.
func TestTieredStorage_UnavailableNoOp(t *testing.T) {
	ctx := context.Background()
	ums := newFakeUMS(t)
	ums.set(func(f *fakeUMS) {
		f.capsUnavailable = map[string]string{
			"kloudfuse_tiered_storage_policy": "object store disabled for every stream",
			"kloudfuse_tiered_storage_cache":  "object store disabled for every stream",
		}
		f.failConfigOps = map[string]int{"objectStorePolicies": 100, "objectStoreCache": 100}
	})
	c, err := client.New(client.Config{URL: ums.URL(), Token: "test-token"})
	if err != nil {
		t.Fatal(err)
	}
	str := func(s string) tftypes.Value { return tftypes.NewValue(tftypes.String, s) }
	boolean := func(b bool) tftypes.Value { return tftypes.NewValue(tftypes.Bool, b) }
	for _, tc := range []struct {
		name  string
		r     fwresource.ResourceWithModifyPlan
		attrs map[string]tftypes.Value
	}{
		{"policy", &TieredStoragePolicyResource{client: c}, map[string]tftypes.Value{
			"id": str("RUM"), "stream": str("RUM"), "min_age": str("7d"), "max_tasks": tftypes.NewValue(tftypes.Number, 4),
			"paused": boolean(false), "query_use_object_store": boolean(true), "enabled": boolean(true),
		}},
		{"cache", &TieredStorageCacheResource{client: c}, map[string]tftypes.Value{
			"id": str("default"), "percent": tftypes.NewValue(tftypes.Number, 20),
		}},
	} {
		var sr fwresource.SchemaResponse
		tc.r.Schema(ctx, fwresource.SchemaRequest{}, &sr)
		typ, _ := sr.Schema.Type().TerraformType(ctx).(tftypes.Object)
		val := func(managed bool) tftypes.Value {
			attrs := map[string]tftypes.Value{"managed": boolean(managed)}
			for k, v := range tc.attrs {
				attrs[k] = v
			}
			return objValue(typ, attrs)
		}
		for _, step := range []struct {
			name        string
			state, plan tftypes.Value
		}{
			{"no-op", val(true), val(true)},
			{"re-lock only", val(false), val(true)},
		} {
			req := fwresource.ModifyPlanRequest{
				State: tfsdk.State{Schema: sr.Schema, Raw: step.state},
				Plan:  tfsdk.Plan{Schema: sr.Schema, Raw: step.plan},
			}
			resp := fwresource.ModifyPlanResponse{Plan: req.Plan}
			tc.r.ModifyPlan(ctx, req, &resp)
			for _, d := range resp.Diagnostics {
				if d.Severity() == diag.SeverityError {
					t.Errorf("%s, %s: unexpected error: %s: %s", tc.name, step.name, d.Summary(), d.Detail())
				}
			}
			if !resp.Plan.Raw.Equal(step.state) {
				t.Errorf("%s, %s: the plan changes the resource while its type is unavailable", tc.name, step.name)
			}
		}
	}
}

// A cancelled apply (Ctrl-C) after the create locked the cache: the read
// fails with the cancelled context, and the lock is still taken off.
func TestTieredStorageCache_CancelledCreateUnlocks(t *testing.T) {
	ums := newFakeUMS(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	target, err := url.Parse(ums.URL())
	if err != nil {
		t.Fatal(err)
	}
	fwd := httputil.NewSingleHostReverseProxy(target)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		if strings.Contains(string(body), "objectStoreCache") {
			cancel() // the user interrupts while the create reads the cache
		}
		fwd.ServeHTTP(w, r)
	}))
	defer proxy.Close()
	c, err := client.New(client.Config{URL: proxy.URL, Token: "test-token"})
	if err != nil {
		t.Fatal(err)
	}
	r := &TieredStorageCacheResource{client: c}
	var sr fwresource.SchemaResponse
	r.Schema(ctx, fwresource.SchemaRequest{}, &sr)
	typ, _ := sr.Schema.Type().TerraformType(ctx).(tftypes.Object)
	plan := objValue(typ, map[string]tftypes.Value{
		"id": tftypes.NewValue(tftypes.String, tftypes.UnknownValue), "percent": tftypes.NewValue(tftypes.Number, 20),
		"managed": tftypes.NewValue(tftypes.Bool, tftypes.UnknownValue),
	})
	req := fwresource.CreateRequest{Plan: tfsdk.Plan{Schema: sr.Schema, Raw: plan}}
	resp := fwresource.CreateResponse{State: tfsdk.State{Schema: sr.Schema, Raw: tftypes.NewValue(typ, nil)}}
	r.Create(ctx, req, &resp)
	if !resp.Diagnostics.HasError() {
		t.Fatal("the cancelled create reported success")
	}
	if ums.isMarked(client.ManagedTypeObjectStoreCache, client.ObjectStoreCacheMarkerName) {
		t.Error("the cancelled create left the cache locked")
	}
}

// An imported policy whose stored ages are spelled differently from the
// configuration (7d under 168h) plans only the re-lock, and the apply writes
// nothing.
func TestTieredStoragePolicy_ImportKeepsStoredSpelling(t *testing.T) {
	ums := newFakeUMS(t)
	ums.withConfig(func() {
		ums.tieredStorage().save(client.ObjectStorePolicy{Stream: "LOGS", TargetMode: strPtr("OBJECTSTORE"), MinAge: "7d",
			MaxAge: strPtr("30d"), MaxTasks: 4, QueryUseObjectStore: true}, "admin@example.com")
	})
	cfg := tsPolicyConfig(ums.URL(), `
  stream      = "LOGS"
  target_mode = "OBJECTSTORE"
  min_age     = "168h"
  max_age     = "720h"`)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg, ResourceName: tsPolicyAddr, ImportState: true, ImportStateId: "LOGS", ImportStatePersist: true},
			{
				Config: cfg,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(tsPolicyAddr, plancheck.ResourceActionUpdate),
					plancheck.ExpectKnownValue(tsPolicyAddr, tfjsonpath.New("min_age"), knownvalue.StringExact("7d")),
					plancheck.ExpectKnownValue(tsPolicyAddr, tfjsonpath.New("max_age"), knownvalue.StringExact("30d")),
				}},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(tsPolicyAddr, "managed", "true"),
					checkTieredStorage(ums, func(s *fakeTieredStorage) error {
						if s.policyWrites != 0 {
							return fmt.Errorf("the re-lock wrote the policy")
						}
						return nil
					}),
				),
			},
		},
	})
}
