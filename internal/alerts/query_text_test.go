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

// Several =~ values become one alternation, which reads back as the values.
func TestRegexAlternatives(t *testing.T) {
	joined := joinRegexAlternatives([]Filter{{Attribute: "a", Operator: FilterRegex, Values: []string{"GET .*", "x|y", `\(z`}}})
	if got := joined[0].Values; len(got) != 1 || got[0] != `(GET .*)|(x|y)|(\(z)` {
		t.Fatalf("joined %q", got)
	}
	if got := splitRegexAlternatives(joined[0].Values[0]); strings.Join(got, ",") != `GET .*,x|y,\(z` {
		t.Errorf("split %q", got)
	}
	for _, v := range []string{"GET .*", "(a)", "(a)(b)|(c)", "(a)|b", "(a|b)", "([)])|(c)x", "(a))|((b)", "(?:a)|(?:b)", "(?i:GET .*)|(POST)", "(a)|(?i)b"} {
		if got := splitRegexAlternatives(v); got != nil {
			t.Errorf("%q split into %q", v, got)
		}
	}
	// A value holding a flag group is wrapped in a plain group, and splits back.
	if got := splitRegexAlternatives(joinRegexAlternatives([]Filter{{Operator: FilterRegex, Values: []string{"(?i)get", "(?:post)"}}})[0].Values[0]); strings.Join(got, ",") != "(?i)get,(?:post)" {
		t.Errorf("flag groups: %q", got)
	}
	if got := splitRegexAlternatives("([)])|(c)"); strings.Join(got, ",") != "[)],c" {
		t.Errorf("class: %q", got)
	}
	// Negated values stay separate: excluding each is excluding them all.
	if got := joinRegexAlternatives([]Filter{{Operator: FilterNotRegex, Values: []string{"a", "b"}}}); len(got[0].Values) != 2 {
		t.Errorf("!~ joined: %q", got[0].Values)
	}
}

// A traces measure or group-by refuses every control character, as RUM's does.
func TestValidate_TracesNamesRefuseControlCharacters(t *testing.T) {
	for _, name := range []string{"a\tb", "a\x01b", `a"b`, `a\b`, "a\nb"} {
		s := thresholdSpec()
		s.Stream = Traces{GroupBy: []string{name}}
		var all []string
		for _, e := range s.Validate() {
			all = append(all, e.Error())
		}
		if !strings.Contains(strings.Join(all, "\n"), "can't be a measure or group-by") {
			t.Errorf("%q: %q", name, all)
		}
	}
}
