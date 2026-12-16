package provider

import (
	"fmt"
	"regexp"
	"strings"
	"testing"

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
			{Config: pipelinesConfig(ums.URL(), renamed+","+pipeWebErrors+","+pipeHealth), Check: checkPipelines(ums, "web2:true:v1\nweb-errors:true:v1\ndrop-health:true:v1")},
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
				Config: pipelinesConfig(ums.URL(), pipeHealth+","+bad),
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
				Check: func(*terraform.State) (err error) {
					ums.withConfig(func() {
						if ops := ums.pipelinesState().ops; len(ops) != 0 {
							err = fmt.Errorf("writes before the refusal: %v", ops)
						}
					})
					return err
				},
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
    { conditions = [{ matcher = "#source", op = "==", value = "nginx" }], log_level = { words = [] } },
    { timestamp = { formats = ["yyyy-MM-dd HH:mm:ss"], timestamp_sources = ["MESSAGE", "INGEST"], max_past_ms = 0, max_cached_formats = 4 } },
    { conditions = [{ matcher = "#source", op = "==", value = "app" }], timestamp = { formats = [] } },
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
	for _, s := range []string{`{ conditions = [] }`, `{ truncate = { max_bytes = 1 }, limit_facets = { max = 1 } }`,
		`{ log_level = {}, source = { default_source = "x" } }`} {
		resource.UnitTest(t, resource.TestCase{
			ProtoV6ProviderFactories: testProtoV6ProviderFactories,
			Steps:                    []resource.TestStep{{Config: settingsConfig(ums.URL(), s), PlanOnly: true, ExpectError: regexp.MustCompile(`exactly one of truncate`)}},
		})
	}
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
        { dissect = { tokenizer = "%%{a} %%{b}", seek_to = "] ", pattern_definitions = [] } },
        { logfmt = { facet = "payload", max_facets = 50 } },
        { auto_extract = { enabled = true, kv = false, json_depth = 3, separators = ["=", ":"], value_terminators = [], message_keys = ["msg"] } },
        { transform = { op = "SET", target = "#svc", value = "$${@service}", if_absent = false, case = "LOWER" } },
        { transform = { op = "RENAME", match = ["@/svc_(.*)/"], to = "@service_$1", keep_source = false } },
        { transform = { op = "REMOVE", except = ["@status"] } },
        { add_tag = { tag = "t" }, enabled = false, description = "off" },
        { set_source = { chain = [{ kind = "LABEL", value = "app" }, { kind = "AGENT_SOURCE" }, { kind = "LITERAL", value = "" }] } },
        { set_log_level = { chain = [{ kind = "FACET", value = "level" }] } },
        { set_timestamp = { chain = [] } },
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
