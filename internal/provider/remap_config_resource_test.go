package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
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

const remapAddr = "kloudfuse_remap_config.test"

func remapConfig(url, rules string) string {
	return providerConfig(url) + `
resource "kloudfuse_remap_config" "test" {
  rules = [` + rules + `]
}
`
}

const (
	remapFluentBit = `
    {
      args       = jsonencode({ kf_msg = ["$.log"], kf_source = ["$.service", "$.app"] })
      conditions = [{ matcher = "__kf_agent", op = "==", value = "fluent-bit" }]
    }`
	remapDatadog = `
    {
      args       = jsonencode({ kf_additional_tags = ["$.ddtags"] })
      conditions = [{ matcher = "__kf_agent", op = "==", value = "datadog" }]
    }`
)

// checkRemap checks the fake's stored rules.
func checkRemap(ums *fakeUMS, fn func(s *fakeRemap) error) resource.TestCheckFunc {
	return func(*terraform.State) (err error) {
		ums.withConfig(func() { err = fn(ums.remapState()) })
		return err
	}
}

// remapSummary is the stored rules as "agent:enabled:args" lines.
func remapSummary(s *fakeRemap) string {
	var out []string
	for _, r := range s.rules {
		agent := ""
		for _, c := range r.Conditions {
			if c.Matcher == "__kf_agent" {
				agent = c.Value
			}
		}
		args, _ := json.Marshal(r.Args)
		out = append(out, fmt.Sprintf("%s:%v:%s", agent, r.Enabled, args))
	}
	return strings.Join(out, "\n")
}

// rawRemapWrite sends updateRemapConfig as the UI does: without the
// managed-by header. It returns the response body.
func rawRemapWrite(t *testing.T, url string, rules []map[string]any) string {
	t.Helper()
	body, _ := json.Marshal(map[string]any{
		"query":     `mutation($config: RemapDocumentInput!) { updateRemapConfig(config: $config) { config { rules { id } } } }`,
		"variables": map[string]any{"config": map[string]any{"rules": rules}},
	})
	req, err := http.NewRequest(http.MethodPost, url+"/config/graph/api", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer test-token")
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return string(b)
}

func TestRemapConfig_Lifecycle(t *testing.T) {
	ums := newFakeUMS(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		CheckDestroy: func(*terraform.State) (err error) {
			ums.withConfig(func() {
				s := ums.remapState()
				switch {
				case !s.written || len(s.rules) != 0:
					err = fmt.Errorf("after destroy: written %v, %d rules, want cleared", s.written, len(s.rules))
				case ums.markers[client.ManagedTypeRemapConfig+"/default"]:
					err = fmt.Errorf("marker left")
				}
			})
			return err
		},
		Steps: []resource.TestStep{
			{
				Config: remapConfig(ums.URL(), remapFluentBit+","+remapDatadog),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(remapAddr, "id", "default"),
					resource.TestCheckResourceAttr(remapAddr, "managed", "true"),
					resource.TestCheckResourceAttr(remapAddr, "rules.#", "2"),
					resource.TestCheckResourceAttr(remapAddr, "rules.0.enabled", "true"),
					checkRemap(ums, func(s *fakeRemap) error {
						want := "fluent-bit:true:{\"kf_msg\":[\"$.log\"],\"kf_source\":[\"$.service\",\"$.app\"]}\n" +
							"datadog:true:{\"kf_additional_tags\":[\"$.ddtags\"]}"
						if got := remapSummary(s); got != want {
							return fmt.Errorf("rules:\n%s\nwant:\n%s", got, want)
						}
						sent, _ := s.lastInput["rules"].([]any)
						if len(sent) != 2 {
							return fmt.Errorf("rules sent: %v", s.lastInput)
						}
						for _, r := range sent {
							m, _ := r.(map[string]any)
							if _, has := m["id"]; m == nil || has {
								return fmt.Errorf("a rule id was sent: %v", r)
							}
						}
						if !ums.markers[client.ManagedTypeRemapConfig+"/default"] {
							return fmt.Errorf("not locked")
						}
						return nil
					}),
				),
			},
			// Server-assigned ids and normalized args: no diff.
			{Config: remapConfig(ums.URL(), remapFluentBit+","+remapDatadog), PlanOnly: true},
			// The same args, formatted differently and keys reordered in the
			// configuration: Terraform shows an in-place update ("whitespace
			// changes"), which writes the same rules; then no diff.
			{Config: remapConfig(ums.URL(), `
    {
      args       = <<-EOT
        {
          "kf_source": [ "$.service", "$.app" ],
          "kf_msg":    [ "$.log" ]
        }
      EOT
      enabled    = true
      conditions = [{ matcher = "__kf_agent", op = "==", value = "fluent-bit" }]
    },`+remapDatadog),
				Check: checkRemap(ums, func(s *fakeRemap) error {
					want := "fluent-bit:true:{\"kf_msg\":[\"$.log\"],\"kf_source\":[\"$.service\",\"$.app\"]}\n" +
						"datadog:true:{\"kf_additional_tags\":[\"$.ddtags\"]}"
					if got := remapSummary(s); got != want {
						return fmt.Errorf("rules:\n%s\nwant:\n%s", got, want)
					}
					return nil
				}),
			},
			// Back to jsonencode: the stored rules are unchanged, so the
			// refreshed state matches and only the string form is updated.
			{Config: remapConfig(ums.URL(), remapFluentBit+","+remapDatadog)},
			{Config: remapConfig(ums.URL(), remapFluentBit+","+remapDatadog), PlanOnly: true},
			{ResourceName: remapAddr, ImportState: true, ImportStateId: "default", ImportStateVerify: true},
			{
				// Update a rule's args.
				Config: remapConfig(ums.URL(), `
    {
      args       = jsonencode({ kf_msg = ["$.message", "$.log"] })
      conditions = [{ matcher = "__kf_agent", op = "==", value = "fluent-bit" }]
    },`+remapDatadog),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(remapAddr, plancheck.ResourceActionUpdate)}},
				Check: checkRemap(ums, func(s *fakeRemap) error {
					if got := remapSummary(s); !strings.HasPrefix(got, "fluent-bit:true:{\"kf_msg\":[\"$.message\",\"$.log\"]}\n") {
						return fmt.Errorf("rules:\n%s", got)
					}
					return nil
				}),
			},
			{
				// Reorder.
				Config: remapConfig(ums.URL(), remapDatadog+","+remapFluentBit),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(remapAddr, "rules.0.conditions.0.value", "datadog"),
					checkRemap(ums, func(s *fakeRemap) error {
						if s.rules[0].Conditions[0].Value != "datadog" || s.rules[1].Conditions[0].Value != "fluent-bit" {
							return fmt.Errorf("rules:\n%s", remapSummary(s))
						}
						return nil
					}),
				),
			},
			{Config: remapConfig(ums.URL(), remapDatadog+","+remapFluentBit), PlanOnly: true},
			{
				// Disable a rule; a disabled rule may repeat an enabled rule's conditions.
				Config: remapConfig(ums.URL(), remapDatadog+","+remapFluentBit+`,
    {
      enabled    = false
      args       = jsonencode({ kf_msg = ["$.msg"] })
      conditions = [{ matcher = "__kf_agent", op = "==", value = "datadog" }]
    }`),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(remapAddr, "rules.2.enabled", "false"),
					checkRemap(ums, func(s *fakeRemap) error {
						if len(s.rules) != 3 || s.rules[2].Enabled || !s.rules[0].Enabled {
							return fmt.Errorf("rules:\n%s", remapSummary(s))
						}
						return nil
					}),
				),
			},
			{
				// Changed outside Terraform: the plan shows it.
				PreConfig: func() {
					ums.withConfig(func() { ums.remapState().rules[1].Args = map[string]any{"kf_msg": []any{"$.other"}} })
				},
				Config: remapConfig(ums.URL(), remapDatadog+","+remapFluentBit+`,
    {
      enabled    = false
      args       = jsonencode({ kf_msg = ["$.msg"] })
      conditions = [{ matcher = "__kf_agent", op = "==", value = "datadog" }]
    }`),
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
			{
				// No rules: an empty remap config.
				Config: remapConfig(ums.URL(), ""),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(remapAddr, "rules.#", "0"),
					checkRemap(ums, func(s *fakeRemap) error {
						if len(s.rules) != 0 {
							return fmt.Errorf("rules:\n%s", remapSummary(s))
						}
						return nil
					}),
				),
			},
		},
	})
}

// TestRemapConfig_RefusesExisting: creating the resource refuses to replace
// rules already there, or another configuration's lock, and points to import.
func TestRemapConfig_RefusesExisting(t *testing.T) {
	ums := newFakeUMS(t)
	ums.withConfig(func() {
		s := ums.remapState()
		s.written = true
		s.rules = []fakeRemapRule{{ID: "ui-1", Enabled: true, Args: map[string]any{"kf_msg": []any{"$.x"}},
			Conditions: []client.RemapCondition{{Matcher: "__kf_agent", Op: "==", Value: "otlp"}}}}
	})
	unchanged := func() error {
		var err error
		ums.withConfig(func() {
			if s := ums.remapState(); s.writes != 0 {
				err = fmt.Errorf("%d writes from a refused create:\n%s", s.writes, remapSummary(s))
			}
		})
		return err
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config:      remapConfig(ums.URL(), remapFluentBit),
			ExpectError: regexp.MustCompile(`(?s)has 1 rule\(s\).*terraform import\s+<address>\s+default`),
		}},
	})
	if err := unchanged(); err != nil {
		t.Fatal(err)
	}

	// No rules, but another configuration's lock.
	ums.withConfig(func() { ums.remapState().rules = nil })
	ums.mu.Lock()
	if ums.markers == nil {
		ums.markers = map[string]bool{}
	}
	ums.markers[client.ManagedTypeRemapConfig+"/"+client.RemapConfigMarkerName] = true
	ums.mu.Unlock()
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config:      remapConfig(ums.URL(), remapFluentBit),
			ExpectError: regexp.MustCompile(`(?s)already managed by Terraform.*terraform import\s+<address>\s+default`),
		}},
	})
	if err := unchanged(); err != nil {
		t.Fatal(err)
	}
}

func TestRemapConfig_Validation(t *testing.T) {
	ums := newFakeUMS(t)
	rule := func(enabled, args, matcher, op, value string) string {
		return fmt.Sprintf(`
    {
      enabled    = %s
      args       = %s
      conditions = [{ matcher = %q, op = %q, value = %q }]
    }`, enabled, args, matcher, op, value)
	}
	ok := `jsonencode({ kf_msg = ["$.log"] })`
	for _, tc := range []struct{ rules, want string }{
		{rule("true", ok, "__kf_agent", "not in", "a,b"), `Write "not in" as "!in"`},
		{rule("true", ok, "$.source", "startswith", "app"), `Write "startswith" as "startsWith"`},
		{rule("true", ok, "$.source", "STARTSWITH", "app"), `as "startsWith"`},
		{rule("true", ok, "$.source", "~=", "app"), `isn't a supported operator`},
		{rule("true", ok, "__kf_tags", "==", "apache"), `compares sets: use in or !in`},
		{rule("true", ok, "__kf_tags", "contains", "apache"), `Write "contains" as "in"`},
		{rule("true", ok, " ", "==", "x"), `must not be blank`},
		{rule("true", ok, "$.source", "==", strings.Repeat("v", 1025)), `string length must be at most 1024`},
		{rule("true", `"not json"`, "__kf_agent", "==", "otlp"), `args isn't valid JSON`},
		{rule("true", `jsonencode(["$.log"])`, "__kf_agent", "==", "otlp"), `must be a JSON object, not an array`},
		{rule("true", ok, "__kf_agent", "==", "otlp") + "," + rule("true", ok, "__kf_agent", "==", "otlp"), `Duplicate rule conditions`},
		// Order doesn't make the conditions different.
		{`
    {
      args       = "{}"
      conditions = [{ matcher = "a", op = "==", value = "1" }, { matcher = "b", op = "==", value = "2" }]
    },
    {
      args       = "{}"
      conditions = [{ matcher = "b", op = "==", value = "2" }, { matcher = "a", op = "==", value = "1" }]
    }`, `Rule 1 has the same conditions as rule 0`},
	} {
		resource.UnitTest(t, resource.TestCase{
			ProtoV6ProviderFactories: testProtoV6ProviderFactories,
			Steps:                    []resource.TestStep{{Config: remapConfig(ums.URL(), tc.rules), PlanOnly: true, ExpectError: regexp.MustCompile(regexp.QuoteMeta(tc.want))}},
		})
	}
	ums.withConfig(func() {
		if n := ums.remapState().writes; n != 0 {
			t.Errorf("%d writes from refused configurations", n)
		}
	})
}

// TestRemapConfig_ImportUIRules imports rules as the Remap screen writes
// them, kf_ui_* keys included, then takes them over.
func TestRemapConfig_ImportUIRules(t *testing.T) {
	ums := newFakeUMS(t)
	ums.withConfig(func() {
		s := ums.remapState()
		s.written = true
		s.rules = []fakeRemapRule{
			{ID: "8c1d", Enabled: true, Args: map[string]any{
				"kf_msg": []any{"$.log", "$.message"}, "kf_ui_name": "config 1", "kf_ui_fields": `{"message":{"paths":[]}}`,
			}, Conditions: []client.RemapCondition{{Matcher: "__kf_agent", Op: "==", Value: "fluent-bit"}}},
			{ID: "9e2f", Enabled: false, Args: map[string]any{},
				Conditions: []client.RemapCondition{{Matcher: "__kf_agent", Op: "==", Value: "otlp"}}},
		}
	})
	cfg := remapConfig(ums.URL(), `
    {
      args = jsonencode({
        kf_ui_fields = jsonencode({ message = { paths = [] } })
        kf_ui_name   = "config 1"
        kf_msg       = ["$.log", "$.message"]
      })
      conditions = [{ matcher = "__kf_agent", op = "==", value = "fluent-bit" }]
    },
    {
      enabled    = false
      args       = jsonencode({})
      conditions = [{ matcher = "__kf_agent", op = "==", value = "otlp" }]
    }`)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg, ResourceName: remapAddr, ImportState: true, ImportStateId: "nope", ExpectError: regexp.MustCompile(`Import with the ID "default"`)},
			{
				Config: cfg, ResourceName: remapAddr, ImportState: true, ImportStateId: "default",
				ImportStateCheck: func(s []*terraform.InstanceState) error {
					a := s[0].Attributes
					want := map[string]string{
						"id": "default", "managed": "false", "rules.#": "2", "rules.1.enabled": "false", "rules.1.args": "{}",
						"rules.0.args":                 `{"kf_msg":["$.log","$.message"],"kf_ui_fields":"{\"message\":{\"paths\":[]}}","kf_ui_name":"config 1"}`,
						"rules.0.conditions.0.matcher": "__kf_agent", "rules.0.conditions.0.value": "fluent-bit",
					}
					for k, v := range want {
						if a[k] != v {
							return fmt.Errorf("%s = %q, want %q", k, a[k], v)
						}
					}
					return nil
				},
				ImportStatePersist: true,
			},
			{
				// Only the lock changes.
				Config: cfg,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(remapAddr, plancheck.ResourceActionUpdate),
				}},
				Check: resource.TestCheckResourceAttr(remapAddr, "managed", "true"),
			},
			{Config: cfg, PlanOnly: true},
		},
	})
}

// TestRemapConfig_ImportNeverWritten: a remap config never written (config
// is null) imports as no rules.
func TestRemapConfig_ImportNeverWritten(t *testing.T) {
	ums := newFakeUMS(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config: remapConfig(ums.URL(), ""), ResourceName: remapAddr, ImportState: true, ImportStateId: "default",
			ImportStateCheck: func(s []*terraform.InstanceState) error {
				if n := s[0].Attributes["rules.#"]; n != "0" {
					return fmt.Errorf("rules.# = %s", n)
				}
				return nil
			},
		}},
	})
}

func TestRemapConfig_Lock(t *testing.T) {
	ums := newFakeUMS(t)
	rules := []map[string]any{{"enabled": true, "args": map[string]any{}, "conditions": []any{}}}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		CheckDestroy: func(*terraform.State) error {
			// Unlocked again: the UI can write.
			if resp := rawRemapWrite(t, ums.URL(), rules); strings.Contains(resp, "errors") {
				return fmt.Errorf("a write after destroy: %s", resp)
			}
			return nil
		},
		Steps: []resource.TestStep{{
			Config: remapConfig(ums.URL(), remapFluentBit),
			Check: func(*terraform.State) error {
				resp := rawRemapWrite(t, ums.URL(), rules)
				if !strings.Contains(resp, client.ConfigGraphQLCodeManagedByTerraform) {
					return fmt.Errorf("a write without the managed-by header: %s, want the lock's refusal", resp)
				}
				var err error
				ums.withConfig(func() {
					if s := ums.remapState(); len(s.rules) != 1 || s.writes != 1 {
						err = fmt.Errorf("the refused write changed the rules:\n%s", remapSummary(s))
					}
				})
				return err
			},
		}},
	})
}

func TestRemapConfig_Unavailable(t *testing.T) {
	ums := newFakeUMS(t)
	ums.capsUnavailable = map[string]string{"kloudfuse_remap_config": "logs stream disabled"}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config:      remapConfig(ums.URL(), remapFluentBit),
			PlanOnly:    true,
			ExpectError: regexp.MustCompile(`logs stream\s+disabled`),
		}},
	})
}

// hclString is s as an HCL quoted string.
func hclString(s string) string {
	b, _ := json.Marshal(s)
	q := strings.ReplaceAll(string(b), "${", "$${")
	return strings.ReplaceAll(q, "%{", "%%{")
}

// TestAccRemapConfig runs against a real install.
//
// CAUTION: the remap config is live and global; the ingester applies it to
// every incoming log. So the test reads the install's rules first and keeps
// them, unchanged and in order, in every configuration it applies, adding one
// harmless rule for an agent that doesn't exist (it matches nothing). Destroy
// clears every rule, so CheckDestroy puts the original rules back straight
// away (with their ids), and a cleanup does it again if the test fails
// earlier. Needs TF_ACC=1, an Admin token, and an install with the logs stream
// and config-mgmt-service's remap lock.
func TestAccRemapConfig(t *testing.T) {
	if os.Getenv("TF_ACC") == "" {
		t.Skip("acceptance test: set TF_ACC=1")
	}
	testAccPreCheck(t)
	c, err := client.New(client.Config{URL: strings.TrimSpace(testAccURL()), Token: os.Getenv(envToken)})
	if err != nil {
		t.Fatal(err)
	}
	caps, err := c.GetCapabilities(t.Context())
	if err != nil {
		t.Fatalf("reading capabilities: %v", err)
	}
	if rc := caps.Lookup("kloudfuse_remap_config", "resource"); rc == nil || !rc.Available {
		reason := "not listed (config-mgmt-service predates it)"
		if rc != nil && rc.Reason != nil {
			reason = *rc.Reason
		}
		t.Skipf("kloudfuse_remap_config is unavailable on this install: %s", reason)
	}
	orig, err := c.GetRemapConfig(t.Context())
	if err != nil {
		t.Fatalf("reading the remap config: %v", err)
	}
	original := orig.Rules()
	restore := func(ctx context.Context) error {
		rules := make([]map[string]any, 0, len(original))
		for _, r := range original {
			args := r.Args
			if len(args) == 0 {
				args = json.RawMessage(`{}`)
			}
			conds := r.Conditions
			if conds == nil {
				conds = []client.RemapCondition{}
			}
			rules = append(rules, map[string]any{"id": r.ID, "enabled": r.Enabled, "args": args, "conditions": conds})
		}
		return c.ConfigGraphQL(ctx,
			`mutation($config: RemapDocumentInput!) { updateRemapConfig(config: $config) { updatedAt } }`,
			map[string]any{"config": map[string]any{"rules": rules}}, "updateRemapConfig", nil)
	}
	t.Cleanup(func() {
		// t.Context() is canceled before cleanups run.
		ctx := context.WithoutCancel(t.Context())
		if err := restore(ctx); err != nil {
			t.Errorf("RESTORING THE ORIGINAL REMAP RULES FAILED; restore them by hand: %v", err)
		}
		_ = c.DetachManagedObject(ctx, client.ManagedTypeRemapConfig, client.RemapConfigMarkerName)
	})

	var existing strings.Builder
	for _, r := range original {
		// Normalized, as state holds it, so import verifies.
		args, err := normalizeRemapArgs(string(r.Args))
		if err != nil {
			t.Fatalf("rule %s: %v", r.ID, err)
		}
		fmt.Fprintf(&existing, "\n    {\n      enabled    = %v\n      args       = %s\n      conditions = [", r.Enabled, hclString(args))
		for i, cd := range r.Conditions {
			if i > 0 {
				existing.WriteString(", ")
			}
			fmt.Fprintf(&existing, "{ matcher = %s, op = %s, value = %s }", hclString(cd.Matcher), hclString(cd.Op), hclString(cd.Value))
		}
		existing.WriteString("]\n    },")
	}
	agent := fmt.Sprintf("tf-acc-no-such-agent-%d", time.Now().UnixNano())
	cfg := func(enabled bool, path string) string {
		return `
resource "kloudfuse_remap_config" "test" {
  rules = [` + existing.String() + `
    {
      enabled    = ` + fmt.Sprint(enabled) + `
      args       = jsonencode({ kf_msg = ["` + path + `"] })
      conditions = [{ matcher = "__kf_agent", op = "==", value = "` + agent + `" }]
    },
  ]
}
`
	}
	n := fmt.Sprint(len(original) + 1)
	var steps []resource.TestStep
	if len(original) > 0 {
		// Create refuses to replace existing rules: import them first.
		steps = append(steps, resource.TestStep{Config: cfg(true, "$.tf_acc_message"), ResourceName: remapAddr,
			ImportState: true, ImportStateId: "default", ImportStatePersist: true})
	}
	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		CheckDestroy: func(*terraform.State) error {
			got, err := c.GetRemapConfig(t.Context())
			restoreErr := restore(t.Context())
			switch {
			case err != nil:
				return err
			case len(got.Rules()) != 0:
				return fmt.Errorf("destroy left %d rules", len(got.Rules()))
			}
			return restoreErr
		},
		Steps: append(steps,
			resource.TestStep{
				Config: cfg(true, "$.tf_acc_message"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(remapAddr, "managed", "true"),
					resource.TestCheckResourceAttr(remapAddr, "rules.#", n),
					func(*terraform.State) error {
						// The same document, without the managed-by header: refused, so nothing changes.
						var rules []map[string]any
						got, err := c.GetRemapConfig(t.Context())
						if err != nil {
							return err
						}
						for _, r := range got.Rules() {
							rules = append(rules, map[string]any{"id": r.ID, "enabled": r.Enabled, "args": r.Args, "conditions": r.Conditions})
						}
						body, _ := json.Marshal(map[string]any{
							"query":     `mutation($config: RemapDocumentInput!) { updateRemapConfig(config: $config) { updatedAt } }`,
							"variables": map[string]any{"config": map[string]any{"rules": rules}},
						})
						if code, resp := rawRequest(t, "POST", "/config/graph/api", body); code != 200 || !strings.Contains(resp, client.ConfigGraphQLCodeManagedByTerraform) {
							return fmt.Errorf("a write without the managed-by header: %d %s, want the lock's refusal", code, resp)
						}
						return nil
					},
				),
			},
			resource.TestStep{Config: cfg(true, "$.tf_acc_message"), PlanOnly: true},
			resource.TestStep{Config: cfg(true, "$.tf_acc_msg"), Check: resource.TestCheckResourceAttr(remapAddr, "rules."+fmt.Sprint(len(original))+".args", `{"kf_msg":["$.tf_acc_msg"]}`)},
			resource.TestStep{Config: cfg(false, "$.tf_acc_msg"), Check: resource.TestCheckResourceAttr(remapAddr, "rules."+fmt.Sprint(len(original))+".enabled", "false")},
			resource.TestStep{ResourceName: remapAddr, ImportState: true, ImportStateId: "default", ImportStateVerify: true},
		),
	})
}

// Numbers compare exactly: two integers float64 can't tell apart differ,
// while two spellings of one number don't.
func TestRemapArgsEquivalent_ExactNumbers(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		want bool
	}{
		{`{"n":9007199254740992}`, `{"n":9007199254740993}`, false},
		{`{"n":1}`, `{"n":1.0}`, true},
		{`{"n":1}`, `{"n":1e0}`, true},
		{`{"n":1}`, `{"n":"1"}`, false},
		{`{"a":[1,2]}`, `{ "a" : [1, 2] }`, true},
		{`{"n":1e1000000}`, `{"n":10e999999}`, true},
		{`{"n":1e1000000}`, `{"n":1e1000001}`, false},
		{`{"n":-0.0}`, `{"n":0}`, true},
		{`{"n":120}`, `{"n":1.2e2}`, true},
	} {
		if got := remapArgsEquivalent(tc.a, tc.b); got != tc.want {
			t.Errorf("remapArgsEquivalent(%s, %s) = %v, want %v", tc.a, tc.b, got, tc.want)
		}
	}
}

// args = "null" (accepted as no args) is sent as {}, which the server takes.
func TestRemapConfig_NullArgsSentAsEmptyObject(t *testing.T) {
	ums := newFakeUMS(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config: remapConfig(ums.URL(), `{
      args       = "null"
      conditions = [{ matcher = "__kf_agent", op = "==", value = "fluent-bit" }]
    }`),
		}},
	})
}

func TestCanonicalJSONNumber_Bounded(t *testing.T) {
	if got := canonicalJSONNumber("1e1000000"); got != "1e1000000" {
		t.Fatalf("canonicalJSONNumber(1e1000000) = %.40q, want it unexpanded", got)
	}
}
