package provider

import (
	"fmt"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

func expectMarked(ums *fakeUMS, typ, name string) resource.TestCheckFunc {
	return func(*terraform.State) error {
		if !ums.isMarked(typ, name) {
			return fmt.Errorf("%s/%s isn't locked", typ, name)
		}
		return nil
	}
}

// Every lockable resource is locked on create, whatever it writes.
func TestManaged_LockedOnCreate(t *testing.T) {
	ums := newFakeUMS(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config: providerConfig(ums.URL()) + twoPolicies + `
resource "kloudfuse_team" "t" {
  name = "sre"
}

resource "kloudfuse_service_account" "sa" {
  name = "ci"
}

# Only policies, and the user hasn't signed in: nothing is written to the
# user itself, but it's still locked.
resource "kloudfuse_user" "u" {
  email    = "new@example.com"
  policies = [kloudfuse_policy.logs.name]
}
`,
			Check: resource.ComposeAggregateTestCheckFunc(
				expectMarked(ums, client.ManagedTypePolicy, "logs-read"),
				expectMarked(ums, client.ManagedTypeGroup, "sre"),
				expectMarked(ums, client.ManagedTypeServiceAccount, "ci"),
				expectMarked(ums, client.ManagedTypeUser, "new@example.com"),
				resource.TestCheckResourceAttr("kloudfuse_policy.logs", "managed", "true"),
				resource.TestCheckResourceAttr("kloudfuse_team.t", "managed", "true"),
				resource.TestCheckResourceAttr("kloudfuse_service_account.sa", "managed", "true"),
				resource.TestCheckResourceAttr("kloudfuse_user.u", "managed", "true"),
			),
		}},
	})
}

// An admin detach shows as drift ("managed = false -> true"), and the apply
// locks the object again.
func TestManaged_DetachIsDrift(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := providerConfig(ums.URL()) + `
resource "kloudfuse_team" "t" {
  name = "sre"
}
`
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg},
			{
				PreConfig: func() { ums.detachMarker(client.ManagedTypeGroup, "sre") },
				Config:    cfg,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction("kloudfuse_team.t", plancheck.ResourceActionUpdate),
				}},
				Check: resource.ComposeAggregateTestCheckFunc(
					expectMarked(ums, client.ManagedTypeGroup, "sre"),
					resource.TestCheckResourceAttr("kloudfuse_team.t", "managed", "true"),
				),
			},
		},
	})
}

// An imported object isn't locked until the first apply, which the plan
// shows.
func TestManaged_ImportThenApplyLocks(t *testing.T) {
	ums := newFakeUMS(t)
	ums.setPolicy(client.Policy{Name: "p", Scope: &client.PolicyScope{Type: "custom", Filters: []client.PolicyFilter{
		{Key: client.PolicyStreamKey, Op: "=~", Value: "logs"},
	}}})
	cfg := providerConfig(ums.URL()) + `
import {
  to = kloudfuse_policy.p
  id = "p"
}

resource "kloudfuse_policy" "p" {
  name    = "p"
  streams = ["logs"]
}
`
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config: cfg,
			ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
				plancheck.ExpectResourceAction("kloudfuse_policy.p", plancheck.ResourceActionUpdate),
			}},
			Check: resource.ComposeAggregateTestCheckFunc(
				expectMarked(ums, client.ManagedTypePolicy, "p"),
				resource.TestCheckResourceAttr("kloudfuse_policy.p", "managed", "true"),
			),
		}},
	})
}

// If locking fails on create, the object is saved with managed = false and
// only a warning, so it isn't tainted: the next apply locks it in place
// rather than replacing it.
func TestManaged_LockFailureRetried(t *testing.T) {
	ums := newFakeUMS(t)
	ums.failMarks = 1
	cfg := providerConfig(ums.URL()) + `
resource "kloudfuse_team" "t" {
  name = "sre"
}
`
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config:             cfg,
				ExpectNonEmptyPlan: true,
				Check: resource.ComposeAggregateTestCheckFunc(
					func(*terraform.State) error {
						if !ums.hasTeam("sre") {
							return fmt.Errorf("team missing")
						}
						if ums.isMarked(client.ManagedTypeGroup, "sre") {
							return fmt.Errorf("team locked although the lock failed")
						}
						return nil
					},
					resource.TestCheckResourceAttr("kloudfuse_team.t", "managed", "false"),
				),
			},
			{
				Config: cfg,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction("kloudfuse_team.t", plancheck.ResourceActionUpdate),
				}},
				Check: resource.ComposeAggregateTestCheckFunc(
					expectMarked(ums, client.ManagedTypeGroup, "sre"),
					resource.TestCheckResourceAttr("kloudfuse_team.t", "managed", "true"),
				),
			},
		},
	})
}

// Destroying a kloudfuse_user keeps the user, so it must unlock them.
func TestManaged_UserDestroyUnlocks(t *testing.T) {
	ums := newFakeUMS(t)
	ums.addUser("alice@example.com")
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		CheckDestroy: func(*terraform.State) error {
			if ums.isMarked(client.ManagedTypeUser, "alice@example.com") {
				return fmt.Errorf("user still locked after destroy")
			}
			return nil
		},
		Steps: []resource.TestStep{{
			Config: providerConfig(ums.URL()) + `
resource "kloudfuse_user" "u" {
  email = "alice@example.com"
  role  = "Viewer"
}
`,
			Check: expectMarked(ums, client.ManagedTypeUser, "alice@example.com"),
		}},
	})
}

// A team rename locks the new name, and the old name is left unlocked
// (UMS moves the lock with the rename).
func TestManaged_TeamRenameLocksNewName(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := func(name string) string {
		return providerConfig(ums.URL()) + `
resource "kloudfuse_team" "t" {
  name = "` + name + `"
}
`
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg("sre")},
			{Config: cfg("platform"), Check: resource.ComposeAggregateTestCheckFunc(
				expectMarked(ums, client.ManagedTypeGroup, "platform"),
				func(*terraform.State) error {
					if ums.isMarked(client.ManagedTypeGroup, "sre") {
						return fmt.Errorf("old name still locked after rename")
					}
					return nil
				},
			)},
		},
	})
}

// Folders, dashboards and folder permissions are locked on create; a
// detached dashboard plans as an update and is locked again.
func TestManaged_GrafanaTypes(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := providerConfig(ums.URL()) + `
resource "kloudfuse_folder" "f" {
  uid   = "lockf"
  title = "Lock"
}

resource "kloudfuse_dashboard" "d" {
  folder      = kloudfuse_folder.f.uid
  config_json = jsonencode({ uid = "lockd", title = "Lock", panels = [] })
}

resource "kloudfuse_folder_permission" "p" {
  folder_uid  = kloudfuse_folder.f.uid
  permissions = [{ role = "Viewer", permission = "View" }]
}
`
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: cfg,
				Check: resource.ComposeAggregateTestCheckFunc(
					expectMarked(ums, client.ManagedTypeFolder, "lockf"),
					expectMarked(ums, client.ManagedTypeDashboard, "lockd"),
					expectMarked(ums, client.ManagedTypeFolderPermission, "lockf"),
					resource.TestCheckResourceAttr("kloudfuse_dashboard.d", "managed", "true"),
					resource.TestCheckResourceAttr("kloudfuse_folder.f", "managed", "true"),
					resource.TestCheckResourceAttr("kloudfuse_folder_permission.p", "managed", "true"),
				),
			},
			{
				PreConfig: func() { ums.detachMarker(client.ManagedTypeDashboard, "lockd") },
				Config:    cfg,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction("kloudfuse_dashboard.d", plancheck.ResourceActionUpdate),
					plancheck.ExpectResourceAction("kloudfuse_folder.f", plancheck.ResourceActionNoop),
				}},
				Check: expectMarked(ums, client.ManagedTypeDashboard, "lockd"),
			},
		},
	})
}

// A dashboard whose lock fails on create isn't tainted either: the retry is
// an in-place update that only locks it.
func TestManaged_DashboardLockFailureRetried(t *testing.T) {
	ums := newFakeUMS(t)
	ums.failMarks = 1
	cfg := providerConfig(ums.URL()) + `
resource "kloudfuse_dashboard" "d" {
  config_json = jsonencode({ uid = "lockd", title = "Lock", panels = [] })
}
`
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config:             cfg,
				ExpectNonEmptyPlan: true,
				Check:              resource.TestCheckResourceAttr("kloudfuse_dashboard.d", "managed", "false"),
			},
			{
				Config: cfg,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction("kloudfuse_dashboard.d", plancheck.ResourceActionUpdate),
				}},
				Check: resource.ComposeAggregateTestCheckFunc(
					expectMarked(ums, client.ManagedTypeDashboard, "lockd"),
					resource.TestCheckResourceAttr("kloudfuse_dashboard.d", "version", "1"),
				),
			},
		},
	})
}

// A team whose create-time lock failed can be renamed; the apply locks the
// new name.
func TestManaged_RenameAfterLockFailure(t *testing.T) {
	ums := newFakeUMS(t)
	ums.failMarks = 1
	cfg := func(name string) string {
		return providerConfig(ums.URL()) + `
resource "kloudfuse_team" "t" {
  name = "` + name + `"
}
`
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg("sre"), ExpectNonEmptyPlan: true},
			{Config: cfg("platform"), Check: expectMarked(ums, client.ManagedTypeGroup, "platform")},
		},
	})
}

// user-mgmt-service answers 400 "invalid entity_type, ..." for a marker type
// it doesn't know: the install predates locking that kind of object, which
// the error says. Other 400s and other statuses don't get that hint.
func TestMarkerErrorDetail_UnknownTypeNeedsUpgrade(t *testing.T) {
	err := &client.APIError{Method: "GET", Path: "/rbac/managed-objects/query_priority/group:x", StatusCode: 400,
		Body: "invalid entity_type, must be one of: dashboard, folder, group"}
	if got := markerErrorDetail(client.ManagedTypeQueryPriority, err); !strings.Contains(got, "upgrade Kloudfuse") {
		t.Errorf("400 detail = %q, want an upgrade hint", got)
	}
	err.StatusCode = 500
	if got := markerErrorDetail(client.ManagedTypeQueryPriority, err); strings.Contains(got, "upgrade") {
		t.Errorf("500 detail = %q, want no upgrade hint", got)
	}
	other := &client.APIError{Method: "PUT", Path: "/rbac/managed-objects/query_priority/group:x", StatusCode: 400,
		Body: "Marking an object as managed requires the X-Kloudfuse-Managed-By: terraform header"}
	if got := markerErrorDetail(client.ManagedTypeQueryPriority, other); strings.Contains(got, "upgrade") {
		t.Errorf("other 400 detail = %q, want no upgrade hint", got)
	}
}
