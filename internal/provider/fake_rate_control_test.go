package provider

import (
	"fmt"
	"slices"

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
}

// rcMarkerType is the marker type the fake's writes check. (A variable, so
// configLocked doesn't look single-purpose to unparam until the other wave 3
// resources' fakes call it too.)
var rcMarkerType = client.ManagedTypeRateControlPolicy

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
		if gerr := f.configLocked(rcMarkerType, p.StreamType, terraform); gerr != nil {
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
		if gerr := f.configLocked(rcMarkerType, in.StreamType, terraform); gerr != nil {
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
		s.rules[in.StreamType] = in.LabelRules
		s.ops = append(s.ops, "addOrUpdateRateControlClassLabelRules "+in.StreamType)
		return map[string]any{"streamType": in.StreamType, "labelRules": in.LabelRules}, nil
	})
	registerConfigOp("deleteRateControlPolicy", func(f *fakeUMS, vars map[string]any, terraform bool) (any, *configErr) {
		st, _ := vars["streamType"].(string)
		if gerr := f.configLocked(rcMarkerType, st, terraform); gerr != nil {
			return nil, gerr
		}
		s := f.rateControl()
		_, had := s.policies[st]
		delete(s.policies, st)
		s.ops = append(s.ops, "deleteRateControlPolicy "+st)
		return had, nil
	})
	registerConfigOp("deleteRateControlClassLabelRules", func(f *fakeUMS, vars map[string]any, terraform bool) (any, *configErr) {
		st, _ := vars["streamType"].(string)
		if gerr := f.configLocked(rcMarkerType, st, terraform); gerr != nil {
			return nil, gerr
		}
		s := f.rateControl()
		_, had := s.rules[st]
		delete(s.rules, st)
		s.ops = append(s.ops, "deleteRateControlClassLabelRules "+st)
		return had, nil
	})
}
