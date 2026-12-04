package provider

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

// The fake's remap config: config-mgmt-service's remapConfig and
// updateRemapConfig, with its op rewriting, validation (ops, lengths, the
// exact-duplicate shadow check), server-assigned rule ids and lock.

type fakeRemapRule struct {
	ID         string                  `json:"id"`
	Enabled    bool                    `json:"enabled"`
	Args       map[string]any          `json:"args"`
	Conditions []client.RemapCondition `json:"conditions"`
}

type fakeRemap struct {
	// rules is nil until the first write (config: null).
	rules     []fakeRemapRule
	written   bool
	updatedBy string
	nextID    int
	// lastInput is the config variable of the last write.
	lastInput map[string]any
	writes    int
}

func (f *fakeUMS) remapState() *fakeRemap {
	return configState(f, "remap", func() *fakeRemap { return &fakeRemap{} })
}

// fakeRemapOps is conditionOpAliases (lowercased, single-spaced keys).
var fakeRemapOps = map[string]string{
	"==": "==", "!=": "!=", "=~": "=~", "!~": "!~", "contains": "contains", "!contains": "!contains",
	"not contains": "!contains", "startswith": "startsWith", "!startswith": "!startsWith",
	"not startswith": "!startsWith", "endswith": "endsWith", "!endswith": "!endsWith", "not endswith": "!endsWith",
	"in": "in", "!in": "!in", "not in": "!in",
}

var fakeRemapTagOps = map[string]string{
	"in": "in", "contains": "in", "!in": "!in", "not in": "!in", "not contains": "!in", "!contains": "!in",
}

func fakeRemapNormalizeOp(matcher, op string) (string, bool) {
	key := strings.Join(strings.Fields(strings.ToLower(op)), " ")
	if strings.TrimSpace(matcher) == "__kf_tags" {
		o, ok := fakeRemapTagOps[key]
		return o, ok
	}
	o, ok := fakeRemapOps[key]
	return o, ok
}

func (s *fakeRemap) config() map[string]any {
	out := map[string]any{"config": nil, "updatedAt": nil, "updatedBy": nil}
	if s.written {
		rules := s.rules
		if rules == nil {
			rules = []fakeRemapRule{}
		}
		out["config"] = map[string]any{"rules": rules}
		out["updatedAt"] = time.Now().UTC().Format(time.RFC3339)
		out["updatedBy"] = s.updatedBy
	}
	return out
}

func init() {
	registerConfigOp("remapConfig", func(f *fakeUMS, _ map[string]any, _ bool) (any, *configErr) {
		return f.remapState().config(), nil
	})
	registerConfigOp("updateRemapConfig", func(f *fakeUMS, vars map[string]any, terraform bool) (any, *configErr) {
		s := f.remapState()
		if e := f.configLocked(client.ManagedTypeRemapConfig, client.RemapConfigMarkerName, terraform); e != nil {
			return nil, e
		}
		var in struct {
			Rules *[]struct {
				ID         *string                 `json:"id"`
				Enabled    *bool                   `json:"enabled"`
				Args       map[string]any          `json:"args"`
				Conditions []client.RemapCondition `json:"conditions"`
			} `json:"rules"`
		}
		if err := decodeVar(vars, "config", &in); err != nil || in.Rules == nil {
			return nil, &configErr{msg: "config.rules: must be defined"}
		}
		raw, _ := vars["config"].(map[string]any)
		s.lastInput = raw
		rules := make([]fakeRemapRule, 0, len(*in.Rules))
		for i, r := range *in.Rules {
			if r.Args == nil {
				return nil, &configErr{msg: fmt.Sprintf("config.rules[%d].args: must be defined", i)}
			}
			if r.Conditions == nil {
				return nil, &configErr{msg: fmt.Sprintf("config.rules[%d].conditions: must be defined", i)}
			}
			rule := fakeRemapRule{Enabled: r.Enabled == nil || *r.Enabled, Args: r.Args, Conditions: r.Conditions}
			for j, c := range rule.Conditions {
				where := fmt.Sprintf("rules[%d].conditions[%d]", i, j)
				switch {
				case strings.TrimSpace(c.Matcher) == "":
					return nil, &configErr{msg: where + ": condition matcher must not be empty"}
				case strings.TrimSpace(c.Op) == "":
					return nil, &configErr{msg: where + ": condition op must not be empty"}
				case len(c.Matcher) > 1024:
					return nil, &configErr{msg: where + ": condition matcher exceeds 1024 chars"}
				case len(c.Value) > 1024:
					return nil, &configErr{msg: where + ": condition value exceeds 1024 chars"}
				}
				op, ok := fakeRemapNormalizeOp(c.Matcher, c.Op)
				if !ok {
					return nil, &configErr{msg: fmt.Sprintf("%s: condition op %q is not one of the supported operators", where, c.Op)}
				}
				rule.Conditions[j].Op = op
			}
			if r.ID != nil && *r.ID != "" {
				rule.ID = *r.ID
			} else {
				s.nextID++
				rule.ID = fmt.Sprintf("remap-%d", s.nextID)
			}
			rules = append(rules, rule)
		}
		seen := map[string]int{}
		for i, r := range rules {
			if !r.Enabled {
				continue
			}
			key := fakeRemapConditionKey(r.Conditions)
			if first, ok := seen[key]; ok {
				return nil, &configErr{msg: fmt.Sprintf("remap rules[%d] has the same condition set as rules[%d]; first-match-wins makes it unreachable (exact-duplicate shadow)", i, first)}
			}
			seen[key] = i
		}
		s.rules, s.written, s.updatedBy = rules, true, "admin@example.com"
		s.writes++
		return s.config(), nil
	})
}

func fakeRemapConditionKey(conds []client.RemapCondition) string {
	t := make([]string, 0, len(conds))
	for _, c := range conds {
		b, _ := json.Marshal([3]string{c.Matcher, c.Op, c.Value})
		t = append(t, string(b))
	}
	sort.Strings(t)
	return strings.Join(t, ",")
}
