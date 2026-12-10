package provider

import (
	"fmt"

	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

const (
	qpAddr = "kloudfuse_query_priority.test"
	cdAddr = "kloudfuse_query_class_defaults.test"
)

func teamQPConfig(url, slots string) string {
	return providerConfig(url) + `
resource "kloudfuse_team" "t" {
  name = "payments"
}

resource "kloudfuse_query_priority" "test" {
  entity_type = "team"
  entity_name = kloudfuse_team.t.name
  slots = [` + slots + `]
}
`
}

func TestQueryPriorityResource_Lifecycle(t *testing.T) {
	ums := newFakeUMS(t)
	rows := func() []string { return ums.qpRows(client.EntityTypeTeam, "payments") }
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		CheckDestroy: func(*terraform.State) error {
			if r := rows(); len(r) != 0 {
				return fmt.Errorf("rows left after destroy: %v", r)
			}
			if ums.markers[client.ManagedTypeQueryPriority+"/group:payments"] {
				return fmt.Errorf("query_priority marker left after destroy")
			}
			return nil
		},
		Steps: []resource.TestStep{
			{
				Config: teamQPConfig(ums.URL(), `
    { class = "interactive", stream = "*", priority = "high", timeout_ms = 60000 },
    { class = "interactive", stream = "logs", priority = "medium" },
    { class = "machine", stream = "metrics", priority = "low", timeout_ms = 30000 },`),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(qpAddr, "id", "team/payments"),
					resource.TestCheckResourceAttr(qpAddr, "slots.#", "3"),
					// The rows lock by their own key.
					resource.TestCheckResourceAttr(qpAddr, "managed", "true"),
					func(*terraform.State) error {
						if !ums.markers[client.ManagedTypeQueryPriority+"/group:payments"] {
							return fmt.Errorf("query_priority marker not set: %v", ums.markers)
						}
						return nil
					},
					expectStrings("rows", rows,
						"interactive/*=high,60000", "interactive/logs=medium,-", "machine/metrics=low,30000"),
				),
			},
			{
				// logs: priority removed, timeout added (needs delete+rewrite,
				// since a merge PUT can't clear a field); machine row dropped;
				// "*" unchanged.
				Config: teamQPConfig(ums.URL(), `
    { class = "interactive", stream = "*", priority = "high", timeout_ms = 60000 },
    { class = "interactive", stream = "logs", timeout_ms = 90000 },`),
				Check: expectStrings("rows", rows, "interactive/*=high,60000", "interactive/logs=-,90000"),
			},
			{ResourceName: qpAddr, ImportState: true, ImportStateId: "team/payments", ImportStateVerify: true},
		},
	})
	if ums.writesWithoutHeader != 0 {
		t.Errorf("%d writes were sent without %s", ums.writesWithoutHeader, client.HeaderManagedBy)
	}
}

// Clearing a field deletes the row and writes it again (a merge PUT can't
// clear one). The rewrite is retried, so a transient error doesn't leave a
// blocked row deleted.
func TestQueryPriorityResource_ClearFieldRewriteRetried(t *testing.T) {
	ums := newFakeUMS(t)
	rows := func() []string { return ums.qpRows(client.EntityTypeTeam, "payments") }
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: teamQPConfig(ums.URL(), `{ class = "interactive", stream = "*", priority = "blocked", timeout_ms = 1000 },`),
				Check:  expectStrings("rows", rows, "interactive/*=blocked,1000"),
			},
			{
				PreConfig: func() { ums.set(func(f *fakeUMS) { f.dropWritePuts = 1 }) },
				Config:    teamQPConfig(ums.URL(), `{ class = "interactive", stream = "*", priority = "blocked" },`),
				Check:     expectStrings("rows", rows, "interactive/*=blocked,-"),
			},
		},
	})
}

// A row added outside Terraform is drift: the next apply removes it.
func TestQueryPriorityResource_DriftRemoved(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := teamQPConfig(ums.URL(), `{ class = "interactive", stream = "*", priority = "high" },`)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg},
			{
				PreConfig: func() {
					ums.setQPRow(client.EntityTypeTeam, "payments", "machine", "logs", qslot("blocked", 1))
				},
				Config:             cfg,
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
			{
				Config: cfg,
				Check: expectStrings("rows", func() []string { return ums.qpRows(client.EntityTypeTeam, "payments") },
					"interactive/*=high,-"),
			},
		},
	})
}

func TestQueryPriorityResource_ServiceAccount(t *testing.T) {
	ums := newFakeUMS(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config: providerConfig(ums.URL()) + `
resource "kloudfuse_service_account" "ci" {
  name = "ci"
}

resource "kloudfuse_query_priority" "test" {
  entity_type = "service_account"
  entity_name = kloudfuse_service_account.ci.name
  slots = [{ class = "machine", stream = "*", priority = "low", timeout_ms = 300000 }]
}
`,
			Check: expectStrings("rows", func() []string { return ums.qpRows(client.EntityTypeServiceAccount, "ci") },
				"machine/*=low,300000"),
		}},
	})
}

// UMS checks a service account exists with a substring search, so "ci"
// passes when only "aci" exists. The provider checks the exact name.
func TestQueryPriorityResource_ServiceAccountExactName(t *testing.T) {
	ums := newFakeUMS(t)
	ums.addSA("aci")
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config: providerConfig(ums.URL()) + `
resource "kloudfuse_query_priority" "test" {
  entity_type = "service_account"
  entity_name = "ci"
  slots = [{ class = "machine", stream = "*", priority = "low" }]
}
`,
			ExpectError: regexp.MustCompile(`No service account named "ci"`),
		}},
	})
	if r := ums.qpRows(client.EntityTypeServiceAccount, "ci"); len(r) != 0 {
		t.Errorf("rows written for a missing account: %v", r)
	}
}

func TestQueryPriorityResource_Validation(t *testing.T) {
	cases := map[string]struct{ entity, slots, want string }{
		"interactive on SA": {"service_account", `{ class = "interactive", stream = "*", priority = "low" }`, `machine`},
		"empty slot":        {"team", `{ class = "interactive", stream = "*" }`, `sets\s+neither`},
		"duplicate":         {"team", `{ class = "interactive", stream = "*", priority = "low" }, { class = "interactive", stream = "*", priority = "high" }`, `more\s+than\s+once`},
		"bad priority":      {"team", `{ class = "interactive", stream = "*", priority = "urgent" }`, `value must be one of`},
		"scheduled class":   {"team", `{ class = "scheduled", stream = "*", priority = "low" }`, `value must be one of`},
		"no slots":          {"team", ``, `at least 1`},
		"unknown stream":    {"team", `{ class = "interactive", stream = "traces", priority = "low" }`, `value must be one of`},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: testProtoV6ProviderFactories,
				Steps: []resource.TestStep{{
					Config: providerConfig("https://kfuse.example.com") + `
resource "kloudfuse_query_priority" "test" {
  entity_type = "` + tc.entity + `"
  entity_name = "x"
  slots = [` + tc.slots + `]
}
`,
					PlanOnly:    true,
					ExpectError: regexp.MustCompile(tc.want),
				}},
			})
		})
	}
}

// --- class defaults ---

const defaultSlots = `
    { class = "interactive", stream = "*", priority = "medium", timeout_ms = 60000 },
    { class = "machine", stream = "*", priority = "low", timeout_ms = 120000 },
    { class = "scheduled", stream = "*", priority = "low", timeout_ms = 300000 },`

func cdConfig(url, extra string) string {
	return providerConfig(url) + `
resource "kloudfuse_query_class_defaults" "test" {
  slots = [` + defaultSlots + extra + `]
}
`
}

func TestQueryClassDefaultsResource_Lifecycle(t *testing.T) {
	ums := newFakeUMS(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		CheckDestroy: func(*terraform.State) error {
			// Destroy leaves the defaults in place, and unlocks them.
			if r := ums.defaultRows(); len(r) == 0 {
				return fmt.Errorf("defaults removed on destroy")
			}
			if ums.markers[client.ManagedTypeQueryClassDefaults+"/default"] {
				return fmt.Errorf("class defaults marker left after destroy")
			}
			return nil
		},
		Steps: []resource.TestStep{
			{
				// Adopt the seeded defaults and add a per-stream row.
				Config: cdConfig(ums.URL(), `
    { class = "interactive", stream = "metrics", priority = "high", timeout_ms = 120000 },`),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(cdAddr, "id", "class-defaults"),
					resource.TestCheckResourceAttr(cdAddr, "managed", "true"),
					func(*terraform.State) error {
						if !ums.markers[client.ManagedTypeQueryClassDefaults+"/default"] {
							return fmt.Errorf("class defaults marker not set: %v", ums.markers)
						}
						return nil
					},
					expectStrings("defaults", ums.defaultRows,
						"interactive/*=medium,60000", "interactive/metrics=high,120000",
						"machine/*=low,120000", "scheduled/*=low,300000"),
				),
			},
			{
				// Change a wildcard (rewritten in place: it can't be deleted)
				// and drop the per-stream row.
				Config: providerConfig(ums.URL()) + `
resource "kloudfuse_query_class_defaults" "test" {
  slots = [
    { class = "interactive", stream = "*", priority = "high", timeout_ms = 45000 },
    { class = "machine", stream = "*", priority = "low", timeout_ms = 120000 },
    { class = "scheduled", stream = "*", priority = "low", timeout_ms = 300000 },
  ]
}
`,
				Check: expectStrings("defaults", ums.defaultRows,
					"interactive/*=high,45000", "machine/*=low,120000", "scheduled/*=low,300000"),
			},
			{ResourceName: cdAddr, ImportState: true, ImportStateId: "class-defaults", ImportStateVerify: true},
		},
	})
}

func TestQueryClassDefaultsResource_RequiresWildcards(t *testing.T) {
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config: providerConfig("https://kfuse.example.com") + `
resource "kloudfuse_query_class_defaults" "test" {
  slots = [{ class = "interactive", stream = "*", priority = "medium", timeout_ms = 60000 }]
}
`,
			PlanOnly:    true,
			ExpectError: regexp.MustCompile(`(?s)Missing "\*" rows.*machine, scheduled`),
		}},
	})
}

func TestQueryClassDefaultsResource_BothFieldsRequired(t *testing.T) {
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config: providerConfig("https://kfuse.example.com") + `
resource "kloudfuse_query_class_defaults" "test" {
  slots = [{ class = "interactive", stream = "*", priority = "medium" }]
}
`,
			PlanOnly:    true,
			ExpectError: regexp.MustCompile(`timeout_ms`),
		}},
	})
}

// TestAccQueryPriority sets per-team rows on a real install, changes them,
// imports, and destroys. Class defaults are read and re-applied unchanged so
// the test doesn't alter cluster behaviour. Needs TF_ACC=1 and an Admin token.
func TestAccQueryPriority(t *testing.T) {
	name := fmt.Sprintf("tf-acc-qp-%d", time.Now().UnixNano())
	cfg := func(timeout string) string {
		return `
resource "kloudfuse_team" "t" {
  name = "` + name + `"
}

resource "kloudfuse_query_priority" "test" {
  entity_type = "team"
  entity_name = kloudfuse_team.t.name
  slots = [
    { class = "interactive", stream = "*", priority = "high", timeout_ms = ` + timeout + ` },
    { class = "machine", stream = "logs", priority = "low" },
  ]
}
`
	}
	resource.Test(t, resource.TestCase{
		PreCheck: func() {
			testAccPreCheck(t)
		},
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg("60000"), Check: resource.TestCheckResourceAttr(qpAddr, "slots.#", "2")},
			{Config: cfg("90000"), Check: resource.TestCheckResourceAttr(qpAddr, "slots.#", "2")},
			{ResourceName: qpAddr, ImportState: true, ImportStateId: "team/" + name, ImportStateVerify: true},
		},
	})
}

// Rows are written, then the read-back fails: the resource is already in
// state (tainted), so the rows stay tracked and the next apply converges
// instead of leaving them orphaned.
func TestQueryPriorityResource_ReadBackFailureKeepsState(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := teamQPConfig(ums.URL(), `{ class = "interactive", stream = "*", priority = "high" },`)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		// The first step fails with only the read error: the state saved
		// before it has no unknown managed value for Terraform to report too.
		ErrorCheck: readBackErrorOnly(`Failed to read query priority after update`),
		CheckDestroy: func(*terraform.State) error {
			if r := ums.qpRows(client.EntityTypeTeam, "payments"); len(r) != 0 {
				return fmt.Errorf("rows orphaned after destroy: %v", r)
			}
			return nil
		},
		Steps: []resource.TestStep{
			{
				// See ErrorCheck.
				PreConfig: func() { ums.set(func(f *fakeUMS) { f.failGetAfterPut = true }) },
				Config:    cfg,
			},
			{
				// Tracked (tainted), so Terraform plans a replace, not a create.
				Config: cfg,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(qpAddr, plancheck.ResourceActionReplace),
				}},
				Check: expectStrings("rows", func() []string { return ums.qpRows(client.EntityTypeTeam, "payments") },
					"interactive/*=high,-"),
			},
		},
	})
}

func TestQueryClassDefaultsResource_ReadBackFailureKeepsState(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := cdConfig(ums.URL(), `
    { class = "interactive", stream = "metrics", priority = "high", timeout_ms = 120000 },`)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		// The first step fails with only the read error: the state saved
		// before it has no unknown managed value for Terraform to report too.
		ErrorCheck: readBackErrorOnly(`Failed to read class defaults after update`),
		Steps: []resource.TestStep{
			{
				// See ErrorCheck.
				PreConfig: func() { ums.set(func(f *fakeUMS) { f.failGetAfterPut = true }) },
				Config:    cfg,
			},
			{
				// Tracked (tainted) despite the failure: Terraform plans a
				// replace, not a create, and the replacement adopts the rows
				// the failed apply wrote, since they match the plan.
				Config: cfg,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(cdAddr, plancheck.ResourceActionReplace),
				}},
				Check: expectStrings("defaults", ums.defaultRows,
					"interactive/*=medium,60000", "interactive/metrics=high,120000", "machine/*=low,120000", "scheduled/*=low,300000"),
			},
		},
	})
}

// The PUT takes effect but its response is lost: the create fails, yet the
// resource was saved before writing, so the next plan replaces it (tracked)
// rather than creating it (orphaned rows).
func TestQueryPriorityResource_LostPutResponseKeepsState(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := teamQPConfig(ums.URL(), `{ class = "interactive", stream = "*", priority = "high" },`)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				PreConfig:   func() { ums.set(func(f *fakeUMS) { f.losePutResponse = true }) },
				Config:      cfg,
				ExpectError: regexp.MustCompile(`Failed to update query priority`),
			},
			{
				Config: cfg,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(qpAddr, plancheck.ResourceActionReplace),
				}},
				Check: expectStrings("rows", func() []string { return ums.qpRows(client.EntityTypeTeam, "payments") },
					"interactive/*=high,-"),
			},
		},
	})
}

func TestQueryClassDefaultsResource_LostPutResponseKeepsState(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := cdConfig(ums.URL(), `
    { class = "interactive", stream = "metrics", priority = "high", timeout_ms = 120000 },`)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				PreConfig:   func() { ums.set(func(f *fakeUMS) { f.losePutResponse = true }) },
				Config:      cfg,
				ExpectError: regexp.MustCompile(`Failed to update class defaults`),
			},
			{
				Config: cfg,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(cdAddr, plancheck.ResourceActionReplace),
				}},
				Check: expectStrings("defaults", ums.defaultRows,
					"interactive/*=medium,60000", "interactive/metrics=high,120000", "machine/*=low,120000", "scheduled/*=low,300000"),
			},
		},
	})
}

// Create refuses an entity that already has rows (set in the UI, say)
// instead of silently overwriting them, and suggests importing.
func TestQueryPriorityResource_CreateExistingSuggestsImport(t *testing.T) {
	ums := newFakeUMS(t)
	ums.createTeam("payments", "")
	ums.setQPRow(client.EntityTypeTeam, "payments", client.QueryClassInteractive, "*", qslot("blocked", 1000))
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config: providerConfig(ums.URL()) + `
resource "kloudfuse_query_priority" "test" {
  entity_type = "team"
  entity_name = "payments"
  slots = [{ class = "interactive", stream = "*", priority = "high" }]
}
`,
			ExpectError: regexp.MustCompile(`(?s)already has query priority rows.*terraform import <address> "team/payments"`),
		}},
	})
	if r := ums.qpRows(client.EntityTypeTeam, "payments"); len(r) != 1 || r[0] != "interactive/*=blocked,1000" {
		t.Errorf("rows = %v, want them untouched", r)
	}
}

// Create refuses class defaults someone has written through the API, unless
// they already match the configuration.
func TestQueryClassDefaultsResource_CreateCustomizedSuggestsImport(t *testing.T) {
	ums := newFakeUMS(t)
	ums.set(func(f *fakeUMS) {
		s := qslot("low", 120000)
		s.UpdatedBy = "admin@example.com" // changed in the UI
		f.classDefaults[client.QueryClassMachine]["*"] = s
	})
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config: providerConfig(ums.URL()) + `
resource "kloudfuse_query_class_defaults" "test" {
  slots = [
    { class = "interactive", stream = "*", priority = "medium", timeout_ms = 180000 },
    { class = "machine", stream = "*", priority = "low", timeout_ms = 90000 },
    { class = "scheduled", stream = "*", priority = "high", timeout_ms = 50000 },
  ]
}
`,
			ExpectError: regexp.MustCompile(`(?s)changed since install.*terraform import <address> "class-defaults"`),
		}, {
			// Matching the customized values adopts them.
			Config: providerConfig(ums.URL()) + `
resource "kloudfuse_query_class_defaults" "test" {
  slots = [
    { class = "interactive", stream = "*", priority = "medium", timeout_ms = 180000 },
    { class = "machine", stream = "*", priority = "low", timeout_ms = 120000 },
    { class = "scheduled", stream = "*", priority = "high", timeout_ms = 50000 },
  ]
}
`,
			Check: resource.TestCheckResourceAttr(cdAddr, "id", "class-defaults"),
		}},
	})
}

// Defaults a Kloudfuse upgrade retuned (written by a migration, so with no
// updated_by) aren't a customization: create takes them over.
func TestQueryClassDefaultsResource_CreateOverRetunedDefaults(t *testing.T) {
	ums := newFakeUMS(t)
	ums.set(func(f *fakeUMS) { f.classDefaults[client.QueryClassMachine]["*"] = qslot("low", 75000) })
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config: providerConfig(ums.URL()) + `
resource "kloudfuse_query_class_defaults" "test" {
  slots = [
    { class = "interactive", stream = "*", priority = "medium", timeout_ms = 180000 },
    { class = "machine", stream = "*", priority = "low", timeout_ms = 90000 },
    { class = "scheduled", stream = "*", priority = "high", timeout_ms = 50000 },
  ]
}
`,
			Check: expectStrings("rows", ums.defaultRows,
				"interactive/*=medium,180000", "machine/*=low,90000", "scheduled/*=high,50000"),
		}},
	})
}

// UMS keys user rows by the email as given but stores user emails
// lowercased, so a mixed-case email is refused (in config and on import).
func TestQueryPriorityResource_UserEmailMustBeLowercase(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := providerConfig(ums.URL()) + `
resource "kloudfuse_query_priority" "test" {
  entity_type = "user"
  entity_name = "Alice@Example.com"
  slots = [{ class = "interactive", stream = "*", priority = "low" }]
}
`
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg, PlanOnly: true, ExpectError: regexp.MustCompile(`(?s)must be lowercase.*"alice@example.com"`)},
			{
				Config:        teamQPConfig(ums.URL(), `{ class = "interactive", stream = "*", priority = "high" },`),
				ResourceName:  qpAddr,
				ImportState:   true,
				ImportStateId: "user/Alice@Example.com",
				ExpectError:   regexp.MustCompile(`Invalid import ID`),
			},
		},
	})
}

// UMS leaves a team's query-priority rows under the old name on rename, so
// a rename is refused while the team has rows set outside Terraform...
func TestTeamRename_RefusedWithQueryPriorityRows(t *testing.T) {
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
			{Config: cfg("payments")},
			{
				PreConfig: func() {
					ums.setQPRow(client.EntityTypeTeam, "payments", client.QueryClassInteractive, "*", qslot("blocked", 1000))
				},
				Config:      cfg("pay"),
				ExpectError: regexp.MustCompile(`(?s)has 1 query priority row.*terraform\s+import\s+kloudfuse_query_priority.<name>\s+team/payments`),
			},
		},
	})
}

// ...but a kloudfuse_query_priority that references the team's name is
// replaced around the rename (Terraform destroys it before renaming the
// team), so its rows end up under the new name only.
func TestTeamRename_WithReferencingQueryPriority(t *testing.T) {
	ums := newFakeUMS(t)
	slots := `{ class = "interactive", stream = "*", priority = "high" },`
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: teamQPConfig(ums.URL(), slots)},
			{
				Config: strings.Replace(teamQPConfig(ums.URL(), slots), `name = "payments"`, `name = "pay"`, 1),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(qpAddr, "id", "team/pay"),
					expectStrings("new-name rows", func() []string { return ums.qpRows(client.EntityTypeTeam, "pay") }, "interactive/*=high,-"),
					expectStrings("old-name rows", func() []string { return ums.qpRows(client.EntityTypeTeam, "payments") }),
				),
			},
		},
	})
}

// Rows removed outside Terraform are drift: refresh keeps the resource (with
// no slots) and doesn't touch the marker, so plan and import never write;
// the next apply writes the rows back in place.
func TestQueryPriorityResource_RowsGoneIsDrift(t *testing.T) {
	ums := newFakeUMS(t)
	key := client.ManagedTypeQueryPriority + "/group:payments"
	slots := `
    { class = "interactive", stream = "*", priority = "high", timeout_ms = 60000 },`
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: teamQPConfig(ums.URL(), slots)},
			{
				PreConfig: func() {
					ums.mu.Lock()
					delete(ums.qp, client.EntityTypeTeam+"|payments")
					ums.detached = nil
					ums.mu.Unlock()
				},
				Config: teamQPConfig(ums.URL(), slots),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(qpAddr, plancheck.ResourceActionUpdate),
				}},
				Check: resource.ComposeAggregateTestCheckFunc(
					expectStrings("rows", func() []string { return ums.qpRows(client.EntityTypeTeam, "payments") },
						"interactive/*=high,60000"),
					func(*terraform.State) error {
						ums.mu.Lock()
						defer ums.mu.Unlock()
						if len(ums.detached) != 0 {
							return fmt.Errorf("marker detached outside destroy: %v", ums.detached)
						}
						if !ums.markers[key] {
							return fmt.Errorf("marker gone")
						}
						return nil
					},
				),
			},
		},
	})
}

// An owner deleted outside Terraform takes its rows with it. The resource
// stays in state (only Delete removes the lock), so apply says what happened
// and how to get out; removing the block then destroys it and the lock.
func TestQueryPriorityResource_OwnerDeletedOutside(t *testing.T) {
	ums := newFakeUMS(t)
	ums.addUser("alice@example.com")
	key := client.ManagedTypeQueryPriority + "/user:alice@example.com"
	cfg := providerConfig(ums.URL()) + `
resource "kloudfuse_query_priority" "test" {
  entity_type = "user"
  entity_name = "alice@example.com"
  slots       = [{ class = "interactive", stream = "*", priority = "high" }]
}
`
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg, Check: expectMarked(ums, client.ManagedTypeQueryPriority, "user:alice@example.com")},
			{
				PreConfig: func() {
					ums.mu.Lock()
					delete(ums.users, "alice@example.com")
					delete(ums.qp, client.EntityTypeUser+"|alice@example.com") // UMS DeleteByEntity
					ums.mu.Unlock()
				},
				Config:      cfg,
				ExpectError: regexp.MustCompile(`(?s)No user named "alice@example.com".*deleted outside Terraform.*remove this\s+kloudfuse_query_priority`),
			},
			{
				Config: providerConfig(ums.URL()),
				Check: func(*terraform.State) error {
					ums.mu.Lock()
					defer ums.mu.Unlock()
					if ums.markers[key] {
						return fmt.Errorf("marker %s left after the resource was removed", key)
					}
					return nil
				},
			},
		},
	})
}

// Create refuses rows or class defaults that already carry the marker:
// another configuration, workspace or provider alias manages them, and
// destroying one owner would remove what the other still manages.
func TestQueryLocks_CreateRefusedWhenAlreadyMarked(t *testing.T) {
	for _, c := range []struct{ name, key, config string }{
		{"query priority", client.ManagedTypeQueryPriority + "/group:payments", ""},
		{"class defaults", client.ManagedTypeQueryClassDefaults + "/default", "defaults"},
	} {
		t.Run(c.name, func(t *testing.T) {
			ums := newFakeUMS(t)
			config := teamQPConfig(ums.URL(), `
    { class = "interactive", stream = "*", priority = "high", timeout_ms = 60000 },`)
			if c.config == "defaults" {
				config = cdConfig(ums.URL(), "")
			}
			ums.mu.Lock()
			ums.markers = map[string]bool{c.key: true}
			ums.mu.Unlock()
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: testProtoV6ProviderFactories,
				Steps: []resource.TestStep{{
					Config:      config,
					ExpectError: regexp.MustCompile(`(?s)already locked as managed by\s+Terraform.*terraform\s+import`),
				}},
			})
		})
	}
}

// A failed detach fails destroy, so the resource stays in state and the next
// destroy retries (the marker would otherwise outlive Terraform's record).
func TestQueryLocks_FailedDetachKeepsResource(t *testing.T) {
	for _, c := range []struct{ name, key, config string }{
		{"query priority", client.ManagedTypeQueryPriority + "/group:payments", ""},
		{"class defaults", client.ManagedTypeQueryClassDefaults + "/default", "defaults"},
	} {
		t.Run(c.name, func(t *testing.T) {
			ums := newFakeUMS(t)
			config := teamQPConfig(ums.URL(), `
    { class = "interactive", stream = "*", priority = "high", timeout_ms = 60000 },`)
			if c.config == "defaults" {
				config = cdConfig(ums.URL(), "")
			}
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: testProtoV6ProviderFactories,
				Steps: []resource.TestStep{
					{Config: config},
					{
						PreConfig:   func() { ums.mu.Lock(); ums.failDetach = c.key; ums.mu.Unlock() },
						Config:      config,
						Destroy:     true,
						ExpectError: regexp.MustCompile(`Run\s+destroy\s+again`),
					},
					{
						// Still in state, so destroy runs again and now succeeds.
						PreConfig: func() { ums.mu.Lock(); ums.failDetach = ""; ums.mu.Unlock() },
						Config:    config,
						Destroy:   true,
						Check: func(*terraform.State) error {
							ums.mu.Lock()
							defer ums.mu.Unlock()
							if ums.markers[c.key] {
								return fmt.Errorf("marker %s left after the retried destroy", c.key)
							}
							return nil
						},
					},
				},
			})
		})
	}
}

// readBackErrorOnly accepts an error that contains msg and not Terraform's
// "Provider returned invalid result object after apply".
func readBackErrorOnly(msg string) resource.ErrorCheckFunc {
	return func(err error) error {
		text := strings.Join(strings.Fields(err.Error()), " ")
		if strings.Contains(text, msg) && !strings.Contains(text, "invalid result object") {
			return nil
		}
		return err
	}
}
