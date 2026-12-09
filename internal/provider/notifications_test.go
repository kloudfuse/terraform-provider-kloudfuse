package provider

import (
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/knownvalue"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
	"github.com/hashicorp/terraform-plugin-testing/tfjsonpath"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

const (
	cpAddr   = "kloudfuse_contact_point.test"
	muteAddr = "kloudfuse_mute_timing.test"
	tmplAddr = "kloudfuse_message_template.test"
)

// routeOf returns the contact point's route in the fake's tree.
func (f *fakeUMS) routeOf(name string) map[string]any {
	var out map[string]any
	f.withNotif(func(n *fakeNotifications) {
		if r, ok := client.ContactPointRoute(n.tree, name); ok {
			out = r
		}
	})
	return out
}

func (f *fakeUMS) integrationsNamed(name string) []client.ContactPointIntegration {
	var out []client.ContactPointIntegration
	f.withNotif(func(n *fakeNotifications) {
		for _, ci := range n.integrations {
			if ci.Name == name {
				out = append(out, *ci)
			}
		}
	})
	return out
}

func muteTimingConfig() string {
	return `
resource "kloudfuse_mute_timing" "test" {
  name = "weekends"
  interval {
    weekdays = ["saturday", "sunday"]
  }
  interval {
    times {
      start = "22:00"
      end   = "24:00"
    }
    location = "America/Los_Angeles"
  }
}
`
}

func TestContactPoint_Lifecycle(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := func(body string) string {
		return providerConfig(ums.URL()) + muteTimingConfig() + `
resource "kloudfuse_contact_point" "test" {
  name = "oncall"
` + body + `
}
`
	}
	two := `
  mute_timings = [kloudfuse_mute_timing.test.name]
  integration {
    type     = "slack"
    settings = jsonencode({ recipient = "#oncall" })
    secure_settings = { url = "https://hooks.slack.test/secret1" }
  }
  integration {
    type     = "email"
    settings = jsonencode({ addresses = "sre@example.com" })
  }
`
	edited := `
  integration {
    type     = "slack"
    settings = jsonencode({ recipient = "#oncall-2" })
    secure_settings = { url = "https://hooks.slack.test/secret2" }
  }
`
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		CheckDestroy: func(*terraform.State) error {
			if len(ums.integrationsNamed("oncall")) != 0 || ums.routeOf("oncall") != nil {
				return fmt.Errorf("contact point or its route not destroyed")
			}
			return nil
		},
		Steps: []resource.TestStep{
			{
				Config: cfg(two),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(cpAddr, "routed", "true"),
					resource.TestCheckResourceAttr(cpAddr, "managed", "true"),
					resource.TestCheckResourceAttr(cpAddr, "integration.#", "2"),
					resource.TestCheckResourceAttrSet(cpAddr, "integration.0.uid"),
					func(*terraform.State) error {
						ints := ums.integrationsNamed("oncall")
						if len(ints) != 2 || ints[0].Type != "slack" || ints[0].Settings["url"] != "https://hooks.slack.test/secret1" {
							return fmt.Errorf("integrations = %+v", ints)
						}
						route := ums.routeOf("oncall")
						if route == nil || !client.RouteMatches(route, "oncall", []string{"weekends"}) {
							return fmt.Errorf("route = %v", route)
						}
						if !ums.isMarked(client.ManagedTypeContactPoint, "oncall") {
							return fmt.Errorf("contact point not locked")
						}
						var missing int
						ums.withNotif(func(n *fakeNotifications) { missing = n.writesWithoutDisableProvenance })
						if missing != 0 {
							return fmt.Errorf("%d provisioning writes without X-Disable-Provenance", missing)
						}
						return nil
					},
				),
			},
			{
				// Grafana adds defaults to settings: not drift.
				PreConfig: func() {
					ums.withNotif(func(n *fakeNotifications) {
						for _, ci := range n.integrations {
							if ci.Name == "oncall" {
								ci.Settings["mentionChannel"] = ""
							}
						}
					})
				},
				Config:   cfg(two),
				PlanOnly: true,
			},
			{
				// Drop the second integration, change settings and the secret,
				// remove the mute timing from the route.
				Config: cfg(edited),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(cpAddr, plancheck.ResourceActionUpdate),
				}},
				Check: func(*terraform.State) error {
					ints := ums.integrationsNamed("oncall")
					if len(ints) != 1 || ints[0].Settings["recipient"] != "#oncall-2" || ints[0].Settings["url"] != "https://hooks.slack.test/secret2" {
						return fmt.Errorf("integrations = %+v", ints)
					}
					if route := ums.routeOf("oncall"); !client.RouteMatches(route, "oncall", nil) {
						return fmt.Errorf("route = %v", route)
					}
					return nil
				},
			},
			{
				ResourceName: cpAddr, ImportState: true, ImportStateId: "oncall", ImportStateVerify: true,
				ImportStateVerifyIgnore: []string{"integration.0.secure_settings", "integration.0.settings"},
			},
		},
	})
}

func TestContactPoint_DriftOnUIChanges(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := providerConfig(ums.URL()) + `
resource "kloudfuse_contact_point" "test" {
  name = "oncall"
  integration {
    type     = "webhook"
    settings = jsonencode({ httpMethod = "POST" })
    secure_settings = { url = "https://hook.test/x" }
  }
}
`
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg},
			{
				// The route vanishes (a racing UI save of another contact
				// point): the plan restores it.
				PreConfig: func() {
					ums.withNotif(func(n *fakeNotifications) { client.RemoveContactPointRoute(n.tree, "oncall") })
				},
				Config: cfg,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(cpAddr, plancheck.ResourceActionUpdate),
				}},
				Check: func(*terraform.State) error {
					if ums.routeOf("oncall") == nil {
						return fmt.Errorf("route not restored")
					}
					return nil
				},
			},
			{
				// A setting changed in the UI shows as drift and is reverted.
				PreConfig: func() {
					ums.withNotif(func(n *fakeNotifications) {
						for _, ci := range n.integrations {
							if ci.Name == "oncall" {
								ci.Settings["httpMethod"] = "PUT"
							}
						}
					})
				},
				Config: cfg,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(cpAddr, plancheck.ResourceActionUpdate),
				}},
				Check: func(*terraform.State) error {
					if got := ums.integrationsNamed("oncall")[0].Settings["httpMethod"]; got != "POST" {
						return fmt.Errorf("httpMethod = %v", got)
					}
					return nil
				},
			},
		},
	})
}

func TestContactPoint_RouteRaceRetried(t *testing.T) {
	ums := newFakeUMS(t)
	ums.withNotif(func(n *fakeNotifications) { n.dropRouteAfterPut = "oncall" })
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config: providerConfig(ums.URL()) + `
resource "kloudfuse_contact_point" "test" {
  name = "oncall"
  integration {
    type = "email"
    settings = jsonencode({ addresses = "a@example.com" })
  }
}
`,
			Check: func(*terraform.State) error {
				var puts int
				ums.withNotif(func(n *fakeNotifications) { puts = n.policyPuts })
				if ums.routeOf("oncall") == nil || puts != 2 {
					return fmt.Errorf("route = %v after %d PUTs", ums.routeOf("oncall"), puts)
				}
				return nil
			},
		}},
	})
}

func seedRule(ums *fakeUMS, uid, title string, labels map[string]any, annotations map[string]any) {
	ums.withNotif(func(n *fakeNotifications) {
		n.rules = append(n.rules, client.AlertRule{
			"uid": uid, "title": title, "labels": labels, "annotations": annotations,
			"folderUID": "f1", "ruleGroup": "g1",
		})
	})
}

func (f *fakeUMS) rule(uid string) client.AlertRule {
	var out client.AlertRule
	f.withNotif(func(n *fakeNotifications) {
		for _, r := range n.rules {
			if r.UID() == uid {
				out = r
			}
		}
	})
	return out
}

func TestContactPoint_RenameRelabelsRules(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := func(name string) string {
		return providerConfig(ums.URL()) + `
resource "kloudfuse_contact_point" "test" {
  name = "` + name + `"
  integration {
    type = "email"
    settings = jsonencode({ addresses = "a@example.com" })
  }
}
`
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: cfg("oncall"),
				Check: func(*terraform.State) error {
					seedRule(ums, "r1", "High CPU", map[string]any{"oncall": "true", "team": "core"},
						map[string]any{"warningContacts": `["oncall","other"]`})
					seedRule(ums, "r2", "Unrelated", map[string]any{"team": "core"}, map[string]any{})
					// r3 is a Terraform-managed alert (kloudfuse_alert); r1 was made in the UI.
					seedRule(ums, "r3", "Managed", map[string]any{"oncall": "true"}, map[string]any{})
					ums.mu.Lock()
					if ums.markers == nil {
						ums.markers = map[string]bool{}
					}
					ums.markers[client.ManagedTypeAlertRule+"/r3"] = true
					ums.mu.Unlock()
					return nil
				},
			},
			{
				Config: cfg("oncall-primary"),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(cpAddr, plancheck.ResourceActionUpdate),
				}},
				Check: func(*terraform.State) error {
					r1 := ums.rule("r1")
					if r1.Labels()["oncall-primary"] != "true" || r1.Labels()["oncall"] != nil || r1.Labels()["team"] != "core" {
						return fmt.Errorf("r1 labels = %v", r1.Labels())
					}
					if got := r1.Annotations()["warningContacts"]; got != `["oncall-primary","other"]` {
						return fmt.Errorf("warningContacts = %v", got)
					}
					// Only the managed rule is written as Terraform: a Terraform
					// write would mark the UI rule managed.
					var headers map[string]string
					ums.withNotif(func(n *fakeNotifications) { headers = n.rulePutManagedBy })
					if h, ok := headers["r1"]; !ok || h != "" {
						return fmt.Errorf("UI rule r1 written with %s = %q (written: %v)", client.HeaderManagedBy, h, ok)
					}
					if headers["r3"] != "terraform" || ums.rule("r3").Labels()["oncall-primary"] != "true" {
						return fmt.Errorf("managed rule r3 written with %s = %q, labels %v", client.HeaderManagedBy, headers["r3"], ums.rule("r3").Labels())
					}
					if ums.routeOf("oncall") != nil || ums.routeOf("oncall-primary") == nil {
						return fmt.Errorf("routes not moved")
					}
					if len(ums.integrationsNamed("oncall")) != 0 || len(ums.integrationsNamed("oncall-primary")) != 1 {
						return fmt.Errorf("integrations not renamed")
					}
					if !ums.isMarked(client.ManagedTypeContactPoint, "oncall-primary") {
						return fmt.Errorf("new name not locked")
					}
					return nil
				},
			},
			{
				// Refused while the rule still selects it.
				Config:      providerConfig(ums.URL()),
				Destroy:     false,
				ExpectError: regexp.MustCompile(`Contact point is still used by alert rules`),
			},
			{
				// Point the rule elsewhere; then destroy works.
				PreConfig: func() {
					ums.withNotif(func(n *fakeNotifications) {
						for _, r := range n.rules {
							delete(r.Labels(), "oncall-primary")
							r.Annotations()["warningContacts"] = `["other"]`
						}
					})
				},
				Config: providerConfig(ums.URL()),
				Check: func(*terraform.State) error {
					if len(ums.integrationsNamed("oncall-primary")) != 0 || ums.routeOf("oncall-primary") != nil {
						return fmt.Errorf("not destroyed")
					}
					return nil
				},
			},
		},
	})
}

// A rename whose routing fails after the integrations were renamed saves
// state under the new name: the next apply is an update that finishes the
// move (relabels the rest, retires the old route), not a create that fails
// on the existing name.
func TestContactPoint_RenameRoutingFailureKeepsNewName(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := func(name string) string {
		return providerConfig(ums.URL()) + `
resource "kloudfuse_contact_point" "test" {
  name = "` + name + `"
  integration {
    type     = "email"
    settings = jsonencode({ addresses = "a@example.com" })
  }
}
`
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: cfg("oncall"),
				Check: func(*terraform.State) error {
					seedRule(ums, "r1", "High CPU", map[string]any{"oncall": "true"}, map[string]any{})
					ums.mu.Lock()
					ums.conflictOnRulePut = "r1"
					ums.mu.Unlock()
					return nil
				},
			},
			{
				Config:      cfg("oncall-primary"),
				ExpectError: regexp.MustCompile(`(?s)Failed to move the contact point's routing.*now tracks it under that name`),
			},
			{
				PreConfig: func() {
					ums.mu.Lock()
					ums.conflictOnRulePut = ""
					ums.mu.Unlock()
				},
				Config: cfg("oncall-primary"),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(cpAddr, plancheck.ResourceActionUpdate),
				}},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(cpAddr, "routed", "true"),
					resource.TestCheckResourceAttr(cpAddr, "managed", "true"),
					func(*terraform.State) error {
						if l := ums.rule("r1").Labels(); l["oncall-primary"] != "true" || l["oncall"] != nil {
							return fmt.Errorf("r1 labels = %v", l)
						}
						if ums.routeOf("oncall") != nil || ums.routeOf("oncall-primary") == nil {
							return fmt.Errorf("routes not moved")
						}
						return nil
					},
				),
			},
			{Config: cfg("oncall-primary"), PlanOnly: true},
			{
				PreConfig: func() { ums.withNotif(func(n *fakeNotifications) { n.rules = nil }) },
				Config:    providerConfig(ums.URL()),
			},
		},
	})
}

// A rule that selects the contact point only through simplified routing
// isn't relabelled (Grafana renames the receiver), so its marker isn't read:
// a failing lookup for it doesn't block the rename. And a rule locked after
// the up-front read is still relabelled, as Terraform.
func TestContactPoint_RenameMarkerLookups(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := func(name string) string {
		return providerConfig(ums.URL()) + `
resource "kloudfuse_contact_point" "test" {
  name = "` + name + `"
  integration { type = "email" }
}
`
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: cfg("oncall"),
				Check: func(*terraform.State) error {
					ums.withNotif(func(n *fakeNotifications) {
						n.rules = append(n.rules, client.AlertRule{
							"uid": "direct", "title": "Direct", "labels": map[string]any{}, "annotations": map[string]any{},
							"notification_settings": map[string]any{"receiver": "oncall"},
						})
					})
					seedRule(ums, "late", "Locked meanwhile", map[string]any{"oncall": "true"}, map[string]any{})
					seedRule(ums, "racing", "Locked during the write", map[string]any{"oncall": "true"}, map[string]any{})
					ums.mu.Lock()
					ums.failMarkerGet = client.ManagedTypeAlertRule + "/direct"
					// Unmanaged at the up-front read, locked by the re-read.
					ums.markAfterGets = map[string]int{client.ManagedTypeAlertRule + "/late": 2}
					// Unmanaged at both reads, locked as its header-less PUT arrives.
					ums.lockOnHeaderlessPut = "racing"
					ums.mu.Unlock()
					return nil
				},
			},
			{
				Config: cfg("pager"),
				Check: func(*terraform.State) error {
					if got := ums.rule("late").Labels()["pager"]; got != "true" {
						return fmt.Errorf("late rule labels = %v", ums.rule("late").Labels())
					}
					var headers map[string]string
					ums.withNotif(func(n *fakeNotifications) { headers = n.rulePutManagedBy })
					if headers["late"] != "terraform" {
						return fmt.Errorf("rule locked meanwhile written with %q, want the Terraform header", headers["late"])
					}
					if _, written := headers["direct"]; written {
						return fmt.Errorf("simplified-routing rule was written")
					}
					// The racing rule: refused header-less (lock 409), then
					// written as Terraform.
					var puts []string
					ums.withNotif(func(n *fakeNotifications) { puts = n.rulePutHeaders })
					var racing []string
					for _, p := range puts {
						if strings.HasPrefix(p, "racing=") {
							racing = append(racing, p)
						}
					}
					if len(racing) != 2 || racing[0] != "racing=" || racing[1] != "racing=terraform" {
						return fmt.Errorf("racing rule PUTs = %v, want a header-less one then a Terraform one", racing)
					}
					if ums.rule("racing").Labels()["pager"] != "true" {
						return fmt.Errorf("racing rule not relabelled")
					}
					return nil
				},
			},
			{
				PreConfig: func() { ums.withNotif(func(n *fakeNotifications) { n.rules = nil }) },
				Config:    providerConfig(ums.URL()),
			},
		},
	})
}

// Any other 409 on a UI rule's relabel is returned, never retried as a
// Terraform write (that would claim the rule).
func TestContactPoint_RenamePlainConflictNotRetried(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := func(name string) string {
		return providerConfig(ums.URL()) + `
resource "kloudfuse_contact_point" "test" {
  name = "` + name + `"
  integration { type = "email" }
}
`
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: cfg("oncall"),
				Check: func(*terraform.State) error {
					seedRule(ums, "ui", "UI rule", map[string]any{"oncall": "true"}, map[string]any{})
					ums.mu.Lock()
					ums.conflictOnRulePut = "ui"
					ums.mu.Unlock()
					return nil
				},
			},
			{Config: cfg("pager"), ExpectError: regexp.MustCompile(`updated\s+concurrently`)},
			{
				PreConfig: func() {
					var puts []string
					ums.withNotif(func(n *fakeNotifications) { puts = n.rulePutHeaders })
					for _, p := range puts {
						if p == "ui=terraform" {
							t.Errorf("UI rule retried as Terraform after a plain 409: %v", puts)
						}
					}
					ums.withNotif(func(n *fakeNotifications) { n.rules = nil })
				},
				Config: providerConfig(ums.URL()),
			},
		},
	})
}

func TestContactPoint_RenameConflictRefused(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := func(name string) string {
		return providerConfig(ums.URL()) + `
resource "kloudfuse_contact_point" "test" {
  name = "` + name + `"
  integration {
    type = "email"
    settings = jsonencode({ addresses = "a@example.com" })
  }
}
`
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: cfg("oncall"),
				Check: func(*terraform.State) error {
					seedRule(ums, "r1", "High CPU", map[string]any{"oncall": "true", "pager": "sev1"}, map[string]any{})
					return nil
				},
			},
			{Config: cfg("pager"), ExpectError: regexp.MustCompile(`Rename would overwrite alert rule labels`)},
			{
				PreConfig: func() {
					ums.withNotif(func(n *fakeNotifications) { delete(n.rules[0].Labels(), "oncall") })
				},
				Config: providerConfig(ums.URL()),
			},
		},
	})
}

func TestContactPoint_ImportKeepsSecrets(t *testing.T) {
	ums := newFakeUMS(t)
	ums.withNotif(func(n *fakeNotifications) {
		n.integrations = append(n.integrations, &client.ContactPointIntegration{
			UID: "ui-made", Name: "ui-slack", Type: "slack",
			Settings: map[string]any{"recipient": "#a", "url": "https://hooks.slack.test/kept"},
		})
		client.UpsertContactPointRoute(n.tree, "ui-slack", nil)
	})
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				// Adopt it, with no secret in the configuration and a changed
				// recipient: the stored webhook URL must survive the update.
				Config: providerConfig(ums.URL()) + `
import {
  to = kloudfuse_contact_point.test
  id = "ui-slack"
}
resource "kloudfuse_contact_point" "test" {
  name = "ui-slack"
  integration {
    type     = "slack"
    settings = jsonencode({ recipient = "#b" })
  }
}
`,
				Check: func(*terraform.State) error {
					ints := ums.integrationsNamed("ui-slack")
					if len(ints) != 1 || ints[0].UID != "ui-made" || ints[0].Settings["url"] != "https://hooks.slack.test/kept" ||
						ints[0].Settings["recipient"] != "#b" {
						return fmt.Errorf("integrations = %+v", ints)
					}
					return nil
				},
			},
		},
	})
}

// Objects provisioned through the API (provenance "api") and then imported
// can be updated and destroyed: Grafana refuses to move them to provenance
// none, so those writes go without X-Disable-Provenance and keep "api".
func TestNotifications_ImportedAPIProvenance(t *testing.T) {
	ums := newFakeUMS(t)
	ums.withNotif(func(n *fakeNotifications) {
		n.integrations = append(n.integrations, &client.ContactPointIntegration{
			UID: "api-made", Name: "api-hook", Type: "webhook", Provenance: "api",
			Settings: map[string]any{"httpMethod": "POST", "password": "kept"},
		})
		client.UpsertContactPointRoute(n.tree, "api-hook", nil)
		n.muteTimings["api-mute"] = client.MuteTiming{Name: "api-mute", Provenance: "api",
			TimeIntervals: []client.TimeInterval{{Weekdays: []string{"monday"}}}}
	})
	cfg := func(method, day string) string {
		return providerConfig(ums.URL()) + `
import {
  to = kloudfuse_contact_point.test
  id = "api-hook"
}
import {
  to = kloudfuse_mute_timing.test
  id = "api-mute"
}
resource "kloudfuse_contact_point" "test" {
  name = "api-hook"
  integration {
    type     = "webhook"
    settings = jsonencode({ httpMethod = "` + method + `" })
  }
}
resource "kloudfuse_mute_timing" "test" {
  name = "api-mute"
  interval {
    weekdays = ["` + day + `"]
  }
}
`
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		CheckDestroy: func(*terraform.State) error {
			var cps int
			var mt bool
			ums.withNotif(func(n *fakeNotifications) {
				_, mt = n.muteTimings["api-mute"]
				for _, ci := range n.integrations {
					if ci.Name == "api-hook" {
						cps++
					}
				}
			})
			if cps != 0 || mt {
				return fmt.Errorf("left behind: %d integrations, mute timing %v", cps, mt)
			}
			return nil
		},
		Steps: []resource.TestStep{
			{
				Config: cfg("PUT", "tuesday"),
				Check: func(*terraform.State) error {
					ints := ums.integrationsNamed("api-hook")
					var mt client.MuteTiming
					ums.withNotif(func(n *fakeNotifications) { mt = n.muteTimings["api-mute"] })
					if len(ints) != 1 || ints[0].Settings["httpMethod"] != "PUT" || ints[0].Provenance != "api" ||
						ints[0].Settings["password"] != "kept" {
						return fmt.Errorf("integrations = %+v", ints)
					}
					if mt.TimeIntervals[0].Weekdays[0] != "tuesday" || mt.Provenance != "api" {
						return fmt.Errorf("mute timing = %+v", mt)
					}
					return nil
				},
			},
		},
	})
}

// A secret in settings instead of secure_settings is refused at plan time:
// Grafana returns it redacted, so it would never match and would sit in
// state in plain text. A key that is secret for another type isn't.
func TestContactPoint_SecretInSettingsRefused(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := func(typ, settings string) string {
		return providerConfig(ums.URL()) + `
resource "kloudfuse_contact_point" "test" {
  name = "oncall"
  integration {
    type     = "` + typ + `"
    settings = jsonencode(` + settings + `)
  }
}
`
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config:      cfg("slack", `{ recipient = "#a", url = "https://hooks.slack.test/x", token = "t" }`),
				PlanOnly:    true,
				ExpectError: regexp.MustCompile(`token, url: secret for a slack integration[\s\S]*secure_settings`),
			},
			{
				Config:      cfg("PagerDuty", `{ integrationKey = "k" }`),
				PlanOnly:    true,
				ExpectError: regexp.MustCompile(`integrationKey: secret for a PagerDuty integration`),
			},
			// A webhook's url isn't a secret in Grafana: allowed, and no drift.
			{Config: cfg("webhook", `{ url = "https://hooks.test/plain" }`)},
		},
	})
}

// seedIntegrations adds a UI-made contact point with its route.
func seedIntegrations(ums *fakeUMS, name string, ints ...client.ContactPointIntegration) {
	ums.withNotif(func(n *fakeNotifications) {
		for i := range ints {
			ci := ints[i]
			ci.Name = name
			n.integrations = append(n.integrations, &ci)
		}
		client.UpsertContactPointRoute(n.tree, name, nil)
	})
}

// Blocks pair with integrations by uid, then type and settings, never by
// position: removing the first of two same-type integrations whose secrets
// aren't in the configuration deletes that one, and doesn't write the second
// one's settings onto the first (whose stored secret would then go with them).
func TestContactPoint_PairsSameTypeIntegrationsBySettings(t *testing.T) {
	ums := newFakeUMS(t)
	seedIntegrations(ums, "hooks",
		client.ContactPointIntegration{UID: "w1", Type: "webhook", Settings: map[string]any{"url": "https://a.test", "password": "secret-a"}},
		client.ContactPointIntegration{UID: "w2", Type: "webhook", Settings: map[string]any{"url": "https://b.test", "password": "secret-b"}},
	)
	block := func(url string) string {
		return `
  integration {
    type     = "webhook"
    settings = jsonencode({ url = "` + url + `" })
  }`
	}
	cfg := func(blocks ...string) string {
		return providerConfig(ums.URL()) + `
import {
  to = kloudfuse_contact_point.test
  id = "hooks"
}
resource "kloudfuse_contact_point" "test" {
  name = "hooks"` + strings.Join(blocks, "") + `
}
`
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg(block("https://a.test"), block("https://b.test"))},
			{
				Config: cfg(block("https://b.test")),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectKnownValue(cpAddr, tfjsonpath.New("integration").AtSliceIndex(0).AtMapKey("uid"),
						knownvalue.StringExact("w2")),
				}},
				Check: func(*terraform.State) error {
					ints := ums.integrationsNamed("hooks")
					if len(ints) != 1 || ints[0].UID != "w2" || ints[0].Settings["password"] != "secret-b" ||
						ints[0].Settings["url"] != "https://b.test" {
						return fmt.Errorf("integrations = %+v", ints)
					}
					return nil
				},
			},
		},
	})
}

// A configuration listing the integrations in another order than Grafana
// (or an import) does updates them in place: nothing is deleted and
// recreated, and secrets not in the configuration survive.
func TestContactPoint_ReorderedBlocksUpdateInPlace(t *testing.T) {
	ums := newFakeUMS(t)
	seedIntegrations(ums, "team",
		client.ContactPointIntegration{UID: "e1", Type: "email", Settings: map[string]any{"addresses": "a@example.com"}},
		client.ContactPointIntegration{UID: "s1", Type: "slack", Settings: map[string]any{"recipient": "#a", "url": "https://hooks.slack.test/kept"}},
	)
	cfg := providerConfig(ums.URL()) + `
import {
  to = kloudfuse_contact_point.test
  id = "team"
}
resource "kloudfuse_contact_point" "test" {
  name = "team"
  integration {
    type     = "slack"
    settings = jsonencode({ recipient = "#a" })
  }
  integration {
    type     = "email"
    settings = jsonencode({ addresses = "a@example.com" })
  }
}
`
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: cfg,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectKnownValue(cpAddr, tfjsonpath.New("integration").AtSliceIndex(0).AtMapKey("uid"),
						knownvalue.StringExact("s1")),
					plancheck.ExpectKnownValue(cpAddr, tfjsonpath.New("integration").AtSliceIndex(1).AtMapKey("uid"),
						knownvalue.StringExact("e1")),
				}},
				Check: func(*terraform.State) error {
					ints := ums.integrationsNamed("team")
					got := map[string]client.ContactPointIntegration{}
					for _, ci := range ints {
						got[ci.UID] = ci
					}
					if len(ints) != 2 || got["s1"].Settings["url"] != "https://hooks.slack.test/kept" || got["e1"].Type != "email" {
						return fmt.Errorf("integrations = %+v", ints)
					}
					return nil
				},
			},
			{Config: cfg, PlanOnly: true},
		},
	})
}

// uid in the configuration ties a block to one integration, even when type
// and settings can't tell two apart; a uid of another type is refused.
func TestContactPoint_ConfiguredUID(t *testing.T) {
	ums := newFakeUMS(t)
	seedIntegrations(ums, "hooks",
		client.ContactPointIntegration{UID: "w1", Type: "webhook", Settings: map[string]any{"password": "secret-a"}},
		client.ContactPointIntegration{UID: "w2", Type: "webhook", Settings: map[string]any{"password": "secret-b"}},
	)
	cfg := func(uid, typ string) string {
		return providerConfig(ums.URL()) + `
import {
  to = kloudfuse_contact_point.test
  id = "hooks"
}
resource "kloudfuse_contact_point" "test" {
  name = "hooks"
  integration {
    uid  = "` + uid + `"
    type = "` + typ + `"
  }
}
`
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config:      cfg("w2", "email"),
				ExpectError: regexp.MustCompile(`Integration type can't change`),
			},
			{
				Config: cfg("w2", "webhook"),
				Check: func(*terraform.State) error {
					ints := ums.integrationsNamed("hooks")
					if len(ints) != 1 || ints[0].UID != "w2" || ints[0].Settings["password"] != "secret-b" {
						return fmt.Errorf("integrations = %+v", ints)
					}
					return nil
				},
			},
		},
	})
}

// An import lists integrations by type, then uid; a configuration in
// another order (here two webhooks whose random uids sort the other way, and
// whose secrets aren't in the configuration) pairs each block with its own
// integration: the apply updates both in place, no secret moves, and the
// next plan is empty.
func TestContactPoint_ImportOrderDiffersFromConfig(t *testing.T) {
	ums := newFakeUMS(t)
	seedIntegrations(ums, "hooks",
		client.ContactPointIntegration{UID: "zz9", Type: "webhook", Settings: map[string]any{"url": "https://first.test", "password": "secret-first"}},
		client.ContactPointIntegration{UID: "aa1", Type: "webhook", Settings: map[string]any{"url": "https://second.test", "password": "secret-second"}},
		client.ContactPointIntegration{UID: "mm5", Type: "email", Settings: map[string]any{"addresses": "a@example.com"}},
	)
	cfg := providerConfig(ums.URL()) + `
import {
  to = kloudfuse_contact_point.test
  id = "hooks"
}
resource "kloudfuse_contact_point" "test" {
  name = "hooks"
  integration {
    type     = "webhook"
    settings = jsonencode({ url = "https://first.test" })
  }
  integration {
    type     = "webhook"
    settings = jsonencode({ url = "https://second.test" })
  }
  integration {
    type     = "email"
    settings = jsonencode({ addresses = "a@example.com" })
  }
}
`
	uidAt := func(i int, want string) plancheck.PlanCheck {
		return plancheck.ExpectKnownValue(cpAddr, tfjsonpath.New("integration").AtSliceIndex(i).AtMapKey("uid"),
			knownvalue.StringExact(want))
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: cfg,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(cpAddr, plancheck.ResourceActionUpdate),
					uidAt(0, "zz9"), uidAt(1, "aa1"), uidAt(2, "mm5"),
				}},
				Check: func(*terraform.State) error {
					got := map[string]client.ContactPointIntegration{}
					for _, ci := range ums.integrationsNamed("hooks") {
						got[ci.UID] = ci
					}
					if len(got) != 3 || got["zz9"].Settings["password"] != "secret-first" || got["zz9"].Settings["url"] != "https://first.test" ||
						got["aa1"].Settings["password"] != "secret-second" || got["aa1"].Settings["url"] != "https://second.test" {
						return fmt.Errorf("integrations = %+v", got)
					}
					return nil
				},
			},
			{Config: cfg, PlanOnly: true},
		},
	})
}

func TestContactPoint_ExistingNameRefused(t *testing.T) {
	ums := newFakeUMS(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config: providerConfig(ums.URL()) + `
resource "kloudfuse_contact_point" "test" {
  name = "default-email"
  integration { type = "email" }
}
`,
			ExpectError: regexp.MustCompile(`(?s)Contact point already exists.*terraform import`),
		}},
	})
}

func TestContactPointDataSource(t *testing.T) {
	ums := newFakeUMS(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: providerConfig(ums.URL()) + `
data "kloudfuse_contact_point" "d" {
  name = "default-email"
}
`,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("data.kloudfuse_contact_point.d", "integrations.0.type", "email"),
					resource.TestCheckResourceAttr("data.kloudfuse_contact_point.d", "routed", "false"),
				),
			},
			{
				Config: providerConfig(ums.URL()) + `
data "kloudfuse_contact_point" "d" {
  name = "nope"
}
`,
				ExpectError: regexp.MustCompile(`Contact point not found`),
			},
		},
	})
}

func TestMuteTiming_Lifecycle(t *testing.T) {
	ums := newFakeUMS(t)
	edited := `
resource "kloudfuse_mute_timing" "test" {
  name = "weekends"
  interval {
    weekdays = ["saturday", "sunday"]
    months   = ["1:3"]
  }
}
`
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		CheckDestroy: func(*terraform.State) error {
			var left bool
			ums.withNotif(func(n *fakeNotifications) { _, left = n.muteTimings["weekends"] })
			if left {
				return fmt.Errorf("mute timing not destroyed")
			}
			return nil
		},
		Steps: []resource.TestStep{
			{
				Config: providerConfig(ums.URL()) + muteTimingConfig(),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(muteAddr, "interval.#", "2"),
					resource.TestCheckResourceAttr(muteAddr, "interval.1.times.0.end", "24:00"),
					resource.TestCheckResourceAttr(muteAddr, "managed", "true"),
				),
			},
			{
				Config: providerConfig(ums.URL()) + edited,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(muteAddr, plancheck.ResourceActionUpdate),
				}},
				Check: func(*terraform.State) error {
					var mt client.MuteTiming
					ums.withNotif(func(n *fakeNotifications) { mt = n.muteTimings["weekends"] })
					if len(mt.TimeIntervals) != 1 || len(mt.TimeIntervals[0].Weekdays) != 2 {
						return fmt.Errorf("mute timing = %+v", mt)
					}
					return nil
				},
			},
			{ResourceName: muteAddr, ImportState: true, ImportStateId: "weekends", ImportStateVerify: true},
			{
				// A UI contact point uses it; destroy takes it off that route.
				PreConfig: func() {
					ums.withNotif(func(n *fakeNotifications) {
						client.UpsertContactPointRoute(n.tree, "default-email", []string{"weekends"})
					})
				},
				Config: providerConfig(ums.URL()),
				Check: func(*terraform.State) error {
					if route := ums.routeOf("default-email"); route == nil || len(client.RouteMuteTimings(route)) != 0 {
						return fmt.Errorf("route = %v", route)
					}
					return nil
				},
			},
		},
	})
}

// Grafana returns ranges in Alertmanager's text form ("Monday:Monday" ->
// "monday", "january:march" -> "1:3", "01" -> "1"); written the other way in
// the configuration, they must not show as drift.
func TestMuteTiming_CanonicalFormsNoDrift(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := providerConfig(ums.URL()) + `
resource "kloudfuse_mute_timing" "test" {
  name = "quarter"
  interval {
    weekdays      = ["Monday:Monday", "tuesday:friday"]
    months        = ["january:march", "December", "6:6"]
    days_of_month = ["01:05", "-1"]
    years         = ["2026:2026"]
  }
}
`
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: cfg,
				Check: func(*terraform.State) error {
					var mt client.MuteTiming
					ums.withNotif(func(n *fakeNotifications) { mt = n.muteTimings["quarter"] })
					ti := mt.TimeIntervals[0]
					if strings.Join(ti.Months, ",") != "1:3,12,6" || strings.Join(ti.Weekdays, ",") != "monday,tuesday:friday" {
						return fmt.Errorf("fake didn't store the canonical form: %+v", ti)
					}
					return nil
				},
			},
			{Config: cfg, PlanOnly: true}, // a refresh finds no drift
		},
	})
}

func TestMuteTiming_WeekdayValidation(t *testing.T) {
	ums := newFakeUMS(t)
	for _, c := range []struct{ days, want string }{
		{`["saturday:sunday"]`, `Weekday range runs backwards`},
		{`["funday"]`, `isn't a day of the week`},
		{`["monday:tuesday:wednesday"]`, `use a day or start:end`},
	} {
		resource.UnitTest(t, resource.TestCase{
			ProtoV6ProviderFactories: testProtoV6ProviderFactories,
			Steps: []resource.TestStep{{
				Config: providerConfig(ums.URL()) + `
resource "kloudfuse_mute_timing" "test" {
  name = "x"
  interval {
    weekdays = ` + c.days + `
  }
}
`,
				PlanOnly:    true,
				ExpectError: regexp.MustCompile(c.want),
			}},
		})
	}
}

func TestMessageTemplate_Lifecycle(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := func(name, body string) string {
		return providerConfig(ums.URL()) + `
resource "kloudfuse_message_template" "test" {
  name     = "` + name + `"
  template = <<-EOT
    ` + body + `
  EOT
}
`
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		CheckDestroy: func(*terraform.State) error {
			var n int
			ums.withNotif(func(fn *fakeNotifications) { n = len(fn.templates) })
			if n != 0 {
				return fmt.Errorf("%d templates left", n)
			}
			return nil
		},
		Steps: []resource.TestStep{
			{
				Config: cfg("slack body", `{{ define "slack.body" }}{{ .CommonLabels.alertname }}{{ end }}`),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(tmplAddr, "id", "tmpl-slack-body"),
					resource.TestCheckResourceAttr(tmplAddr, "managed", "true"),
				),
			},
			{
				// Rename in place: Grafana changes the uid.
				Config: cfg("slack text", `{{ define "slack.body" }}{{ .Status }}{{ end }}`),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(tmplAddr, plancheck.ResourceActionUpdate),
				}},
				Check: resource.TestCheckResourceAttr(tmplAddr, "id", "tmpl-slack-text"),
			},
			{
				// No diff when the content is unchanged.
				Config:   cfg("slack text", `{{ define "slack.body" }}{{ .Status }}{{ end }}`),
				PlanOnly: true,
			},
			{
				ResourceName: tmplAddr, ImportState: true, ImportStateId: "slack text",
				ImportStateVerify: true, ImportStateVerifyIdentifierAttribute: "name",
			},
		},
	})
}

func TestContactPoint_LostPolicyResponseNotRetried(t *testing.T) {
	ums := newFakeUMS(t)
	ums.withNotif(func(n *fakeNotifications) { n.losePolicyPutResponse = true })
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config: providerConfig(ums.URL()) + `
resource "kloudfuse_contact_point" "test" {
  name = "oncall"
  integration { type = "email" }
}
`,
			Check: func(*terraform.State) error {
				var puts int
				ums.withNotif(func(n *fakeNotifications) { puts = n.policyPuts })
				// The write landed; the provider re-read instead of re-sending.
				if puts != 1 || ums.routeOf("oncall") == nil {
					return fmt.Errorf("%d policy PUTs, route %v", puts, ums.routeOf("oncall"))
				}
				return nil
			},
		}},
	})
}

func TestContactPoint_TypeChangeRecreatesIntegration(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := func(typ string) string {
		return providerConfig(ums.URL()) + `
resource "kloudfuse_contact_point" "test" {
  name = "oncall"
  integration {
    type     = "` + typ + `"
    settings = jsonencode({ x = "1" })
  }
}
`
	}
	var firstUID string
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: cfg("slack"),
				Check: func(*terraform.State) error {
					// A secret set outside Terraform (e.g. imported).
					ums.withNotif(func(n *fakeNotifications) {
						for _, ci := range n.integrations {
							if ci.Name == "oncall" {
								ci.Settings["url"] = "https://hooks.slack.test/private"
								firstUID = ci.UID
							}
						}
					})
					return nil
				},
			},
			{
				Config: cfg("webhook"),
				Check: func(*terraform.State) error {
					ints := ums.integrationsNamed("oncall")
					if len(ints) != 1 || ints[0].UID == firstUID || ints[0].Type != "webhook" {
						return fmt.Errorf("integrations = %+v", ints)
					}
					if _, leaked := ints[0].Settings["url"]; leaked {
						return fmt.Errorf("the slack webhook URL was carried over to the new integration: %v", ints[0].Settings)
					}
					return nil
				},
			},
		},
	})
}

func TestContactPoint_FailedRenameRolledBack(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := func(name string) string {
		return providerConfig(ums.URL()) + `
resource "kloudfuse_contact_point" "test" {
  name = "` + name + `"
  integration { type = "email" }
  integration { type = "webhook" }
}
`
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg("oncall")},
			{
				// The second integration's rename fails: the first is put back.
				PreConfig: func() {
					ums.withNotif(func(n *fakeNotifications) { n.failContactPointPutsAfter = n.contactPointPuts + 1 })
				},
				Config:      cfg("pager"),
				ExpectError: regexp.MustCompile(`(?s)rename was undone`),
				Check:       nil,
			},
			{
				PreConfig: func() {
					if got := len(ums.integrationsNamed("oncall")); got != 2 {
						t.Errorf("%d integrations under the old name after the rollback, want 2", got)
					}
					if got := len(ums.integrationsNamed("pager")); got != 0 {
						t.Errorf("%d integrations under the new name after the rollback, want 0", got)
					}
				},
				Config: cfg("pager"),
				Check: func(*terraform.State) error {
					if len(ums.integrationsNamed("pager")) != 2 || ums.routeOf("pager") == nil {
						return fmt.Errorf("retry didn't complete the rename")
					}
					return nil
				},
			},
		},
	})
}

func TestContactPoint_RenameWithLostResponseRolledBack(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := func(name string) string {
		return providerConfig(ums.URL()) + `
resource "kloudfuse_contact_point" "test" {
  name = "` + name + `"
  integration { type = "email" }
  integration { type = "webhook" }
}
`
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg("oncall")},
			{
				// The first rename lands but answers 500: it must be undone too.
				PreConfig: func() {
					ums.withNotif(func(n *fakeNotifications) { n.loseContactPointPutResponse = true })
				},
				Config:      cfg("pager"),
				ExpectError: regexp.MustCompile(`(?s)rename was undone`),
			},
			{
				PreConfig: func() {
					if got := len(ums.integrationsNamed("oncall")); got != 2 {
						t.Errorf("%d integrations under the old name after the rollback, want 2", got)
					}
				},
				Config: cfg("pager"),
			},
		},
	})
}

func TestMessageTemplate_RenameOntoTakenName(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := func(name string) string {
		return providerConfig(ums.URL()) + `
resource "kloudfuse_message_template" "test" {
  name     = "` + name + `"
  template = "x"
}
`
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: cfg("mine"),
				Check: func(*terraform.State) error {
					ums.withNotif(func(n *fakeNotifications) {
						n.templates["tmpl-theirs"] = &client.TemplateGroup{
							Metadata: client.TemplateMetadata{Name: "tmpl-theirs", ResourceVersion: "99"},
							Spec:     client.TemplateSpec{Title: "theirs", Content: "x"},
						}
					})
					return nil
				},
			},
			{Config: cfg("theirs"), ExpectError: regexp.MustCompile(`Message template already exists`)},
			{
				PreConfig: func() { ums.withNotif(func(n *fakeNotifications) { delete(n.templates, "tmpl-theirs") }) },
				Config:    cfg("mine"),
			},
		},
	})
}

func TestNotifications_NameValidation(t *testing.T) {
	ums := newFakeUMS(t)
	for _, c := range []struct{ cfg, want string }{
		{`resource "kloudfuse_contact_point" "x" { name = "oncall" }`, `integration`},
		{`resource "kloudfuse_contact_point" "x" {
  name = ".."
  integration { type = "email" }
}`, `none of`},
		{`resource "kloudfuse_mute_timing" "x" { name = "." }`, `none of`},
		{`resource "kloudfuse_message_template" "x" {
  name     = ".."
  template = "x"
}`, `none of`},
	} {
		resource.UnitTest(t, resource.TestCase{
			ProtoV6ProviderFactories: testProtoV6ProviderFactories,
			Steps: []resource.TestStep{{
				Config: providerConfig(ums.URL()) + c.cfg, PlanOnly: true, ExpectError: regexp.MustCompile(c.want),
			}},
		})
	}
	for _, addr := range []string{"kloudfuse_contact_point.x", "kloudfuse_mute_timing.x", "kloudfuse_message_template.x"} {
		resource.UnitTest(t, resource.TestCase{
			ProtoV6ProviderFactories: testProtoV6ProviderFactories,
			Steps: []resource.TestStep{{
				Config: providerConfig(ums.URL()) + `
import {
  to = ` + addr + `
  id = ".."
}
resource "kloudfuse_contact_point" "x" {
  name = "a"
  integration { type = "email" }
}
resource "kloudfuse_mute_timing" "x" { name = "a" }
resource "kloudfuse_message_template" "x" {
  name     = "a"
  template = "x"
}
`,
				PlanOnly:    true,
				ExpectError: regexp.MustCompile(`Invalid import ID`),
			}},
		})
	}
}

func TestMuteTiming_FailedDeleteReattaches(t *testing.T) {
	ums := newFakeUMS(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: providerConfig(ums.URL()) + muteTimingConfig()},
			{
				PreConfig: func() {
					ums.withNotif(func(n *fakeNotifications) {
						client.UpsertContactPointRoute(n.tree, "default-email", []string{"weekends"})
						n.refuseMuteDelete = true
					})
				},
				Config:      providerConfig(ums.URL()),
				ExpectError: regexp.MustCompile(`used by an alert rule`),
			},
			{
				PreConfig: func() {
					if route := ums.routeOf("default-email"); route == nil || len(client.RouteMuteTimings(route)) != 1 {
						t.Errorf("mute timing not put back on its route: %v", route)
					}
					ums.withNotif(func(n *fakeNotifications) { n.refuseMuteDelete = false })
				},
				Config: providerConfig(ums.URL()),
			},
		},
	})
}

// A concurrent edit makes the detached route ambiguous (an identical
// sibling appears) before the rollback: the restore must say it failed.
func TestMuteTiming_RollbackAmbiguousRouteReported(t *testing.T) {
	ums := newFakeUMS(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: providerConfig(ums.URL()) + muteTimingConfig()},
			{
				PreConfig: func() {
					ums.withNotif(func(n *fakeNotifications) {
						client.UpsertContactPointRoute(n.tree, "default-email", []string{"weekends"})
						n.refuseMuteDelete = true
						n.onMuteDeleteRefused = func(n *fakeNotifications) {
							routes, _ := n.tree["routes"].([]any)
							n.tree["routes"] = append(routes, map[string]any{
								"receiver": "default-email", "continue": true,
								"object_matchers": []any{[]any{"default-email", "=", "true"}},
							})
						}
					})
				},
				Config:      providerConfig(ums.URL()),
				ExpectError: regexp.MustCompile(`(?s)couldn't be put back`),
			},
			{
				PreConfig: func() {
					ums.withNotif(func(n *fakeNotifications) { n.refuseMuteDelete = false; n.onMuteDeleteRefused = nil })
				},
				Config: providerConfig(ums.URL()),
			},
		},
	})
}

func TestMessageTemplate_LostRenameResponse(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := func(name string) string {
		return providerConfig(ums.URL()) + `
resource "kloudfuse_message_template" "test" {
  name     = "` + name + `"
  template = "{{ define \"x\" }}x{{ end }}"
}
`
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg("before")},
			{
				PreConfig: func() { ums.withNotif(func(n *fakeNotifications) { n.loseTemplatePutResponse = true }) },
				Config:    cfg("after"),
				Check:     resource.TestCheckResourceAttr(tmplAddr, "id", "tmpl-after"),
			},
			{Config: cfg("after"), PlanOnly: true},
		},
	})
}

func TestContactPointDataSource_BrokenRouteNotRouted(t *testing.T) {
	ums := newFakeUMS(t)
	ums.withNotif(func(n *fakeNotifications) {
		// The label route exists but points elsewhere and doesn't continue.
		n.tree["routes"] = []any{map[string]any{
			"receiver": "default-email", "object_matchers": []any{[]any{"pager", "=", "true"}},
		}}
		n.integrations = append(n.integrations, &client.ContactPointIntegration{UID: "p", Name: "pager", Type: "email", Settings: map[string]any{}})
	})
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config: providerConfig(ums.URL()) + `
data "kloudfuse_contact_point" "d" {
  name = "pager"
}
`,
			Check: resource.TestCheckResourceAttr("data.kloudfuse_contact_point.d", "routed", "false"),
		}},
	})
}

// TestAccNotifications creates a mute timing, a template and a contact point
// on a real install, checks the contact point's route and that writes
// without the Terraform header are refused (provisioning and k8s-style
// routes), renames the contact point, imports, and destroys. Needs TF_ACC=1
// and an Admin token.
func TestAccNotifications(t *testing.T) {
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	cp := "tf-acc-cp-" + suffix
	cfg := func(name, recipient string) string {
		return `
resource "kloudfuse_mute_timing" "m" {
  name = "tf-acc-mute-` + suffix + `"
  interval {
    weekdays = ["saturday", "sunday"]
  }
}

resource "kloudfuse_message_template" "t" {
  name     = "tf-acc-tmpl-` + suffix + `"
  template = "{{ define \"tfacc` + suffix + `\" }}{{ .Status }}{{ end }}"
}

# Integrations in type order (email, webhook), the order an import lists
# them in: ImportStateVerify compares the list position by position. (In any
# other order an apply would only reorder them in place; see
# TestContactPoint_ImportOrderDiffersFromConfig.)
resource "kloudfuse_contact_point" "c" {
  name         = "` + name + `"
  mute_timings = [kloudfuse_mute_timing.m.name]
  integration {
    type     = "email"
    settings = jsonencode({ addresses = "` + recipient + `" })
  }
  integration {
    type            = "webhook"
    settings        = jsonencode({ httpMethod = "POST" })
    secure_settings = { url = "https://example.invalid/hook/` + suffix + `" }
  }
}
`
	}
	routeOK := func(name string, want bool) resource.TestCheckFunc {
		return func(*terraform.State) error {
			code, body := rawRequest(t, http.MethodGet, "/grafana/api/v1/provisioning/policies", nil)
			if code != http.StatusOK {
				return fmt.Errorf("reading policy tree: %d %s", code, body)
			}
			var tree client.PolicyTree
			if err := json.Unmarshal([]byte(body), &tree); err != nil {
				return err
			}
			route, ok := client.ContactPointRoute(tree, name)
			if ok != want {
				return fmt.Errorf("route for %q present = %v, want %v", name, ok, want)
			}
			if want && len(client.RouteMuteTimings(route)) != 1 {
				return fmt.Errorf("route = %v", route)
			}
			return nil
		}
	}
	locked := func(s *terraform.State) error {
		res := s.RootModule().Resources
		uid := res["kloudfuse_contact_point.c"].Primary.Attributes["integration.0.uid"]
		mute := res["kloudfuse_mute_timing.m"].Primary.Attributes["name"]
		tmplUID := res["kloudfuse_message_template.t"].Primary.Attributes["id"]
		k8s := "/grafana/apis/notifications.alerting.grafana.app/v0alpha1/namespaces/default"
		checks := []struct {
			what, method, path string
			body               []byte
		}{
			{"contact point edit", http.MethodPut, "/grafana/api/v1/provisioning/contact-points/" + uid,
				[]byte(`{"name":"` + cp + `","type":"email","settings":{"addresses":"ui@example.com"}}`)},
			{"contact point delete", http.MethodDelete, "/grafana/api/v1/provisioning/contact-points/" + uid, nil},
			{"integration added", http.MethodPost, "/grafana/api/v1/provisioning/contact-points",
				[]byte(`{"name":"` + cp + `","type":"email","settings":{"addresses":"ui@example.com"}}`)},
			{"mute timing edit", http.MethodPut, "/grafana/api/v1/provisioning/mute-timings/" + mute,
				[]byte(`{"name":"` + mute + `","time_intervals":[]}`)},
			{"template delete (k8s)", http.MethodDelete, k8s + "/templategroups/" + tmplUID, nil},
		}
		for _, c := range checks {
			if code, body := rawRequest(t, c.method, c.path, c.body); code != http.StatusConflict {
				return fmt.Errorf("%s without the Terraform header: got %d %s, want 409", c.what, code, body)
			}
		}
		// Grafana's own UI path: the receiver by its k8s uid.
		code, body := rawRequest(t, http.MethodGet, k8s+"/receivers", nil)
		if code != http.StatusOK {
			return fmt.Errorf("listing receivers: %d %s", code, body)
		}
		var list struct {
			Items []struct {
				Metadata struct{ Name string }  `json:"metadata"`
				Spec     struct{ Title string } `json:"spec"`
			} `json:"items"`
		}
		if err := json.Unmarshal([]byte(body), &list); err != nil {
			return err
		}
		for _, it := range list.Items {
			if it.Spec.Title == cp {
				if code, body := rawRequest(t, http.MethodDelete, k8s+"/receivers/"+it.Metadata.Name, nil); code != http.StatusConflict {
					return fmt.Errorf("receiver delete (k8s) without the Terraform header: got %d %s, want 409", code, body)
				}
				return nil
			}
		}
		return fmt.Errorf("receiver %q not found through the k8s API", cp)
	}
	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: cfg(cp, "sre@example.com"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("kloudfuse_contact_point.c", "routed", "true"),
					resource.TestCheckResourceAttr("kloudfuse_contact_point.c", "managed", "true"),
					resource.TestCheckResourceAttr("kloudfuse_mute_timing.m", "managed", "true"),
					resource.TestCheckResourceAttr("kloudfuse_message_template.t", "managed", "true"),
					routeOK(cp, true),
					locked,
				),
			},
			// Nothing to change on a second plan (Grafana's defaults aren't drift).
			{Config: cfg(cp, "sre@example.com"), PlanOnly: true},
			{
				// Rename and edit in place.
				Config: cfg(cp+"-2", "oncall@example.com"),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction("kloudfuse_contact_point.c", plancheck.ResourceActionUpdate),
				}},
				Check: resource.ComposeAggregateTestCheckFunc(
					routeOK(cp+"-2", true),
					routeOK(cp, false),
					resource.TestCheckResourceAttr("kloudfuse_contact_point.c", "managed", "true"),
				),
			},
			{
				ResourceName: "kloudfuse_contact_point.c", ImportState: true, ImportStateId: cp + "-2",
				ImportStateVerify:       true,
				ImportStateVerifyIgnore: []string{"integration.1.secure_settings", "integration.0.settings", "integration.1.settings"},
			},
			{
				ResourceName: "kloudfuse_mute_timing.m", ImportState: true, ImportStateId: "tf-acc-mute-" + suffix,
				ImportStateVerify: true,
			},
		},
	})
}
