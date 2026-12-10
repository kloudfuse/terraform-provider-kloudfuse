package alerts

import (
	"strings"
	"testing"
)

// A heredoc's trailing newline doesn't stop a detection alert importing.
func TestImport_WrappedQueryWhitespace(t *testing.T) {
	for _, d := range []Detection{
		{Type: TypeAnomaly, Algorithm: AnomalyBasic},
		{Type: TypeOutliers},
		{Type: TypeChange},
		{Type: TypeForecast, Algorithm: ForecastLinear},
	} {
		s := thresholdSpec()
		s.Stream = Metrics{Query: "sum(rate(m[5m]))\n"}
		s.Detection = d
		if d.Type == TypeOutliers {
			s.Condition.Threshold = nil
		}
		main := buildMain(t, s)
		if _, err := FromRules(main, nil, ReadOptions{IntervalSecs: 60, MinStepSecs: 15}); err != nil {
			t.Errorf("%s: %v", d.Type, err)
		}
	}
}

// A comment in a wrapped query would swallow the rest of the stored
// expression; a plain threshold query keeps it.
func TestValidate_CommentInWrappedQuery(t *testing.T) {
	s := thresholdSpec()
	s.Stream = Metrics{Query: "up # note"}
	if errs := s.Validate(); len(errs) != 0 {
		t.Errorf("threshold: %v", errs)
	}
	for _, mod := range []func(*Spec){
		func(s *Spec) { s.Detection = Detection{Type: TypeChange} },
		func(s *Spec) { s.NoDataState = EvaluateAsZero },
	} {
		s := thresholdSpec()
		s.Stream = Metrics{Query: "up # note"}
		mod(&s)
		errs := s.Validate()
		if len(errs) == 0 || !strings.Contains(errs[0].Error(), "metrics.query: remove the # comment") {
			t.Errorf("errors %v", errs)
		}
	}
}

// A logs query ending in a comment would swallow the detection stage
// appended after it.
func TestValidate_LogsTrailingComment(t *testing.T) {
	for q, bad := range map[string]bool{
		`level="error" | count # prod errors`:  true,
		`level="error" | count // prod errors`: true,
		`level="error" | count /* prod`:        true,
		`level="error" | count`:                false,
		`msg="a # b" | count`:                  false,
		"level=\"error\" # prod\n| count":      false,
	} {
		s := thresholdSpec()
		s.Stream = Logs{Query: q}
		s.Detection = Detection{Type: TypeOutliers}
		s.Condition.Threshold = nil
		var all []string
		for _, e := range s.Validate() {
			all = append(all, e.Error())
		}
		got := strings.Contains(strings.Join(all, "\n"), "ends in a comment")
		if got != bad {
			t.Errorf("%q: errors %q", q, all)
		}
		if !bad {
			main := buildMain(t, s)
			if _, err := FromRules(main, nil, ReadOptions{IntervalSecs: 60, MinStepSecs: 15}); err != nil {
				t.Errorf("%q doesn't import: %v", q, err)
			}
		}
	}
	// Threshold appends nothing.
	s := thresholdSpec()
	s.Stream = Logs{Query: `level="error" | count # prod errors`}
	if errs := s.Validate(); len(errs) != 0 {
		t.Errorf("threshold: %v", errs)
	}
}
