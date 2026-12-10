package provider

import (
	"fmt"
	"os"
	"reflect"
	"regexp"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/terraform"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

const teamAddr = "kloudfuse_team.test"

func expectStrings(what string, got func() []string, want ...string) resource.TestCheckFunc {
	return func(*terraform.State) error {
		g := got()
		if len(g) == 0 && len(want) == 0 {
			return nil
		}
		if !reflect.DeepEqual(g, want) {
			return fmt.Errorf("%s = %v, want %v", what, g, want)
		}
		return nil
	}
}

const twoPolicies = `
resource "kloudfuse_policy" "logs" {
  name    = "logs-read"
  streams = ["logs"]
}

resource "kloudfuse_policy" "apm" {
  name    = "apm-read"
  streams = ["apm"]
}
`

func TestTeamResource_Lifecycle(t *testing.T) {
	ums := newFakeUMS(t)
	for _, u := range []string{"alice@example.com", "bob@example.com", "carol@example.com"} {
		ums.addUser(u)
	}

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		CheckDestroy: func(*terraform.State) error {
			if ums.hasTeam("payments") {
				return fmt.Errorf("team still exists")
			}
			if m := ums.mappingsFor("payments"); len(m) != 0 {
				return fmt.Errorf("policy mappings left behind after destroy: %v", m)
			}
			return nil
		},
		Steps: []resource.TestStep{
			{
				Config: providerConfig(ums.URL()) + twoPolicies + `
resource "kloudfuse_team" "test" {
  name     = "payments"
  email    = "payments@example.com"
  members  = ["alice@example.com", "bob@example.com"]
  policies = [kloudfuse_policy.logs.name]
}
`,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(teamAddr, "id", "payments"),
					resource.TestCheckResourceAttr(teamAddr, "email", "payments@example.com"),
					resource.TestCheckResourceAttr(teamAddr, "members.#", "2"),
					resource.TestCheckTypeSetElemAttr(teamAddr, "policies.*", "logs-read"),
					expectStrings("members", func() []string { return ums.teamMembers("payments") }, "alice@example.com", "bob@example.com"),
					expectStrings("mappings", func() []string { return ums.mappingsFor("payments") }, "logs-read"),
				),
			},
			{
				// Swap a member and a policy; clear the email.
				Config: providerConfig(ums.URL()) + twoPolicies + `
resource "kloudfuse_team" "test" {
  name     = "payments"
  members  = ["alice@example.com", "carol@example.com"]
  policies = [kloudfuse_policy.apm.name]
}
`,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(teamAddr, "email", ""),
					expectStrings("members", func() []string { return ums.teamMembers("payments") }, "alice@example.com", "carol@example.com"),
					expectStrings("mappings", func() []string { return ums.mappingsFor("payments") }, "apm-read"),
				),
			},
			{ResourceName: teamAddr, ImportState: true, ImportStateId: "payments", ImportStateVerify: true},
		},
	})

	if ums.writesWithoutHeader != 0 {
		t.Errorf("%d writes were sent without %s", ums.writesWithoutHeader, client.HeaderManagedBy)
	}
}

// UMS renames the Grafana team but leaves policy mappings under the old name;
// the provider moves them so the renamed team keeps its access.
func TestTeamResource_RenameKeepsPolicies(t *testing.T) {
	ums := newFakeUMS(t)
	ums.addUser("alice@example.com")
	cfg := func(name string) string {
		return providerConfig(ums.URL()) + twoPolicies + `
resource "kloudfuse_team" "test" {
  name     = "` + name + `"
  members  = ["alice@example.com"]
  policies = [kloudfuse_policy.logs.name, kloudfuse_policy.apm.name]
}
`
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg("web")},
			{
				Config: cfg("web platform (prod)"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(teamAddr, "id", "web platform (prod)"),
					func(*terraform.State) error {
						if ums.hasTeam("web") || !ums.hasTeam("web platform (prod)") {
							return fmt.Errorf("team not renamed in place")
						}
						return nil
					},
					expectStrings("new-name mappings", func() []string { return ums.mappingsFor("web platform (prod)") }, "apm-read", "logs-read"),
					expectStrings("old-name mappings", func() []string { return ums.mappingsFor("web") }),
					expectStrings("members", func() []string { return ums.teamMembers("web platform (prod)") }, "alice@example.com"),
				),
			},
		},
	})
}

// Policies assigned outside Terraform (members and policies left out of
// config) are moved on rename too: the move doesn't depend on management.
func TestTeamResource_RenameMovesUnmanagedPolicies(t *testing.T) {
	ums := newFakeUMS(t)
	ums.setPolicy(client.Policy{Name: "ui-policy", Scope: &client.PolicyScope{Type: "all",
		Filters: []client.PolicyFilter{{Key: "kf_stream", Op: "=~", Value: "logs"}}}})
	cfg := func(name string) string {
		return providerConfig(ums.URL()) + `
resource "kloudfuse_team" "test" {
  name = "` + name + `"
}
`
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg("ops")},
			{
				PreConfig: func() { ums.addMapping("ui-policy", "ops") },
				Config:    cfg("ops-renamed"),
				Check: resource.ComposeAggregateTestCheckFunc(
					expectStrings("new-name mappings", func() []string { return ums.mappingsFor("ops-renamed") }, "ui-policy"),
					expectStrings("old-name mappings", func() []string { return ums.mappingsFor("ops") }),
				),
			},
		},
	})
}

// Members and policies left out of config are read but never changed, so
// SSO-synced members or UI-assigned policies don't show as drift.
func TestTeamResource_UnmanagedMembersAndPolicies(t *testing.T) {
	ums := newFakeUMS(t)
	ums.addUser("sso-user@example.com")
	ums.setPolicy(client.Policy{Name: "ui-policy", Scope: &client.PolicyScope{Type: "all",
		Filters: []client.PolicyFilter{{Key: "kf_stream", Op: "=~", Value: "logs"}}}})
	cfg := providerConfig(ums.URL()) + `
resource "kloudfuse_team" "test" {
  name = "sso-team"
}
`
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg, Check: resource.TestCheckResourceAttr(teamAddr, "members.#", "0")},
			{
				PreConfig: func() {
					ums.addTeamMember("sso-team", "sso-user@example.com", client.TeamRoleMember)
					ums.addMapping("ui-policy", "sso-team")
				},
				Config: cfg, // the framework fails this step if the plan isn't empty
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(teamAddr, "members.#", "1"),
					resource.TestCheckResourceAttr(teamAddr, "policies.#", "1"),
					expectStrings("members untouched", func() []string { return ums.teamMembers("sso-team") }, "sso-user@example.com"),
					expectStrings("mappings untouched", func() []string { return ums.mappingsFor("sso-team") }, "ui-policy"),
				),
			},
		},
	})
}

// With members managed, a member added outside Terraform is drift and the
// next apply removes them; members = [] empties the team.
func TestTeamResource_ManagedMembersDriftAndEmpty(t *testing.T) {
	ums := newFakeUMS(t)
	ums.addUser("alice@example.com")
	ums.addUser("mallory@example.com")
	cfg := func(members string) string {
		return providerConfig(ums.URL()) + `
resource "kloudfuse_team" "test" {
  name    = "core"
  members = [` + members + `]
}
`
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg(`"alice@example.com"`)},
			{
				PreConfig:          func() { ums.addTeamMember("core", "mallory@example.com", client.TeamRoleMember) },
				Config:             cfg(`"alice@example.com"`),
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
			{
				Config: cfg(`"alice@example.com"`),
				Check:  expectStrings("members", func() []string { return ums.teamMembers("core") }, "alice@example.com"),
			},
			{
				Config: cfg(``),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(teamAddr, "members.#", "0"),
					expectStrings("members", func() []string { return ums.teamMembers("core") }),
				),
			},
		},
	})
}

// An email stored with different casing doesn't show a diff.
func TestTeamResource_MemberEmailCase(t *testing.T) {
	ums := newFakeUMS(t)
	ums.addUser("Alice.Smith@Example.com")
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config: providerConfig(ums.URL()) + `
resource "kloudfuse_team" "test" {
  name    = "case"
  members = ["alice.smith@example.com"]
}
`,
			Check: resource.TestCheckTypeSetElemAttr(teamAddr, "members.*", "alice.smith@example.com"),
		}},
	})
}

func TestTeamResource_UnknownUser(t *testing.T) {
	ums := newFakeUMS(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config: providerConfig(ums.URL()) + `
resource "kloudfuse_team" "test" {
  name    = "t"
  members = ["nobody@example.com"]
}
`,
			ExpectError: regexp.MustCompile(`No Kloudfuse user with email "nobody@example.com"`),
		}},
	})
}

func TestTeamResource_UnknownPolicy(t *testing.T) {
	ums := newFakeUMS(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config: providerConfig(ums.URL()) + `
resource "kloudfuse_team" "test" {
  name     = "t"
  policies = ["no-such-policy"]
}
`,
			ExpectError: regexp.MustCompile(`No policy named "no-such-policy"`),
		}},
	})
}

func TestTeamResource_CreateExistingSuggestsImport(t *testing.T) {
	ums := newFakeUMS(t)
	ums.createTeam("taken", "")
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config: providerConfig(ums.URL()) + `
resource "kloudfuse_team" "test" {
  name = "taken"
}
`,
			ExpectError: regexp.MustCompile(`(?s)already exists.*terraform import`),
		}},
	})
}

func TestTeamResource_NameValidation(t *testing.T) {
	for name, tc := range map[string]struct{ name, want string }{
		"slash":     {"a/b", `not "/"`},
		"too long":  {string(make([]byte, 129)), `length`},
		"bad char":  {"team!", `may contain only`},
		"backslash": {`a\\b`, `may contain only`},
		"spaces":    {"   ", `must not start or end with whitespace`},
		"leading":   {" ops", `must not start or end with whitespace`},
		"trailing":  {"ops ", `must not start or end with whitespace`},
		"nbsp":      {"\u00a0x", `must not start or end with whitespace`},
		"dot":       {".", `value must be none of`},
		"dot dot":   {"..", `value must be none of`},
	} {
		t.Run(name, func(t *testing.T) {
			n := tc.name
			if name == "too long" {
				n = fmt.Sprintf("%0129d", 0)
			}
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: testProtoV6ProviderFactories,
				Steps: []resource.TestStep{{
					Config: providerConfig("https://kfuse.example.com") + `
resource "kloudfuse_team" "test" {
  name = "` + n + `"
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
func TestTeamResource_PolicyNameDotSegments(t *testing.T) {
	for _, n := range []string{".", ".."} {
		t.Run(n, func(t *testing.T) {
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: testProtoV6ProviderFactories,
				Steps: []resource.TestStep{{
					Config: providerConfig("https://kfuse.example.com") + `
resource "kloudfuse_team" "test" {
  name     = "ops"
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

// TestAccTeamResource runs against a real install: create with a policy,
// rename (checking the policy follows), import, destroy. Set
// KLOUDFUSE_TEST_USER_EMAIL to an existing user to also test membership.
func TestAccTeamResource(t *testing.T) {
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	member := os.Getenv("KLOUDFUSE_TEST_USER_EMAIL")
	members := ""
	if member != "" {
		members = `members = ["` + member + `"]`
	}
	cfg := func(name string) string {
		return `
resource "kloudfuse_policy" "test" {
  name    = "tf-acc-team-` + suffix + `"
  streams = ["logs"]
}

resource "kloudfuse_team" "test" {
  name     = "` + name + `"
  ` + members + `
  policies = [kloudfuse_policy.test.name]
}
`
	}
	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: cfg("tf-acc-" + suffix),
				Check:  resource.TestCheckResourceAttr(teamAddr, "policies.#", "1"),
			},
			{
				Config: cfg("tf-acc-renamed-" + suffix),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(teamAddr, "id", "tf-acc-renamed-"+suffix),
					resource.TestCheckResourceAttr(teamAddr, "policies.#", "1"),
				),
			},
			{ResourceName: teamAddr, ImportState: true, ImportStateId: "tf-acc-renamed-" + suffix, ImportStateVerify: true},
		},
	})
}

// UMS deletes a team but not its policy mappings; the provider removes them
// so a later team with the same name doesn't inherit the policies. The policy
// here lives outside this config, so it survives the destroy and nothing else
// would clean the mapping up.
func TestTeamResource_DeleteRemovesMappings(t *testing.T) {
	ums := newFakeUMS(t)
	ums.setPolicy(client.Policy{Name: "shared", Scope: &client.PolicyScope{Type: "all",
		Filters: []client.PolicyFilter{{Key: "kf_stream", Op: "=~", Value: "logs"}}}})
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		CheckDestroy: func(*terraform.State) error {
			if _, ok := ums.policy("shared"); !ok {
				return fmt.Errorf("test setup: shared policy should survive")
			}
			if m := ums.mappingsFor("temp"); len(m) != 0 {
				return fmt.Errorf("policy mappings left behind after team destroy: %v", m)
			}
			return nil
		},
		Steps: []resource.TestStep{{
			Config: providerConfig(ums.URL()) + `
resource "kloudfuse_team" "test" {
  name     = "temp"
  policies = ["shared"]
}
`,
			Check: expectStrings("mappings", func() []string { return ums.mappingsFor("temp") }, "shared"),
		}},
	})
}

func TestTeamResource_DuplicateMembersIgnoringCase(t *testing.T) {
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config: providerConfig("https://kfuse.example.com") + `
resource "kloudfuse_team" "test" {
  name    = "t"
  members = ["alice@example.com", "Alice@Example.com"]
}
`,
			PlanOnly:    true,
			ExpectError: regexp.MustCompile(`(?s)Duplicate member.*not case-sensitive`),
		}},
	})
}

func renameCfg(url, name string) string {
	return providerConfig(url) + `
resource "kloudfuse_team" "test" {
  name     = "` + name + `"
  policies = ["shared"]
}
`
}

func newFakeWithSharedPolicy(t *testing.T) *fakeUMS {
	ums := newFakeUMS(t)
	ums.setPolicy(client.Policy{Name: "shared", Scope: &client.PolicyScope{Type: "all",
		Filters: []client.PolicyFilter{{Key: "kf_stream", Op: "=~", Value: "logs"}}}})
	return ums
}

// The rename takes effect but its response is lost; the client's retried PUT
// hits the old name with 404. The provider checks both names, sees the rename
// happened, and finishes moving the policies.
func TestTeamResource_RenameResponseLost(t *testing.T) {
	ums := newFakeWithSharedPolicy(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: renameCfg(ums.URL(), "before")},
			{
				PreConfig: func() { ums.set(func(f *fakeUMS) { f.loseRenameResponses = 1 }) },
				Config:    renameCfg(ums.URL(), "after"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(teamAddr, "id", "after"),
					expectStrings("new-name mappings", func() []string { return ums.mappingsFor("after") }, "shared"),
					expectStrings("old-name mappings", func() []string { return ums.mappingsFor("before") }),
				),
			},
		},
	})
}

// Removing the old-name mapping fails after the rename: the error says so,
// but state already names the renamed team (with its policy), so the next
// apply converges instead of losing track of the team.
func TestTeamResource_RenameCheckpointsBeforeCleanup(t *testing.T) {
	ums := newFakeWithSharedPolicy(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: renameCfg(ums.URL(), "before")},
			{
				PreConfig:   func() { ums.set(func(f *fakeUMS) { f.failUnassigns = 1 }) },
				Config:      renameCfg(ums.URL(), "after"),
				ExpectError: regexp.MustCompile(`(?s)renamed to "after" and has its policies.*by hand`),
			},
			{
				Config: renameCfg(ums.URL(), "after"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(teamAddr, "id", "after"),
					expectStrings("new-name mappings", func() []string { return ums.mappingsFor("after") }, "shared"),
				),
			},
		},
	})
}

// Renaming onto a name another team uses is refused before anything is
// assigned, so the other team never gains this team's policies.
func TestTeamResource_RenameOntoExistingTeamIsRefused(t *testing.T) {
	ums := newFakeWithSharedPolicy(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: renameCfg(ums.URL(), "mine")},
			{
				PreConfig:   func() { ums.createTeam("taken", "") },
				Config:      renameCfg(ums.URL(), "taken"),
				ExpectError: regexp.MustCompile(`(?s)Team name already in use.*a team named "taken" already exists`),
			},
			{
				Config: renameCfg(ums.URL(), "mine"),
				Check: resource.ComposeAggregateTestCheckFunc(
					expectStrings("taken team mappings", func() []string { return ums.mappingsFor("taken") }),
					expectStrings("original mappings", func() []string { return ums.mappingsFor("mine") }, "shared"),
				),
			},
		},
	})
}

// A rename the server rejects (without applying it) undoes the policy
// assignments made to the new name in advance.
func TestTeamResource_FailedRenameUndoesPreassignment(t *testing.T) {
	ums := newFakeWithSharedPolicy(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: renameCfg(ums.URL(), "mine")},
			{
				PreConfig:   func() { ums.set(func(f *fakeUMS) { f.failRenames = 1 }) },
				Config:      renameCfg(ums.URL(), "elsewhere"),
				ExpectError: regexp.MustCompile(`Failed to rename team`),
			},
			{
				Config: renameCfg(ums.URL(), "mine"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(teamAddr, "id", "mine"),
					expectStrings("unused-name mappings", func() []string { return ums.mappingsFor("elsewhere") }),
					expectStrings("original mappings", func() []string { return ums.mappingsFor("mine") }, "shared"),
				),
			},
		},
	})
}

// Mappings left under the destination name by a deleted team (UMS keeps
// them) don't become live on rename: the renamed team ends up with exactly
// its own policies, even with policies unmanaged.
func TestTeamResource_RenameClearsDestinationLeftovers(t *testing.T) {
	ums := newFakeWithSharedPolicy(t)
	ums.setPolicy(client.Policy{Name: "admin-ish", Scope: &client.PolicyScope{Type: "all",
		Filters: []client.PolicyFilter{{Key: "kf_stream", Op: "=~", Value: "logs|metrics"}}}})
	cfg := func(name string) string {
		return providerConfig(ums.URL()) + `
resource "kloudfuse_team" "test" {
  name = "` + name + `"
}
`
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg("before")},
			{
				PreConfig: func() {
					ums.addMapping("shared", "before")   // the team's own (unmanaged) policy
					ums.addMapping("admin-ish", "after") // leftover from a deleted team "after"
				},
				Config: cfg("after"),
				Check: resource.ComposeAggregateTestCheckFunc(
					expectStrings("renamed team mappings", func() []string { return ums.mappingsFor("after") }, "shared"),
					expectStrings("old-name mappings", func() []string { return ums.mappingsFor("before") }),
				),
			},
		},
	})
}

// The rename takes effect, its response is lost, and checking the names then
// fails too: the outcome is unknown, so nothing is undone and the pending name
// is remembered. The next refresh finds the team under its new name instead of
// dropping it from state.
func TestTeamResource_UnconfirmedRenameRecoversOnRefresh(t *testing.T) {
	ums := newFakeWithSharedPolicy(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: renameCfg(ums.URL(), "before")},
			{
				PreConfig: func() {
					ums.set(func(f *fakeUMS) { f.loseRenameResponses, f.failTeamGetsAfterRenameError = 1, 1 })
				},
				Config:      renameCfg(ums.URL(), "after"),
				ExpectError: regexp.MustCompile(`(?s)Couldn't confirm the team rename.*Run apply again`),
			},
			{
				Config: renameCfg(ums.URL(), "after"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(teamAddr, "id", "after"),
					expectStrings("renamed team mappings", func() []string { return ums.mappingsFor("after") }, "shared"),
					// The copy kept under the losing name during the unclear
					// rename is cleaned up by this apply.
					expectStrings("old-name mappings", func() []string { return ums.mappingsFor("before") }),
					func(*terraform.State) error {
						if !ums.hasTeam("after") || ums.hasTeam("before") {
							return fmt.Errorf("unexpected teams")
						}
						return nil
					},
				),
			},
		},
	})
}

// The rename did NOT happen, and confirming that failed too: the next apply
// finds the team under its old name, clears the copy left on the unused new
// name, and then renames properly.
func TestTeamResource_UnconfirmedRenameThatDidNotHappen(t *testing.T) {
	ums := newFakeWithSharedPolicy(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: renameCfg(ums.URL(), "before")},
			{
				PreConfig: func() {
					ums.set(func(f *fakeUMS) { f.failRenames, f.failTeamGetsAfterRenameError = 1, 1 })
				},
				Config:      renameCfg(ums.URL(), "after"),
				ExpectError: regexp.MustCompile(`Couldn't confirm the team rename`),
			},
			{
				Config: renameCfg(ums.URL(), "after"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(teamAddr, "id", "after"),
					expectStrings("renamed team mappings", func() []string { return ums.mappingsFor("after") }, "shared"),
					expectStrings("old-name mappings", func() []string { return ums.mappingsFor("before") }),
				),
			},
		},
	})
}

// Going back to the old name after an unconfirmed rename that didn't happen
// still cleans the copy left on the never-used new name.
func TestTeamResource_UnconfirmedRenameAbandoned(t *testing.T) {
	ums := newFakeWithSharedPolicy(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: renameCfg(ums.URL(), "before")},
			{
				PreConfig: func() {
					ums.set(func(f *fakeUMS) { f.failRenames, f.failTeamGetsAfterRenameError = 1, 1 })
				},
				Config:      renameCfg(ums.URL(), "after"),
				ExpectError: regexp.MustCompile(`Couldn't confirm the team rename`),
			},
			{
				Config: renameCfg(ums.URL(), "before"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(teamAddr, "id", "before"),
					expectStrings("unused-name mappings", func() []string { return ums.mappingsFor("after") }),
					expectStrings("team mappings", func() []string { return ums.mappingsFor("before") }, "shared"),
				),
			},
		},
	})
}

// Another apply claims the destination name between the first check and the
// rename: the re-check catches it, nothing is renamed, and the other team
// doesn't keep this team's policies.
func TestTeamResource_NameClaimedDuringRename(t *testing.T) {
	ums := newFakeWithSharedPolicy(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: renameCfg(ums.URL(), "mine")},
			{
				PreConfig:   func() { ums.set(func(f *fakeUMS) { f.claimAfterFirstGet = "contested" }) },
				Config:      renameCfg(ums.URL(), "contested"),
				ExpectError: regexp.MustCompile(`Team name taken during rename`),
			},
			{
				Config: renameCfg(ums.URL(), "mine"),
				Check: resource.ComposeAggregateTestCheckFunc(
					expectStrings("other team's mappings", func() []string { return ums.mappingsFor("contested") }),
					expectStrings("team mappings", func() []string { return ums.mappingsFor("mine") }, "shared"),
				),
			},
		},
	})
}

// Destroying the team after an unconfirmed rename (instead of retrying the
// apply) also clears the copy left on the losing name.
func TestTeamResource_DestroyAfterUnconfirmedRename(t *testing.T) {
	ums := newFakeWithSharedPolicy(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: renameCfg(ums.URL(), "before")},
			{
				PreConfig: func() {
					ums.set(func(f *fakeUMS) { f.loseRenameResponses, f.failTeamGetsAfterRenameError = 1, 1 })
				},
				Config:      renameCfg(ums.URL(), "after"),
				ExpectError: regexp.MustCompile(`Couldn't confirm the team rename`),
			},
			{
				Config: providerConfig(ums.URL()), // team removed from config: destroy
				Check: resource.ComposeAggregateTestCheckFunc(
					func(*terraform.State) error {
						if ums.hasTeam("after") || ums.hasTeam("before") {
							return fmt.Errorf("team not destroyed")
						}
						return nil
					},
					expectStrings("losing-name mappings", func() []string { return ums.mappingsFor("before") }),
					expectStrings("team-name mappings", func() []string { return ums.mappingsFor("after") }),
				),
			},
		},
	})
}

func TestTeamResource_DotSegmentMember(t *testing.T) {
	for _, m := range []string{".", ".."} {
		t.Run(m, func(t *testing.T) {
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: testProtoV6ProviderFactories,
				Steps: []resource.TestStep{{
					Config: providerConfig("https://kfuse.example.com") + `
resource "kloudfuse_team" "test" {
  name    = "t"
  members = ["` + m + `"]
}
`,
					PlanOnly:    true,
					ExpectError: regexp.MustCompile(`none of`),
				}},
			})
		})
	}
}

// Members and policies left out of config are planned from state. If the
// server changes them between plan and apply (SSO sync adds a member), the
// apply keeps the planned value instead of failing with "inconsistent result
// after apply", and the next refresh picks up the change.
func TestTeamResource_UnmanagedChangedDuringApply(t *testing.T) {
	ums := newFakeUMS(t)
	ums.addUser("sso-user@example.com")
	ums.setPolicy(client.Policy{Name: "ui-policy", Scope: &client.PolicyScope{Type: "all",
		Filters: []client.PolicyFilter{{Key: "kf_stream", Op: "=~", Value: "logs"}}}})
	cfg := func(email string) string {
		return providerConfig(ums.URL()) + `
resource "kloudfuse_team" "test" {
  name  = "sso-team"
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
					ums.set(func(f *fakeUMS) {
						f.afterTeamPut = func(f *fakeUMS) {
							f.teams["sso-team"].members["sso-user@example.com"] = client.TeamMember{
								Email: "sso-user@example.com", Login: "sso-user@example.com", Role: client.TeamRoleMember}
							f.mappings[mappingKey{"ui-policy", client.EntityTypeTeam, "sso-team"}] = true
						}
					})
				},
				Config: cfg("b@example.com"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(teamAddr, "email", "b@example.com"),
					resource.TestCheckResourceAttr(teamAddr, "members.#", "0"),
					resource.TestCheckResourceAttr(teamAddr, "policies.#", "0"),
				),
			},
			{
				Config: cfg("b@example.com"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(teamAddr, "members.#", "1"),
					resource.TestCheckResourceAttr(teamAddr, "policies.#", "1"),
					expectStrings("members untouched", func() []string { return ums.teamMembers("sso-team") }, "sso-user@example.com"),
				),
			},
		},
	})
}

// UMS answers 404 on GET /groups/{name} when Grafana is unreachable. A
// refresh during such a blip must fail, not drop the team from state (which
// would make the next apply hit "Team already exists").
func TestTeamResource_LookupBlipDoesNotDropTeam(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := providerConfig(ums.URL()) + `
resource "kloudfuse_team" "test" {
  name = "ops"
}
`
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg},
			{
				PreConfig:   func() { ums.set(func(f *fakeUMS) { f.failTeamGets = 1 }) },
				Config:      cfg,
				ExpectError: regexp.MustCompile(`confirming that with the team list failed`),
			},
			{Config: cfg, Check: resource.TestCheckResourceAttr(teamAddr, "id", "ops")},
		},
	})
}
