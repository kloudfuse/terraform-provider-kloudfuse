package provider

import (
	"fmt"
	"maps"
	"strconv"
	"strings"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

// The fake's log pipelines and admin parser settings: config-mgmt-service's
// parserPipelines (paged), createParserPipeline (disabled, at the bottom),
// updateParserPipeline and deleteParserPipeline (version checked),
// moveParserPipeline, setParserPipelineEnabled, parserSettings and
// setParserSettings, all behind the lock. Rules are kept in input form and
// read back in the API's output form, which fills the fields the API always
// returns. The live-set check is reduced to the tag rule the provider's write
// order exists for: an enabled pipeline's __kf_tags condition must name a tag
// an enabled pipeline above it adds.

type fakePipeline struct {
	ID, Name, Description string
	Conditions            []client.ParserCondition
	Rules                 []fakePipelineRule
	Enabled, Editable     bool
	Version               int
}

type fakePipelineRule struct {
	Enabled     bool
	Description string
	Input       string         // the one-of key (grok, transform, ...)
	Args        map[string]any // the input's fields
}

type fakePipelines struct {
	list   []*fakePipeline
	nextID int
	// ops records each write as "<op> <name>", in order.
	ops      []string
	settings []client.ParserSettingInput
}

func (f *fakeUMS) pipelinesState() *fakePipelines {
	return configState(f, "pipelines", func() *fakePipelines { return &fakePipelines{} })
}

// fakeRuleOutputs are, per input key, the API's RuleType, __typename and the
// zero values it returns for unset fields.
var fakeRuleOutputs = map[string]struct {
	typ, typename string
	defaults      map[string]any
}{
	"grok":         {"GROK", "GrokArguments", map[string]any{"patternDefinitions": []any{}}},
	"dissect":      {"DISSECT", "DissectArguments", map[string]any{"patternDefinitions": []any{}, "tokenizer": ""}},
	"logfmt":       {"LOGFMT", "LogfmtArguments", nil},
	"autoExtract":  {"AUTO_EXTRACT", "AutoExtractArguments", nil},
	"transform":    {"TRANSFORM", "TransformArguments", map[string]any{"target": "", "to": "", "ifAbsent": false, "keepSource": false}},
	"addTag":       {"ADD_TAG", "AddTagArguments", nil},
	"dropLogLine":  {"DROP_LOG_LINE", "DropLogLineArguments", map[string]any{"drop": true}},
	"setSource":    {"SET_SOURCE", "SetSourceArguments", map[string]any{"chain": []any{}}},
	"setLogLevel":  {"SET_LOG_LEVEL", "SetLogLevelArguments", map[string]any{"chain": []any{}}},
	"setTimestamp": {"SET_TIMESTAMP", "SetTimestampArguments", map[string]any{"chain": []any{}}},
}

// chainOnly are the core-field steps, which take only a chain: their tuning is the settings' (logs-parser-go
// ADR-0014), and the API refuses anything else.
var chainOnly = map[string]bool{"setSource": true, "setLogLevel": true, "setTimestamp": true}

func (p *fakePipeline) output() map[string]any {
	rules := []any{}
	for _, r := range p.Rules {
		out := fakeRuleOutputs[r.Input]
		args := map[string]any{"__typename": out.typename}
		maps.Copy(args, out.defaults)
		maps.Copy(args, r.Args)
		// A chain step's value is non-null in the API's output: "" when unset (AGENT_SOURCE).
		if chain, ok := args["chain"].([]any); ok {
			out := make([]any, len(chain))
			for i, st := range chain {
				step, _ := st.(map[string]any)
				m := maps.Clone(step)
				if m["value"] == nil {
					m["value"] = ""
				}
				out[i] = m
			}
			args["chain"] = out
		}
		typ := any(out.typ)
		if !p.Editable {
			typ = nil
		}
		rules = append(rules, map[string]any{"type": typ, "enabled": r.Enabled, "description": r.Description, "arguments": args})
	}
	conds := p.Conditions
	if conds == nil {
		conds = []client.ParserCondition{}
	}
	return map[string]any{"id": p.ID, "name": p.Name, "description": p.Description, "conditions": conds, "rules": rules,
		"enabled": p.Enabled, "editable": p.Editable, "version": p.Version}
}

func (s *fakePipelines) find(id string) (int, *fakePipeline) {
	for i, p := range s.list {
		if p.ID == id {
			return i, p
		}
	}
	return -1, nil
}

func (s *fakePipelines) outputs() []any {
	out := []any{}
	for _, p := range s.list {
		out = append(out, p.output())
	}
	return out
}

// tagCheck is the reduced live-set check over list.
func tagCheck(list []*fakePipeline) *configErr {
	added := map[string]bool{}
	for _, p := range list {
		if !p.Enabled {
			continue
		}
		for _, c := range p.Conditions {
			if c.Matcher != "__kf_tags" {
				continue
			}
			for tag := range strings.SplitSeq(c.Value, ",") {
				if !added[strings.TrimSpace(tag)] {
					return &configErr{msg: fmt.Sprintf("pipeline %q reads tag %q, which no pipeline above it adds", p.Name, tag),
						code: "PIPELINE_COMPILE_FAILED"}
				}
			}
		}
		for _, r := range p.Rules {
			if r.Enabled && r.Input == "addTag" {
				added[fmt.Sprint(r.Args["tag"])] = true
			}
		}
	}
	return nil
}

// decodePipelineInput reads a ParserPipelineInput variable.
func decodePipelineInput(vars map[string]any) (*fakePipeline, *configErr) {
	var in struct {
		Name        string                   `json:"name"`
		Description string                   `json:"description"`
		Conditions  []client.ParserCondition `json:"conditions"`
		Rules       []struct {
			Arguments   map[string]map[string]any `json:"arguments"`
			Enabled     bool                      `json:"enabled"`
			Description string                    `json:"description"`
		} `json:"rules"`
	}
	if err := decodeVar(vars, "pipeline", &in); err != nil {
		return nil, &configErr{msg: "pipeline: " + err.Error()}
	}
	if strings.TrimSpace(in.Name) == "" {
		return nil, &configErr{msg: "name: must not be empty"}
	}
	p := &fakePipeline{Name: in.Name, Description: in.Description, Conditions: in.Conditions, Editable: true}
	for i, r := range in.Rules {
		if len(r.Arguments) != 1 {
			return nil, &configErr{msg: fmt.Sprintf("rules[%d]: arguments must set exactly one rule type", i)}
		}
		for k, v := range r.Arguments {
			if _, ok := fakeRuleOutputs[k]; !ok {
				return nil, &configErr{msg: fmt.Sprintf("rules[%d]: unknown rule type %q", i, k)}
			}
			if _, ok := v["chain"]; chainOnly[k] && (!ok || len(v) != 1) {
				return nil, &configErr{msg: fmt.Sprintf("rules[%d]: %s takes only chain", i, k)}
			}
			p.Rules = append(p.Rules, fakePipelineRule{Enabled: r.Enabled, Description: r.Description, Input: k, Args: v})
		}
	}
	return p, nil
}

func (s *fakePipelines) nameTaken(name, except string) bool {
	for _, p := range s.list {
		if p.ID != except && strings.EqualFold(p.Name, name) {
			return true
		}
	}
	return false
}

func init() {
	locked := func(f *fakeUMS, terraform bool) *configErr {
		return f.configLocked(client.ManagedTypeLogPipelines, client.LogPipelinesMarkerName, terraform)
	}
	registerConfigOp("parserPipelines", func(f *fakeUMS, vars map[string]any, _ bool) (any, *configErr) {
		s := f.pipelinesState()
		start := 0
		if c, ok := vars["cursor"].(string); ok && c != "" {
			start, _ = strconv.Atoi(c)
		}
		limit := 200
		if l, ok := vars["limit"].(float64); ok {
			limit = int(l)
		}
		items := s.outputs()
		end := min(start+limit, len(items))
		var next any
		if end < len(items) {
			next = strconv.Itoa(end)
		}
		return map[string]any{"items": items[start:end], "total": len(items), "nextCursor": next}, nil
	})
	registerConfigOp("createParserPipeline", func(f *fakeUMS, vars map[string]any, terraform bool) (any, *configErr) {
		s := f.pipelinesState()
		if e := locked(f, terraform); e != nil {
			return nil, e
		}
		p, e := decodePipelineInput(vars)
		if e != nil {
			return nil, e
		}
		if s.nameTaken(p.Name, "") {
			return nil, &configErr{msg: fmt.Sprintf("parser pipeline with name %q already exists", p.Name)}
		}
		s.nextID++
		p.ID, p.Version = fmt.Sprintf("p-%d", s.nextID), 1
		s.list = append(s.list, p)
		s.ops = append(s.ops, "create "+p.Name)
		return p.output(), nil
	})
	registerConfigOp("updateParserPipeline", func(f *fakeUMS, vars map[string]any, terraform bool) (any, *configErr) {
		s := f.pipelinesState()
		if e := locked(f, terraform); e != nil {
			return nil, e
		}
		i, old := s.find(fmt.Sprint(vars["id"]))
		if old == nil {
			return nil, &configErr{msg: "not found", code: "PIPELINE_NOT_FOUND"}
		}
		if v, _ := vars["expectedVersion"].(float64); int(v) != old.Version {
			return nil, &configErr{msg: "the pipeline changed", code: "PIPELINE_CONFLICT"}
		}
		if !old.Editable {
			return nil, &configErr{msg: "read only", code: "PIPELINE_READ_ONLY"}
		}
		p, e := decodePipelineInput(vars)
		if e != nil {
			return nil, e
		}
		if s.nameTaken(p.Name, old.ID) {
			return nil, &configErr{msg: fmt.Sprintf("parser pipeline with name %q already exists", p.Name)}
		}
		p.ID, p.Enabled, p.Version = old.ID, old.Enabled, old.Version+1
		next := append(append(append([]*fakePipeline{}, s.list[:i]...), p), s.list[i+1:]...)
		if e := tagCheck(next); e != nil {
			return nil, e
		}
		s.list = next
		s.ops = append(s.ops, "update "+p.Name)
		return p.output(), nil
	})
	registerConfigOp("moveParserPipeline", func(f *fakeUMS, vars map[string]any, terraform bool) (any, *configErr) {
		s := f.pipelinesState()
		if e := locked(f, terraform); e != nil {
			return nil, e
		}
		i, p := s.find(fmt.Sprint(vars["id"]))
		if p == nil {
			return nil, &configErr{msg: "not found", code: "PIPELINE_NOT_FOUND"}
		}
		rest := append(append([]*fakePipeline{}, s.list[:i]...), s.list[i+1:]...)
		at := 0
		if after, _ := vars["after"].(string); after != "" {
			at = -1
			for j, q := range rest {
				if q.ID == after {
					at = j + 1
				}
			}
			if at < 0 {
				return nil, &configErr{msg: "neighbour not found", code: "PIPELINE_NOT_FOUND"}
			}
		}
		next := append(append(append([]*fakePipeline{}, rest[:at]...), p), rest[at:]...)
		if e := tagCheck(next); e != nil {
			return nil, e
		}
		s.list = next
		s.ops = append(s.ops, "move "+p.Name)
		return s.outputs(), nil
	})
	registerConfigOp("setParserPipelineEnabled", func(f *fakeUMS, vars map[string]any, terraform bool) (any, *configErr) {
		s := f.pipelinesState()
		if e := locked(f, terraform); e != nil {
			return nil, e
		}
		_, p := s.find(fmt.Sprint(vars["id"]))
		if p == nil {
			return nil, &configErr{msg: "not found", code: "PIPELINE_NOT_FOUND"}
		}
		was := p.Enabled
		p.Enabled, _ = vars["enabled"].(bool)
		if e := tagCheck(s.list); e != nil && p.Enabled {
			p.Enabled = was
			return nil, e
		}
		s.ops = append(s.ops, fmt.Sprintf("enable=%v %s", p.Enabled, p.Name))
		return p.output(), nil
	})
	registerConfigOp("deleteParserPipeline", func(f *fakeUMS, vars map[string]any, terraform bool) (any, *configErr) {
		s := f.pipelinesState()
		if e := locked(f, terraform); e != nil {
			return nil, e
		}
		i, p := s.find(fmt.Sprint(vars["id"]))
		if p == nil {
			return nil, &configErr{msg: "not found", code: "PIPELINE_NOT_FOUND"}
		}
		if v, _ := vars["expectedVersion"].(float64); int(v) != p.Version {
			return nil, &configErr{msg: "the pipeline changed", code: "PIPELINE_CONFLICT"}
		}
		s.list = append(s.list[:i], s.list[i+1:]...)
		s.ops = append(s.ops, "delete "+p.Name)
		return true, nil
	})
	registerConfigOp("parserSettings", func(f *fakeUMS, _ map[string]any, _ bool) (any, *configErr) {
		return f.pipelinesState().settingOutputs(), nil
	})
	registerConfigOp("setParserSettings", func(f *fakeUMS, vars map[string]any, terraform bool) (any, *configErr) {
		s := f.pipelinesState()
		if e := f.configLocked(client.ManagedTypeLogParserSettings, client.LogParserSettingsMarkerName, terraform); e != nil {
			return nil, e
		}
		var in []client.ParserSettingInput
		if err := decodeVar(vars, "settings", &in); err != nil {
			return nil, &configErr{msg: err.Error()}
		}
		for i, st := range in {
			if len(st.Arguments) != 1 {
				return nil, &configErr{msg: fmt.Sprintf("settings[%d]: set exactly one kind", i)}
			}
			for k := range st.Arguments {
				if _, ok := fakeSettingOutputs[k]; !ok && k != "truncate" && k != "limitFacets" {
					return nil, &configErr{msg: fmt.Sprintf("settings[%d]: unknown kind %q", i, k)}
				}
			}
		}
		s.settings = in
		return s.settingOutputs(), nil
	})
}

// fakeSettingOutputs are, per setting input key, the __typename and the zero values the API returns for
// unset fields.
var fakeSettingOutputs = map[string]struct {
	typename string
	defaults map[string]any
}{
	"autoExtract": {"AutoExtractArguments", nil},
	"logLevel":    {"LogLevelSettingArguments", map[string]any{"words": []any{}}},
	"timestamp":   {"TimestampSettingArguments", map[string]any{"formats": []any{}}},
	"source":      {"SourceSettingArguments", nil},
}

func (s *fakePipelines) settingOutputs() []any {
	out := []any{}
	for _, st := range s.settings {
		args := map[string]any{}
		for k, o := range fakeSettingOutputs {
			if in, ok := st.Arguments[k].(map[string]any); ok {
				args["__typename"] = o.typename
				maps.Copy(args, o.defaults)
				maps.Copy(args, in)
			}
		}
		// A level source's name is non-null in the API's output: "" when unset.
		if srcs, ok := args["levelSources"].([]any); ok {
			named := make([]any, len(srcs))
			for i, src := range srcs {
				m, _ := src.(map[string]any)
				m = maps.Clone(m)
				if m["name"] == nil {
					m["name"] = ""
				}
				named[i] = m
			}
			args["levelSources"] = named
		}
		if t, ok := st.Arguments["truncate"].(map[string]any); ok {
			args["__typename"], args["maxBytes"] = "TruncateArguments", t["maxBytes"]
		}
		if l, ok := st.Arguments["limitFacets"].(map[string]any); ok {
			scope := l["scope"]
			if scope == nil {
				scope = "EXTRACTION"
			}
			args["__typename"], args["max"], args["scope"] = "LimitFacetsArguments", l["max"], scope
		}
		out = append(out, map[string]any{"conditions": st.Conditions, "arguments": args})
	}
	return out
}

// summary is the pipelines as "name:enabled:vN" lines, in order.
func (s *fakePipelines) summary() string {
	var out []string
	for _, p := range s.list {
		out = append(out, fmt.Sprintf("%s:%v:v%d", p.Name, p.Enabled, p.Version))
	}
	return strings.Join(out, "\n")
}
