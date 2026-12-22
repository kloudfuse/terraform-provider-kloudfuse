package provider

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/terraform"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

const policyAddr = "kloudfuse_policy.test"

func TestPolicyResource_Lifecycle(t *testing.T) {
	ums := newFakeUMS(t)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		CheckDestroy: func(*terraform.State) error {
			if _, ok := ums.policy("payments-read"); ok {
				return fmt.Errorf("policy still exists after destroy")
			}
			return nil
		},
		Steps: []resource.TestStep{
			// Create a custom policy with a filter.
			{
				Config: providerConfig(ums.URL()) + `
resource "kloudfuse_policy" "test" {
  name    = "payments-read"
  streams = ["metrics", "logs"]
  filters = [
    { key = "service", op = "=", value = "payments" },
  ]
}
`,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(policyAddr, "id", "payments-read"),
					resource.TestCheckResourceAttr(policyAddr, "type", "custom"),
					resource.TestCheckResourceAttr(policyAddr, "streams.#", "2"),
					resource.TestCheckTypeSetElemAttr(policyAddr, "streams.*", "logs"),
					resource.TestCheckTypeSetElemAttr(policyAddr, "streams.*", "metrics"),
					resource.TestCheckResourceAttr(policyAddr, "filters.0.key", "service"),
					func(*terraform.State) error {
						p, ok := ums.policy("payments-read")
						if !ok {
							return fmt.Errorf("not stored")
						}
						// Streams are written as one sorted kf_stream filter, first.
						want := client.PolicyFilter{Key: "kf_stream", Op: "=~", Value: "logs|metrics"}
						if p.Scope == nil || len(p.Scope.Filters) != 2 || p.Scope.Filters[0] != want {
							return fmt.Errorf("stored scope = %+v", p.Scope)
						}
						return nil
					},
				),
			},
			// Update in place: add a stream and a filter.
			{
				Config: providerConfig(ums.URL()) + `
resource "kloudfuse_policy" "test" {
  name    = "payments-read"
  streams = ["metrics", "logs", "apm"]
  filters = [
    { key = "service", op = "=", value = "payments" },
    { key = "env", op = "=~", value = "prod|staging" },
  ]
}
`,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(policyAddr, "streams.#", "3"),
					resource.TestCheckResourceAttr(policyAddr, "filters.#", "2"),
					resource.TestCheckResourceAttr(policyAddr, "filters.1.value", "prod|staging"),
				),
			},
			// Import by name reproduces the same state.
			{
				ResourceName:      policyAddr,
				ImportState:       true,
				ImportStateId:     "payments-read",
				ImportStateVerify: true,
			},
		},
	})

	if ums.writesWithoutHeader != 0 {
		t.Errorf("%d writes were sent without %s", ums.writesWithoutHeader, client.HeaderManagedBy)
	}
}

func TestPolicyResource_AllTypeNoFilters(t *testing.T) {
	ums := newFakeUMS(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config: providerConfig(ums.URL()) + `
resource "kloudfuse_policy" "test" {
  name    = "everything"
  type    = "all"
  streams = ["logs", "metrics", "apm", "events", "rum"]
}
`,
			Check: resource.ComposeAggregateTestCheckFunc(
				resource.TestCheckResourceAttr(policyAddr, "type", "all"),
				resource.TestCheckNoResourceAttr(policyAddr, "filters"),
			),
		}},
	})
}

func TestPolicyResource_FiltersNeedCustom(t *testing.T) {
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config: providerConfig("https://kfuse.example.com") + `
resource "kloudfuse_policy" "test" {
  name    = "bad"
  type    = "all"
  streams = ["logs"]
  filters = [{ key = "service", op = "=", value = "x" }]
}
`,
			PlanOnly:    true,
			ExpectError: regexp.MustCompile(`Only type = "custom" policies can have filters`),
		}},
	})
}

func TestPolicyResource_Validation(t *testing.T) {
	cases := map[string]struct{ body, want string }{
		"no streams":        {`streams = []`, `at least 1`},
		"pipe in stream":    {`streams = ["logs|metrics"]`, `must contain only letters`},
		"regex in stream":   {`streams = ["logs.*"]`, `must contain only letters`},
		"empty stream":      {`streams = [""]`, `must contain only letters`},
		"slash in name":     {`name = "a/b"` + "\n" + `streams = ["logs"]`, `must not contain "/"`},
		"reserved name":     {`name = "new"` + "\n" + `streams = ["logs"]`, `value must be none of`},
		"dot name":          {`name = "."` + "\n" + `streams = ["logs"]`, `value must be none of`},
		"dot-dot name":      {`name = ".."` + "\n" + `streams = ["logs"]`, `value must be none of`},
		"padded name":       {`name = " ops"` + "\n" + `streams = ["logs"]`, `must not start or end with whitespace`},
		"nbsp-padded name":  {"name = \"\u00a0ops\"\n" + `streams = ["logs"]`, `must not start or end with whitespace`},
		"kf_stream as data": {`streams = ["logs"]` + "\n" + `filters = [{ key = "kf_stream", op = "=", value = "x" }]`, `kf_stream`},
		"bad op":            {`streams = ["logs"]` + "\n" + `filters = [{ key = "a", op = "==", value = "x" }]`, `value must be one of`},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: testProtoV6ProviderFactories,
				Steps: []resource.TestStep{{
					Config: providerConfig("https://kfuse.example.com") + `
resource "kloudfuse_policy" "test" {
  ` + nameLine(tc.body) + tc.body + `
}
`,
					PlanOnly:    true,
					ExpectError: regexp.MustCompile(tc.want),
				}},
			})
		})
	}
}

// A policy changed outside Terraform (for example in the UI) shows as drift
// and the next apply restores the configured scope.
func TestPolicyResource_DriftIsCorrected(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := providerConfig(ums.URL()) + `
resource "kloudfuse_policy" "test" {
  name    = "payments-read"
  streams = ["logs"]
  filters = [{ key = "service", op = "=", value = "payments" }]
}
`
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg},
			{
				PreConfig: func() {
					ums.setPolicy(client.Policy{Name: "payments-read", Scope: &client.PolicyScope{
						Type: "custom",
						Filters: []client.PolicyFilter{
							{Key: "kf_stream", Op: "=~", Value: "logs|metrics"},
							{Key: "service", Op: "=", Value: "billing"},
						},
					}})
				},
				Config:             cfg,
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
			{
				Config: cfg,
				Check: func(*terraform.State) error {
					p, _ := ums.policy("payments-read")
					if p.Scope.Filters[0].Value != "logs" || p.Scope.Filters[1].Value != "payments" {
						return fmt.Errorf("drift not corrected: %+v", p.Scope.Filters)
					}
					return nil
				},
			},
		},
	})
}

// A policy written by the UI with streams in a different order, and an
// unrecognised stream, imports with no diff.
func TestPolicyResource_ImportUIPolicy(t *testing.T) {
	ums := newFakeUMS(t)
	ums.setPolicy(client.Policy{Name: "ui-made", Scope: &client.PolicyScope{
		Type: "custom",
		Filters: []client.PolicyFilter{
			{Key: "kf_stream", Op: "=~", Value: "rum|llm|apm"},
			{Key: "team", Op: "=", Value: "web"},
		},
	}})
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: providerConfig(ums.URL()) + `
import {
  to = kloudfuse_policy.test
  id = "ui-made"
}

resource "kloudfuse_policy" "test" {
  name    = "ui-made"
  streams = ["apm", "llm", "rum"]
  filters = [{ key = "team", op = "=", value = "web" }]
}
`,
				PlanOnly: false,
				Check:    resource.TestCheckResourceAttr(policyAddr, "streams.#", "3"),
			},
		},
	})
}

func TestPolicyResource_CreateExistingSuggestsImport(t *testing.T) {
	ums := newFakeUMS(t)
	ums.setPolicy(client.Policy{Name: "taken", Scope: &client.PolicyScope{
		Type: "all", Filters: []client.PolicyFilter{{Key: "kf_stream", Op: "=~", Value: "logs"}},
	}})
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config: providerConfig(ums.URL()) + `
resource "kloudfuse_policy" "test" {
  name    = "taken"
  streams = ["logs"]
}
`,
			ExpectError: regexp.MustCompile(`(?s)already exists.*terraform import`),
		}},
	})
}

func TestPolicyResource_DeletedOutsideIsRecreated(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := providerConfig(ums.URL()) + `
resource "kloudfuse_policy" "test" {
  name    = "gone"
  streams = ["logs"]
}
`
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg},
			{
				PreConfig: func() {
					ums.mu.Lock()
					delete(ums.policies, "gone")
					ums.mu.Unlock()
				},
				Config: cfg,
				Check: func(*terraform.State) error {
					if _, ok := ums.policy("gone"); !ok {
						return fmt.Errorf("not recreated")
					}
					return nil
				},
			},
		},
	})
}

// TestAccPolicyResource creates, updates, imports and destroys a real policy.
// Needs TF_ACC=1, KLOUDFUSE_URL and an admin KLOUDFUSE_TOKEN.
func TestAccPolicyResource(t *testing.T) {
	name := fmt.Sprintf("tf-acc-%d", time.Now().UnixNano())
	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: `
resource "kloudfuse_policy" "test" {
  name    = "` + name + `"
  streams = ["logs", "metrics"]
  filters = [{ key = "kube_namespace", op = "=", value = "tf-acc" }]
}
`,
				Check: resource.TestCheckResourceAttr(policyAddr, "streams.#", "2"),
			},
			{
				Config: `
resource "kloudfuse_policy" "test" {
  name    = "` + name + `"
  type    = "all"
  streams = ["logs"]
}
`,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(policyAddr, "type", "all"),
					resource.TestCheckNoResourceAttr(policyAddr, "filters"),
				),
			},
			{ResourceName: policyAddr, ImportState: true, ImportStateId: name, ImportStateVerify: true},
		},
	})
}

// Names with characters that need escaping reach the API as one segment,
// escaped once, through create, update, import and destroy.
func TestPolicyResource_NameNeedsEscaping(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := func(streams string) string {
		return providerConfig(ums.URL()) + `
resource "kloudfuse_policy" "test" {
  name    = "payments read 100%"
  streams = [` + streams + `]
}
`
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		CheckDestroy: func(*terraform.State) error {
			if _, ok := ums.policy("payments read 100%"); ok {
				return fmt.Errorf("policy still exists after destroy")
			}
			return nil
		},
		Steps: []resource.TestStep{
			{Config: cfg(`"logs"`), Check: resource.TestCheckResourceAttr(policyAddr, "id", "payments read 100%")},
			{Config: cfg(`"logs", "apm"`), Check: resource.TestCheckResourceAttr(policyAddr, "streams.#", "2")},
			{ResourceName: policyAddr, ImportState: true, ImportStateId: "payments read 100%", ImportStateVerify: true},
		},
	})
}

// filters = [] stays an empty list: no inconsistent result after apply and
// no diff on the next plan (the test framework checks both).
func TestPolicyResource_EmptyFiltersList(t *testing.T) {
	ums := newFakeUMS(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: providerConfig(ums.URL()) + `
resource "kloudfuse_policy" "test" {
  name    = "empty-filters"
  streams = ["logs"]
  filters = []
}
`,
				Check: resource.TestCheckResourceAttr(policyAddr, "filters.#", "0"),
			},
			// Dropping the attribute is also stable (null).
			{
				Config: providerConfig(ums.URL()) + `
resource "kloudfuse_policy" "test" {
  name    = "empty-filters"
  streams = ["logs"]
}
`,
				Check: resource.TestCheckNoResourceAttr(policyAddr, "filters"),
			},
		},
	})
}

// If the read-back after a successful create fails, the policy is still in
// state (tainted), so the next apply replaces it rather than failing with
// "already exists".
func TestPolicyResource_ReadBackFailureKeepsState(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := providerConfig(ums.URL()) + `
resource "kloudfuse_policy" "test" {
  name    = "flaky"
  streams = ["logs"]
}
`
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				PreConfig: func() {
					ums.mu.Lock()
					ums.failGets = 1
					ums.mu.Unlock()
				},
				Config:      cfg,
				ExpectError: regexp.MustCompile(`Failed to read policy after write`),
			},
			{
				Config: cfg,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(policyAddr, "id", "flaky"),
					func(*terraform.State) error {
						if _, ok := ums.policy("flaky"); !ok {
							return fmt.Errorf("policy missing after recovery")
						}
						return nil
					},
				),
			},
		},
	})
}

// The state saved before the read-back has managed known (false): an unknown
// left in it makes Terraform add "Provider returned invalid result object
// after apply" to the read error.
func TestPolicyResource_EarlySaveHasKnownManaged(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := providerConfig(ums.URL()) + `
resource "kloudfuse_policy" "test" {
  name    = "flaky"
  streams = ["logs"]
}
`
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		ErrorCheck: func(err error) error {
			msg := strings.Join(strings.Fields(err.Error()), " ")
			if strings.Contains(msg, "Failed to read policy after write") && !strings.Contains(msg, "invalid result object") {
				return nil
			}
			return err
		},
		Steps: []resource.TestStep{
			{
				PreConfig: func() {
					ums.mu.Lock()
					ums.failGets = 1
					ums.mu.Unlock()
				},
				Config: cfg,
			},
		},
	})
}

// nameLine adds a default name unless the case sets its own.
func nameLine(body string) string {
	if regexp.MustCompile(`(?m)^\s*name\s*=`).MatchString(body) {
		return ""
	}
	return "name = \"x\"\n  "
}

// A stream named twice by the server, in one filter or in two, is read once:
// a set can't hold duplicates, and Terraform refuses the read otherwise.
func TestPolicyResource_DuplicateStreamsReadOnce(t *testing.T) {
	var m PolicyResourceModel
	diags := m.fromAPI(&client.Policy{Name: "p", Scope: &client.PolicyScope{Type: client.PolicyTypeCustom, Filters: []client.PolicyFilter{
		{Key: client.PolicyStreamKey, Op: "=~", Value: "logs|metrics|logs"},
		{Key: client.PolicyStreamKey, Op: "=~", Value: "metrics|apm"},
	}}})
	if diags.HasError() {
		t.Fatal(diags)
	}
	var got []string
	diags = m.Streams.ElementsAs(context.Background(), &got, false)
	if diags.HasError() {
		t.Fatal(diags)
	}
	sort.Strings(got)
	if strings.Join(got, ",") != "apm,logs,metrics" {
		t.Errorf("streams = %v", got)
	}
}

// A policy from before streams were required doesn't read, with a message
// saying why, rather than failing the streams validator after import.
func TestPolicyResource_NoStreamsExplained(t *testing.T) {
	var m PolicyResourceModel
	diags := m.fromAPI(&client.Policy{Name: "old", Scope: &client.PolicyScope{Type: client.PolicyTypeAll}})
	if !diags.HasError() || !strings.Contains(diags.Errors()[0].Detail(), "predates that") {
		t.Fatalf("diags = %v", diags)
	}
}
