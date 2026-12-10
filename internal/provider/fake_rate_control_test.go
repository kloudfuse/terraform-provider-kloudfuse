package provider

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

// The fake's rate-control side: config-mgmt-service's listRateControlPolicy,
// listRateControlClassLabelRules, addOrUpdate/delete of both, with its
// validation (validateRateControlPolicyInput, validateRateControlClassLabelRulesInput)
// and its lock (every write checks the stream's rate_control_policy marker).

type fakeRateControl struct {
	policies map[string]*client.RateControlPolicy
	// rules are each stream's label rules; a stream without an entry has no
	// rules object (an empty list is one, as the editor saves it).
	rules map[string][]client.RateControlLabelRule
	// ops logs each write, "<field> <stream>", in order.
	ops []string
	// dropped logs, after each write, the label rules that route to a class
	// the stream's policy lacks, whose traffic the ingester drops
	// (RequestRateLimitStrategy.Action answers Drop for an unknown class
	// once a policy with an ingestion rate exists).
	dropped []string
}

// noteDrops records the stream's rules that route to a class its policy
// lacks, after a write.
func (s *fakeRateControl) noteDrops(stream string) {
	p := s.policies[stream]
	if p == nil || p.IngestionRate == 0 {
		return
	}
	has := map[string]bool{client.RateControlDefaultClass: true}
	for _, c := range p.CustomClasses {
		has[c.Name] = true
	}
	for _, r := range s.rules[stream] {
		if !has[r.ClassName] {
			s.dropped = append(s.dropped, fmt.Sprintf("after %s: %s rules route to missing class %q", s.ops[len(s.ops)-1], stream, r.ClassName))
		}
	}
}

// labelRuleClassesError is config-mgmt-service's labelRuleClassesError
// (internal/resolver/validation.go): a label rule must name the default
// class, a custom class of the stream's stored policy, or a class the
// stream's current rules already name. The policy write isn't checked.
func (s *fakeRateControl) labelRuleClassesError(stream string, rules []client.RateControlLabelRule) *configErr {
	if len(rules) == 0 {
		return nil
	}
	known := map[string]bool{client.RateControlDefaultClass: true}
	p := s.policies[stream]
	if p != nil {
		for _, c := range p.CustomClasses {
			known[c.Name] = true
		}
	}
	for _, r := range s.rules[stream] {
		known[r.ClassName] = true
	}
	var missing []string
	for _, r := range rules {
		if q := strconv.Quote(r.ClassName); !known[r.ClassName] && !slices.Contains(missing, q) {
			missing = append(missing, q)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	if p == nil {
		return &configErr{msg: fmt.Sprintf("Class label rules name %s, but %s has no rate control policy; create the policy with these classes first", strings.Join(missing, ", "), stream)}
	}
	return &configErr{msg: fmt.Sprintf("Class label rules name %s, which the %s rate control policy doesn't have; add the classes to the policy first", strings.Join(missing, ", "), stream)}
}

func (f *fakeUMS) rateControl() *fakeRateControl {
	return configState(f, "rate_control", func() *fakeRateControl {
		return &fakeRateControl{policies: map[string]*client.RateControlPolicy{}, rules: map[string][]client.RateControlLabelRule{}}
	})
}

func rcStreamVar(vars map[string]any) (string, *configErr) {
	s, _ := vars["streamType"].(string)
	if s == "" {
		return "", nil // all streams
	}
	if !slices.Contains(client.RateControlStreamTypes, s) {
		return "", &configErr{msg: fmt.Sprintf("Value %q does not exist in \"StreamType!\" enum.", s)}
	}
	return s, nil
}

func init() {
	registerConfigOp("listRateControlPolicy", func(f *fakeUMS, vars map[string]any, _ bool) (any, *configErr) {
		s, gerr := rcStreamVar(vars)
		if gerr != nil {
			return nil, gerr
		}
		out := []*client.RateControlPolicy{}
		for _, st := range client.RateControlStreamTypes {
			if p := f.rateControl().policies[st]; p != nil && (s == "" || s == st) {
				out = append(out, p)
			}
		}
		return out, nil
	})
	registerConfigOp("listRateControlClassLabelRules", func(f *fakeUMS, vars map[string]any, _ bool) (any, *configErr) {
		s, gerr := rcStreamVar(vars)
		if gerr != nil {
			return nil, gerr
		}
		out := []map[string]any{}
		for _, st := range client.RateControlStreamTypes {
			if r, ok := f.rateControl().rules[st]; ok && (s == "" || s == st) {
				out = append(out, map[string]any{"streamType": st, "labelRules": r})
			}
		}
		return out, nil
	})
	registerConfigOp("addOrUpdateRateControlPolicy", func(f *fakeUMS, vars map[string]any, terraform bool) (any, *configErr) {
		var p client.RateControlPolicy
		if err := decodeVar(vars, "p", &p); err != nil {
			return nil, &configErr{msg: "bad rateControlPolicy: " + err.Error()}
		}
		if !slices.Contains(client.RateControlStreamTypes, p.StreamType) {
			return nil, &configErr{msg: fmt.Sprintf("Value %q does not exist in \"StreamType!\" enum.", p.StreamType)}
		}
		if gerr := f.configLocked(client.ManagedTypeRateControlPolicy, p.StreamType, terraform); gerr != nil {
			return nil, gerr
		}
		if p.DefaultClass == nil || p.DefaultClass.Name != client.RateControlDefaultClass {
			return nil, &configErr{msg: "Default rate control policy class requires default as class name"}
		}
		total := p.DefaultClass.Rate
		for _, c := range p.CustomClasses {
			total += c.Rate
			if c.Name == client.RateControlDefaultClass {
				return nil, &configErr{msg: "Default class name is reserved for default rate control policy class"}
			}
			if c.Name == "" {
				return nil, &configErr{msg: "Class name cannot be empty"}
			}
		}
		if total > p.IngestionRate {
			return nil, &configErr{msg: fmt.Sprintf("Total rate of rate control policy classes (%d) exceeds ingestion rate (%d)", total, p.IngestionRate)}
		}
		s := f.rateControl()
		s.policies[p.StreamType] = &p
		s.ops = append(s.ops, "addOrUpdateRateControlPolicy "+p.StreamType)
		s.noteDrops(p.StreamType)
		return p, nil
	})
	registerConfigOp("addOrUpdateRateControlClassLabelRules", func(f *fakeUMS, vars map[string]any, terraform bool) (any, *configErr) {
		var in struct {
			StreamType string                        `json:"streamType"`
			LabelRules []client.RateControlLabelRule `json:"labelRules"`
		}
		if err := decodeVar(vars, "r", &in); err != nil {
			return nil, &configErr{msg: "bad rateControlClassLabelRules: " + err.Error()}
		}
		if in.LabelRules == nil {
			return nil, &configErr{msg: "must be defined: labelRules"}
		}
		if gerr := f.configLocked(client.ManagedTypeRateControlPolicy, in.StreamType, terraform); gerr != nil {
			return nil, gerr
		}
		for _, r := range in.LabelRules {
			if r.ClassName == "" {
				return nil, &configErr{msg: "Class name cannot be empty"}
			}
			if len(r.Labels) == 0 {
				return nil, &configErr{msg: "Class label rules cannot have empty filters"}
			}
			for _, l := range r.Labels {
				if l.Key == "" {
					return nil, &configErr{msg: "Label key cannot be empty"}
				}
				if l.Value == "" {
					return nil, &configErr{msg: "Label value cannot be empty"}
				}
			}
		}
		s := f.rateControl()
		if gerr := s.labelRuleClassesError(in.StreamType, in.LabelRules); gerr != nil {
			return nil, gerr
		}
		s.rules[in.StreamType] = in.LabelRules
		s.ops = append(s.ops, "addOrUpdateRateControlClassLabelRules "+in.StreamType)
		s.noteDrops(in.StreamType)
		return map[string]any{"streamType": in.StreamType, "labelRules": in.LabelRules}, nil
	})
	registerConfigOp("deleteRateControlPolicy", func(f *fakeUMS, vars map[string]any, terraform bool) (any, *configErr) {
		st, _ := vars["streamType"].(string)
		if gerr := f.configLocked(client.ManagedTypeRateControlPolicy, st, terraform); gerr != nil {
			return nil, gerr
		}
		s := f.rateControl()
		_, had := s.policies[st]
		delete(s.policies, st)
		s.ops = append(s.ops, "deleteRateControlPolicy "+st)
		s.noteDrops(st)
		return had, nil
	})
	registerConfigOp("deleteRateControlClassLabelRules", func(f *fakeUMS, vars map[string]any, terraform bool) (any, *configErr) {
		st, _ := vars["streamType"].(string)
		if gerr := f.configLocked(client.ManagedTypeRateControlPolicy, st, terraform); gerr != nil {
			return nil, gerr
		}
		s := f.rateControl()
		_, had := s.rules[st]
		delete(s.rules, st)
		s.ops = append(s.ops, "deleteRateControlClassLabelRules "+st)
		s.noteDrops(st)
		return had, nil
	})
}
