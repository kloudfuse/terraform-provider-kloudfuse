package provider

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/knownvalue"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
	"github.com/hashicorp/terraform-plugin-testing/tfjsonpath"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

func pairModel(uid, typ, settings string) IntegrationModel {
	m := IntegrationModel{
		UID:            types.StringNull(),
		Type:           types.StringValue(typ),
		Settings:       types.StringValue(settings),
		SecureSettings: types.MapNull(types.StringType),
	}
	if uid != "" {
		m.UID = types.StringValue(uid)
	}
	return m
}

// pairIntegrations never guesses between same-type integrations: a block
// either has one integration its settings point to, or is the only block
// left for the only integration of its type left; otherwise the plan fails
// and asks for uid.
func TestPairIntegrations(t *testing.T) {
	slackA := pairModel("a", "slack", `{"recipient":"#a"}`)
	slackB := pairModel("b", "slack", `{"recipient":"#b"}`)
	email := pairModel("e", "email", `{"addresses":"x@example.com"}`)
	block := func(typ, settings string) IntegrationModel { return pairModel("", typ, settings) }
	unknown := "?"
	for _, tc := range []struct {
		name   string
		state  []IntegrationModel
		config []IntegrationModel
		want   []string // planned uids; "?" is unknown (created)
		errs   int      // blocks refused
	}{
		{
			name:   "unchanged, reordered",
			state:  []IntegrationModel{slackA, slackB},
			config: []IntegrationModel{block("slack", `{"recipient":"#b"}`), block("slack", `{"recipient":"#a"}`)},
			want:   []string{"b", "a"},
		},
		{
			name:   "first removed, second unchanged",
			state:  []IntegrationModel{slackA, slackB},
			config: []IntegrationModel{block("slack", `{"recipient":"#b"}`)},
			want:   []string{"b"},
		},
		{
			name:   "unchanged, reordered among other types",
			state:  []IntegrationModel{slackA, email, slackB},
			config: []IntegrationModel{block("slack", `{"recipient":"#b"}`), block("email", `{"addresses":"x@example.com"}`), block("slack", `{"recipient":"#a"}`)},
			want:   []string{"b", "e", "a"},
		},
		{
			name:   "single integration edited",
			state:  []IntegrationModel{slackA},
			config: []IntegrationModel{block("slack", `{"recipient":"#z","username":"x"}`)},
			want:   []string{"a"},
		},
		{
			name:   "one of two edited in place",
			state:  []IntegrationModel{slackA, slackB},
			config: []IntegrationModel{block("slack", `{"recipient":"#a","username":"x"}`), block("slack", `{"recipient":"#b"}`)},
			want:   []string{"a", "b"},
		},
		{
			// Sharing "#b" with b doesn't make it b's edit: refused.
			name:   "first removed, key added to second",
			state:  []IntegrationModel{slackA, slackB},
			config: []IntegrationModel{block("slack", `{"recipient":"#b","username":"x"}`)},
			want:   []string{unknown},
			errs:   1,
		},
		{
			// The review's first case: B's block shares username with a and
			// nothing with b. Refused, not paired with a.
			name:   "first removed, second edited to share a value with it",
			state:  []IntegrationModel{pairModel("a", "slack", `{"recipient":"#a","username":"bot"}`), slackB},
			config: []IntegrationModel{block("slack", `{"recipient":"#b2","username":"bot"}`)},
			want:   []string{unknown},
			errs:   1,
		},
		{
			// The review's second case: B repointed at A's channel. Refused,
			// not paired with a (whose webhook would then carry B's settings).
			name:   "first removed, second repointed at its channel",
			state:  []IntegrationModel{pairModel("a", "slack", `{"recipient":"#a","username":"bot"}`), slackB},
			config: []IntegrationModel{block("slack", `{"recipient":"#a","username":"x"}`)},
			want:   []string{unknown},
			errs:   1,
		},
		{
			name:  "swapped, key added to each",
			state: []IntegrationModel{slackA, slackB},
			config: []IntegrationModel{
				block("slack", `{"recipient":"#b","username":"x"}`),
				block("slack", `{"recipient":"#a","username":"y"}`),
			},
			want: []string{unknown, unknown},
			errs: 2,
		},
		{
			name:   "first removed, second's settings all changed",
			state:  []IntegrationModel{slackA, slackB},
			config: []IntegrationModel{block("slack", `{"recipient":"#c"}`)},
			want:   []string{unknown},
			errs:   1,
		},
		{
			name:  "swapped, both changed",
			state: []IntegrationModel{slackA, slackB},
			config: []IntegrationModel{
				block("slack", `{"recipient":"#c"}`),
				block("slack", `{"recipient":"#d"}`),
			},
			want: []string{unknown, unknown},
			errs: 2,
		},
		{
			name:  "one unchanged, the other changed",
			state: []IntegrationModel{slackA, slackB},
			config: []IntegrationModel{
				block("slack", `{"recipient":"#c"}`),
				block("slack", `{"recipient":"#a"}`),
			},
			want: []string{"b", "a"},
		},
		{
			name:   "only one of its type, changed",
			state:  []IntegrationModel{slackA, email},
			config: []IntegrationModel{block("email", `{"addresses":"y@example.com"}`), block("slack", `{"recipient":"#z"}`)},
			want:   []string{"e", "a"},
		},
		{
			// Which of the two is the edit and which the new one?
			name:   "one integration left, changed, and a block added",
			state:  []IntegrationModel{slackA},
			config: []IntegrationModel{block("slack", `{"recipient":"#c"}`), block("slack", `{"recipient":"#d"}`)},
			want:   []string{unknown, unknown},
			errs:   2,
		},
		{
			name:   "block added beside an unchanged one",
			state:  []IntegrationModel{slackA},
			config: []IntegrationModel{block("slack", `{"recipient":"#c"}`), block("slack", `{"recipient":"#a"}`)},
			want:   []string{unknown, "a"},
		},
		{
			name:  "both edited",
			state: []IntegrationModel{pairModel("a", "slack", `{"recipient":"#a","username":"u"}`), slackB},
			config: []IntegrationModel{
				block("slack", `{"recipient":"#a","username":"v"}`),
				block("slack", `{"recipient":"#c","username":"u"}`),
			},
			want: []string{unknown, unknown},
			errs: 2,
		},
		{
			name:   "configured uid settles it",
			state:  []IntegrationModel{slackA, slackB},
			config: []IntegrationModel{pairModel("a", "slack", `{"recipient":"#c"}`)},
			want:   []string{"a"},
		},
		{
			name:   "new type",
			state:  []IntegrationModel{slackA},
			config: []IntegrationModel{block("email", `{}`)},
			want:   []string{unknown},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, diags := pairIntegrations(tc.config, tc.state)
			var uids []string
			for _, u := range got {
				if u.IsUnknown() {
					uids = append(uids, unknown)
				} else {
					uids = append(uids, u.ValueString())
				}
			}
			if strings.Join(uids, ",") != strings.Join(tc.want, ",") {
				t.Errorf("uids = %v, want %v", uids, tc.want)
			}
			if diags.ErrorsCount() != tc.errs {
				t.Errorf("errors = %d, want %d: %v", diags.ErrorsCount(), tc.errs, diags)
			}
		})
	}
}

// Removing one of two Slack integrations whose webhooks aren't in the
// configuration and editing the other in the same apply: when the edited
// block's settings still point to its integration, that one is updated (with
// its own webhook) and the other deleted; when they don't, the plan fails
// and asks for uid instead of writing the settings onto the other
// integration's webhook. Swapping the blocks and editing both keeps each
// webhook with its own settings.
func TestContactPoint_RemoveOrReorderWithEdit(t *testing.T) {
	seed := func(ums *fakeUMS) {
		seedIntegrations(ums, "team",
			client.ContactPointIntegration{UID: "a", Type: "slack", Settings: map[string]any{"recipient": "#a", "username": "bot", "url": "https://hooks.slack.test/a"}},
			client.ContactPointIntegration{UID: "b", Type: "slack", Settings: map[string]any{"recipient": "#b", "url": "https://hooks.slack.test/b"}},
		)
	}
	block := func(uid, settings string) string {
		u := ""
		if uid != "" {
			u = "\n    uid      = \"" + uid + "\""
		}
		return `
  integration {` + u + `
    type     = "slack"
    settings = jsonencode(` + settings + `)
  }`
	}
	cfg := func(ums *fakeUMS, blocks ...string) string {
		return providerConfig(ums.URL()) + `
import {
  to = kloudfuse_contact_point.test
  id = "team"
}
resource "kloudfuse_contact_point" "test" {
  name = "team"` + strings.Join(blocks, "") + `
}
`
	}
	// want: uid -> recipient, url, for the integrations left.
	check := func(ums *fakeUMS, want map[string][2]string) resource.TestCheckFunc {
		return func(*terraform.State) error {
			ints := ums.integrationsNamed("team")
			if len(ints) != len(want) {
				return fmt.Errorf("integrations = %+v", ints)
			}
			for _, ci := range ints {
				w, ok := want[ci.UID]
				if !ok || ci.Settings["recipient"] != w[0] || ci.Settings["url"] != w[1] {
					return fmt.Errorf("integrations = %+v", ints)
				}
			}
			return nil
		}
	}
	uidAt := func(i int, want string) plancheck.PlanCheck {
		return plancheck.ExpectKnownValue(cpAddr, tfjsonpath.New("integration").AtSliceIndex(i).AtMapKey("uid"),
			knownvalue.StringExact(want))
	}

	// The review's cases: B's edited block shares a value with A (its
	// username, or its channel) and none with B. Refused rather than
	// written onto A with A's webhook; uid then says which.
	t.Run("remove and edit", func(t *testing.T) {
		ums := newFakeUMS(t)
		seed(ums)
		refused := regexp.MustCompile(`(?s)Can.t tell which integration this block updates.*"a",\s+"b".*uid`)
		resource.UnitTest(t, resource.TestCase{
			ProtoV6ProviderFactories: testProtoV6ProviderFactories,
			Steps: []resource.TestStep{
				{Config: cfg(ums, block("", `{ recipient = "#a", username = "bot" }`), block("", `{ recipient = "#b" }`))},
				{Config: cfg(ums, block("", `{ recipient = "#b2", username = "bot" }`)), ExpectError: refused},
				{Config: cfg(ums, block("", `{ recipient = "#a", username = "x" }`)), ExpectError: refused},
				{Config: cfg(ums, block("", `{ recipient = "#b", username = "x" }`)), ExpectError: refused},
				{
					Config:           cfg(ums, block("b", `{ recipient = "#a", username = "x" }`)),
					ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{uidAt(0, "b")}},
					Check:            check(ums, map[string][2]string{"b": {"#a", "https://hooks.slack.test/b"}}),
				},
			},
		})
	})

	t.Run("edit one in place", func(t *testing.T) {
		ums := newFakeUMS(t)
		seed(ums)
		resource.UnitTest(t, resource.TestCase{
			ProtoV6ProviderFactories: testProtoV6ProviderFactories,
			Steps: []resource.TestStep{
				{Config: cfg(ums, block("", `{ recipient = "#a", username = "bot" }`), block("", `{ recipient = "#b" }`))},
				{
					Config:           cfg(ums, block("", `{ recipient = "#a2" }`), block("", `{ recipient = "#b" }`)),
					ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{uidAt(0, "a"), uidAt(1, "b")}},
					Check: check(ums, map[string][2]string{
						"a": {"#a2", "https://hooks.slack.test/a"},
						"b": {"#b", "https://hooks.slack.test/b"},
					}),
				},
			},
		})
	})

	t.Run("remove and edit beyond recognition", func(t *testing.T) {
		ums := newFakeUMS(t)
		seed(ums)
		resource.UnitTest(t, resource.TestCase{
			ProtoV6ProviderFactories: testProtoV6ProviderFactories,
			Steps: []resource.TestStep{
				{Config: cfg(ums, block("", `{ recipient = "#a", username = "bot" }`), block("", `{ recipient = "#b" }`))},
				{
					Config:      cfg(ums, block("", `{ recipient = "#c" }`)),
					ExpectError: regexp.MustCompile(`(?s)Can.t tell which integration this block updates.*"a",\s+"b".*uid`),
				},
				{
					Config: cfg(ums, block("b", `{ recipient = "#c" }`)),
					Check:  check(ums, map[string][2]string{"b": {"#c", "https://hooks.slack.test/b"}}),
				},
			},
		})
	})

	t.Run("reorder and edit", func(t *testing.T) {
		ums := newFakeUMS(t)
		seed(ums)
		resource.UnitTest(t, resource.TestCase{
			ProtoV6ProviderFactories: testProtoV6ProviderFactories,
			Steps: []resource.TestStep{
				{Config: cfg(ums, block("", `{ recipient = "#a", username = "bot" }`), block("", `{ recipient = "#b" }`))},
				{
					// Reordered, unchanged: each block keeps its integration.
					Config:           cfg(ums, block("", `{ recipient = "#b" }`), block("", `{ recipient = "#a", username = "bot" }`)),
					ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{uidAt(0, "b"), uidAt(1, "a")}},
					Check: check(ums, map[string][2]string{
						"a": {"#a", "https://hooks.slack.test/a"},
						"b": {"#b", "https://hooks.slack.test/b"},
					}),
				},
				{
					// Reordered, one edited: the unchanged one pairs, the edited
					// one is the one left.
					Config:           cfg(ums, block("", `{ recipient = "#b" }`), block("", `{ recipient = "#a", username = "y" }`)),
					ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{uidAt(0, "b"), uidAt(1, "a")}},
					Check: check(ums, map[string][2]string{
						"a": {"#a", "https://hooks.slack.test/a"},
						"b": {"#b", "https://hooks.slack.test/b"},
					}),
				},
				{
					Config: cfg(ums,
						block("", `{ recipient = "#b", username = "x" }`),
						block("", `{ recipient = "#a", username = "z" }`)),
					ExpectError: regexp.MustCompile(`Can't tell which integration this block updates`),
				},
				{
					Config:      cfg(ums, block("", `{ recipient = "#d" }`), block("", `{ recipient = "#c" }`)),
					ExpectError: regexp.MustCompile(`Can't tell which integration this block updates`),
				},
			},
		})
	})
}

// Two blocks with one uid are refused, not merged into one integration.
func TestContactPoint_DuplicateUIDRefused(t *testing.T) {
	ums := newFakeUMS(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config: providerConfig(ums.URL()) + `
resource "kloudfuse_contact_point" "test" {
  name = "dup"
  integration {
    uid  = "same"
    type = "email"
  }
  integration {
    uid  = "same"
    type = "email"
  }
}
`,
			PlanOnly:    true,
			ExpectError: regexp.MustCompile(`(?s)Duplicate integration uid.*blocks 1 and 2`),
		}},
	})
}

// A secret nested in an object (a webhook's TLS client key, SNS's sigv4
// keys) is refused in settings too, and in secure_settings goes under its
// dotted path to that place in the settings Grafana gets. Read back
// redacted, it doesn't show as drift.
func TestContactPoint_NestedSecrets(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := func(typ, settings, secure string) string {
		s := ""
		if secure != "" {
			s = "\n    secure_settings = " + secure
		}
		return providerConfig(ums.URL()) + `
resource "kloudfuse_contact_point" "test" {
  name = "nested"
  integration {
    type     = "` + typ + `"
    settings = jsonencode(` + settings + `)` + s + `
  }
}
`
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: cfg("webhook",
					`{ url = "https://hooks.test", tlsConfig = { insecureSkipVerify = true, clientKey = "k" }, hmacConfig = { secret = "s" } }`, ""),
				PlanOnly:    true,
				ExpectError: regexp.MustCompile(`hmacConfig\.secret, tlsConfig\.clientKey: secret for a webhook`),
			},
			{
				Config:      cfg("sns", `{ topic_arn = "arn:x", sigv4 = { region = "us-east-1", secret_key = "s" } }`, ""),
				PlanOnly:    true,
				ExpectError: regexp.MustCompile(`sigv4\.secret_key: secret for a sns integration`),
			},
			{
				Config: cfg("webhook", `{ url = "https://hooks.test", tlsConfig = { insecureSkipVerify = true } }`,
					`{ "tlsConfig.clientKey" = "client-key", "hmacConfig.secret" = "hmac" }`),
				Check: func(*terraform.State) error {
					ints := ums.integrationsNamed("nested")
					if len(ints) != 1 {
						return fmt.Errorf("integrations = %+v", ints)
					}
					tls, _ := ints[0].Settings["tlsConfig"].(map[string]any)
					hmac, _ := ints[0].Settings["hmacConfig"].(map[string]any)
					if tls["clientKey"] != "client-key" || tls["insecureSkipVerify"] != true || hmac["secret"] != "hmac" {
						return fmt.Errorf("settings = %+v", ints[0].Settings)
					}
					if _, flat := ints[0].Settings["tlsConfig.clientKey"]; flat {
						return fmt.Errorf("settings = %+v", ints[0].Settings)
					}
					return nil
				},
			},
			{
				Config: cfg("webhook", `{ url = "https://hooks.test", tlsConfig = { insecureSkipVerify = true } }`,
					`{ "tlsConfig.clientKey" = "client-key", "hmacConfig.secret" = "hmac" }`),
				PlanOnly: true,
			},
		},
	})
}

// Read leaves redacted values out of settings at any depth, and an object
// holding nothing else.
func TestWithoutSecrets(t *testing.T) {
	got := withoutSecrets(map[string]any{
		"url":        "https://hooks.test",
		"password":   client.RedactedValue,
		"tlsConfig":  map[string]any{"insecureSkipVerify": true, "clientKey": client.RedactedValue},
		"hmacConfig": map[string]any{"secret": client.RedactedValue},
		"extra":      map[string]any{},
		"sigv4":      map[string]any{"region": "r", "access_key": "configured"},
	}, map[string]bool{"sigv4.access_key": true}, "")
	want := `{"extra":{},"sigv4":{"region":"r"},"tlsConfig":{"insecureSkipVerify":true},"url":"https://hooks.test"}`
	if b, _ := json.Marshal(got); string(b) != want {
		t.Errorf("got %s, want %s", b, want)
	}
}

// A rename that fails partway, and whose undo fails too, leaves the
// integrations split between the two names: state follows the new name, Read
// finds them under either, and the next apply finishes the rename (instead
// of the resource being dropped or the apply failing on the taken name).
func TestContactPoint_RenameUndoFailureFinishedNextApply(t *testing.T) {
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
				// The first integration is renamed; the second write fails, and
				// so does renaming the first one back.
				PreConfig: func() {
					ums.withNotif(func(n *fakeNotifications) {
						n.failContactPointPutsAfter = n.contactPointPuts + 1
						n.keepFailingContactPointPuts = true
					})
				},
				Config:      cfg("pager"),
				ExpectError: regexp.MustCompile(`(?s)split between "oncall" and "pager".*tracks it under "pager"`),
			},
			{
				PreConfig: func() {
					ums.withNotif(func(n *fakeNotifications) {
						n.failContactPointPutsAfter = -1
						n.keepFailingContactPointPuts = false
					})
					if len(ums.integrationsNamed("oncall")) != 1 || len(ums.integrationsNamed("pager")) != 1 {
						t.Errorf("not split: oncall %d, pager %d", len(ums.integrationsNamed("oncall")), len(ums.integrationsNamed("pager")))
					}
				},
				Config: cfg("pager"),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(cpAddr, plancheck.ResourceActionUpdate),
				}},
				Check: func(*terraform.State) error {
					if len(ums.integrationsNamed("pager")) != 2 || len(ums.integrationsNamed("oncall")) != 0 ||
						ums.routeOf("pager") == nil || ums.routeOf("oncall") != nil {
						return fmt.Errorf("rename not finished")
					}
					return nil
				},
			},
			{Config: cfg("pager"), PlanOnly: true},
		},
	})
}

// Renaming and removing an integration in one apply: when deleting the
// removed one (still under the old name) fails, the next apply deletes it.
func TestContactPoint_RenameWithRemovalDeleteFailure(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := func(name string, webhook bool) string {
		w := ""
		if webhook {
			w = "\n  integration { type = \"webhook\" }"
		}
		return providerConfig(ums.URL()) + `
resource "kloudfuse_contact_point" "test" {
  name = "` + name + `"
  integration { type = "email" }` + w + `
}
`
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg("oncall", true)},
			{
				PreConfig: func() {
					ums.withNotif(func(n *fakeNotifications) {
						for _, ci := range n.integrations {
							if ci.Type == "webhook" {
								n.failContactPointDelete = ci.UID
							}
						}
					})
				},
				Config:      cfg("pager", false),
				ExpectError: regexp.MustCompile(`Failed to delete contact point integration`),
			},
			{
				PreConfig: func() { ums.withNotif(func(n *fakeNotifications) { n.failContactPointDelete = "" }) },
				Config:    cfg("pager", false),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(cpAddr, plancheck.ResourceActionUpdate),
				}},
				Check: func(*terraform.State) error {
					if len(ums.integrationsNamed("pager")) != 1 || len(ums.integrationsNamed("oncall")) != 0 {
						return fmt.Errorf("leftover integration: oncall %d, pager %d",
							len(ums.integrationsNamed("oncall")), len(ums.integrationsNamed("pager")))
					}
					return nil
				},
			},
			{Config: cfg("pager", false), PlanOnly: true},
		},
	})
}

// While a rename's routing is unfinished, another contact point created
// under the old name isn't read as part of this one: its integration isn't
// adopted (and deleted), and its route and the rules labelled with that name
// are left to it.
func TestContactPoint_PendingRenameOldNameRetaken(t *testing.T) {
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
				ExpectError: regexp.MustCompile(`Failed to move the contact point's routing`),
			},
			{
				// Someone creates a new "oncall" contact point; r1 is now its rule.
				PreConfig: func() {
					ums.mu.Lock()
					ums.conflictOnRulePut = ""
					ums.mu.Unlock()
					seedIntegrations(ums, "oncall", client.ContactPointIntegration{
						UID: "other", Type: "slack", Settings: map[string]any{"recipient": "#other"},
					})
				},
				Config: cfg("oncall-primary"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(cpAddr, "integration.#", "1"),
					func(*terraform.State) error {
						if o := ums.integrationsNamed("oncall"); len(o) != 1 || o[0].UID != "other" {
							return fmt.Errorf("oncall integrations = %+v", o)
						}
						if p := ums.integrationsNamed("oncall-primary"); len(p) != 1 || p[0].Type != "email" {
							return fmt.Errorf("oncall-primary integrations = %+v", p)
						}
						if l := ums.rule("r1").Labels(); l["oncall"] != "true" || l["oncall-primary"] != nil {
							return fmt.Errorf("r1 labels = %v", l)
						}
						if ums.routeOf("oncall") == nil || ums.routeOf("oncall-primary") == nil {
							return fmt.Errorf("routes changed")
						}
						return nil
					},
				),
			},
			{Config: cfg("oncall-primary"), PlanOnly: true},
		},
		CheckDestroy: func(*terraform.State) error {
			if o := ums.integrationsNamed("oncall"); len(o) != 1 || ums.routeOf("oncall") == nil {
				return fmt.Errorf("destroy removed the other contact point: %+v", o)
			}
			return nil
		},
	})
}
