package provider

import (
	"fmt"
	"sort"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

// The fake's metric shaping rules: config-mgmt-service's
// getMetricShapingRule, listMetricShapingRules and the create, update,
// delete, pause and resume mutations, with its lock (a marked rule written
// without the managed-by header is refused) and its partial updates (null
// filters, interval or keepOriginal leave the stored value alone).

type fakeShaping struct {
	rules  map[string]*client.MetricShapingRule
	nextID int
	// lastInput is the input variable of the last create or update.
	lastInput map[string]any
	// toggles counts pause and resume calls.
	toggles int
	// destructive logs each rule that was ever enabled with keepOriginal
	// false, dropping its source's original series.
	destructive []string
}

// noteDestructive records r if it's enabled and drops the originals.
func (s *fakeShaping) noteDestructive(r *client.MetricShapingRule) {
	if r.Enabled && !r.KeepOriginal {
		s.destructive = append(s.destructive, r.DestinationMetricName)
	}
}

func shapingState(f *fakeUMS) *fakeShaping {
	return configState(f, "metric_shaping_rule", func() *fakeShaping {
		return &fakeShaping{rules: map[string]*client.MetricShapingRule{}}
	})
}

// newID is a UUID, as config-mgmt-service mints.
func (s *fakeShaping) newID() string {
	s.nextID++
	return fmt.Sprintf("00000000-0000-4000-8000-%012d", s.nextID)
}

// add stores a rule as the UI would create it, and returns its id.
func (s *fakeShaping) add(r client.MetricShapingRule) string {
	r.ID = s.newID()
	if r.Filters == nil {
		r.Filters = []client.MetricShapingFilter{}
	}
	if r.Labels == nil {
		r.Labels = []string{}
	}
	s.rules[r.ID] = &r
	return r.ID
}

func (s *fakeShaping) byName(name string) *client.MetricShapingRule {
	for _, r := range s.rules {
		if r.DestinationMetricName == name {
			return r
		}
	}
	return nil
}

// shapingInput is MetricShapingRuleInput / UpdateMetricShapingRuleInput,
// with pointers where null means something.
type shapingInput struct {
	DestinationMetricName string                        `json:"destinationMetricName"`
	SourceMetricName      string                        `json:"sourceMetricName"`
	SourceMetricType      string                        `json:"sourceMetricType"`
	Aggregations          []string                      `json:"aggregations"`
	Labels                []string                      `json:"labels"`
	LabelOperation        string                        `json:"labelOperation"`
	Filters               *[]client.MetricShapingFilter `json:"filters"`
	FolderID              string                        `json:"folderId"`
	Interval              *string                       `json:"interval"`
	KeepOriginal          *bool                         `json:"keepOriginal"`
}

func copyRule(r *client.MetricShapingRule) *client.MetricShapingRule {
	c := *r
	c.Aggregations = append([]string{}, r.Aggregations...)
	c.Labels = append([]string{}, r.Labels...)
	c.Filters = append([]client.MetricShapingFilter{}, r.Filters...)
	return &c
}

// keepOriginalConflict is config-mgmt-service's rule that enabled rules on
// one source metric agree on keepOriginal.
func (s *fakeShaping) keepOriginalConflict(source string, keep bool, exclude string) *configErr {
	for _, r := range s.rules {
		if r.ID != exclude && r.Enabled && r.SourceMetricName == source && r.KeepOriginal != keep {
			return &configErr{msg: fmt.Sprintf("source metric %q already has an enabled rule (%q) with keepOriginal=%v", source, r.DestinationMetricName, r.KeepOriginal)}
		}
	}
	return nil
}

func shapingRuleID(vars map[string]any) string {
	id, _ := vars["id"].(string)
	return id
}

func init() {
	registerConfigOp("getMetricShapingRule", func(f *fakeUMS, vars map[string]any, _ bool) (any, *configErr) {
		name, _ := vars["destinationMetricName"].(string)
		if r := shapingState(f).byName(name); r != nil {
			return copyRule(r), nil
		}
		return nil, nil
	})
	registerConfigOp("listMetricShapingRules", func(f *fakeUMS, vars map[string]any, _ bool) (any, *configErr) {
		s := shapingState(f)
		var all []*client.MetricShapingRule
		for _, r := range s.rules {
			all = append(all, r)
		}
		// Sorted by destination name, as the server does.
		sort.Slice(all, func(i, j int) bool { return all[i].DestinationMetricName < all[j].DestinationMetricName })
		limit, offset := 200, 0
		if l, ok := vars["limit"].(float64); ok {
			limit = int(l)
		}
		if o, ok := vars["offset"].(float64); ok {
			offset = int(o)
		}
		items := []*client.MetricShapingRule{}
		for i := offset; i < len(all) && i < offset+limit; i++ {
			items = append(items, copyRule(all[i]))
		}
		return map[string]any{"items": items, "total": len(all)}, nil
	})
	registerConfigOp("createMetricShapingRule", func(f *fakeUMS, vars map[string]any, _ bool) (any, *configErr) {
		s := shapingState(f)
		s.lastInput, _ = vars["input"].(map[string]any)
		var in shapingInput
		if err := decodeVar(vars, "input", &in); err != nil {
			return nil, &configErr{msg: err.Error()}
		}
		if s.byName(in.DestinationMetricName) != nil {
			return nil, &configErr{msg: fmt.Sprintf("metric shaping rule with destinationMetricName %q already exists", in.DestinationMetricName)}
		}
		r := &client.MetricShapingRule{
			DestinationMetricName: in.DestinationMetricName, SourceMetricName: in.SourceMetricName, SourceMetricType: in.SourceMetricType,
			Aggregations: in.Aggregations, Labels: in.Labels, LabelOperation: in.LabelOperation, FolderID: in.FolderID,
			Filters: []client.MetricShapingFilter{}, Interval: "1m", Enabled: true,
		}
		if in.Filters != nil {
			r.Filters = *in.Filters
		}
		if in.Interval != nil {
			r.Interval = *in.Interval
		}
		if in.KeepOriginal != nil {
			r.KeepOriginal = *in.KeepOriginal
		}
		if e := s.keepOriginalConflict(r.SourceMetricName, r.KeepOriginal, ""); e != nil {
			return nil, e
		}
		r.ID = s.newID()
		s.rules[r.ID] = r
		s.noteDestructive(r)
		return copyRule(r), nil
	})
	registerConfigOp("updateMetricShapingRule", func(f *fakeUMS, vars map[string]any, terraform bool) (any, *configErr) {
		id := shapingRuleID(vars)
		if e := f.configLocked(client.ManagedTypeMetricShapingRule, id, terraform); e != nil {
			return nil, e
		}
		s := shapingState(f)
		s.lastInput, _ = vars["input"].(map[string]any)
		cur := s.rules[id]
		if cur == nil {
			return nil, &configErr{msg: fmt.Sprintf("metric shaping rule with id %q not found", id)}
		}
		var in shapingInput
		if err := decodeVar(vars, "input", &in); err != nil {
			return nil, &configErr{msg: err.Error()}
		}
		next := copyRule(cur)
		next.Aggregations, next.Labels, next.LabelOperation, next.FolderID = in.Aggregations, in.Labels, in.LabelOperation, in.FolderID
		if in.Filters != nil {
			next.Filters = *in.Filters
		}
		if in.Interval != nil {
			next.Interval = *in.Interval
		}
		if in.KeepOriginal != nil {
			next.KeepOriginal = *in.KeepOriginal
		}
		if next.Enabled {
			if e := s.keepOriginalConflict(next.SourceMetricName, next.KeepOriginal, id); e != nil {
				return nil, e
			}
		}
		s.rules[id] = next
		s.noteDestructive(next)
		return copyRule(next), nil
	})
	registerConfigOp("deleteMetricShapingRule", func(f *fakeUMS, vars map[string]any, terraform bool) (any, *configErr) {
		id := shapingRuleID(vars)
		if e := f.configLocked(client.ManagedTypeMetricShapingRule, id, terraform); e != nil {
			return nil, e
		}
		s := shapingState(f)
		if s.rules[id] == nil {
			return false, nil
		}
		delete(s.rules, id)
		return true, nil
	})
	toggle := func(enabled bool) configOp {
		return func(f *fakeUMS, vars map[string]any, terraform bool) (any, *configErr) {
			id := shapingRuleID(vars)
			if e := f.configLocked(client.ManagedTypeMetricShapingRule, id, terraform); e != nil {
				return nil, e
			}
			s := shapingState(f)
			r := s.rules[id]
			if r == nil {
				return nil, &configErr{msg: fmt.Sprintf("metric shaping rule with id %q not found", id)}
			}
			if enabled && !r.Enabled {
				if e := s.keepOriginalConflict(r.SourceMetricName, r.KeepOriginal, id); e != nil {
					return nil, e
				}
			}
			s.toggles++
			r.Enabled = enabled
			s.noteDestructive(r)
			return copyRule(r), nil
		}
	}
	registerConfigOp("pauseMetricShapingRule", toggle(false))
	registerConfigOp("resumeMetricShapingRule", toggle(true))
}
