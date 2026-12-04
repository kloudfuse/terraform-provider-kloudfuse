package provider

import (
	"fmt"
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

const rumFacetAddr = "kloudfuse_rum_custom_facet.test"

func rumFacetConfig(url, body string) string {
	return providerConfig(url) + `
resource "kloudfuse_rum_custom_facet" "test" {
` + body + `
}
`
}

// checkRumFacet checks the stored custom facet.
func checkRumFacet(ums *fakeUMS, jsonPath string, fn func(cf client.RumCustomFacet) error) resource.TestCheckFunc {
	return func(*terraform.State) error {
		var cf client.RumCustomFacet
		var found bool
		ums.withRum(func(r *fakeRum) {
			if p := r.facets[jsonPath]; p != nil {
				cf, found = *p, true
			}
		})
		if !found {
			return fmt.Errorf("custom facet %s not stored", jsonPath)
		}
		return fn(cf)
	}
}

func rumFacetFriendly(want string) func(cf client.RumCustomFacet) error {
	return func(cf client.RumCustomFacet) error {
		if cf.FriendlyName != want {
			return fmt.Errorf("friendly name = %q, want %q", cf.FriendlyName, want)
		}
		return nil
	}
}

const rumFacetBody = `
  application   = "web"
  path          = "context.work.city"
  friendly_name = "City"
`

const rumFacetKey = "web:context.work.city"

func TestRumCustomFacet_Lifecycle(t *testing.T) {
	ums := newFakeUMS(t)
	renamed := strings.Replace(rumFacetBody, `"City"`, `"Work city"`, 1)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		CheckDestroy: func(*terraform.State) error {
			var n int
			ums.withRum(func(r *fakeRum) { n = len(r.facets) })
			if n != 0 {
				return fmt.Errorf("%d custom facets left", n)
			}
			return noRumMarkers(ums, client.ManagedTypeRumCustomFacet)
		},
		Steps: []resource.TestStep{
			{
				Config: rumFacetConfig(ums.URL(), rumFacetBody),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(rumFacetAddr, "id", rumFacetKey),
					resource.TestCheckResourceAttr(rumFacetAddr, "managed", "true"),
					expectMarked(ums, client.ManagedTypeRumCustomFacet, rumFacetKey),
					checkRumFacet(ums, rumFacetKey, rumFacetFriendly("City")),
				),
			},
			{Config: rumFacetConfig(ums.URL(), rumFacetBody), PlanOnly: true},
			{ResourceName: rumFacetAddr, ImportState: true, ImportStateVerify: true},
			{
				// The friendly name changes in place.
				Config:           rumFacetConfig(ums.URL(), renamed),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(rumFacetAddr, plancheck.ResourceActionUpdate)}},
				Check:            checkRumFacet(ums, rumFacetKey, rumFacetFriendly("Work city")),
			},
			{Config: rumFacetConfig(ums.URL(), renamed), PlanOnly: true},
			{
				// A new path replaces it.
				Config: rumFacetConfig(ums.URL(), `
  application   = "web"
  path          = "usr.plan"
  friendly_name = "Plan"
`),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(rumFacetAddr, plancheck.ResourceActionDestroyBeforeCreate)}},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(rumFacetAddr, "id", "web:usr.plan"),
					expectMarked(ums, client.ManagedTypeRumCustomFacet, "web:usr.plan"),
					checkRumFacet(ums, "web:usr.plan", rumFacetFriendly("Plan")),
					func(*terraform.State) error {
						var old bool
						ums.withRum(func(r *fakeRum) { old = r.facets[rumFacetKey] != nil })
						if old || ums.isMarked(client.ManagedTypeRumCustomFacet, rumFacetKey) {
							return fmt.Errorf("the replaced facet or its marker is left")
						}
						return nil
					},
				),
			},
			{
				// So does a new application: here, global.
				Config: rumFacetConfig(ums.URL(), `
  application   = "*"
  path          = "usr.plan"
  friendly_name = "Plan"
`),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(rumFacetAddr, plancheck.ResourceActionDestroyBeforeCreate)}},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(rumFacetAddr, "id", "*:usr.plan"),
					expectMarked(ums, client.ManagedTypeRumCustomFacet, "*:usr.plan"),
					checkRumFacet(ums, "*:usr.plan", rumFacetFriendly("Plan")),
				),
			},
		},
	})
}

// A json path in use is refused before anything is written.
func TestRumCustomFacet_CreateOverExisting(t *testing.T) {
	ums := newFakeUMS(t)
	ums.withRum(func(r *fakeRum) {
		r.facets[rumFacetKey] = &client.RumCustomFacet{ID: 7, JSONPath: rumFacetKey, FriendlyName: "Town"}
	})
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config:      rumFacetConfig(ums.URL(), rumFacetBody),
			ExpectError: regexp.MustCompile(`(?s)already exists \(friendly name\s+"Town"\).*terraform\s+import <address>\s+'web:context.work.city'`),
		}},
	})
	ums.withRum(func(r *fakeRum) {
		if r.writes != 0 || r.facets[rumFacetKey].FriendlyName != "Town" {
			t.Errorf("the existing facet was written: %+v", r.facets[rumFacetKey])
		}
	})
	if ums.isMarked(client.ManagedTypeRumCustomFacet, rumFacetKey) {
		t.Error("the existing facet was locked")
	}
}

func TestRumCustomFacet_Validation(t *testing.T) {
	ums := newFakeUMS(t)
	body := func(app, path, name string) string {
		return fmt.Sprintf("application = %q\npath = %q\nfriendly_name = %q", app, path, name)
	}
	long := strings.Repeat("a", 250)
	for _, tc := range []struct{ body, want string }{
		{body("web", "work.city", "City"), `must start with usr. or context.`},
		{body("web", "context.a", "City"), `must be dot-separated segments`},
		{body("web", "context.work-city", "City"), `must be dot-separated segments`},
		{body("web", "context.9work", "City"), `must be dot-separated segments`},
		{body("web", "usr.", "City"), `must be dot-separated segments`},
		{body("web", "usr.email", "Email"), `value must be none of`},
		{body("web", "context.rrweb_tab_id", "Tab"), `value must be none of`},
		{body("", "usr.plan", "Plan"), `must not be blank`},
		{body("my:app", "usr.plan", "Plan"), `must not be blank or contain ":"`},
		{body("web/prod", "usr.plan", "Plan"), `must not be blank or contain ":" or "/"`},
		{body("web", "usr.plan", ""), `string length must be at least 1`},
		{body("web", "usr.plan", strings.Repeat("x", 256)), `at most 255 bytes`},
		// 200 characters, 400 bytes: the server counts bytes.
		{body("web", "usr.plan", strings.Repeat("é", 200)), `at most 255 bytes`},
		{body("web", "usr."+long, "Plan"), `is 258 bytes; Kloudfuse accepts at most 255`},
	} {
		resource.UnitTest(t, resource.TestCase{
			ProtoV6ProviderFactories: testProtoV6ProviderFactories,
			Steps:                    []resource.TestStep{{Config: rumFacetConfig(ums.URL(), tc.body), PlanOnly: true, ExpectError: regexp.MustCompile(tc.want)}},
		})
	}
}

// The import ID splits at the first ":"; the facet's path keeps its dots.
func TestRumCustomFacet_Import(t *testing.T) {
	ums := newFakeUMS(t)
	ums.withRum(func(r *fakeRum) {
		r.facets["*:usr.plan"] = &client.RumCustomFacet{ID: 3, JSONPath: "*:usr.plan", FriendlyName: "Plan"}
	})
	cfg := rumFacetConfig(ums.URL(), `
  application   = "*"
  path          = "usr.plan"
  friendly_name = "Plan"
`)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: cfg, ResourceName: rumFacetAddr, ImportState: true, ImportStateId: "*:usr.plan", ImportStatePersist: true,
				ImportStateCheck: func(s []*terraform.InstanceState) error {
					a := s[0].Attributes
					want := map[string]string{"id": "*:usr.plan", "application": "*", "path": "usr.plan", "friendly_name": "Plan", "managed": "false"}
					for k, v := range want {
						if a[k] != v {
							return fmt.Errorf("%s = %q, want %q", k, a[k], v)
						}
					}
					return nil
				},
			},
			{
				// Only the lock is planned, and applying it writes nothing to the facet.
				Config:           cfg,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(rumFacetAddr, plancheck.ResourceActionUpdate)}},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(rumFacetAddr, "managed", "true"),
					expectMarked(ums, client.ManagedTypeRumCustomFacet, "*:usr.plan"),
					func(*terraform.State) error {
						var writes int
						ums.withRum(func(r *fakeRum) { writes = r.writes })
						if writes != 0 {
							return fmt.Errorf("%d writes", writes)
						}
						return nil
					},
				),
			},
		},
	})
}

func TestRumCustomFacet_ImportErrors(t *testing.T) {
	ums := newFakeUMS(t)
	for _, tc := range []struct{ id, want string }{
		{"usr.plan", `Invalid import ID`},
		{":usr.plan", `Invalid import ID`},
		{"web:", `Invalid import ID`},
		{"web/prod:usr.plan", `Invalid import ID`},
		{"web:usr.missing", `Cannot import non-existent remote object`},
	} {
		resource.UnitTest(t, resource.TestCase{
			ProtoV6ProviderFactories: testProtoV6ProviderFactories,
			Steps: []resource.TestStep{{
				Config:        rumFacetConfig(ums.URL(), rumFacetBody),
				ResourceName:  rumFacetAddr,
				ImportState:   true,
				ImportStateId: tc.id,
				ExpectError:   regexp.MustCompile(tc.want),
			}},
		})
	}
}

func TestRumCustomFacet_DeletedOutsideTerraform(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := rumFacetConfig(ums.URL(), rumFacetBody)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg},
			{
				PreConfig:          func() { ums.withRum(func(r *fakeRum) { delete(r.facets, rumFacetKey) }) },
				Config:             cfg,
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
			{Config: cfg, Check: checkRumFacet(ums, rumFacetKey, rumFacetFriendly("City"))},
		},
	})
}

// An update of a facet deleted since the refresh fails clearly; the next
// plan recreates it.
func TestRumCustomFacet_UpdateDeleted(t *testing.T) {
	ums := newFakeUMS(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: rumFacetConfig(ums.URL(), rumFacetBody)},
			{
				Config: rumFacetConfig(ums.URL(), strings.Replace(rumFacetBody, `"City"`, `"Town"`, 1)),
				PreConfig: func() {
					// Deleted after the refresh: customFacet still finds it.
					overrideRumOp(ums, "updateCustomFacet", func(*fakeUMS, map[string]any, bool) (any, *configErr) {
						return nil, &configErr{msg: "custom facet does not exist", errType: "NOT_FOUND"}
					})
				},
				ExpectError: regexp.MustCompile(`(?s)deleted outside\s+Terraform.*next plan\s+recreates it`),
			},
		},
	})
}

const (
	rumUpdateFacetMutation = `mutation($customFacet: CustomFacetInput!) { updateCustomFacet(customFacet: $customFacet) { id friendlyName } }`
	rumDeleteFacetMutation = `mutation($jsonPath: String!) { deleteCustomFacet(jsonPath: $jsonPath) }`
	rumAddFacetMutation    = `mutation($customFacet: CustomFacetInput!) { addCustomFacet(customFacet: $customFacet) { id } }`
)

// A locked custom facet refuses writes without the managed-by header (as
// from the UI), and accepts them once detached; the edit shows as drift.
func TestRumCustomFacet_LockRefusesRawWrites(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := rumFacetConfig(ums.URL(), rumFacetBody)
	vars := map[string]any{"jsonPath": rumFacetKey, "customFacet": map[string]any{"jsonPath": rumFacetKey, "friendlyName": "Town"}}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: cfg,
				Check: func(*terraform.State) error {
					for _, q := range []string{rumUpdateFacetMutation, rumDeleteFacetMutation, rumAddFacetMutation} {
						resp := rawRumGraph(t, ums, q, vars)
						if !strings.Contains(resp, "Managed by Terraform") || !strings.Contains(resp, client.ConfigGraphQLCodeManagedByTerraform) {
							return fmt.Errorf("%s without the header: %s, want the lock's refusal", q, resp)
						}
					}
					return nil
				},
			},
			{
				PreConfig: func() {
					ums.detachMarker(client.ManagedTypeRumCustomFacet, rumFacetKey)
					if resp := rawRumGraph(t, ums, rumUpdateFacetMutation, vars); strings.Contains(resp, "errors") {
						t.Fatalf("an update after the detach: %s", resp)
					}
				},
				Config:             cfg,
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
			{
				Config: cfg,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(rumFacetAddr, "managed", "true"),
					resource.TestCheckResourceAttr(rumFacetAddr, "friendly_name", "City"),
					expectMarked(ums, client.ManagedTypeRumCustomFacet, rumFacetKey),
					checkRumFacet(ums, rumFacetKey, rumFacetFriendly("City")),
				),
			},
		},
	})
}

// A facet for an application declared in the same configuration.
func TestRumCustomFacet_ForManagedApplication(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := providerConfig(ums.URL()) + `
resource "kloudfuse_rum_application" "shop" {
  name = "shop"
  type = "web"
}

resource "kloudfuse_rum_custom_facet" "test" {
  application   = kloudfuse_rum_application.shop.name
  path          = "usr.plan"
  friendly_name = "Plan"
}
`
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: cfg,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(rumFacetAddr, "id", "shop:usr.plan"),
					checkRumFacet(ums, "shop:usr.plan", rumFacetFriendly("Plan")),
				),
			},
			{Config: cfg, PlanOnly: true},
		},
	})
}

func TestRumCustomFacet_Unavailable(t *testing.T) {
	ums := newFakeUMS(t)
	ums.capsUnavailable = map[string]string{"kloudfuse_rum_custom_facet": "the rum stream is disabled"}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config:      rumFacetConfig(ums.URL(), rumFacetBody),
			PlanOnly:    true,
			ExpectError: regexp.MustCompile(`the rum stream\s+is\s+disabled`),
		}},
	})
}

// TestAccRumCustomFacet runs against a real install: a custom facet of an
// application the test creates (random name), the lock against writes
// without the Terraform header, an admin detach and an edit from outside
// Terraform (drift), an in-place rename, import, and a replacement. Needs
// TF_ACC=1, an Admin token, and an install with rum-query-service's lock.
func TestAccRumCustomFacet(t *testing.T) {
	if os.Getenv("TF_ACC") == "" {
		t.Skip("acceptance test: set TF_ACC=1")
	}
	testAccPreCheck(t)
	testAccCapability(t, "kloudfuse_rum_custom_facet")
	testAccCapability(t, "kloudfuse_rum_application")
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	app := "tf-acc-facets-" + suffix
	key := client.RumCustomFacetKey(app, "context.tf_acc.city")
	cfg := func(path, friendly string) string {
		return fmt.Sprintf(`
resource "kloudfuse_rum_application" "app" {
  name = %q
  type = "web"
}

resource "kloudfuse_rum_custom_facet" "test" {
  application   = kloudfuse_rum_application.app.name
  path          = %q
  friendly_name = %q
}
`, app, path, friendly)
	}
	vars := map[string]any{"jsonPath": key, "customFacet": map[string]any{"jsonPath": key, "friendlyName": "Town"}}
	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: cfg("context.tf_acc.city", "City"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(rumFacetAddr, "managed", "true"),
					resource.TestCheckResourceAttr(rumFacetAddr, "id", key),
					func(*terraform.State) error {
						for _, q := range []string{rumUpdateFacetMutation, rumDeleteFacetMutation} {
							if resp := testAccRumGraph(t, q, vars); !strings.Contains(resp, "Managed by Terraform") {
								return fmt.Errorf("%s without the managed-by header: %s, want the lock's refusal", q, resp)
							}
						}
						return nil
					},
				),
			},
			{Config: cfg("context.tf_acc.city", "City"), PlanOnly: true},
			{
				PreConfig: func() {
					if code, body := rawRequest(t, "DELETE", "/rbac/managed-objects/"+client.ManagedTypeRumCustomFacet+"/"+key, nil); code != 204 {
						t.Fatalf("detaching: %d %s", code, body)
					}
					if resp := testAccRumGraph(t, rumUpdateFacetMutation, vars); strings.Contains(resp, "errors") {
						t.Fatalf("updating after the detach: %s", resp)
					}
				},
				Config:             cfg("context.tf_acc.city", "City"),
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
			{
				Config: cfg("context.tf_acc.city", "City"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(rumFacetAddr, "managed", "true"),
					resource.TestCheckResourceAttr(rumFacetAddr, "friendly_name", "City"),
				),
			},
			{
				Config:           cfg("context.tf_acc.city", "Work city"),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(rumFacetAddr, plancheck.ResourceActionUpdate)}},
				Check:            resource.TestCheckResourceAttr(rumFacetAddr, "friendly_name", "Work city"),
			},
			{ResourceName: rumFacetAddr, ImportState: true, ImportStateVerify: true},
			{
				Config:           cfg("usr.tf_acc_plan", "Plan"),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(rumFacetAddr, plancheck.ResourceActionDestroyBeforeCreate)}},
				Check:            resource.TestCheckResourceAttr(rumFacetAddr, "id", client.RumCustomFacetKey(app, "usr.tf_acc_plan")),
			},
			{Config: cfg("usr.tf_acc_plan", "Plan"), PlanOnly: true},
		},
	})
}
