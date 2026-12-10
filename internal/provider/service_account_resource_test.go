package provider

import (
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/terraform"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

const (
	saAddr    = "kloudfuse_service_account.test"
	tokenAddr = "kloudfuse_service_account_token.test"
)

func TestServiceAccountResource_Lifecycle(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := func(role, disabled, policy string) string {
		return providerConfig(ums.URL()) + twoPolicies + `
resource "kloudfuse_service_account" "test" {
  name     = "ci deploy"
  role     = "` + role + `"
  disabled = ` + disabled + `
  policies = [kloudfuse_policy.` + policy + `.name]
}
`
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		CheckDestroy: func(*terraform.State) error {
			if _, ok := ums.sa("ci deploy"); ok {
				return fmt.Errorf("service account still exists")
			}
			return nil
		},
		Steps: []resource.TestStep{
			{
				Config: cfg("Admin", "false", "logs"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(saAddr, "id", "ci deploy"),
					resource.TestCheckResourceAttr(saAddr, "role", "Admin"),
					resource.TestCheckResourceAttr(saAddr, "disabled", "false"),
					// The list doesn't return the login; it comes from Grafana by id.
					resource.TestCheckResourceAttr(saAddr, "login", "sa-1-ci-deploy"),
					resource.TestCheckResourceAttrSet(saAddr, "grafana_id"),
					expectStrings("mappings", func() []string { return ums.saMappings("ci deploy") }, "logs-read"),
				),
			},
			{
				Config: cfg("Editor", "true", "apm"),
				Check: resource.ComposeAggregateTestCheckFunc(
					func(*terraform.State) error {
						sa, _ := ums.sa("ci deploy")
						if sa.Role != "Editor" || !sa.IsDisabled {
							return fmt.Errorf("server has role=%s disabled=%v", sa.Role, sa.IsDisabled)
						}
						return nil
					},
					expectStrings("mappings", func() []string { return ums.saMappings("ci deploy") }, "apm-read"),
				),
			},
			{ResourceName: saAddr, ImportState: true, ImportStateId: "ci deploy", ImportStateVerify: true},
		},
	})
	if ums.writesWithoutHeader != 0 {
		t.Errorf("%d writes were sent without %s", ums.writesWithoutHeader, client.HeaderManagedBy)
	}
}

// Leaving role out takes the install's default, with no diff afterwards.
func TestServiceAccountResource_DefaultRole(t *testing.T) {
	ums := newFakeUMS(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config: providerConfig(ums.URL()) + `
resource "kloudfuse_service_account" "test" {
  name = "reader"
}
`,
			Check: resource.ComposeAggregateTestCheckFunc(
				resource.TestCheckResourceAttr(saAddr, "role", "Viewer"),
				resource.TestCheckResourceAttr(saAddr, "policies.#", "0"),
			),
		}},
	})
}

func TestServiceAccountResource_CreateExistingSuggestsImport(t *testing.T) {
	ums := newFakeUMS(t)
	ums.addSA("taken")
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config: providerConfig(ums.URL()) + `
resource "kloudfuse_service_account" "test" {
  name = "taken"
}
`,
			ExpectError: regexp.MustCompile(`(?s)already exists.*terraform\s+import`),
		}},
	})
}

// UMS resolves "ci" to "aci" (substring search, first by name). The provider
// must refuse to change or delete "ci" rather than touch "aci".
func TestServiceAccountResource_RefusesNameThatResolvesElsewhere(t *testing.T) {
	ums := newFakeUMS(t)
	ums.addSA("aci")
	cfg := func(role string) string {
		return providerConfig(ums.URL()) + `
resource "kloudfuse_service_account" "test" {
  name = "ci"
  role = "` + role + `"
}
`
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				// Create goes by body, and reads use the exact list. The login
				// is read by id: the by-name GET would answer with "aci".
				Config: cfg("Viewer"),
				Check:  resource.TestCheckResourceAttr(saAddr, "login", "sa-1-ci"),
			},
			{
				Config:      cfg("Admin"),
				ExpectError: regexp.MustCompile(`(?s)Unsafe service account name.*resolves\s+"ci"\s+to\s+the\s+account\s+"aci"`),
				Check:       nil,
			},
			{
				// With the colliding account gone, changes go through again
				// (and the final destroy is safe).
				PreConfig: func() {
					if sa, _ := ums.sa("aci"); sa.Role != client.RoleViewer {
						t.Errorf("aci was modified: role %s", sa.Role)
					}
					ums.removeSA("aci")
				},
				Config: cfg("Admin"),
				Check:  resource.TestCheckResourceAttr(saAddr, "role", "Admin"),
			},
		},
	})
}

// Deleting an account removes its policy mappings (UMS leaves them, so a
// later account with the same name would inherit them).
func TestServiceAccountResource_DeleteRemovesMappings(t *testing.T) {
	ums := newFakeWithSharedPolicy(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		CheckDestroy: func(*terraform.State) error {
			if m := ums.saMappings("bot"); len(m) != 0 {
				return fmt.Errorf("policy mappings left behind: %v", m)
			}
			return nil
		},
		Steps: []resource.TestStep{{
			Config: providerConfig(ums.URL()) + `
resource "kloudfuse_service_account" "test" {
  name     = "bot"
  policies = ["shared"]
}
`,
			Check: expectStrings("mappings", func() []string { return ums.saMappings("bot") }, "shared"),
		}},
	})
}

func TestServiceAccountResource_NameValidation(t *testing.T) {
	for name, tc := range map[string]struct{ name, want string }{
		"slash":    {"a/b", `must not contain "/"`},
		"leading":  {" ci", `must not start or end with whitespace`},
		"trailing": {"ci ", `must not start or end with whitespace`},
		"nbsp":     {"\u00a0x", `must not start or end with whitespace`},
		"dot":      {".", `value must be none of`},
		"dot dot":  {"..", `value must be none of`},
	} {
		t.Run(name, func(t *testing.T) {
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: testProtoV6ProviderFactories,
				Steps: []resource.TestStep{{
					Config: providerConfig("https://kfuse.example.com") + `
resource "kloudfuse_service_account" "test" {
  name = "` + tc.name + `"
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
func TestServiceAccountResource_PolicyNameDotSegments(t *testing.T) {
	for _, n := range []string{".", ".."} {
		t.Run(n, func(t *testing.T) {
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: testProtoV6ProviderFactories,
				Steps: []resource.TestStep{{
					Config: providerConfig("https://kfuse.example.com") + `
resource "kloudfuse_service_account" "test" {
  name     = "ci"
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

// --- tokens ---

func tokenCfg(url, ttl string) string {
	ttlLine := ""
	if ttl != "" {
		ttlLine = "seconds_to_live = " + ttl
	}
	return providerConfig(url) + `
resource "kloudfuse_service_account" "test" {
  name = "ci"
  role = "Admin"
}

resource "kloudfuse_service_account_token" "test" {
  service_account = kloudfuse_service_account.test.name
  name            = "deploy"
  ` + ttlLine + `
}
`
}

func TestServiceAccountTokenResource_Lifecycle(t *testing.T) {
	ums := newFakeUMS(t)
	var firstKey string
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		CheckDestroy: func(*terraform.State) error {
			if names := ums.tokenNames("ci"); len(names) != 0 {
				return fmt.Errorf("tokens left: %v", names)
			}
			return nil
		},
		Steps: []resource.TestStep{
			{
				Config: tokenCfg(ums.URL(), "3600"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(tokenAddr, "id", "ci/deploy"),
					resource.TestCheckResourceAttr(tokenAddr, "has_expired", "false"),
					resource.TestMatchResourceAttr(tokenAddr, "key", regexp.MustCompile(`^glsa_`)),
					resource.TestMatchResourceAttr(tokenAddr, "expiration", regexp.MustCompile(`^\d{4}-\d\d-\d\dT`)),
					func(s *terraform.State) error {
						firstKey = s.RootModule().Resources[tokenAddr].Primary.Attributes["key"]
						exp, err := time.Parse(time.RFC3339, s.RootModule().Resources[tokenAddr].Primary.Attributes["expiration"])
						if err != nil || time.Until(exp) < 50*time.Minute || time.Until(exp) > 61*time.Minute {
							return fmt.Errorf("expiration %v not about an hour out (%v)", exp, err)
						}
						return nil
					},
					expectStrings("tokens", func() []string { return ums.tokenNames("ci") }, "deploy"),
				),
			},
			{
				// Any change replaces the token: new key.
				Config: tokenCfg(ums.URL(), ""),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(tokenAddr, "expiration", ""),
					func(s *terraform.State) error {
						if k := s.RootModule().Resources[tokenAddr].Primary.Attributes["key"]; k == firstKey || k == "" {
							return fmt.Errorf("key not replaced: %q", k)
						}
						return nil
					},
					expectStrings("tokens", func() []string { return ums.tokenNames("ci") }, "deploy"),
				),
			},
			{
				// Import works but can't recover the key.
				ResourceName:            tokenAddr,
				ImportState:             true,
				ImportStateId:           "ci/deploy",
				ImportStateVerify:       true,
				ImportStateVerifyIgnore: []string{"key"},
			},
		},
	})
}

func TestServiceAccountTokenResource_DeletedOutsideIsRecreated(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := tokenCfg(ums.URL(), "")
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg},
			{
				PreConfig: func() { ums.deleteToken("ci", "deploy") },
				Config:    cfg,
				Check:     expectStrings("tokens", func() []string { return ums.tokenNames("ci") }, "deploy"),
			},
		},
	})
}

func TestServiceAccountTokenResource_ExistingNameRefused(t *testing.T) {
	ums := newFakeUMS(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: tokenCfg(ums.URL(), ""),
			},
			{
				Config: tokenCfg(ums.URL(), "") + `
resource "kloudfuse_service_account_token" "dup" {
  service_account = kloudfuse_service_account.test.name
  name            = "deploy"
}
`,
				ExpectError: regexp.MustCompile(`(?s)already\s+has\s+a\s+token\s+named\s+"deploy".*can't\s+be\s+read\s+back`),
			},
		},
	})
}

func TestServiceAccountTokenResource_UnknownAccount(t *testing.T) {
	ums := newFakeUMS(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config: providerConfig(ums.URL()) + `
resource "kloudfuse_service_account_token" "test" {
  service_account = "nobody"
  name            = "t"
}
`,
			ExpectError: regexp.MustCompile(`No service account named "nobody"`),
		}},
	})
}

// A token for "ci" must not be minted on "aci", which UMS would resolve
// "ci" to.
func TestServiceAccountTokenResource_RefusesNameThatResolvesElsewhere(t *testing.T) {
	ums := newFakeUMS(t)
	ums.addSA("aci")
	ums.addSA("ci")
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config: providerConfig(ums.URL()) + `
resource "kloudfuse_service_account_token" "test" {
  service_account = "ci"
  name            = "t"
}
`,
			ExpectError: regexp.MustCompile(`Unsafe service account name`),
			Check:       nil,
		}},
	})
	if n := ums.tokenNames("aci"); len(n) != 0 {
		t.Errorf("token minted on the wrong account: %v", n)
	}
}

func TestServiceAccountTokenResource_ImportIDValidation(t *testing.T) {
	ums := newFakeUMS(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: tokenCfg(ums.URL(), "")},
			{
				ResourceName:  tokenAddr,
				ImportState:   true,
				ImportStateId: "no-slash",
				ExpectError:   regexp.MustCompile(`Expected <service_account>/<token_name>`),
			},
		},
	})
}

// TestAccServiceAccountResource creates an account with a policy and a token,
// checks the token authenticates against the install, updates the account,
// imports both, and destroys them. Needs TF_ACC=1 and an Admin token.
func TestAccServiceAccountResource(t *testing.T) {
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	cfg := func(role string) string {
		return `
resource "kloudfuse_policy" "test" {
  name    = "tf-acc-sa-` + suffix + `"
  streams = ["logs"]
}

resource "kloudfuse_service_account" "test" {
  name     = "tf-acc-sa-` + suffix + `"
  role     = "` + role + `"
  policies = [kloudfuse_policy.test.name]
}

resource "kloudfuse_service_account_token" "test" {
  service_account = kloudfuse_service_account.test.name
  name            = "tf-acc"
  seconds_to_live = 3600
}
`
	}
	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: cfg("Viewer"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(saAddr, "policies.#", "1"),
					resource.TestMatchResourceAttr(tokenAddr, "key", regexp.MustCompile(`^glsa_`)),
					testAccTokenWorks(t),
				),
			},
			{
				Config: cfg("Editor"),
				Check:  resource.TestCheckResourceAttr(saAddr, "role", "Editor"),
			},
			{ResourceName: saAddr, ImportState: true, ImportStateId: "tf-acc-sa-" + suffix, ImportStateVerify: true},
			{
				ResourceName:            tokenAddr,
				ImportState:             true,
				ImportStateId:           "tf-acc-sa-" + suffix + "/tf-acc",
				ImportStateVerify:       true,
				ImportStateVerifyIgnore: []string{"key", "seconds_to_live"}, // neither can be read back
			},
		},
	})
}

// testAccTokenWorks uses the new token to call the install.
func testAccTokenWorks(t *testing.T) resource.TestCheckFunc {
	return func(s *terraform.State) error {
		key := s.RootModule().Resources[tokenAddr].Primary.Attributes["key"]
		c, err := client.New(client.Config{URL: strings.TrimSpace(testAccURL()), Token: key})
		if err != nil {
			return err
		}
		if _, err := c.SearchFolders(t.Context(), ""); err != nil {
			return fmt.Errorf("new token doesn't authenticate: %w", err)
		}
		return nil
	}
}

// A delete of "ci" succeeds but its response is lost. A retry would resolve
// "ci" to "ci-deploy" (substring match) and delete it; the provider must not
// retry. The next run sees "ci" is gone.
func TestServiceAccountResource_LostDeleteResponseNotRetried(t *testing.T) {
	ums := newFakeUMS(t)
	ums.addSA("ci-deploy")
	sa := providerConfig(ums.URL()) + `
resource "kloudfuse_service_account" "test" {
  name = "ci"
}
`
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: sa},
			{
				PreConfig:   func() { ums.set(func(f *fakeUMS) { f.loseSADeleteResponses = 1 }) },
				Config:      providerConfig(ums.URL()),
				ExpectError: regexp.MustCompile(`Failed to delete service account`),
			},
			{
				Config: providerConfig(ums.URL()),
				Check: func(*terraform.State) error {
					if _, ok := ums.sa("ci-deploy"); !ok {
						return fmt.Errorf("ci-deploy was deleted by a retried request")
					}
					if _, ok := ums.sa("ci"); ok {
						return fmt.Errorf("ci still exists")
					}
					return nil
				},
			},
		},
	})
}

// An existing account differing only in case is reported with its stored
// spelling, which is what an import needs.
func TestServiceAccountResource_CaseOnlyConflict(t *testing.T) {
	ums := newFakeUMS(t)
	ums.addSA("Taken")
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config: providerConfig(ums.URL()) + `
resource "kloudfuse_service_account" "test" {
  name = "taken"
}
`,
			ExpectError: regexp.MustCompile(`(?s)named\s+"Taken"\s+already\s+exists.*name\s+=\s+"Taken"`),
		}},
	})
}

// A token deleted and recreated outside Terraform under the same name gets a
// new id; the stale key is cleared rather than presented as current.
func TestServiceAccountTokenResource_ReplacedOutsideClearsKey(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := tokenCfg(ums.URL(), "")
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: cfg,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestMatchResourceAttr(tokenAddr, "key", regexp.MustCompile(`^glsa_`)),
					resource.TestCheckResourceAttrSet(tokenAddr, "token_id"),
					resource.TestCheckResourceAttrSet(tokenAddr, "service_account_id"),
				),
			},
			{
				PreConfig: func() { ums.recreateToken("ci", "deploy") },
				Config:    cfg,
				Check:     resource.TestCheckResourceAttr(tokenAddr, "key", ""),
			},
		},
	})
}

func TestServiceAccountTokenResource_ImportIDStrict(t *testing.T) {
	for name, id := range map[string]string{
		"extra slash":   "ci/deploy/extra",
		"leading space": " ci/deploy",
		"empty token":   "ci/",
		"dot token":     "ci/.",
		"dot-dot token": "ci/..",
		"dot-dot sa":    "../deploy",
	} {
		t.Run(name, func(t *testing.T) {
			ums := newFakeUMS(t)
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: testProtoV6ProviderFactories,
				Steps: []resource.TestStep{
					{Config: tokenCfg(ums.URL(), "")},
					{
						ResourceName:  tokenAddr,
						ImportState:   true,
						ImportStateId: id,
						ExpectError:   regexp.MustCompile(`Invalid import ID`),
					},
				},
			})
		})
	}
}

// Importing a token that has an expiry, with seconds_to_live in config: the
// API doesn't return seconds_to_live, so the first apply records it in place
// instead of replacing the token (which would mint a new key). Changing it
// afterwards does replace the token.
func TestServiceAccountTokenResource_ImportWithTTLKeepsToken(t *testing.T) {
	ums := newFakeUMS(t)
	ums.addSA("ci")
	originalID := ums.addToken("ci", "deploy", 3600)
	cfg := func(ttl string) string {
		return providerConfig(ums.URL()) + `
import {
  to = kloudfuse_service_account_token.test
  id = "ci/deploy"
}

resource "kloudfuse_service_account_token" "test" {
  service_account = "ci"
  name            = "deploy"
  seconds_to_live = ` + ttl + `
}
`
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: cfg("3600"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(tokenAddr, "seconds_to_live", "3600"),
					resource.TestCheckResourceAttr(tokenAddr, "key", ""),
					func(*terraform.State) error {
						if got := ums.tokenID("ci", "deploy"); got != originalID {
							return fmt.Errorf("token was replaced on import: id %d, want %d", got, originalID)
						}
						return nil
					},
				),
			},
			{
				Config: cfg("7200"),
				Check: func(*terraform.State) error {
					if got := ums.tokenID("ci", "deploy"); got == originalID || got == 0 {
						return fmt.Errorf("changing seconds_to_live after import should replace the token (id %d)", got)
					}
					return nil
				},
			},
		},
	})
}

// Importing with a seconds_to_live the token doesn't actually have (it never
// expires, or expires at another time) replaces it, so state never claims a
// lifetime the credential lacks.
func TestServiceAccountTokenResource_ImportWithMismatchedTTLReplaces(t *testing.T) {
	for name, tc := range map[string]struct{ actual int64 }{
		"never expires":      {0},
		"different lifetime": {3600},
	} {
		t.Run(name, func(t *testing.T) {
			ums := newFakeUMS(t)
			ums.addSA("ci")
			originalID := ums.addToken("ci", "deploy", tc.actual)
			want := "7200"
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: testProtoV6ProviderFactories,
				Steps: []resource.TestStep{{
					Config: providerConfig(ums.URL()) + `
import {
  to = kloudfuse_service_account_token.test
  id = "ci/deploy"
}

resource "kloudfuse_service_account_token" "test" {
  service_account = "ci"
  name            = "deploy"
  seconds_to_live = ` + want + `
}
`,
					Check: resource.ComposeAggregateTestCheckFunc(
						resource.TestCheckResourceAttr(tokenAddr, "seconds_to_live", want),
						resource.TestMatchResourceAttr(tokenAddr, "key", regexp.MustCompile(`^glsa_`)),
						func(*terraform.State) error {
							if got := ums.tokenID("ci", "deploy"); got == originalID || got == 0 {
								return fmt.Errorf("token with a different lifetime was kept (id %d)", got)
							}
							return nil
						},
					),
				}},
			})
		})
	}
}

// role and policies left out of config are planned from state. A change on
// the server after the last refresh (made in the UI, say) is neither undone
// by an update of another attribute nor reported as an inconsistent result;
// the next refresh shows it.
func TestServiceAccountResource_UnconfiguredChangedBeforeApply(t *testing.T) {
	ums := newFakeUMS(t)
	ums.setPolicy(client.Policy{Name: "ui-policy", Scope: &client.PolicyScope{Type: "all",
		Filters: []client.PolicyFilter{{Key: "kf_stream", Op: "=~", Value: "logs"}}}})
	cfg := func(disabled string) string {
		return providerConfig(ums.URL()) + `
resource "kloudfuse_service_account" "test" {
  name     = "bot"
  disabled = ` + disabled + `
}
`
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg("false"), Check: resource.TestCheckResourceAttr(saAddr, "role", client.RoleViewer)},
			{
				// The plan's refresh reads the policies last; change the
				// server right after it, before the apply.
				PreConfig: func() {
					ums.set(func(f *fakeUMS) {
						f.afterNext = map[string]func(*fakeUMS){"GET /rbac/service-accounts/bot/policies": func(f *fakeUMS) {
							for _, sa := range f.sas {
								if sa.Name == "bot" {
									sa.Role = client.RoleEditor
								}
							}
							f.mappings[mappingKey{"ui-policy", client.EntityTypeServiceAccount, "bot"}] = true
						}}
					})
				},
				Config: cfg("true"),
				Check: resource.ComposeAggregateTestCheckFunc(
					func(*terraform.State) error {
						sa, _ := ums.sa("bot")
						if sa.Role != client.RoleEditor || !sa.IsDisabled {
							return fmt.Errorf("server has role=%s disabled=%v, want Editor/true", sa.Role, sa.IsDisabled)
						}
						return nil
					},
					expectStrings("mappings untouched", func() []string { return ums.saMappings("bot") }, "ui-policy"),
				),
			},
			{
				Config: cfg("true"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(saAddr, "role", client.RoleEditor),
					resource.TestCheckResourceAttr(saAddr, "policies.#", "1"),
				),
			},
		},
	})
}
