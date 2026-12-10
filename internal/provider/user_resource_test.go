package provider

import (
	"fmt"
	"os"
	"regexp"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

const userAddr = "kloudfuse_user.test"

func userConfig(url, body string) string {
	return providerConfig(url) + twoPolicies + `
resource "kloudfuse_user" "test" {
  email = "alice@example.com"
` + body + `
}
`
}

// A+: declared before the user's first sign-in. Policies are assigned right
// away; name and role wait. After the user signs in, the next apply sets
// name and role.
func TestUserResource_BeforeFirstSignIn(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := userConfig(ums.URL(), `
  name     = "Alice Smith"
  role     = "Editor"
  policies = [kloudfuse_policy.logs.name]
`)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: cfg,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(userAddr, "exists", "false"),
					resource.TestCheckResourceAttr(userAddr, "role", "Editor"), // pending
					resource.TestCheckNoResourceAttr(userAddr, "login"),
					expectStrings("policies assigned before sign-in", func() []string { return ums.userMappings("alice@example.com") }, "logs-read"),
					func(*terraform.State) error {
						if ums.userState("alice@example.com") != nil {
							return fmt.Errorf("the provider must not create users")
						}
						return nil
					},
				),
			},
			{
				// Nothing changed and the user still hasn't signed in: no diff.
				Config:   cfg,
				PlanOnly: true,
			},
			{
				// The user signs in (as a Viewer, named after their email): the
				// next plan updates role and name, and apply sets them.
				PreConfig: func() { ums.addUser("alice@example.com") },
				Config:    cfg,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(userAddr, plancheck.ResourceActionUpdate),
				}},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(userAddr, "exists", "true"),
					resource.TestCheckResourceAttr(userAddr, "login", "alice"),
					func(*terraform.State) error {
						u := ums.userState("alice@example.com")
						if u.Role != "Editor" || u.Name != "Alice Smith" {
							return fmt.Errorf("server has role=%s name=%q", u.Role, u.Name)
						}
						return nil
					},
				),
			},
		},
	})
}

func TestUserResource_ExistingUserLifecycle(t *testing.T) {
	ums := newFakeUMS(t)
	ums.addUser("alice@example.com")
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		CheckDestroy: func(*terraform.State) error {
			if m := ums.userMappings("alice@example.com"); len(m) != 0 {
				return fmt.Errorf("policies left after destroy: %v", m)
			}
			if ums.userState("alice@example.com") == nil {
				return fmt.Errorf("user was deleted without delete_on_destroy")
			}
			return nil
		},
		Steps: []resource.TestStep{
			{
				Config: userConfig(ums.URL(), `
  role     = "Editor"
  policies = [kloudfuse_policy.logs.name]
`),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(userAddr, "exists", "true"),
					resource.TestCheckResourceAttr(userAddr, "auth_type", "sso"),
					expectStrings("policies", func() []string { return ums.userMappings("alice@example.com") }, "logs-read"),
				),
			},
			{
				Config: userConfig(ums.URL(), `
  role     = "Admin"
  policies = [kloudfuse_policy.apm.name]
`),
				Check: resource.ComposeAggregateTestCheckFunc(
					func(*terraform.State) error {
						if r := ums.userState("alice@example.com").Role; r != "Admin" {
							return fmt.Errorf("role = %s", r)
						}
						return nil
					},
					expectStrings("policies", func() []string { return ums.userMappings("alice@example.com") }, "apm-read"),
				),
			},
			{ResourceName: userAddr, ImportState: true, ImportStateId: "alice@example.com", ImportStateVerify: true},
		},
	})
	if ums.writesWithoutHeader != 0 {
		t.Errorf("%d writes were sent without %s", ums.writesWithoutHeader, client.HeaderManagedBy)
	}
}

// With role left out (identity provider assigns it), a role change outside
// Terraform is not drift.
func TestUserResource_UnmanagedRole(t *testing.T) {
	ums := newFakeUMS(t)
	ums.addUser("alice@example.com")
	cfg := userConfig(ums.URL(), `
  policies = [kloudfuse_policy.logs.name]
`)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg, Check: resource.TestCheckResourceAttr(userAddr, "role", "Viewer")},
			{
				PreConfig: func() { ums.setUserRole("alice@example.com", "Admin") },
				Config:    cfg, // the framework fails the step if the plan isn't empty
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(userAddr, "role", "Admin"),
					func(*terraform.State) error {
						if r := ums.userState("alice@example.com").Role; r != "Admin" {
							return fmt.Errorf("unmanaged role was changed to %s", r)
						}
						return nil
					},
				),
			},
		},
	})
}

// A managed role changed outside Terraform is drift and gets restored.
func TestUserResource_ManagedRoleDrift(t *testing.T) {
	ums := newFakeUMS(t)
	ums.addUser("alice@example.com")
	cfg := userConfig(ums.URL(), `
  role = "Viewer"
`)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg},
			{
				PreConfig:          func() { ums.setUserRole("alice@example.com", "Admin") },
				Config:             cfg,
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
			{
				Config: cfg,
				Check: func(*terraform.State) error {
					if r := ums.userState("alice@example.com").Role; r != "Viewer" {
						return fmt.Errorf("role not restored: %s", r)
					}
					return nil
				},
			},
		},
	})
}

func TestUserResource_DeleteOnDestroy(t *testing.T) {
	ums := newFakeUMS(t)
	ums.addUser("alice@example.com")
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		CheckDestroy: func(*terraform.State) error {
			if ums.userState("alice@example.com") != nil {
				return fmt.Errorf("user not removed")
			}
			if m := ums.userMappings("alice@example.com"); len(m) != 0 {
				return fmt.Errorf("policies left: %v", m)
			}
			return nil
		},
		Steps: []resource.TestStep{{
			Config: userConfig(ums.URL(), `
  policies          = [kloudfuse_policy.logs.name]
  delete_on_destroy = true
`),
		}},
	})
}

func TestUserResource_Validation(t *testing.T) {
	for name, tc := range map[string]struct{ email, want string }{
		"uppercase":       {"Alice@example.com", `lowercase email`},
		"uppercase local": {"TestUser", `lowercase email`},
		"empty":           {"", `lowercase email|length`},
		"spaces":          {" alice@example.com", `lowercase email`},
		"no domain":       {"alice@", `lowercase email`},
		"no local":        {"@example.com", `lowercase email`},
		"two ats":         {"a@b@example.com", `lowercase email`},
		"slash":           {"alice/ops@example.com", `lowercase email`},
		"dot":             {".", `none of`},
		"dot dot":         {"..", `none of`},
	} {
		t.Run(name, func(t *testing.T) {
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: testProtoV6ProviderFactories,
				Steps: []resource.TestStep{{
					Config: providerConfig("https://kfuse.example.com") + `
resource "kloudfuse_user" "test" {
  email = "` + tc.email + `"
}
`,
					PlanOnly:    true,
					ExpectError: regexp.MustCompile(tc.want),
				}},
			})
		})
	}
}

// Policy names go into the mapping request path, so "." and ".." are refused.
func TestUserResource_PolicyNameDotSegments(t *testing.T) {
	for _, n := range []string{".", ".."} {
		t.Run(n, func(t *testing.T) {
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: testProtoV6ProviderFactories,
				Steps: []resource.TestStep{{
					Config: providerConfig("https://kfuse.example.com") + `
resource "kloudfuse_user" "test" {
  email    = "alice@example.com"
  policies = ["` + n + `"]
}
`,
					PlanOnly:    true,
					ExpectError: regexp.MustCompile(`value must be none of`),
				}},
			})
		})
	}
}

func TestUserResource_UnknownPolicy(t *testing.T) {
	ums := newFakeUMS(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config: providerConfig(ums.URL()) + `
resource "kloudfuse_user" "test" {
  email    = "alice@example.com"
  policies = ["no-such-policy"]
}
`,
			ExpectError: regexp.MustCompile(`No policy named "no-such-policy"`),
		}},
	})
}

// TestAccUserResource manages an existing user's policies and name on a real
// install, plus pre-assigns a policy to an email that has never signed in.
// Set KLOUDFUSE_TEST_USER_EMAIL to an existing (non-admin preferred) user;
// the test restores that user's name and leaves their role alone.
func TestAccUserResource(t *testing.T) {
	existing := os.Getenv("KLOUDFUSE_TEST_USER_EMAIL")
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	ghost := "tf-acc-" + suffix + "@example.com"
	resource.Test(t, resource.TestCase{
		PreCheck: func() {
			testAccPreCheck(t)
			if existing == "" {
				t.Skip("KLOUDFUSE_TEST_USER_EMAIL not set")
			}
		},
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: `
resource "kloudfuse_policy" "test" {
  name    = "tf-acc-user-` + suffix + `"
  streams = ["logs"]
}

resource "kloudfuse_user" "existing" {
  email    = "` + existing + `"
  policies = [kloudfuse_policy.test.name]
}

resource "kloudfuse_user" "ghost" {
  email    = "` + ghost + `"
  role     = "Viewer"
  policies = [kloudfuse_policy.test.name]
}
`,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("kloudfuse_user.existing", "exists", "true"),
					resource.TestCheckResourceAttr("kloudfuse_user.existing", "policies.#", "1"),
					resource.TestCheckResourceAttr("kloudfuse_user.ghost", "exists", "false"),
					resource.TestCheckResourceAttr("kloudfuse_user.ghost", "policies.#", "1"),
				),
			},
			{
				ResourceName:            "kloudfuse_user.existing",
				ImportState:             true,
				ImportStateId:           existing,
				ImportStateVerify:       true,
				ImportStateVerifyIgnore: []string{"delete_on_destroy"},
			},
		},
	})
}

// Destroy removes the policies the resource assigned. The policy lives
// outside this config so it survives the destroy and nothing else would
// remove the mapping; left behind, it would re-grant access at the user's
// next sign-in (UMS keeps mappings when users are deleted).
func TestUserResource_DestroyRemovesPolicies(t *testing.T) {
	ums := newFakeWithSharedPolicy(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		CheckDestroy: func(*terraform.State) error {
			if _, ok := ums.policy("shared"); !ok {
				return fmt.Errorf("test setup: shared policy should survive")
			}
			if m := ums.userMappings("bob@example.com"); len(m) != 0 {
				return fmt.Errorf("policies left after destroy: %v", m)
			}
			if ums.userState("bob@example.com") != nil {
				return fmt.Errorf("the provider must not create users")
			}
			return nil
		},
		Steps: []resource.TestStep{{
			Config: providerConfig(ums.URL()) + `
resource "kloudfuse_user" "test" {
  email    = "bob@example.com"
  policies = ["shared"]
}
`,
			Check: expectStrings("policies", func() []string { return ums.userMappings("bob@example.com") }, "shared"),
		}},
	})
}

// Emails without a dot in the domain are valid (Grafana's built-in admin is
// admin@localhost).
func TestUserResource_DotlessDomain(t *testing.T) {
	ums := newFakeUMS(t)
	ums.addUser("admin@localhost")
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config: providerConfig(ums.URL()) + `
resource "kloudfuse_user" "test" {
  email = "admin@localhost"
}
`,
			Check: resource.TestCheckResourceAttr(userAddr, "exists", "true"),
		}},
	})
}

// Local (htpasswd) users have no email: UMS keeps their username in the
// email field, so a bare username is a valid identifier, including for
// import and for policies.
func TestUserResource_LocalUser(t *testing.T) {
	ums := newFakeUMS(t)
	ums.addUser("testuser")
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: providerConfig(ums.URL()) + twoPolicies + `
resource "kloudfuse_user" "test" {
  email    = "testuser"
  role     = "Viewer"
  policies = [kloudfuse_policy.logs.name]
}
`,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(userAddr, "exists", "true"),
					resource.TestCheckResourceAttr(userAddr, "id", "testuser"),
					func(*terraform.State) error {
						if got := ums.userMappings("testuser"); len(got) != 1 {
							return fmt.Errorf("policies for testuser: %v, want one", got)
						}
						return nil
					},
				),
			},
			{ResourceName: userAddr, ImportState: true, ImportStateId: "testuser", ImportStateVerify: true,
				ImportStateVerifyIgnore: []string{"delete_on_destroy"}},
		},
	})
}

// A resource that manages only role leaves policies it never managed in
// place on destroy (assigned in the UI, by another system, etc.).
func TestUserResource_DestroyKeepsUnmanagedPolicies(t *testing.T) {
	ums := newFakeWithSharedPolicy(t)
	ums.addUser("carol@example.com")
	ums.addUserMapping("shared", "carol@example.com")
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		CheckDestroy: func(*terraform.State) error {
			if m := ums.userMappings("carol@example.com"); len(m) != 1 {
				return fmt.Errorf("unmanaged policy was removed on destroy: %v", m)
			}
			return nil
		},
		Steps: []resource.TestStep{{
			Config: providerConfig(ums.URL()) + `
resource "kloudfuse_user" "test" {
  email = "carol@example.com"
  role  = "Editor"
}
`,
			Check: resource.TestCheckResourceAttr(userAddr, "policies.#", "1"),
		}},
	})
}

// delete_on_destroy on a user that can't be removed (the protected admin):
// destroy fails and the user keeps their policies, since they're only
// removed after the user is gone.
func TestUserResource_FailedDeleteKeepsPolicies(t *testing.T) {
	ums := newFakeWithSharedPolicy(t)
	ums.addUser("admin@localhost")
	cfg := func(deleteOnDestroy string) string {
		return providerConfig(ums.URL()) + `
resource "kloudfuse_user" "test" {
  email             = "admin@localhost"
  policies          = ["shared"]
  delete_on_destroy = ` + deleteOnDestroy + `
}
`
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg("true")},
			{
				Config:      providerConfig(ums.URL()), // destroy
				ExpectError: regexp.MustCompile(`Cannot delete admin user`),
			},
			{
				PreConfig: func() {
					if m := ums.userMappings("admin@localhost"); len(m) != 1 {
						t.Errorf("policies removed although the user wasn't: %v", m)
					}
				},
				Config: cfg("false"), // let the final destroy succeed
			},
		},
	})
}

// delete_on_destroy for a user who never signed in: UMS would answer 500 to
// the DELETE, so the provider checks first; destroy completes and removes
// the pre-assigned policies.
func TestUserResource_DeleteOnDestroyNeverSignedIn(t *testing.T) {
	ums := newFakeWithSharedPolicy(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		CheckDestroy: func(*terraform.State) error {
			if m := ums.userMappings("dave@example.com"); len(m) != 0 {
				return fmt.Errorf("policies left: %v", m)
			}
			return nil
		},
		Steps: []resource.TestStep{{
			Config: providerConfig(ums.URL()) + `
resource "kloudfuse_user" "test" {
  email             = "dave@example.com"
  policies          = ["shared"]
  delete_on_destroy = true
}
`,
		}},
	})
}

// "." and ".." would be path segments a proxy can normalize away, so import
// refuses them too.
func TestUserResource_ImportDotSegment(t *testing.T) {
	ums := newFakeUMS(t)
	for _, id := range []string{".", ".."} {
		t.Run(id, func(t *testing.T) {
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: testProtoV6ProviderFactories,
				Steps: []resource.TestStep{{
					Config:        userConfig(ums.URL(), ""),
					ResourceName:  userAddr,
					ImportState:   true,
					ImportStateId: id,
					ExpectError:   regexp.MustCompile(`(?i)invalid`),
				}},
			})
		})
	}
}

// Policies, teams and service accounts refuse "." and ".." as import IDs, as
// users do: they would be path segments a proxy can normalize away.
func TestRBACNameImportDotSegment(t *testing.T) {
	ums := newFakeUMS(t)
	for addr, body := range map[string]string{
		"kloudfuse_policy.test":          `resource "kloudfuse_policy" "test" {` + "\n  name = \"p\"\n  streams = [\"logs\"]\n}\n",
		"kloudfuse_team.test":            `resource "kloudfuse_team" "test" {` + "\n  name = \"t\"\n}\n",
		"kloudfuse_service_account.test": `resource "kloudfuse_service_account" "test" {` + "\n  name = \"s\"\n}\n",
	} {
		for _, id := range []string{".", ".."} {
			t.Run(addr+"/"+id, func(t *testing.T) {
				resource.UnitTest(t, resource.TestCase{
					ProtoV6ProviderFactories: testProtoV6ProviderFactories,
					Steps: []resource.TestStep{{
						Config:        providerConfig(ums.URL()) + body,
						ResourceName:  addr,
						ImportState:   true,
						ImportStateId: id,
						ExpectError:   regexp.MustCompile(`Invalid import ID`),
					}},
				})
			})
		}
	}
}

// UMS answers 404 on GET /users/{email} when Grafana is unreachable. With
// delete_on_destroy, such a blip must fail the destroy, not pass for "user
// already gone" and remove the policies while the user still exists.
func TestUserResource_DestroyDuringLookupBlip(t *testing.T) {
	ums := newFakeUMS(t)
	ums.addUser("alice@example.com")
	cfg := userConfig(ums.URL(), `
  policies          = [kloudfuse_policy.logs.name]
  delete_on_destroy = true
`)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg},
			{
				// The plan's refresh takes the first failed lookup (and reads
				// the user as not signed in yet); destroy gets the second.
				PreConfig:   func() { ums.set(func(f *fakeUMS) { f.failUserGets = 2 }) },
				Config:      providerConfig(ums.URL()) + twoPolicies, // destroy the user only
				ExpectError: regexp.MustCompile(`(?s)confirming that with the user list\s+failed`),
			},
			{
				PreConfig: func() {
					ums.set(func(f *fakeUMS) { f.failUserGets, f.failUserList = 0, 0 })
					if ums.userState("alice@example.com") == nil {
						t.Error("user removed")
					}
					if m := ums.userMappings("alice@example.com"); len(m) != 1 {
						t.Errorf("policies removed although the user still exists: %v", m)
					}
				},
				Config: cfg,
			},
		},
	})
}

// UMS reports a Grafana server admin as Admin whatever their org role, so
// another role can never be applied; say so instead of failing with an
// inconsistent result.
func TestUserResource_ServerAdminRole(t *testing.T) {
	ums := newFakeUMS(t)
	ums.addUser("alice@example.com")
	ums.set(func(f *fakeUMS) { f.serverAdmins["alice@example.com"] = true })
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config:      userConfig(ums.URL(), `  role = "Editor"`),
			ExpectError: regexp.MustCompile(`(?s)server admin.*role = "Admin"`),
		}, {
			Config: userConfig(ums.URL(), `  role = "Admin"`),
			Check:  resource.TestCheckResourceAttr(userAddr, "role", "Admin"),
		}},
	})
}

// name, role and policies left out of config are planned from state. A
// change on the server after the plan (the identity provider resetting the
// role at sign-in, say) doesn't fail the apply as an inconsistent result;
// the next refresh shows it.
func TestUserResource_UnconfiguredChangedBeforeApply(t *testing.T) {
	ums := newFakeUMS(t)
	ums.addUser("alice@example.com")
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: userConfig(ums.URL(), ``), Check: resource.TestCheckResourceAttr(userAddr, "role", "Viewer")},
			{
				// The plan's refresh reads the user last; change the server
				// right after it, before the apply.
				PreConfig: func() {
					ums.set(func(f *fakeUMS) {
						f.afterNext = map[string]func(*fakeUMS){"GET /rbac/users/alice@example.com": func(f *fakeUMS) {
							f.userInfo["alice@example.com"].Role = client.RoleEditor
							f.userInfo["alice@example.com"].Name = "Alice"
							f.mappings[mappingKey{"apm-read", client.EntityTypeUser, "alice@example.com"}] = true
						}}
					})
				},
				Config: userConfig(ums.URL(), `  delete_on_destroy = true`),
			},
			{
				Config: userConfig(ums.URL(), `  delete_on_destroy = true`),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(userAddr, "role", "Editor"),
					resource.TestCheckResourceAttr(userAddr, "name", "Alice"),
					resource.TestCheckResourceAttr(userAddr, "policies.#", "1"),
				),
			},
		},
	})
}
