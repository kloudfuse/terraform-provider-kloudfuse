package provider

import (
	"encoding/json"
	"fmt"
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

const llmPriceAddr = "kloudfuse_llm_model_price.test"

func llmPriceConfig(url, body string) string {
	return providerConfig(url) + `
resource "kloudfuse_llm_model_price" "test" {
` + body + `}
`
}

func checkPrices(ums *fakeUMS, fn func(p *fakePrices) error) resource.TestCheckFunc {
	return func(*terraform.State) (err error) {
		ums.withPrices(func(p *fakePrices) { err = fn(p) })
		return err
	}
}

func expectUserPrice(ums *fakeUMS, name, pattern string, rates [4]int64) resource.TestCheckFunc {
	return checkPrices(ums, func(p *fakePrices) error {
		row, ok := p.user[name]
		if !ok || row.pattern != pattern || row.rates != rates {
			return fmt.Errorf("user price of %q = %+v (set %v), want %s %v", name, row, ok, pattern, rates)
		}
		return nil
	})
}

const llmUpsertMutation = `mutation($input: GenaiModelPriceInput!) { upsertGenaiModelPrice(input: $input) { version } }`

func TestLlmModelPrice_Lifecycle(t *testing.T) {
	ums := newFakeUMS(t)
	body := func(rates string) string { return "  model_name = \"acme.llm-1\"\n" + rates }
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		CheckDestroy: func(*terraform.State) error {
			var err error
			ums.withPrices(func(p *fakePrices) {
				if len(p.user) != 0 {
					err = fmt.Errorf("user prices left: %v", p.user)
				}
			})
			if ums.isMarked(client.ManagedTypeLlmModelPrice, "acme.llm-2") {
				return fmt.Errorf("marker left")
			}
			return err
		},
		Steps: []resource.TestStep{
			{
				Config: llmPriceConfig(ums.URL(), body("  input_per_token = 300\n  output_per_token = 1500\n")),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(llmPriceAddr, "match_pattern", `acme\.llm-1`),
					resource.TestCheckResourceAttr(llmPriceAddr, "cache_read_per_token", "0"),
					resource.TestCheckResourceAttr(llmPriceAddr, "overrides_builtin", "false"),
					resource.TestCheckResourceAttr(llmPriceAddr, "managed", "true"),
					expectUserPrice(ums, "acme.llm-1", `acme\.llm-1`, [4]int64{300, 1500, 0, 0}),
					expectMarked(ums, client.ManagedTypeLlmModelPrice, "acme.llm-1"),
				),
			},
			{Config: llmPriceConfig(ums.URL(), body("  input_per_token = 300\n  output_per_token = 1500\n")), PlanOnly: true},
			{
				Config:           llmPriceConfig(ums.URL(), body("  match_pattern = \"acme[.]llm\"\n  input_per_token = 0\n  output_per_token = 1000000000\n  cache_read_per_token = 30\n  cache_write_per_token = 375\n")),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(llmPriceAddr, plancheck.ResourceActionUpdate)}},
				Check:            expectUserPrice(ums, "acme.llm-1", `acme[.]llm`, [4]int64{0, 1000000000, 30, 375}),
			},
			{ResourceName: llmPriceAddr, ImportState: true, ImportStateId: "acme.llm-1", ImportStateVerify: true, ImportStateVerifyIdentifierAttribute: "model_name"},
			{
				// Unset match_pattern: back to the default.
				Config: llmPriceConfig(ums.URL(), body("  input_per_token = 1\n  output_per_token = 2\n")),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(llmPriceAddr, "match_pattern", `acme\.llm-1`),
					expectUserPrice(ums, "acme.llm-1", `acme\.llm-1`, [4]int64{1, 2, 0, 0}),
				),
			},
			{
				// A new name replaces the price.
				Config:           llmPriceConfig(ums.URL(), "  model_name = \"acme.llm-2\"\n  input_per_token = 1\n  output_per_token = 2\n"),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(llmPriceAddr, plancheck.ResourceActionDestroyBeforeCreate)}},
				Check: resource.ComposeAggregateTestCheckFunc(
					checkPrices(ums, func(p *fakePrices) error {
						if _, ok := p.user["acme.llm-1"]; ok || len(p.user) != 1 {
							return fmt.Errorf("user prices: %v", p.user)
						}
						return nil
					}),
					func(*terraform.State) error {
						if ums.isMarked(client.ManagedTypeLlmModelPrice, "acme.llm-1") {
							return fmt.Errorf("the replaced price's marker is left")
						}
						return nil
					},
				),
			},
		},
	})
}

// A price for a built-in model replaces it; destroying it brings the
// built-in price back.
func TestLlmModelPrice_OverrideBuiltin(t *testing.T) {
	ums := newFakeUMS(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		CheckDestroy: checkPrices(ums, func(p *fakePrices) error {
			if row := p.row("gpt-4o"); row == nil || row["source"] != "builtin" {
				return fmt.Errorf("after destroy: %v", row)
			}
			return nil
		}),
		Steps: []resource.TestStep{{
			Config: llmPriceConfig(ums.URL(), "  model_name = \"gpt-4o\"\n  input_per_token = 200\n  output_per_token = 800\n"),
			Check: resource.ComposeAggregateTestCheckFunc(
				resource.TestCheckResourceAttr(llmPriceAddr, "overrides_builtin", "true"),
				resource.TestCheckResourceAttr(llmPriceAddr, "match_pattern", "gpt-4o"),
				expectUserPrice(ums, "gpt-4o", "gpt-4o", [4]int64{200, 800, 0, 0}),
			),
		}},
	})
}

// A model whose price was set in the UI can't be created over: import it.
func TestLlmModelPrice_AlreadySet(t *testing.T) {
	ums := newFakeUMS(t)
	ums.withPrices(func(p *fakePrices) { p.user["mine"] = fakePriceRow{pattern: "mine", rates: [4]int64{1, 2, 3, 4}} })
	cfg := llmPriceConfig(ums.URL(), "  model_name = \"mine\"\n  input_per_token = 1\n  output_per_token = 2\n  cache_read_per_token = 3\n  cache_write_per_token = 4\n")
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg, ExpectError: regexp.MustCompile(`(?s)already has a price.*terraform import <address> 'mine'`)},
			{
				Config: cfg, ResourceName: llmPriceAddr, ImportState: true, ImportStateId: "mine", ImportStatePersist: true,
				ImportStateCheck: func(s []*terraform.InstanceState) error {
					if a := s[0].Attributes; a["cache_write_per_token"] != "4" || a["managed"] != "false" {
						return fmt.Errorf("imported: %v", a)
					}
					return nil
				},
			},
			{Config: cfg, Check: expectMarked(ums, client.ManagedTypeLlmModelPrice, "mine")},
			{Config: cfg, PlanOnly: true},
		},
	})
}

func TestLlmModelPrice_ImportErrors(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := llmPriceConfig(ums.URL(), "  model_name = \"x\"\n  input_per_token = 1\n  output_per_token = 2\n")
	for _, tc := range []struct{ id, want string }{
		{"a/b", `Invalid import ID`},
		{" x", `Invalid import ID`},
		// A built-in model has no user price to import.
		{"gpt-4o", `Cannot import non-existent remote object`},
		{"nothing", `Cannot import non-existent remote object`},
	} {
		resource.UnitTest(t, resource.TestCase{
			ProtoV6ProviderFactories: testProtoV6ProviderFactories,
			Steps: []resource.TestStep{{
				Config: cfg, ResourceName: llmPriceAddr, ImportState: true, ImportStateId: tc.id,
				ExpectError: regexp.MustCompile(tc.want),
			}},
		})
	}
}

// Removed outside Terraform (once detached): the next plan sets it again,
// even for a built-in model, whose built-in price shows through meanwhile.
func TestLlmModelPrice_DeletedOutsideTerraform(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := llmPriceConfig(ums.URL(), "  model_name = \"claude-sonnet-4\"\n  input_per_token = 1\n  output_per_token = 2\n")
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg},
			{
				PreConfig: func() {
					ums.detachMarker(client.ManagedTypeLlmModelPrice, "claude-sonnet-4")
					resp := rawAgentGraph(t, ums, `mutation($modelName: String!) { deleteGenaiModelPrice(modelName: $modelName) { version } }`,
						map[string]any{"modelName": "claude-sonnet-4"})
					if strings.Contains(resp, "errors") {
						t.Fatalf("deleting: %s", resp)
					}
				},
				Config: cfg,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(llmPriceAddr, plancheck.ResourceActionCreate),
				}},
				Check: expectUserPrice(ums, "claude-sonnet-4", "claude-sonnet-4", [4]int64{1, 2, 0, 0}),
			},
		},
	})
}

// A locked price refuses writes without the managed-by header (as from the
// UI), and accepts them once detached; the edit shows as drift.
func TestLlmModelPrice_LockRefusesRawWrites(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := llmPriceConfig(ums.URL(), "  model_name = \"acme\"\n  input_per_token = 1\n  output_per_token = 2\n")
	in := map[string]any{"input": map[string]any{"modelName": "acme", "inputPerToken": "9", "outputPerToken": "9",
		"cacheReadPerToken": "0", "cacheWritePerToken": "0"}}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: cfg,
				Check: func(*terraform.State) error {
					for _, q := range []struct {
						query string
						vars  map[string]any
					}{
						{llmUpsertMutation, in},
						{`mutation($modelName: String!) { deleteGenaiModelPrice(modelName: $modelName) { version } }`, map[string]any{"modelName": "acme"}},
					} {
						if resp := rawAgentGraph(t, ums, q.query, q.vars); !strings.Contains(resp, client.ConfigGraphQLCodeManagedByTerraform) {
							return fmt.Errorf("a write without the header: %s, want the lock's refusal", resp)
						}
					}
					return expectUserPrice(ums, "acme", "acme", [4]int64{1, 2, 0, 0})(nil)
				},
			},
			{
				PreConfig: func() {
					ums.detachMarker(client.ManagedTypeLlmModelPrice, "acme")
					if resp := rawAgentGraph(t, ums, llmUpsertMutation, in); strings.Contains(resp, "errors") {
						t.Fatalf("an upsert after the detach: %s", resp)
					}
				},
				Config:             cfg,
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
			{
				Config: cfg,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(llmPriceAddr, "managed", "true"),
					expectMarked(ums, client.ManagedTypeLlmModelPrice, "acme"),
					expectUserPrice(ums, "acme", "acme", [4]int64{1, 2, 0, 0}),
				),
			},
		},
	})
}

func TestLlmModelPrice_Validation(t *testing.T) {
	ums := newFakeUMS(t)
	rates := "  input_per_token = 1\n  output_per_token = 2\n"
	for _, tc := range []struct{ body, want string }{
		{"  model_name = \"a/b\"\n" + rates, `contain "/"`},
		{"  model_name = \" a\"\n" + rates, `whitespace`},
		{"  model_name = \"\"\n" + rates, `must not be blank`},
		{"  model_name = \"a\"\n  input_per_token = -1\n  output_per_token = 2\n", `between 0 and 1000000000`},
		{"  model_name = \"a\"\n  input_per_token = 1\n  output_per_token = 1000000001\n", `between 0 and 1000000000`},
		{"  model_name = \"a\"\n  cache_read_per_token = 1000000001\n" + rates, `between 0 and 1000000000`},
		{"  model_name = \"a\"\n  match_pattern = \"(\"\n" + rates, `doesn't compile`},
		{"  model_name = \"a\"\n  match_pattern = \" \"\n" + rates, `must not be blank`},
		{"  model_name = \"a\"\n  input_per_token = 1\n", `"output_per_token" is required`},
	} {
		resource.UnitTest(t, resource.TestCase{
			ProtoV6ProviderFactories: testProtoV6ProviderFactories,
			Steps: []resource.TestStep{{
				Config:      llmPriceConfig(ums.URL(), tc.body),
				PlanOnly:    true,
				ExpectError: regexp.MustCompile(tc.want),
			}},
		})
	}
}

func TestLlmModelPrice_Unavailable(t *testing.T) {
	ums := newFakeUMS(t)
	ums.capsUnavailable = map[string]string{"kloudfuse_llm_model_price": "agentic is disabled"}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config:      llmPriceConfig(ums.URL(), "  model_name = \"a\"\n  input_per_token = 1\n  output_per_token = 2\n"),
			PlanOnly:    true,
			ExpectError: regexp.MustCompile(`agentic is\s+disabled`),
		}},
	})
}

// TestAccLlmModelPrice runs against a real install: a price for a model name
// no built-in price has (random suffix), the lock against writes without the
// Terraform header, an admin detach and an edit from outside Terraform
// (drift), in-place changes, import, and a replacement. It doesn't touch a
// built-in model's price: replacing one would change every cost on the
// install while the test runs. Needs TF_ACC=1, an Admin token, and an
// install with agent-query-service's lock and LLM Observability enabled.
func TestAccLlmModelPrice(t *testing.T) {
	if os.Getenv("TF_ACC") == "" {
		t.Skip("acceptance test: set TF_ACC=1")
	}
	testAccPreCheck(t)
	testAccCapability(t, "kloudfuse_llm_model_price")
	name := fmt.Sprintf("tf-acc-model-%d", time.Now().UnixNano())
	cfg := func(name string, in int64, pattern string) string {
		p := ""
		if pattern != "" {
			p = fmt.Sprintf("  match_pattern = %q\n", pattern)
		}
		return fmt.Sprintf(`
resource "kloudfuse_llm_model_price" "test" {
  model_name       = %q
  input_per_token  = %d
  output_per_token = 2000
%s}
`, name, in, p)
	}
	agentGraph := func(query string, vars map[string]any) string {
		t.Helper()
		body, _ := json.Marshal(map[string]any{"query": query, "variables": vars})
		code, resp := rawRequest(t, "POST", client.AgentGraphQLPath, body)
		if code != 200 {
			t.Fatalf("%s: %d %s", query, code, resp)
		}
		return resp
	}
	upsert := map[string]any{"input": map[string]any{"modelName": name, "inputPerToken": "7", "outputPerToken": "7",
		"cacheReadPerToken": "0", "cacheWritePerToken": "0"}}
	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: cfg(name, 100, ""),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(llmPriceAddr, "managed", "true"),
					resource.TestCheckResourceAttr(llmPriceAddr, "overrides_builtin", "false"),
					resource.TestCheckResourceAttr(llmPriceAddr, "match_pattern", regexp.QuoteMeta(name)),
					func(*terraform.State) error {
						if resp := agentGraph(llmUpsertMutation, upsert); !strings.Contains(resp, client.ConfigGraphQLCodeManagedByTerraform) {
							return fmt.Errorf("an upsert without the managed-by header: %s, want the lock's refusal", resp)
						}
						return nil
					},
				),
			},
			{Config: cfg(name, 100, ""), PlanOnly: true},
			{
				PreConfig: func() {
					if code, body := rawRequest(t, "DELETE", "/rbac/managed-objects/"+client.ManagedTypeLlmModelPrice+"/"+name, nil); code != 204 {
						t.Fatalf("detaching: %d %s", code, body)
					}
					if resp := agentGraph(llmUpsertMutation, upsert); strings.Contains(resp, "errors") {
						t.Fatalf("upserting after the detach: %s", resp)
					}
				},
				Config:             cfg(name, 100, ""),
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
			{Config: cfg(name, 150, "tf-acc-model-[0-9]+"), Check: resource.ComposeAggregateTestCheckFunc(
				resource.TestCheckResourceAttr(llmPriceAddr, "managed", "true"),
				resource.TestCheckResourceAttr(llmPriceAddr, "input_per_token", "150"),
				resource.TestCheckResourceAttr(llmPriceAddr, "match_pattern", "tf-acc-model-[0-9]+"),
			)},
			{ResourceName: llmPriceAddr, ImportState: true, ImportStateId: name, ImportStateVerify: true, ImportStateVerifyIdentifierAttribute: "model_name"},
			{Config: cfg(name+"-b", 150, ""), Check: resource.TestCheckResourceAttr(llmPriceAddr, "model_name", name+"-b")},
		},
	})
}
