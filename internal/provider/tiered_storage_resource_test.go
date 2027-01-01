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
		f.failConfigOps = map[string]int{"objectStoreTiering": 100, "objectStoreCache": 100}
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
			"id": str("RUM"), "stream": str("RUM"), "max_tasks": tftypes.NewValue(tftypes.Number, 4),
			"paused": boolean(false), "enabled": boolean(true),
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
			if rt, ok := typ.AttributeTypes["rules"]; ok {
				attrs["rules"] = tftypes.NewValue(rt, []tftypes.Value{})
			}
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
