package provider

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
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

const policyCfg = `
resource "kloudfuse_policy" "test" {
  name    = "p"
  streams = ["logs"]
}
`

func TestInstallCheck_NoCapabilitiesQuery(t *testing.T) {
	ums := newFakeUMS(t)
	ums.capsMissing = true
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config:      providerConfig(ums.URL()) + policyCfg,
			ExpectError: regexp.MustCompile(`(?s)Kloudfuse release doesn't support Terraform.*capabilities`),
		}},
	})
}

func TestInstallCheck_NoEditLock(t *testing.T) {
	ums := newFakeUMS(t)
	ums.lockMissing = true
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config:      providerConfig(ums.URL()) + policyCfg,
			ExpectError: regexp.MustCompile(`(?s)doesn't support Terraform.*managed-objects`),
		}},
	})
}

func TestInstallCheck_NewerCapabilitiesAPI(t *testing.T) {
	ums := newFakeUMS(t)
	ums.capsAPIVersion = 2
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config:      providerConfig(ums.URL()) + policyCfg,
			ExpectError: regexp.MustCompile(`(?s)Provider too old.*API version 2`),
		}},
	})
}

func TestAvailability_UnavailableTypeRefusedAtPlan(t *testing.T) {
	ums := newFakeUMS(t)
	ums.capsUnavailable = map[string]string{"kloudfuse_team": "user-mgmt-service disabled"}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config: providerConfig(ums.URL()) + `
resource "kloudfuse_team" "test" {
  name = "t"
}
`,
			ExpectError: regexp.MustCompile(`(?s)kloudfuse_team isn't available.*user-mgmt-service\s+disabled`),
		}},
	})
	if ums.hasTeam("t") {
		t.Error("team created although unavailable")
	}
}

func TestAvailability_UnlistedTypeRefused(t *testing.T) {
	ums := newFakeUMS(t)
	ums.capsOmit = map[string]bool{"kloudfuse_user": true}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config: providerConfig(ums.URL()) + `
resource "kloudfuse_user" "test" {
  email = "a@example.com"
}
`,
			ExpectError: regexp.MustCompile(`kloudfuse_user isn't supported by this Kloudfuse release`),
		}},
	})
}

func TestAvailability_DataSourceRefused(t *testing.T) {
	ums := newFakeUMS(t)
	ums.capsUnavailable = map[string]string{"kloudfuse_folder": "grafana disabled"}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config: providerConfig(ums.URL()) + `
data "kloudfuse_folder" "x" {
  title = "SRE"
}
`,
			ExpectError: regexp.MustCompile(`kloudfuse_folder isn't available`),
		}},
	})
}

// A type that becomes unavailable can still be destroyed.
func TestAvailability_DestroyAllowedWhenUnavailable(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := providerConfig(ums.URL()) + `
resource "kloudfuse_team" "test" {
  name = "t"
}
`
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		CheckDestroy: func(*terraform.State) error {
			if ums.hasTeam("t") {
				return fmt.Errorf("team not destroyed")
			}
			return nil
		},
		Steps: []resource.TestStep{
			{Config: cfg},
			{
				PreConfig: func() {
					ums.set(func(f *fakeUMS) { f.capsUnavailable = map[string]string{"kloudfuse_team": "disabled"} })
				},
				Config: providerConfig(ums.URL()), // removed from config: destroy
			},
		},
	})
}

// A type that becomes unavailable doesn't block a no-op plan for a resource
// already in state (a warning instead), but changing it is still refused.
func TestAvailability_NoOpPlanWarnsWhenUnavailable(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := func(email string) string {
		return providerConfig(ums.URL()) + `
resource "kloudfuse_team" "test" {
  name  = "t"
  email = "` + email + `"
}
`
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg("a@example.com")},
			{
				PreConfig: func() {
					ums.set(func(f *fakeUMS) { f.capsUnavailable = map[string]string{"kloudfuse_team": "disabled"} })
				},
				Config:   cfg("a@example.com"),
				PlanOnly: true,
			},
			{
				Config:      cfg("b@example.com"),
				ExpectError: regexp.MustCompile(`kloudfuse_team isn't available`),
			},
			{
				// Re-enable so the test can destroy the team.
				PreConfig: func() { ums.set(func(f *fakeUMS) { f.capsUnavailable = nil }) },
				Config:    cfg("a@example.com"),
			},
		},
	})
}

// A detached (or just imported) resource whose type becomes unavailable plans
// as a no-op with a warning: the lock is left off rather than refusing the
// plan for "managed = false -> true". Once the type is back, the plan locks it.
func TestAvailability_UnlockedNoOpPlanWarnsWhenUnavailable(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := providerConfig(ums.URL()) + `
resource "kloudfuse_team" "test" {
  name = "t"
}
`
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg},
			{
				PreConfig: func() {
					ums.detachMarker(client.ManagedTypeGroup, "t")
					ums.set(func(f *fakeUMS) { f.capsUnavailable = map[string]string{"kloudfuse_team": "disabled"} })
				},
				Config: cfg,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction("kloudfuse_team.test", plancheck.ResourceActionNoop),
				}},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("kloudfuse_team.test", "managed", "false"),
					func(*terraform.State) error {
						if ums.isMarked(client.ManagedTypeGroup, "t") {
							return fmt.Errorf("team was locked while its type was unavailable")
						}
						return nil
					},
				),
			},
			{
				PreConfig: func() { ums.set(func(f *fakeUMS) { f.capsUnavailable = nil }) },
				Config:    cfg,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction("kloudfuse_team.test", plancheck.ResourceActionUpdate),
				}},
				Check: expectMarked(ums, client.ManagedTypeGroup, "t"),
			},
		},
	})
}

func TestCapabilitiesDataSource(t *testing.T) {
	ums := newFakeUMS(t)
	ums.capsUnavailable = map[string]string{"kloudfuse_user": "users disabled"}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config: providerConfig(ums.URL()) + `
data "kloudfuse_capabilities" "this" {}
`,
			Check: resource.ComposeAggregateTestCheckFunc(
				resource.TestCheckResourceAttr("data.kloudfuse_capabilities.this", "kfuse_version", "4.4.0"),
				resource.TestCheckResourceAttr("data.kloudfuse_capabilities.this", "api_version", "1"),
				resource.TestCheckResourceAttr("data.kloudfuse_capabilities.this", "resources.#", fmt.Sprint(len(allResourceTypes))),
				resource.TestCheckTypeSetElemNestedAttrs("data.kloudfuse_capabilities.this", "resources.*", map[string]string{
					"type": "kloudfuse_user", "kind": "resource", "available": "false", "reason": "users disabled",
				}),
				resource.TestCheckTypeSetElemNestedAttrs("data.kloudfuse_capabilities.this", "resources.*", map[string]string{
					"type": "kloudfuse_team", "available": "true",
				}),
			),
		}},
	})
}

// --- acceptance tests (need TF_ACC=1, KLOUDFUSE_URL, an Admin KLOUDFUSE_TOKEN,
// and an install with the capabilities query and the edit lock) ---

func TestAccCapabilitiesDataSource(t *testing.T) {
	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config: `data "kloudfuse_capabilities" "this" {}`,
			Check: resource.ComposeAggregateTestCheckFunc(
				resource.TestCheckResourceAttrSet("data.kloudfuse_capabilities.this", "kfuse_version"),
				resource.TestCheckResourceAttr("data.kloudfuse_capabilities.this", "api_version", "1"),
				resource.TestCheckTypeSetElemNestedAttrs("data.kloudfuse_capabilities.this", "resources.*", map[string]string{
					"type": "kloudfuse_policy", "available": "true",
				}),
			),
		}},
	})
}

// TestAccEditLock checks the "Managed by Terraform" lock end to end: a policy
// created by Terraform is marked; a write without the Terraform header (as
// the UI would send) gets 409; Terraform's own update still works; an admin
// detach unlocks it, after which the outside write succeeds.
func TestAccEditLock(t *testing.T) {
	name := fmt.Sprintf("tf-acc-lock-%d", time.Now().UnixNano())
	cfg := func(streams string) string {
		return `
resource "kloudfuse_policy" "test" {
  name    = "` + name + `"
  streams = [` + streams + `]
}
`
	}
	outsideWrite := func() (int, string) {
		body, _ := json.Marshal(map[string]any{"name": name, "scope": map[string]any{
			"type": "custom", "filters": []map[string]string{{"key": "kf_stream", "op": "=~", "value": "metrics"}},
		}})
		return rawRequest(t, http.MethodPut, "/rbac/policies/"+url.PathEscape(name), body)
	}
	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: cfg(`"logs"`),
				Check: resource.ComposeAggregateTestCheckFunc(
					func(*terraform.State) error {
						code, body := rawRequest(t, http.MethodGet, "/rbac/managed-objects?entity_type=policy", nil)
						if code != http.StatusOK || !strings.Contains(body, `"`+name+`"`) {
							return fmt.Errorf("policy not marked as managed (%d): %s", code, body)
						}
						return nil
					},
					func(*terraform.State) error {
						code, body := outsideWrite()
						if code != http.StatusConflict || !strings.Contains(body, "managed_by_terraform") {
							return fmt.Errorf("write without the Terraform header: got %d %s, want 409", code, body)
						}
						return nil
					},
				),
			},
			{
				// Terraform's own update goes through the lock.
				Config: cfg(`"logs", "apm"`),
				Check:  resource.TestCheckResourceAttr("kloudfuse_policy.test", "streams.#", "2"),
			},
			{
				// An admin detaches it; then the outside write succeeds, and
				// Terraform sees the change as drift.
				PreConfig: func() {
					if code, body := rawRequest(t, http.MethodDelete, "/rbac/managed-objects/policy/"+url.PathEscape(name), nil); code != http.StatusNoContent {
						t.Fatalf("detach: got %d %s", code, body)
					}
					if code, body := outsideWrite(); code != http.StatusOK {
						t.Fatalf("write after detach: got %d %s", code, body)
					}
				},
				Config:             cfg(`"logs", "apm"`),
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
		},
	})
}

// rawRequest calls the install directly, without the provider's
// X-Kloudfuse-Managed-By header, as the UI or another client would.
func rawRequest(t *testing.T, method, path string, body []byte) (int, string) {
	t.Helper()
	req, err := http.NewRequest(method, strings.TrimRight(os.Getenv(envURL), "/")+path, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+os.Getenv(envToken))
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}
