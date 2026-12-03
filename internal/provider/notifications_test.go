package provider

import (
	"fmt"
	"regexp"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"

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
    weekdays = ["saturday:sunday"]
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
