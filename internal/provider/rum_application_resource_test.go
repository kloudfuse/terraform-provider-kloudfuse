package provider

import (
	"encoding/json"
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

const rumAppAddr = "kloudfuse_rum_application.test"

func rumAppConfig(url, body string) string {
	return providerConfig(url) + `
resource "kloudfuse_rum_application" "test" {
` + body + `
}
`
}

// checkShopApp checks the stored application named "shop".
func checkShopApp(ums *fakeUMS, fn func(a client.RumApplication) error) resource.TestCheckFunc {
	return func(*terraform.State) error {
		var found []client.RumApplication
		ums.withRum(func(r *fakeRum) { found = rumApplicationsNamed(r.apps, "shop") })
		if len(found) != 1 {
			return fmt.Errorf("%d applications named shop stored, want 1", len(found))
		}
		return fn(found[0])
	}
}

// captureRumAppID saves the application's id into *out.
func captureRumAppID(out *string) resource.TestCheckFunc {
	return resource.TestCheckResourceAttrWith(rumAppAddr, "id", func(v string) error {
		*out = v
		return nil
	})
}

// noRumMarkers checks no marker of the type is left.
func noRumMarkers(ums *fakeUMS, typ string) error {
	ums.mu.Lock()
	defer ums.mu.Unlock()
	for k, v := range ums.markers {
		if v && strings.HasPrefix(k, typ+"/") {
			return fmt.Errorf("marker %s left", k)
		}
	}
	return nil
}

const rumAppBody = `
  name = "shop"
  type = "web"
`

func TestRumApplication_Lifecycle(t *testing.T) {
	ums := newFakeUMS(t)
	var firstID, secondID string
	noIP := rumAppBody + "  collect_client_ip = false\n"
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		CheckDestroy: func(*terraform.State) error {
			var n int
			ums.withRum(func(r *fakeRum) { n = len(r.apps) })
			if n != 3 { // the seeded ones
				return fmt.Errorf("%d applications left, want the 3 seeded", n)
			}
			return noRumMarkers(ums, client.ManagedTypeRumApplication)
		},
		Steps: []resource.TestStep{
			{
				Config: rumAppConfig(ums.URL(), rumAppBody),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestMatchResourceAttr(rumAppAddr, "id", uuidRE),
					resource.TestMatchResourceAttr(rumAppAddr, "client_token", regexp.MustCompile(`^pub[0-9a-f]{32}$`)),
					resource.TestCheckResourceAttr(rumAppAddr, "collect_client_ip", "true"),
					resource.TestCheckResourceAttr(rumAppAddr, "managed", "true"),
					captureRumAppID(&firstID),
					func(s *terraform.State) error {
						return expectMarked(ums, client.ManagedTypeRumApplication, firstID)(s)
					},
					checkShopApp(ums, func(a client.RumApplication) error {
						if a.Type != "web" || !a.CollectClientIP || a.ID != firstID {
							return fmt.Errorf("stored = %+v", a)
						}
						return nil
					}),
				),
			},
			{Config: rumAppConfig(ums.URL(), rumAppBody), PlanOnly: true},
			{ResourceName: rumAppAddr, ImportState: true, ImportStateVerify: true},
			{
				// collect_client_ip changes in place; the id and token stay.
				Config:           rumAppConfig(ums.URL(), noIP),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(rumAppAddr, plancheck.ResourceActionUpdate)}},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(rumAppAddr, "collect_client_ip", "false"),
					resource.TestCheckResourceAttrPtr(rumAppAddr, "id", &firstID),
					checkShopApp(ums, func(a client.RumApplication) error {
						if a.CollectClientIP {
							return fmt.Errorf("stored = %+v", a)
						}
						return nil
					}),
				),
			},
			{Config: rumAppConfig(ums.URL(), noIP), PlanOnly: true},
			// By name too.
			{ResourceName: rumAppAddr, ImportState: true, ImportStateId: "shop", ImportStateVerify: true},
			{
				// A new type replaces it: a new id and token.
				Config: rumAppConfig(ums.URL(), `
  name = "shop"
  type = "react-native"
  collect_client_ip = false
`),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(rumAppAddr, plancheck.ResourceActionDestroyBeforeCreate)}},
				Check: resource.ComposeAggregateTestCheckFunc(
					captureRumAppID(&secondID),
					checkShopApp(ums, func(a client.RumApplication) error {
						if a.Type != "react-native" || a.ID == firstID {
							return fmt.Errorf("stored = %+v (first id %s)", a, firstID)
						}
						return nil
					}),
					func(s *terraform.State) error {
						if ums.isMarked(client.ManagedTypeRumApplication, firstID) {
							return fmt.Errorf("the replaced application's marker is left")
						}
						return expectMarked(ums, client.ManagedTypeRumApplication, secondID)(s)
					},
				),
			},
			{
				// So does a new name.
				Config: rumAppConfig(ums.URL(), `
  name = "shop-v2"
  type = "react-native"
`),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(rumAppAddr, plancheck.ResourceActionDestroyBeforeCreate)}},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(rumAppAddr, "name", "shop-v2"),
					resource.TestCheckResourceAttr(rumAppAddr, "collect_client_ip", "true"),
					func(*terraform.State) error {
						var old []client.RumApplication
						ums.withRum(func(r *fakeRum) { old = rumApplicationsNamed(r.apps, "shop") })
						if len(old) != 0 {
							return fmt.Errorf("the replaced application is left: %+v", old)
						}
						return nil
					},
				),
			},
		},
	})
}

// A name in use is refused before anything is written.
func TestRumApplication_CreateOverExisting(t *testing.T) {
	ums := newFakeUMS(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config:      rumAppConfig(ums.URL(), "name = \"web\"\ntype = \"web\""),
			ExpectError: regexp.MustCompile(`(?s)already exists \(id app-web-1\).*terraform\s+import\s+<address>\s+'app-web-1'`),
		}},
	})
	ums.withRum(func(r *fakeRum) {
		if r.writes != 0 {
			t.Errorf("%d writes", r.writes)
		}
	})
	if ums.isMarked(client.ManagedTypeRumApplication, "app-web-1") {
		t.Error("the existing application was locked")
	}
}

// The server's conflict (an application added between the check and the
// add) is reported the same way.
func TestRumApplication_CreateConflict(t *testing.T) {
	ums := newFakeUMS(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config: rumAppConfig(ums.URL(), rumAppBody),
			PreConfig: func() {
				// Hide "shop" from applicationList only.
				overrideRumOp(ums, "applicationList", func(f *fakeUMS, _ map[string]any, _ bool) (any, *configErr) {
					return []client.RumApplication{}, nil
				})
				ums.withRum(func(r *fakeRum) {
					r.apps = append(r.apps, client.RumApplication{ID: "00000000-0000-4000-8000-0000000000aa", Name: "shop", Type: "web"})
				})
			},
			ExpectError: regexp.MustCompile(`(?s)already exists.*terraform\s+import <address> 'shop'`),
		}},
	})
}

// overrideRumOp replaces a RUM op of the fake.
func overrideRumOp(ums *fakeUMS, field string, op configOp) {
	ums.withRum(func(r *fakeRum) {
		if r.override == nil {
			r.override = map[string]configOp{}
		}
		r.override[field] = op
	})
}

func TestRumApplication_Validation(t *testing.T) {
	ums := newFakeUMS(t)
	for _, tc := range []struct{ body, want string }{
		{`name = ""` + "\ntype = \"web\"", `must not be blank`},
		{`name = "  "` + "\ntype = \"web\"", `must not be blank`},
		{`name = "a:b"` + "\ntype = \"web\"", `contain ":"`},
		{`name = "*"` + "\ntype = \"web\"", `value must be none of`},
		{`name = "x"` + "\ntype = \"\"", `at least 1`},
		{`name = "x"`, `The argument "type" is required`},
	} {
		resource.UnitTest(t, resource.TestCase{
			ProtoV6ProviderFactories: testProtoV6ProviderFactories,
			Steps:                    []resource.TestStep{{Config: rumAppConfig(ums.URL(), tc.body), PlanOnly: true, ExpectError: regexp.MustCompile(tc.want)}},
		})
	}
}

func TestRumApplication_ImportErrors(t *testing.T) {
	ums := newFakeUMS(t)
	for _, tc := range []struct{ id, want string }{
		{"nope", `No RUM application has the id or name "nope"`},
		{"mobile", `(?s)2 RUM applications are named "mobile".*app-android-1, app-ios-1`},
		{"00000000-0000-4000-8000-000000000999", `No RUM application has the id or name`},
	} {
		resource.UnitTest(t, resource.TestCase{
			ProtoV6ProviderFactories: testProtoV6ProviderFactories,
			Steps: []resource.TestStep{{
				Config:        rumAppConfig(ums.URL(), rumAppBody),
				ResourceName:  rumAppAddr,
				ImportState:   true,
				ImportStateId: tc.id,
				ExpectError:   regexp.MustCompile(tc.want),
			}},
		})
	}
}

// A UUID-shaped import ID that isn't an id is a name: any name is valid,
// even one that looks like an id. An id match wins over a name match.
func TestRumApplication_ImportUUIDShapedName(t *testing.T) {
	ums := newFakeUMS(t)
	const idApp, nameUUID = "00000000-0000-4000-8000-000000000071", "123e4567-e89b-12d3-a456-426614174000"
	ums.withRum(func(r *fakeRum) {
		r.apps = append(r.apps, client.RumApplication{ID: idApp, Name: nameUUID, Type: "web", CollectClientIP: true, ClientToken: "pubuuid"})
	})
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config:        rumAppConfig(ums.URL(), "  name = \""+nameUUID+"\"\n  type = \"web\"\n"),
			ResourceName:  rumAppAddr,
			ImportState:   true,
			ImportStateId: nameUUID,
			ImportStateCheck: func(s []*terraform.InstanceState) error {
				if got := s[0].Attributes["id"]; got != idApp {
					return fmt.Errorf("id = %q, want %q (the app named %q)", got, idApp, nameUUID)
				}
				return nil
			},
		}},
	})
}

// An imported application isn't locked until the next apply, which only
// locks it.
func TestRumApplication_ImportThenLock(t *testing.T) {
	ums := newFakeUMS(t)
	const id = "00000000-0000-4000-8000-000000000042"
	ums.withRum(func(r *fakeRum) {
		r.apps = append(r.apps, client.RumApplication{ID: id, Name: "shop", Type: "web", CollectClientIP: false, ClientToken: "pubshop"})
	})
	cfg := rumAppConfig(ums.URL(), rumAppBody+"  collect_client_ip = false\n")
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: cfg, ResourceName: rumAppAddr, ImportState: true, ImportStateId: "shop", ImportStatePersist: true,
				ImportStateCheck: func(s []*terraform.InstanceState) error {
					a := s[0].Attributes
					want := map[string]string{"id": id, "name": "shop", "type": "web", "collect_client_ip": "false",
						"client_token": "pubshop", "managed": "false"}
					for k, v := range want {
						if a[k] != v {
							return fmt.Errorf("%s = %q, want %q", k, a[k], v)
						}
					}
					return nil
				},
			},
			{
				Config:           cfg,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(rumAppAddr, plancheck.ResourceActionUpdate)}},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(rumAppAddr, "managed", "true"),
					expectMarked(ums, client.ManagedTypeRumApplication, id),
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

func TestRumApplication_DeletedOutsideTerraform(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := rumAppConfig(ums.URL(), rumAppBody)
	var id string
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg, Check: captureRumAppID(&id)},
			{
				PreConfig: func() {
					ums.withRum(func(r *fakeRum) { r.apps = r.apps[:3] })
				},
				Config:             cfg,
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
			{
				Config: cfg,
				Check: resource.ComposeAggregateTestCheckFunc(
					checkShopApp(ums, func(client.RumApplication) error { return nil }),
					resource.TestCheckResourceAttrWith(rumAppAddr, "id", func(v string) error {
						if v == id {
							return fmt.Errorf("id unchanged")
						}
						return nil
					}),
				),
			},
		},
	})
}

const rumUpdateAppMutation = `mutation($applicationId: String!, $collectClientIP: Boolean) { updateApplication(applicationId: $applicationId, collectClientIP: $collectClientIP) { id collectClientIP } }`
const rumDeleteAppMutation = `mutation($applicationId: String!) { deleteApplication(applicationId: $applicationId) }`

// A locked application refuses writes without the managed-by header (as
// from the UI), and accepts them once detached; the edit shows as drift.
func TestRumApplication_LockRefusesRawWrites(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := rumAppConfig(ums.URL(), rumAppBody)
	var id string
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: cfg,
				Check: resource.ComposeAggregateTestCheckFunc(
					captureRumAppID(&id),
					func(*terraform.State) error {
						for _, q := range []string{rumUpdateAppMutation, rumDeleteAppMutation} {
							resp := rawRumGraph(t, ums, q, map[string]any{"applicationId": id, "collectClientIP": false})
							if !strings.Contains(resp, "Managed by Terraform") || !strings.Contains(resp, client.ConfigGraphQLCodeManagedByTerraform) {
								return fmt.Errorf("%s without the header: %s, want the lock's refusal", q, resp)
							}
						}
						return nil
					},
				),
			},
			{
				PreConfig: func() {
					ums.detachMarker(client.ManagedTypeRumApplication, id)
					if resp := rawRumGraph(t, ums, rumUpdateAppMutation, map[string]any{"applicationId": id, "collectClientIP": false}); strings.Contains(resp, "errors") {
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
					resource.TestCheckResourceAttr(rumAppAddr, "managed", "true"),
					resource.TestCheckResourceAttr(rumAppAddr, "collect_client_ip", "true"),
					func(s *terraform.State) error { return expectMarked(ums, client.ManagedTypeRumApplication, id)(s) },
					checkShopApp(ums, func(a client.RumApplication) error {
						if !a.CollectClientIP {
							return fmt.Errorf("stored = %+v", a)
						}
						return nil
					}),
				),
			},
		},
	})
}

// An update of an application deleted since the refresh fails clearly; the
// next plan recreates it.
func TestRumApplication_UpdateDeleted(t *testing.T) {
	ums := newFakeUMS(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: rumAppConfig(ums.URL(), rumAppBody)},
			{
				Config: rumAppConfig(ums.URL(), rumAppBody+"  collect_client_ip = false\n"),
				PreConfig: func() {
					// Deleted after the refresh: applicationDetail still finds it.
					overrideRumOp(ums, "updateApplication", func(f *fakeUMS, vars map[string]any, _ bool) (any, *configErr) {
						return nil, &configErr{msg: "application does not exist", errType: "NOT_FOUND"}
					})
				},
				ExpectError: regexp.MustCompile(`(?s)deleted outside\s+Terraform.*next plan\s+recreates it`),
			},
		},
	})
}

func TestRumApplication_Unavailable(t *testing.T) {
	ums := newFakeUMS(t)
	ums.capsUnavailable = map[string]string{"kloudfuse_rum_application": "the rum stream is disabled"}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config:      rumAppConfig(ums.URL(), rumAppBody),
			PlanOnly:    true,
			ExpectError: regexp.MustCompile(`the rum stream\s+is\s+disabled`),
		}},
	})
}

// testAccRumGraph sends a rum-query-service request as the UI would:
// without the managed-by header.
func testAccRumGraph(t *testing.T, query string, vars map[string]any) string {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"query": query, "variables": vars})
	code, resp := rawRequest(t, "POST", client.RumGraphQLPath, body)
	if code != 200 {
		t.Fatalf("%s: %d %s", query, code, resp)
	}
	return resp
}

// TestAccRumApplication runs against a real install: an application with a
// random name, the lock against writes without the Terraform header, an
// admin detach and an edit from outside Terraform (drift), an in-place
// change, import by id and by name, and a replacement. Needs TF_ACC=1, an
// Admin token, and an install with rum-query-service's lock.
func TestAccRumApplication(t *testing.T) {
	if os.Getenv("TF_ACC") == "" {
		t.Skip("acceptance test: set TF_ACC=1")
	}
	testAccPreCheck(t)
	testAccCapability(t, "kloudfuse_rum_application")
	name := fmt.Sprintf("tf-acc-rum-%d", time.Now().UnixNano())
	cfg := func(typ string, collect bool) string {
		return fmt.Sprintf(`
resource "kloudfuse_rum_application" "test" {
  name              = %q
  type              = %q
  collect_client_ip = %t
}
`, name, typ, collect)
	}
	var id string
	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: cfg("web", true),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(rumAppAddr, "managed", "true"),
					resource.TestMatchResourceAttr(rumAppAddr, "id", uuidRE),
					resource.TestMatchResourceAttr(rumAppAddr, "client_token", regexp.MustCompile(`^pub`)),
					captureRumAppID(&id),
					func(*terraform.State) error {
						for _, q := range []string{rumUpdateAppMutation, rumDeleteAppMutation} {
							if resp := testAccRumGraph(t, q, map[string]any{"applicationId": id, "collectClientIP": false}); !strings.Contains(resp, "Managed by Terraform") {
								return fmt.Errorf("%s without the managed-by header: %s, want the lock's refusal", q, resp)
							}
						}
						return nil
					},
				),
			},
			{Config: cfg("web", true), PlanOnly: true},
			{
				PreConfig: func() {
					if code, body := rawRequest(t, "DELETE", "/rbac/managed-objects/"+client.ManagedTypeRumApplication+"/"+id, nil); code != 204 {
						t.Fatalf("detaching: %d %s", code, body)
					}
					if resp := testAccRumGraph(t, rumUpdateAppMutation, map[string]any{"applicationId": id, "collectClientIP": false}); strings.Contains(resp, "errors") {
						t.Fatalf("updating after the detach: %s", resp)
					}
				},
				Config:             cfg("web", true),
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
			{
				Config: cfg("web", true),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(rumAppAddr, "managed", "true"),
					resource.TestCheckResourceAttr(rumAppAddr, "collect_client_ip", "true"),
				),
			},
			{
				Config:           cfg("web", false),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(rumAppAddr, plancheck.ResourceActionUpdate)}},
				Check:            resource.TestCheckResourceAttr(rumAppAddr, "collect_client_ip", "false"),
			},
			{ResourceName: rumAppAddr, ImportState: true, ImportStateVerify: true},
			{ResourceName: rumAppAddr, ImportState: true, ImportStateId: name, ImportStateVerify: true},
			{
				Config:           cfg("react-native", false),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(rumAppAddr, plancheck.ResourceActionDestroyBeforeCreate)}},
				Check:            resource.TestCheckResourceAttr(rumAppAddr, "type", "react-native"),
			},
			{Config: cfg("react-native", false), PlanOnly: true},
		},
	})
}
