package provider

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

const pipelinesAddr = "kloudfuse_log_pipelines.test"

func pipelinesConfig(url, pipelines string) string {
	return providerConfig(url) + `
resource "kloudfuse_log_pipelines" "test" {
  pipelines = [` + pipelines + `]
}
`
}

const (
	// pipeWeb parses nginx lines and tags them "web".
	pipeWeb = `
    {
      name       = "web"
      conditions = [{ matcher = "#source", op = "==", value = "nginx" }]
      rules = [
        { grok = { patterns = ["%%{IP:client} %%{WORD:method} %%{NOTSPACE:path} %%{INT:status}"] } },
        { transform = { op = "SET", target = "@area", from = "@path", regex = "^/(\\w+).*", value = "$1" }, description = "first path segment" },
        { add_tag = { tag = "web" } },
      ]
    }`
	// pipeWebErrors reads the tag pipeWeb adds, so it must run below it.
	pipeWebErrors = `
    {
      name       = "web-errors"
      conditions = [{ matcher = "__kf_tags", op = "in", value = "web" }]
      rules = [
        { set_log_level = { chain = [{ kind = "FACET", value = "level" }, { kind = "LITERAL", value = "ERROR" }] } },
      ]
    }`
	pipeHealth = `
    {
      name       = "drop-health"
      conditions = [{ matcher = "@path", op = "==", value = "/healthz" }]
      rules      = [{ drop_log_line = {} }]
    }`
)

// checkOps checks the fake's writes, in order, as "op name" joined by commas.
func checkOps(ums *fakeUMS, want string) resource.TestCheckFunc {
	return func(*terraform.State) (err error) {
		ums.withConfig(func() {
			if got := strings.Join(ums.pipelinesState().ops, ","); got != want {
				err = fmt.Errorf("writes %s, want %s", got, want)
			}
		})
		return err
	}
}

func checkPipelines(ums *fakeUMS, want string) resource.TestCheckFunc {
	return func(*terraform.State) (err error) {
		ums.withConfig(func() {
			if got := ums.pipelinesState().summary(); got != want {
				err = fmt.Errorf("pipelines:\n%s\nwant:\n%s", got, want)
			}
		})
		return err
	}
}

func TestLogPipelines_Lifecycle(t *testing.T) {
	ums := newFakeUMS(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		CheckDestroy: func(*terraform.State) (err error) {
			ums.withConfig(func() {
				switch {
				case len(ums.pipelinesState().list) != 0:
					err = fmt.Errorf("after destroy:\n%s", ums.pipelinesState().summary())
				case ums.markers[client.ManagedTypeLogPipelines+"/default"]:
					err = fmt.Errorf("marker left")
				}
			})
			return err
		},
		Steps: []resource.TestStep{
			{
				// web-errors reads web's tag: both are created disabled, then enabled top down.
				Config: pipelinesConfig(ums.URL(), pipeWeb+","+pipeWebErrors),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(pipelinesAddr, "id", "default"),
					resource.TestCheckResourceAttr(pipelinesAddr, "managed", "true"),
					resource.TestCheckResourceAttr(pipelinesAddr, "pipelines.#", "2"),
					resource.TestCheckNoResourceAttr(pipelinesAddr, "pipelines.0.rules.1.transform.if_absent"),
					checkPipelines(ums, "web:true:v1\nweb-errors:true:v1"),
					func(*terraform.State) (err error) {
						ums.withConfig(func() {
							want := "create web,create web-errors,enable=true web,enable=true web-errors"
							if got := strings.Join(ums.pipelinesState().ops, ","); got != want {
								err = fmt.Errorf("writes %s, want %s", got, want)
							}
						})
						return err
					},
				),
			},
			{
				// A new pipeline on top, web-errors disabled: web is untouched (still v1), and nothing is rewritten.
				Config: pipelinesConfig(ums.URL(), pipeHealth+","+pipeWeb+","+strings.Replace(pipeWebErrors,
					`name       = "web-errors"`, `name       = "web-errors"
      enabled    = false`, 1)),
				Check: checkPipelines(ums, "drop-health:true:v1\nweb:true:v1\nweb-errors:false:v1"),
			},
			{
				// web goes; web-errors, which read its tag, goes first.
				Config: pipelinesConfig(ums.URL(), pipeHealth),
				Check:  checkPipelines(ums, "drop-health:true:v1"),
			},
			{
				// A changed rule is an update in place.
				Config: pipelinesConfig(ums.URL(), strings.Replace(pipeHealth, `"/healthz"`, `"/livez"`, 1)),
				Check: resource.ComposeAggregateTestCheckFunc(
					checkPipelines(ums, "drop-health:true:v2"),
					resource.TestCheckResourceAttr(pipelinesAddr, "pipelines.0.conditions.0.value", "/livez"),
				),
			},
		},
	})
}

// TestLogPipelines_Reorder moves pipelines into the configured order, and a
// tag read above its writer is refused by the server.
func TestLogPipelines_Reorder(t *testing.T) {
	ums := newFakeUMS(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: pipelinesConfig(ums.URL(), pipeWeb+","+pipeHealth), Check: checkPipelines(ums, "web:true:v1\ndrop-health:true:v1")},
			{Config: pipelinesConfig(ums.URL(), pipeHealth+","+pipeWeb), Check: checkPipelines(ums, "drop-health:true:v1\nweb:true:v1")},
			{
				Config:      pipelinesConfig(ums.URL(), pipeWebErrors+","+pipeWeb),
				ExpectError: regexp.MustCompile(`reads tag "web", which no pipeline above it adds`),
			},
		},
	})
}

// TestLogPipelines_TagReadersThroughChanges: a pipeline reading a tag stays
// valid while its writer is renamed (deleted and created again), and an
// existing pipeline can start reading a tag a new pipeline adds. Tag readers
// are disabled while the list changes, then enabled again from the top down.
func TestLogPipelines_TagReadersThroughChanges(t *testing.T) {
	ums := newFakeUMS(t)
	renamed := strings.Replace(pipeWeb, `name       = "web"`, `name       = "web2"`, 1)
	newWriter := `
    {
      name  = "tagger"
      rules = [{ add_tag = { tag = "t2" } }]
    }`
	healthReadingT2 := strings.Replace(pipeHealth, `conditions = [{ matcher = "@path", op = "==", value = "/healthz" }]`,
		`conditions = [{ matcher = "__kf_tags", op = "in", value = "t2" }]`, 1)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: pipelinesConfig(ums.URL(), pipeWeb+","+pipeWebErrors+","+pipeHealth), Check: checkPipelines(ums, "web:true:v1\nweb-errors:true:v1\ndrop-health:true:v1")},
			{
				PreConfig: func() { ums.withConfig(func() { ums.pipelinesState().ops = nil }) },
				Config:    pipelinesConfig(ums.URL(), renamed+","+pipeWebErrors+","+pipeHealth),
				Check: resource.ComposeAggregateTestCheckFunc(
					checkPipelines(ums, "web2:true:v1\nweb-errors:true:v1\ndrop-health:true:v1"),
					// web2 is created first (disabled); the reader is parked before its writer goes, and enabled
					// after web2 is.
					checkOps(ums, "create web2,enable=false web-errors,enable=false web,delete web,move web2,enable=true web2,enable=true web-errors"),
				),
			},
			{Config: pipelinesConfig(ums.URL(), newWriter+","+renamed+","+pipeWebErrors+","+healthReadingT2), Check: checkPipelines(ums, "tagger:true:v1\nweb2:true:v1\nweb-errors:true:v1\ndrop-health:true:v2")},
		},
	})
}

// TestLogPipelines_PartialCreate: a create that fails partway keeps what it
// wrote in state (tainted) and locked, so the next apply replaces it.
func TestLogPipelines_PartialCreate(t *testing.T) {
	ums := newFakeUMS(t)
	bad := `
    {
      name  = "bad"
      rules = [{ add_tag = { tag = "x" } }]
    }`
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				// The first create passes, the second fails.
				PreConfig: func() {
					ums.withConfig(func() {
						ums.passConfigOps = map[string]int{"createParserPipeline": 1}
						ums.failConfigOps = map[string]int{"createParserPipeline": 1}
					})
				},
				Config:      pipelinesConfig(ums.URL(), pipeHealth+","+bad),
				ExpectError: regexp.MustCompile(`Failed to create pipeline "bad"`),
			},
			{
				// What the failed create wrote is locked, and in state tainted: this apply replaces it.
				PreConfig: func() {
					ums.withConfig(func() {
						if !ums.markers[client.ManagedTypeLogPipelines+"/default"] {
							t.Errorf("the partial create isn't locked")
						}
					})
				},
				Config: pipelinesConfig(ums.URL(), pipeHealth+","+bad),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(pipelinesAddr, plancheck.ResourceActionDestroyBeforeCreate),
				}},
				Check: resource.ComposeAggregateTestCheckFunc(
					checkPipelines(ums, "drop-health:true:v1\nbad:true:v1"),
					resource.TestCheckResourceAttr(pipelinesAddr, "managed", "true"),
				),
			},
		},
	})
}

// TestLogPipelines_ReadOnlyKeptRefusedFirst: a kept pipeline the API can only
// show read-only is refused before anything is written.
func TestLogPipelines_ReadOnlyKeptRefusedFirst(t *testing.T) {
	ums := newFakeUMS(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: pipelinesConfig(ums.URL(), pipeWeb+","+pipeHealth)},
			{
				PreConfig: func() {
					ums.withConfig(func() {
						for _, p := range ums.pipelinesState().list {
							if p.Name == "drop-health" {
								p.Editable, p.Rules = false, nil
							}
						}
						ums.pipelinesState().ops = nil
					})
				},
				Config:      pipelinesConfig(ums.URL(), pipeHealth),
				ExpectError: regexp.MustCompile(`Pipeline "drop-health" has rules`),
			},
			{
				// A step's Check doesn't run when its apply fails as expected, so the failed apply's writes are
				// checked here, before this step plans.
				PreConfig: func() {
					ums.withConfig(func() {
						if ops := ums.pipelinesState().ops; len(ops) != 0 {
							t.Errorf("writes before the refusal: %v", ops)
						}
					})
				},
				Config:      pipelinesConfig(ums.URL(), pipeHealth),
				ExpectError: regexp.MustCompile(`Pipeline "drop-health" has rules`),
			},
		},
	})
}

func TestLogPipelines_RefusesExisting(t *testing.T) {
	ums := newFakeUMS(t)
	ums.withConfig(func() {
		s := ums.pipelinesState()
		s.list = []*fakePipeline{{ID: "ui-1", Name: "from-the-ui", Editable: true, Version: 3}}
	})
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config:      pipelinesConfig(ums.URL(), pipeHealth),
			ExpectError: regexp.MustCompile(`There are 1 log pipeline\(s\)`),
		}},
	})
}

func TestLogPipelines_Import(t *testing.T) {
	ums := newFakeUMS(t)
	ums.withConfig(func() {
		s := ums.pipelinesState()
		s.list = []*fakePipeline{{ID: "ui-1", Name: "drop-health", Editable: true, Enabled: true, Version: 4,
			Conditions: []client.ParserCondition{{Matcher: "@path", Op: "==", Value: "/healthz"}},
			Rules:      []fakePipelineRule{{Enabled: true, Input: "dropLogLine", Args: map[string]any{"drop": true}}}}}
	})
	cfg := pipelinesConfig(ums.URL(), pipeHealth)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg, ResourceName: pipelinesAddr, ImportState: true, ImportStateId: "nope", ExpectError: regexp.MustCompile(`Import with the ID "default"`)},
			{
				Config: cfg, ResourceName: pipelinesAddr, ImportState: true, ImportStateId: "default", ImportStatePersist: true,
				ImportStateCheck: func(s []*terraform.InstanceState) error {
					a := s[0].Attributes
					for k, v := range map[string]string{"pipelines.#": "1", "pipelines.0.name": "drop-health", "managed": "false"} {
						if a[k] != v {
							return fmt.Errorf("%s = %q, want %q", k, a[k], v)
						}
					}
					return nil
				},
			},
			{
				// Only the lock changes; the pipeline isn't rewritten.
				Config: cfg,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(pipelinesAddr, plancheck.ResourceActionUpdate),
				}},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(pipelinesAddr, "managed", "true"),
					checkPipelines(ums, "drop-health:true:v4"),
				),
			},
			{Config: cfg, PlanOnly: true},
		},
	})
}

// TestLogPipelines_ReadOnly refuses a pipeline the typed form can't show.
func TestLogPipelines_ReadOnly(t *testing.T) {
	ums := newFakeUMS(t)
	ums.withConfig(func() {
		ums.pipelinesState().list = []*fakePipeline{{ID: "old-1", Name: "legacy", Version: 1,
			Rules: []fakePipelineRule{{Enabled: true, Input: "grok", Args: map[string]any{"patterns": []any{"x"}}}}}}
	})
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config: pipelinesConfig(ums.URL(), pipeHealth), ResourceName: pipelinesAddr, ImportState: true, ImportStateId: "default",
			ExpectError: regexp.MustCompile(`Pipeline "legacy" has rules in a form`),
		}},
	})
}

func TestLogPipelines_Lock(t *testing.T) {
	ums := newFakeUMS(t)
	uiCreate := func() string {
		return rawConfigGraph(t, ums, `mutation($pipeline: ParserPipelineInput!) { createParserPipeline(pipeline: $pipeline) { id } }`,
			map[string]any{"pipeline": map[string]any{"name": "from-the-ui", "rules": []any{}}})
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		CheckDestroy: func(*terraform.State) error {
			if resp := uiCreate(); strings.Contains(resp, "errors") {
				return fmt.Errorf("a UI create after destroy: %s", resp)
			}
			return nil
		},
		Steps: []resource.TestStep{{
			Config: pipelinesConfig(ums.URL(), pipeHealth),
			Check: func(*terraform.State) error {
				if resp := uiCreate(); !strings.Contains(resp, client.ConfigGraphQLCodeManagedByTerraform) {
					return fmt.Errorf("a UI create while managed: %s, want the lock's refusal", resp)
				}
				return checkPipelines(ums, "drop-health:true:v1")(nil)
			},
		}},
	})
}

func TestLogPipelines_Validation(t *testing.T) {
	ums := newFakeUMS(t)
	for _, c := range []struct{ name, pipelines, want string }{
		{"two rule types", `{ name = "a", rules = [{ add_tag = { tag = "x" }, drop_log_line = {} }] }`, `sets 2 \(add_tag, drop_log_line\)`},
		{"no rule type", `{ name = "a", rules = [{ description = "nothing" }] }`, `sets 0`},
		{"another op's field", `{ name = "a", rules = [{ transform = { op = "REMOVE", match = ["@a"], target = "@b" } }] }`, `REMOVE takes match, except`},
		{"remove both", `{ name = "a", rules = [{ transform = { op = "REMOVE", match = ["@a"], except = ["@b"] } }] }`, `not both and not neither`},
		{"rename two", `{ name = "a", rules = [{ transform = { op = "RENAME", match = ["@a", "@b"], to = "@c" } }] }`, `moves one name or pattern`},
		{"set without target", `{ name = "a", rules = [{ transform = { op = "SET", value = "x" } }] }`, `SET needs a target`},
		{"duplicate names", `{ name = "a", rules = [] }, { name = "A", rules = [] }`, `compared without case`},
		{"bad enum", `{ name = "a", rules = [{ set_log_level = { chain = [{ kind = "LOUD", value = "x" }] } }] }`, `must\s+be\s+one\s+of`},
		// The core-field steps take only a chain: their tuning is kloudfuse_log_parser_settings'.
		{"step without chain", `{ name = "a", rules = [{ set_timestamp = {} }] }`, `chain`},
		{"empty chain", `{ name = "a", rules = [{ set_timestamp = { chain = [] } }] }`, `at\s+least\s+1`},
		{"empty literal", `{ name = "a", rules = [{ set_source = { chain = [{ kind = "LITERAL", value = "" }] } }] }`, `Not a literal`},
		{"spaced literal", `{ name = "a", rules = [{ set_source = { chain = [{ kind = "LITERAL", value = " x" }] } }] }`, `Not a literal`},
		{"agent source literal", `{ name = "a", rules = [{ set_source = { chain = [{ kind = "LITERAL", value = "field" }] } }] }`, `AGENT_SOURCE`},
		{"prefixed facet", `{ name = "a", rules = [{ set_log_level = { chain = [{ kind = "FACET", value = "@lvl" }] } }] }`, `without its`},
		// What the server refuses or rewrites is caught before any write.
		{"bad op", `{ name = "a", conditions = [{ matcher = "@a", op = "equals", value = "x" }], rules = [] }`, `must\s+be\s+one\s+of`},
		{"alias op", `{ name = "a", conditions = [{ matcher = "@a", op = "not in", value = "x" }], rules = [] }`, `must\s+be\s+one\s+of`},
		{"tag op", `{ name = "a", conditions = [{ matcher = "__kf_tags", op = "==", value = "x" }], rules = [] }`, `use in or !in`},
		{"blank name", `{ name = "   ", rules = [] }`, `whitespace`},
		{"spaced name", `{ name = "nginx ", rules = [] }`, `whitespace`},
		{"long name", `{ name = "` + strings.Repeat("n", 257) + `", rules = [] }`, `length`},
		{"reserved name", `{ name = "__PARSER_SETTINGS", rules = [] }`, `__parser_settings`},
		{"set without value", `{ name = "a", rules = [{ transform = { op = "SET", target = "@b" } }] }`, `SET needs a value`},
		{"from without regex", `{ name = "a", rules = [{ transform = { op = "SET", target = "@b", value = "x", from = "@c" } }] }`, `go together`},
		{"bare target", `{ name = "a", rules = [{ transform = { op = "SET", target = "b", value = "x" } }] }`, `want #name`},
		{"empty auto_extract", `{ name = "a", rules = [{ auto_extract = { message_keys = null } }] }`, `at least one argument`},
		{"zero max_facets", `{ name = "a", rules = [{ logfmt = { max_facets = 0 } }] }`, `at least 1`},
		{"two-char separator", `{ name = "a", rules = [{ auto_extract = { separators = ["=>"] } }] }`, `one\s+character`},
		{"comma tag", `{ name = "a", rules = [{ add_tag = { tag = "a,b" } }] }`, `no comma`},
	} {
		t.Run(c.name, func(t *testing.T) {
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: testProtoV6ProviderFactories,
				Steps:                    []resource.TestStep{{Config: pipelinesConfig(ums.URL(), c.pipelines), PlanOnly: true, ExpectError: regexp.MustCompile(c.want)}},
			})
		})
	}
}

func TestLogPipelines_Unavailable(t *testing.T) {
	ums := newFakeUMS(t)
	ums.capsUnavailable = map[string]string{"kloudfuse_log_pipelines": "logs stream disabled"}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps:                    []resource.TestStep{{Config: pipelinesConfig(ums.URL(), pipeHealth), PlanOnly: true, ExpectError: regexp.MustCompile(`logs stream\s+disabled`)}},
	})
}

// TestLogPipelines_ServerNormalizes: values the server trims or lowercases on the way in read back as
// configured, so a second apply writes nothing (no new version, no tag readers parked).
func TestLogPipelines_ServerNormalizes(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := pipelinesConfig(ums.URL(), `
    {
      name        = "web"
      description = <<-EOT
        Parses nginx lines.
      EOT
      rules = [
        { grok = { patterns = [" %%{WORD:w} "] }, description = "  first word  " },
        { add_tag = { tag = " web " } },
        { transform = { op = "SET", target = " @area", value = "x" } },
      ]
    }`+","+pipeWebErrors)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg, Check: checkPipelines(ums, "web:true:v1\nweb-errors:true:v1")},
			{Config: cfg, PlanOnly: true},
			{
				PreConfig: func() { ums.withConfig(func() { ums.pipelinesState().ops = nil }) },
				Config:    cfg,
				Check:     resource.ComposeAggregateTestCheckFunc(checkPipelines(ums, "web:true:v1\nweb-errors:true:v1"), checkOps(ums, "")),
			},
		},
	})
}

// TestLogPipelines_AutoExtractParked: an AUTO_EXTRACT whose pipeline's conditions read a label a step above
// writes is refused by the server, so such a pipeline is parked while the list changes, as a tag reader is.
// Updating the writer first, with the reader live, would fail on every apply (Ashish's case).
func TestLogPipelines_AutoExtractParked(t *testing.T) {
	ums := newFakeUMS(t)
	pipes := func(writes, reads string) string {
		return `
    {
      name  = "t"
      rules = [{ transform = { op = "SET", target = "#` + writes + `", value = "x" } }]
    },
    {
      name       = "ae"
      conditions = [{ matcher = "#` + reads + `", op = "==", value = "v" }]
      rules      = [{ auto_extract = { enabled = true } }]
    }`
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: pipelinesConfig(ums.URL(), pipes("a", "b")), Check: checkPipelines(ums, "t:true:v1\nae:true:v1")},
			{
				PreConfig: func() { ums.withConfig(func() { ums.pipelinesState().ops = nil }) },
				Config:    pipelinesConfig(ums.URL(), pipes("b", "a")),
				Check: resource.ComposeAggregateTestCheckFunc(
					checkPipelines(ums, "t:true:v2\nae:true:v2"),
					checkOps(ums, "enable=false ae,update t,update ae,enable=true ae"),
				),
			},
		},
	})
}

// TestLogPipelines_FailedApplyRestoresParked: when a write after the parking fails, the parked tag reader is
// enabled again, not left off until the next apply.
func TestLogPipelines_FailedApplyRestoresParked(t *testing.T) {
	ums := newFakeUMS(t)
	changed := strings.Replace(pipeWeb, `name       = "web"`, `name        = "web"
      description = "changed"`, 1)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: pipelinesConfig(ums.URL(), pipeWeb+","+pipeWebErrors)},
			{
				PreConfig: func() {
					ums.withConfig(func() {
						ums.pipelinesState().ops = nil
						ums.failConfigOps = map[string]int{"updateParserPipeline": 1}
					})
				},
				Config:      pipelinesConfig(ums.URL(), changed+","+pipeWebErrors),
				ExpectError: regexp.MustCompile(`Failed to update pipeline "web"`),
			},
			{
				PreConfig: func() {
					ums.withConfig(func() {
						if got := strings.Join(ums.pipelinesState().ops, ","); got != "enable=false web-errors,enable=true web-errors" {
							t.Errorf("writes of the failed apply: %s", got)
						}
						if got := ums.pipelinesState().summary(); got != "web:true:v1\nweb-errors:true:v1" {
							t.Errorf("after the failed apply:\n%s", got)
						}
					})
				},
				Config: pipelinesConfig(ums.URL(), changed+","+pipeWebErrors),
				Check:  checkPipelines(ums, "web:true:v2\nweb-errors:true:v1"),
			},
		},
	})
}

// TestLogPipelines_FailedApplyReportsLeftDisabled: a parked pipeline that can't be enabled again is named in an
// error of its own.
func TestLogPipelines_FailedApplyReportsLeftDisabled(t *testing.T) {
	ums := newFakeUMS(t)
	changed := strings.Replace(pipeWeb, `name       = "web"`, `name        = "web"
      description = "changed"`, 1)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: pipelinesConfig(ums.URL(), pipeWeb+","+pipeWebErrors)},
			{
				// The parking disable passes; the update and the enable after it fail.
				PreConfig: func() {
					ums.withConfig(func() {
						ums.passConfigOps = map[string]int{"setParserPipelineEnabled": 1}
						ums.failConfigOps = map[string]int{"updateParserPipeline": 1, "setParserPipelineEnabled": 1}
					})
				},
				Config:      pipelinesConfig(ums.URL(), changed+","+pipeWebErrors),
				ExpectError: regexp.MustCompile(`Pipelines left disabled`),
			},
			{
				PreConfig: func() {
					ums.withConfig(func() {
						if got := ums.pipelinesState().summary(); got != "web:true:v1\nweb-errors:false:v1" {
							t.Errorf("after the failed apply:\n%s", got)
						}
					})
				},
				// The next successful apply enables it.
				Config: pipelinesConfig(ums.URL(), changed+","+pipeWebErrors),
				Check:  checkPipelines(ums, "web:true:v2\nweb-errors:true:v1"),
			},
		},
	})
}

// TestLogPipelines_RefreshPastUnknownRuleType: a pipeline with a rule type this provider doesn't know warns on
// refresh instead of failing it, so plan and destroy still work; writing over it is refused.
func TestLogPipelines_RefreshPastUnknownRuleType(t *testing.T) {
	ums := newFakeUMS(t)
	future := []fakePipelineRule{{Enabled: true, Input: "future", Args: map[string]any{}}}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		CheckDestroy: func(*terraform.State) (err error) {
			ums.withConfig(func() {
				if len(ums.pipelinesState().list) != 0 {
					err = fmt.Errorf("after destroy:\n%s", ums.pipelinesState().summary())
				}
			})
			return err
		},
		Steps: []resource.TestStep{
			{Config: pipelinesConfig(ums.URL(), pipeHealth)},
			{
				// A pipeline made in the UI on a newer release: not in state, so the plan is still empty.
				PreConfig: func() {
					ums.withConfig(func() {
						s := ums.pipelinesState()
						s.list = append(s.list, &fakePipeline{ID: "new-1", Name: "from-a-newer-release", Editable: true, Version: 1, Rules: future})
					})
				},
				Config:   pipelinesConfig(ums.URL(), pipeHealth),
				PlanOnly: true,
			},
			{
				// An unrelated change would delete it with nothing in the plan saying so: refused before any write.
				PreConfig: func() {
					ums.withConfig(func() { ums.pipelinesState().ops = nil })
				},
				Config:      pipelinesConfig(ums.URL(), strings.Replace(pipeHealth, `"/healthz"`, `"/readyz"`, 1)),
				ExpectError: regexp.MustCompile(`Pipeline missing from the plan[\s\S]*"from-a-newer-release"`),
			},
			{
				// A read-only pipeline the same way.
				PreConfig: func() {
					ums.withConfig(func() {
						if ops := ums.pipelinesState().ops; len(ops) != 0 {
							t.Errorf("writes before the refusal: %v", ops)
						}
						s := ums.pipelinesState()
						s.list[1].Rules, s.list[1].Editable = nil, false
					})
				},
				Config:      pipelinesConfig(ums.URL(), strings.Replace(pipeHealth, `"/healthz"`, `"/readyz"`, 1)),
				ExpectError: regexp.MustCompile(`Pipeline missing from the plan[\s\S]*read-only`),
			},
			{
				// A managed pipeline gains one: the refresh keeps it as applied, and changing it is refused.
				PreConfig: func() {
					ums.withConfig(func() {
						if ops := ums.pipelinesState().ops; len(ops) != 0 {
							t.Errorf("writes before the refusal: %v", ops)
						}
						ums.pipelinesState().list[0].Rules = future
						ums.pipelinesState().ops = nil
					})
				},
				Config:      pipelinesConfig(ums.URL(), strings.Replace(pipeHealth, `"/healthz"`, `"/livez"`, 1)),
				ExpectError: regexp.MustCompile(`Error running apply[\s\S]*Unknown rule type`),
			},
		},
	})
}

// TestLogPipelines_CreatesFirst: a new pipeline the server refuses fails the apply before anything live
// changes: no pipeline is disabled or deleted.
func TestLogPipelines_CreatesFirst(t *testing.T) {
	ums := newFakeUMS(t)
	newOne := `
    {
      name  = "new"
      rules = [{ add_tag = { tag = "n" } }]
    }`
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: pipelinesConfig(ums.URL(), pipeWeb+","+pipeWebErrors)},
			{
				PreConfig: func() {
					ums.withConfig(func() {
						ums.pipelinesState().ops = nil
						ums.failConfigOps = map[string]int{"createParserPipeline": 1}
					})
				},
				// web-errors goes and a pipeline is created: the create fails first.
				Config:      pipelinesConfig(ums.URL(), pipeWeb+","+newOne),
				ExpectError: regexp.MustCompile(`Failed to create pipeline "new"`),
			},
			{
				PreConfig: func() {
					ums.withConfig(func() {
						if ops := ums.pipelinesState().ops; len(ops) != 0 {
							t.Errorf("writes before the failed create: %v", ops)
						}
					})
				},
				Config: pipelinesConfig(ums.URL(), pipeWeb+","+newOne),
				Check:  checkPipelines(ums, "web:true:v1\nnew:true:v1"),
			},
		},
	})
}

// TestFakeLivePipelines: the fake checks disables and deletes against the live set, as the server does, so a
// writer disabled or deleted above its reader is refused.
func TestFakeLivePipelines(t *testing.T) {
	ums := newFakeUMS(t)
	ums.withConfig(func() {
		ums.pipelinesState().list = []*fakePipeline{
			{ID: "w", Name: "writer", Enabled: true, Editable: true, Version: 1,
				Rules: []fakePipelineRule{{Enabled: true, Input: "addTag", Args: map[string]any{"tag": "t"}}}},
			{ID: "r", Name: "reader", Enabled: true, Editable: true, Version: 1,
				Conditions: []client.ParserCondition{{Matcher: "__kf_tags", Op: "in", Value: "t"}}},
		}
	})
	disable := rawConfigGraph(t, ums, `mutation($id: ID!) { setParserPipelineEnabled(id: $id, enabled: false) { version } }`, map[string]any{"id": "w"})
	if !strings.Contains(disable, "no pipeline above it adds") {
		t.Errorf("disabling the writer above its reader: %s", disable)
	}
	del := rawConfigGraph(t, ums, `mutation($id: ID!, $v: Int!) { deleteParserPipeline(id: $id, expectedVersion: $v) }`,
		map[string]any{"id": "w", "expectedVersion": 1})
	if !strings.Contains(del, "no pipeline above it adds") {
		t.Errorf("deleting the writer above its reader: %s", del)
	}
}

// # kloudfuse_log_parser_settings

const settingsAddr = "kloudfuse_log_parser_settings.test"

func settingsConfig(url, settings string) string {
	return providerConfig(url) + `
resource "kloudfuse_log_parser_settings" "test" {
  settings = [` + settings + `]
}
`
}

func TestLogParserSettings_Lifecycle(t *testing.T) {
	ums := newFakeUMS(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		CheckDestroy: func(*terraform.State) (err error) {
			ums.withConfig(func() {
				if n := len(ums.pipelinesState().settings); n != 0 || ums.markers[client.ManagedTypeLogParserSettings+"/default"] {
					err = fmt.Errorf("after destroy: %d settings, marker %v", n, ums.markers[client.ManagedTypeLogParserSettings+"/default"])
				}
			})
			return err
		},
		Steps: []resource.TestStep{
			{
				Config: settingsConfig(ums.URL(), `
    { truncate = { max_bytes = 65536 } },
    { conditions = [{ matcher = "#source", op = "==", value = "nginx" }], limit_facets = { max = 40 } }`),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(settingsAddr, "managed", "true"),
					resource.TestCheckResourceAttr(settingsAddr, "settings.1.limit_facets.scope", "EXTRACTION"),
					func(*terraform.State) (err error) {
						ums.withConfig(func() {
							if n := len(ums.pipelinesState().settings); n != 2 {
								err = fmt.Errorf("%d settings stored", n)
							}
						})
						return err
					},
				),
			},
			{
				Config: settingsConfig(ums.URL(), `{ limit_facets = { max = 10, scope = "FINGERPRINT" } }`),
				Check:  resource.TestCheckResourceAttr(settingsAddr, "settings.#", "1"),
			},
		},
	})
}

// TestLogParserSettings_EveryKind round-trips every kind, explicit zeros and
// empty lists included: the plan after the apply must be empty.
func TestLogParserSettings_EveryKind(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := settingsConfig(ums.URL(), `
    { truncate = { max_bytes = 0 } },
    { auto_extract = { enabled = true, kv = false, separators = ["="], value_terminators = [] } },
    { log_level = { level_sources = [{ kind = "AGENT" }, { kind = "FACET", name = "severity" }], words = [{ token = "oops", level = "ERROR" }], default_level = "WARN", lookahead_bytes = 80 } },
    { conditions = [{ matcher = "#source", op = "==", value = "nginx" }], log_level = { default_level = "ERROR" } },
    { timestamp = { formats = ["yyyy-MM-dd HH:mm:ss"], timestamp_sources = ["MESSAGE", "INGEST"], max_past_ms = 0, max_cached_formats = 4 } },
    { conditions = [{ matcher = "#source", op = "==", value = "app" }], timestamp = { max_future_ms = 0 } },
    { source = { default_source = "fallback" } },
    { limit_facets = { max = 40 } }`)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg, Check: resource.ComposeAggregateTestCheckFunc(
				resource.TestCheckResourceAttr(settingsAddr, "settings.#", "8"),
				resource.TestCheckResourceAttr(settingsAddr, "settings.2.log_level.level_sources.1.name", "severity"),
				resource.TestCheckResourceAttr(settingsAddr, "settings.6.source.default_source", "fallback"),
			)},
			{Config: cfg, PlanOnly: true},
		},
	})
}

func TestLogParserSettings_Validation(t *testing.T) {
	ums := newFakeUMS(t)
	for _, c := range []struct{ name, settings, want string }{
		{"no kind", `{ conditions = [] }`, `exactly one of truncate`},
		{"two kinds", `{ truncate = { max_bytes = 1 }, limit_facets = { max = 1 } }`, `exactly one of truncate`},
		{"two new kinds", `{ log_level = {}, source = { default_source = "x" } }`, `exactly one of truncate`},
		{"empty log_level", `{ log_level = { words = [] } }`, `at least one argument`},
		{"empty timestamp", `{ timestamp = {} }`, `at least one argument`},
		{"empty auto_extract", `{ auto_extract = {} }`, `at least one argument`},
		{"named agent source", `{ log_level = { level_sources = [{ kind = "AGENT", name = "x" }] } }`, `takes no name`},
		{"word twice", `{ log_level = { words = [{ token = "Oops", level = "ERROR" }, { token = "oops", level = "WARN" }] } }`, `Listed twice`},
		{"spaced word", `{ log_level = { words = [{ token = "o ops", level = "ERROR" }] } }`, `no spaces`},
		{"ingest not last", `{ timestamp = { timestamp_sources = ["INGEST", "MESSAGE"] } }`, `INGEST must be last`},
		{"negative window", `{ timestamp = { max_past_ms = -1 } }`, `at least 0`},
		{"blank source", `{ source = { default_source = " " } }`, `must not be empty`},
		{"tag op", `{ conditions = [{ matcher = "__kf_tags", op = "==", value = "x" }], truncate = {} }`, `use in or !in`},
		{"bound on a conditioned row", `{ timestamp = { formats = ["x"] } }, { conditions = [{ matcher = "#source", op = "==", value = "a" }], timestamp = { max_cached_formats = 1 } }`, `Default row only`},
		{"bound on a later row", `{ timestamp = { formats = ["x"] } }, { timestamp = { max_detection_events = 1 } }`, `Default row only`},
	} {
		t.Run(c.name, func(t *testing.T) {
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: testProtoV6ProviderFactories,
				Steps:                    []resource.TestStep{{Config: settingsConfig(ums.URL(), c.settings), PlanOnly: true, ExpectError: regexp.MustCompile(c.want)}},
			})
		})
	}
}

// TestLogParserSettings_ServerNormalizes: a level word's token and a format read back as configured, though
// the server lowercases and trims them.
func TestLogParserSettings_ServerNormalizes(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := settingsConfig(ums.URL(), `
    { log_level = { words = [{ token = "OOPS", level = "ERROR" }] } },
    { timestamp = { formats = [" yyyy-MM-dd "] } }`)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg, Check: resource.TestCheckResourceAttr(settingsAddr, "settings.0.log_level.words.0.token", "OOPS")},
			{Config: cfg, PlanOnly: true},
		},
	})
}

func TestLogParserSettings_RefusesExisting(t *testing.T) {
	ums := newFakeUMS(t)
	ums.withConfig(func() {
		ums.pipelinesState().settings = []client.ParserSettingInput{{Arguments: map[string]any{"truncate": map[string]any{}}}}
	})
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config:      settingsConfig(ums.URL(), `{ truncate = { max_bytes = 1 } }`),
			ExpectError: regexp.MustCompile(`There are 1 log parser setting\(s\)`),
		}},
	})
}

func TestLogParserSettings_Import(t *testing.T) {
	ums := newFakeUMS(t)
	ums.withConfig(func() {
		ums.pipelinesState().settings = []client.ParserSettingInput{
			{Arguments: map[string]any{"truncate": map[string]any{"maxBytes": float64(1024)}}},
			{Arguments: map[string]any{"source": map[string]any{"defaultSource": "app"}}},
		}
	})
	cfg := settingsConfig(ums.URL(), `
    { truncate = { max_bytes = 1024 } },
    { source = { default_source = "app" } }`)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg, ResourceName: settingsAddr, ImportState: true, ImportStateId: "nope", ExpectError: regexp.MustCompile(`Import with the ID "default"`)},
			{
				Config: cfg, ResourceName: settingsAddr, ImportState: true, ImportStateId: "default", ImportStatePersist: true,
				ImportStateCheck: func(s []*terraform.InstanceState) error {
					a := s[0].Attributes
					for k, v := range map[string]string{"settings.#": "2", "settings.1.source.default_source": "app", "managed": "false"} {
						if a[k] != v {
							return fmt.Errorf("%s = %q, want %q", k, a[k], v)
						}
					}
					return nil
				},
			},
			{Config: cfg, Check: resource.TestCheckResourceAttr(settingsAddr, "managed", "true")},
			{Config: cfg, PlanOnly: true},
		},
	})
}

func TestLogParserSettings_Lock(t *testing.T) {
	ums := newFakeUMS(t)
	uiWrite := func() string {
		return rawConfigGraph(t, ums, `mutation($s: [ParserSettingInput!]!) { setParserSettings(settings: $s) { conditions { op } } }`,
			map[string]any{"s": []any{}})
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		CheckDestroy: func(*terraform.State) error {
			if resp := uiWrite(); strings.Contains(resp, "errors") {
				return fmt.Errorf("a UI write after destroy: %s", resp)
			}
			return nil
		},
		Steps: []resource.TestStep{{
			Config: settingsConfig(ums.URL(), `{ truncate = { max_bytes = 1 } }`),
			Check: func(*terraform.State) error {
				if resp := uiWrite(); !strings.Contains(resp, client.ConfigGraphQLCodeManagedByTerraform) {
					return fmt.Errorf("a UI write while managed: %s, want the lock's refusal", resp)
				}
				return nil
			},
		}},
	})
}

func TestLogParserSettings_Unavailable(t *testing.T) {
	ums := newFakeUMS(t)
	ums.capsUnavailable = map[string]string{"kloudfuse_log_parser_settings": "logs stream disabled"}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config:      settingsConfig(ums.URL(), `{ truncate = { max_bytes = 1 } }`),
			ExpectError: regexp.MustCompile(`kloudfuse_log_parser_settings isn't available`),
		}},
	})
}

// TestLogParserSettings_LostResponse: a create whose write committed but whose response was lost keeps the
// settings in state (tainted) and locks them, so the next apply replaces them instead of refusing to create
// over settings it wrote itself.
func TestLogParserSettings_LostResponse(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := settingsConfig(ums.URL(), `{ truncate = { max_bytes = 1 } }`)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				PreConfig:   func() { ums.withConfig(func() { ums.lostConfigOps = map[string]int{"setParserSettings": 1} }) },
				Config:      cfg,
				ExpectError: regexp.MustCompile(`response lost`),
			},
			{
				PreConfig: func() {
					ums.withConfig(func() {
						if !ums.markers[client.ManagedTypeLogParserSettings+"/default"] {
							t.Errorf("the written settings aren't locked")
						}
					})
				},
				Config: cfg,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(settingsAddr, plancheck.ResourceActionDestroyBeforeCreate),
				}},
				Check: resource.TestCheckResourceAttr(settingsAddr, "managed", "true"),
			},
		},
	})
}

// TestLogPipelines_EveryRuleType round-trips every rule type, explicit zeros
// and empty lists included: the plan after the apply must be empty.
func TestLogPipelines_EveryRuleType(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := pipelinesConfig(ums.URL(), `
    {
      name        = "everything"
      description = "one of each"
      rules = [
        { grok = { patterns = ["%%{WORD:w}"], facet = "message", pattern_definitions = [{ name = "SVC", pattern = "[a-z]+" }] } },
        { dissect = { tokenizer = "%%{a} %%{b}", pattern_definitions = [] } },
        { logfmt = { facet = "payload", max_facets = 50 } },
        { auto_extract = { enabled = true, kv = false, json_depth = 3, separators = ["=", ":"], value_terminators = [], message_keys = ["msg"] } },
        { transform = { op = "SET", target = "#svc", value = "$${@service}", if_absent = false, case = "LOWER" } },
        { transform = { op = "RENAME", match = ["@/svc_(.*)/"], to = "@service_$1", keep_source = false } },
        { transform = { op = "REMOVE", match = ["@status"] } },
        { add_tag = { tag = "t" }, enabled = false, description = "off" },
        { set_source = { chain = [{ kind = "LABEL", value = "app" }, { kind = "AGENT_SOURCE" }, { kind = "LITERAL", value = "fallback" }] } },
        { set_log_level = { chain = [{ kind = "FACET", value = "level" }] } },
        { set_timestamp = { chain = [{ kind = "FACET", value = "ts" }] } },
        { drop_log_line = {} },
      ]
    }`)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg, Check: checkPipelines(ums, "everything:true:v1")},
			{Config: cfg, PlanOnly: true},
		},
	})
}

// TestLogPipelines_Except keeps a pipeline saved with REMOVE's except before Kloudfuse dropped it, as long as
// it isn't written, and refuses at plan time, before any write, a plan that would save one.
func TestLogPipelines_Except(t *testing.T) {
	ums := newFakeUMS(t)
	ums.withConfig(func() {
		ums.pipelinesState().list = []*fakePipeline{{ID: "old-1", Name: "keep-status", Editable: true, Enabled: true, Version: 3,
			Rules: []fakePipelineRule{{Enabled: true, Input: "transform", Args: map[string]any{"op": "REMOVE", "except": []any{"@status"}}}}}}
	})
	legacy := func(description, remove string) string {
		return fmt.Sprintf(`
    {
      name        = "keep-status"
      description = %q
      rules       = [{ transform = { op = "REMOVE", %s } }]
    }`, description, remove)
	}
	kept := legacy("", `except = ["@status"]`)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: pipelinesConfig(ums.URL(), kept), ResourceName: pipelinesAddr, ImportState: true, ImportStateId: "default", ImportStatePersist: true},
			{
				// Saving it again with a new description would be refused by the API: refused at plan.
				Config:      pipelinesConfig(ums.URL(), legacy("changed", `except = ["@status"]`)),
				ExpectError: regexp.MustCompile(`Kloudfuse no longer takes except[\s\S]*"keep-status" would be saved`),
			},
			{
				// So is a new pipeline that holds it.
				Config:      pipelinesConfig(ums.URL(), kept+","+strings.Replace(kept, `"keep-status"`, `"new-one"`, 1)),
				ExpectError: regexp.MustCompile(`Kloudfuse no longer takes except[\s\S]*"new-one" would be saved`),
			},
			{
				// A name known only at apply (terraform_data's id): Terraform plans again with it known before
				// the apply writes, and that plan refuses it.
				Config:      pipelinesConfig(ums.URL(), kept+","+strings.Replace(kept, `"keep-status"`, `"new-${terraform_data.name.id}"`, 1)) + "\nresource \"terraform_data\" \"name\" {}\n",
				ExpectError: regexp.MustCompile(`Kloudfuse no longer takes except[\s\S]*"new-[^"]+" would be saved`),
			},
			{
				// Kept unchanged, it isn't written: the apply only locks and adds the new pipeline.
				Config: pipelinesConfig(ums.URL(), kept+","+pipeHealth),
				Check: resource.ComposeAggregateTestCheckFunc(
					checkOps(ums, "create drop-health,enable=true drop-health"), // and nothing before: the refusals wrote nothing
					checkPipelines(ums, "keep-status:true:v3\ndrop-health:true:v1"),
				),
			},
			{Config: pipelinesConfig(ums.URL(), kept+","+pipeHealth), PlanOnly: true},
			{
				// Rewritten with match, it is saved.
				Config: pipelinesConfig(ums.URL(), legacy("", `match = ["@other"]`)+","+pipeHealth),
				Check:  resource.TestCheckResourceAttr(pipelinesAddr, "pipelines.0.rules.0.transform.match.0", "@other"),
			},
		},
	})
}

// TestLogPipelines_ExceptRefusedAtApply covers what ModifyPlan can't see, such as a plan made with
// -refresh=false against pipelines changed since: apply refuses saving a pipeline that holds except,
// created or updated, before any write.
func TestLogPipelines_ExceptRefusedAtApply(t *testing.T) {
	except := func(name string, keep ...string) wantPipeline {
		return wantPipeline{enabled: true, in: client.ParserPipelineInput{Name: name, Rules: []client.ParserPipelineRuleInput{{
			Enabled: true, Arguments: map[string]any{"transform": map[string]any{"op": "REMOVE", "except": keep}}}}}}
	}
	stored := func() *fakePipeline {
		return &fakePipeline{ID: "old-1", Name: "keep-status", Editable: true, Enabled: true, Version: 3,
			Rules: []fakePipelineRule{{Enabled: true, Input: "transform", Args: map[string]any{"op": "REMOVE", "except": []any{"@status"}}}}}
	}
	for _, tc := range []struct {
		name    string
		want    []wantPipeline
		refused string
	}{
		{"unchanged", []wantPipeline{except("keep-status", "@status")}, ""},
		{"changed since the plan", []wantPipeline{except("keep-status", "@level")}, `"keep-status" would be saved`},
		{"deleted since the plan", []wantPipeline{{enabled: true, in: client.ParserPipelineInput{Name: "web",
			Rules: []client.ParserPipelineRuleInput{{Enabled: true, Arguments: map[string]any{"addTag": map[string]any{"tag": "web"}}}}}},
			except("gone", "@status")}, `"gone" would be saved`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ums := newFakeUMS(t)
			ums.withConfig(func() { ums.pipelinesState().list = []*fakePipeline{stored()} })
			c, err := client.New(client.Config{URL: ums.URL(), Token: "test-token"})
			if err != nil {
				t.Fatal(err)
			}
			var diags diag.Diagnostics
			(&LogPipelinesResource{client: c}).apply(context.Background(), tc.want,
				types.ListNull(pipelineObjType), types.ListNull(pipelineObjType), &diags)
			var ops []string
			ums.withConfig(func() { ops = ums.pipelinesState().ops })
			if tc.refused == "" {
				if diags.HasError() {
					t.Fatalf("refused: %v", diags)
				}
				return
			}
			if !diags.HasError() || !strings.Contains(diags[0].Detail(), tc.refused) || diags[0].Summary() != exceptSummary {
				t.Fatalf("diags %v, want %s: %s", diags, exceptSummary, tc.refused)
			}
			if len(ops) != 0 {
				t.Errorf("writes before the refusal: %v", ops)
			}
		})
	}
}
