package alerts

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

// Every firebird fixture reads back into the spec that builds it again.
func TestImport_RoundTripsFirebirdFixtures(t *testing.T) {
	for _, f := range loadFixtures(t) {
		t.Run(f.Name, func(t *testing.T) {
			var main Rule
			if err := json.Unmarshal(f.Expected.Main, &main); err != nil {
				t.Fatal(err)
			}
			var warning *Rule
			if string(f.Expected.Warning) != "null" {
				warning = &Rule{}
				if err := json.Unmarshal(f.Expected.Warning, warning); err != nil {
					t.Fatal(err)
				}
			}
			userTrue := map[string]bool{}
			for k, v := range f.TF.Labels {
				if v == "true" {
					userTrue[k] = true
				}
			}
			// A traces rule whose `=` and `!=` on one facet overlap stores the
			// difference in extraData (toLegacyTraceFilters), while query A keeps
			// both: the editor reopens it without the `!=`, and import refuses it.
			if f.Name == "traces_filters_merge_regex" || f.Name == "traces_include_minus_exclude" {
				if _, err := FromRules(main, warning, ReadOptions{IntervalSecs: 60, DatasourceUID: f.datasource().UID}); err == nil || !strings.Contains(err.Error(), "isn't what the editor writes") {
					t.Fatalf("lossy extraData import: %v", err)
				}
				return
			}
			// RUM: a performance-chart alert, and = with != on one facet
			// (which firebird runs as != for both), are refused.
			if r := f.TF.Rum; r != nil && (r.SeriesOperation != "" || f.Name == "rum_eq_neq_same_facet" || f.Name == "rum_distinctcount_no_measure") {
				want := "has both = and != filters"
				if f.Name == "rum_distinctcount_no_measure" {
					want = "distinctcount counts the distinct values"
				}
				if r.SeriesOperation != "" {
					want = "created from a RUM performance chart and watches the error rate (errorSeries)"
				}
				if _, err := FromRules(main, warning, ReadOptions{IntervalSecs: 60, DatasourceUID: f.datasource().UID}); err == nil || !strings.Contains(err.Error(), want) {
					t.Fatalf("RUM import: %v", err)
				}
				return
			}
			if f.TF.APM != nil && !HasExtraData(f.TF.APM.KPI) {
				// Without extraData (errors/s) the editors reopen it only as a raw query; import refuses it.
				if _, err := FromRules(main, warning, ReadOptions{IntervalSecs: 60}); err == nil || !strings.Contains(err.Error(), "no readable APM extraData") {
					t.Fatalf("errors/s import: %v", err)
				}
				return
			}
			s, err := FromRules(main, warning, ReadOptions{IntervalSecs: IntervalSeconds(f.Expected.EvalInterval), MinStepSecs: f.MinStepSecs, UserTrueLabels: userTrue, NativeHistogram: f.NativeHistogram(), DatasourceUID: f.datasource().UID})
			if err != nil {
				t.Fatal(err)
			}
			ds := f.datasource()
			rebuilt, rebuiltWarning, err := BuildRules(s, ds)
			if err != nil {
				t.Fatal(err)
			}
			if d := Diff(rebuilt, main); len(d) > 0 {
				t.Errorf("main differs after import: %v", d)
			}
			if warning != nil {
				if rebuiltWarning == nil {
					t.Fatal("warning lost on import")
				}
				if d := Diff(*rebuiltWarning, *warning); len(d) > 0 {
					t.Errorf("warning differs after import: %v", d)
				}
			}
			want := f.spec(t).withDefaults()
			got := s.withDefaults()
			if want.Detection.Interval == "" {
				got.Detection.Interval = ""
			}
			if !sameStream(got.Stream, want.Stream) || !reflect.DeepEqual(got.Detection, want.Detection) || !reflect.DeepEqual(got.Condition, want.Condition) {
				t.Errorf("spec differs:\n got  %+v %+v %+v\n want %+v %+v %+v", got.Stream, got.Detection, got.Condition, want.Stream, want.Detection, want.Condition)
			}
		})
	}
}

// sameStream compares streams, an empty map equal to none.
func sameStream(a, b Stream) bool {
	// Events filters read back merged as the builder stores them: compare
	// what they write.
	if ea, ok := a.(Events); ok {
		if eb, ok := b.(Events); ok {
			return reflect.DeepEqual(ea.ExtraAnnotations(nil), eb.ExtraAnnotations(nil))
		}
	}
	if ta, ok := a.(Traces); ok {
		if tb, ok := b.(Traces); ok {
			ea, _ := ta.Expr(&Spec{Window: "5m"}, 60)
			eb, _ := tb.Expr(&Spec{Window: "5m"}, 60)
			return ea == eb && reflect.DeepEqual(ta.ExtraAnnotations(nil), tb.ExtraAnnotations(nil))
		}
	}
	// A RUM regex chip's " OR " alternatives read back as separate values:
	// compare what they write.
	if ra, ok := a.(Rum); ok {
		if rb, ok := b.(Rum); ok {
			ea, _ := ra.Expr(&Spec{Window: "5m"}, 60)
			eb, _ := rb.Expr(&Spec{Window: "5m"}, 60)
			return ea == eb && reflect.DeepEqual(ra.ExtraAnnotations(nil), rb.ExtraAnnotations(nil))
		}
	}
	norm := func(s Stream) Stream {
		if x, ok := s.(APM); ok {
			if len(x.Filters) == 0 {
				x.Filters = nil
			}
			if len(x.Service.Labels) == 0 {
				x.Service.Labels = nil
			}
			return x
		}
		return s
	}
	return reflect.DeepEqual(norm(a), norm(b))
}

func TestImport_Refusals(t *testing.T) {
	base := func() Rule {
		return Rule{UID: "u", Annotations: map[string]string{"kfuseAlertVersion": KfuseAlertVersion, "ruleType": "metrics", "alertType": "threshold"}}
	}
	r := base()
	r.Annotations["kfuseAlertVersion"] = "2.1.0"
	if _, err := FromRules(r, nil, ReadOptions{IntervalSecs: 60, MinStepSecs: 15}); err == nil || !strings.Contains(err.Error(), "newer Kloudfuse release") {
		t.Errorf("unknown version: %v", err)
	}
	// An older version isn't blamed on a newer release.
	for _, v := range []string{"1.0.0", "2.0.0", "2"} {
		r = base()
		r.Annotations["kfuseAlertVersion"] = v
		if _, err := FromRules(r, nil, ReadOptions{IntervalSecs: 60, MinStepSecs: 15}); err == nil || !strings.Contains(err.Error(), "older than any this provider reads") {
			t.Errorf("%s: %v", v, err)
		}
	}
	r = base()
	r.Annotations["kfuseAlertVersion"] = "next"
	if _, err := FromRules(r, nil, ReadOptions{IntervalSecs: 60, MinStepSecs: 15}); err == nil || !strings.Contains(err.Error(), "newer Kloudfuse release") {
		t.Errorf("unparsable version: %v", err)
	}
	r = base()
	delete(r.Annotations, "kfuseAlertVersion")
	if _, err := FromRules(r, nil, ReadOptions{IntervalSecs: 60, MinStepSecs: 15}); err == nil || !strings.Contains(err.Error(), "wasn't written by the Kloudfuse alert editor") {
		t.Errorf("no version: %v", err)
	}
	r = base()
	r.Annotations["ruleType"] = "synthetics"
	if _, err := FromRules(r, nil, ReadOptions{IntervalSecs: 60, MinStepSecs: 15}); err == nil || !strings.Contains(err.Error(), "metrics, logs, APM, events, traces and RUM alerts only") {
		t.Errorf("unknown stream: %v", err)
	}
	// LogQL logs rules, by their extraData or legacy's logQL annotation.
	for _, ann := range []map[string]string{
		{"extraData": `{"queryLangType":"logql","queries":[{"expr":"{app=\"api\"} |= \"error\""}]}`},
		{"logQL": `sum(count_over_time({app="api"}[5m]))`},
	} {
		r = base()
		r.Annotations["ruleType"] = "logs"
		for k, v := range ann {
			r.Annotations[k] = v
		}
		r.Data = []Query{{RefID: "A", Model: map[string]any{"expr": `{app="api"} |= "error"`}}}
		if _, err := FromRules(r, nil, ReadOptions{IntervalSecs: 60, MinStepSecs: 15}); err == nil || !strings.Contains(err.Error(), "LogQL") {
			t.Errorf("LogQL %v: %v", ann, err)
		}
	}
}

func TestStandIns_SameLength(t *testing.T) {
	for _, q := range []string{
		`rate(m[$__rate_interval])`, `m offset $o`, `m * $__interval_ms`, `rate(m[${win}])[$__range:$__interval]`,
		`m{job="$job"}`, `${metric}_total`, `rate(m[[[w]]])`, `# $x
m`,
	} {
		vars := standIns(q)
		sub := render(q, vars)
		if len(sub) != len(q) {
			t.Errorf("%q: stand-in %q changed length", q, sub)
		}
		if _, err := promParser.ParseExpr(sub); err != nil {
			t.Errorf("%q: stand-in %q doesn't parse: %v", q, sub, err)
		}
		if strings.Contains(q, `"$job"`) && len(vars) != 0 {
			t.Errorf("%q: a variable inside a string was replaced", q)
		}
	}
}

// A variable where the grammar wants a scalar reads as a number.
func TestParsePromQL_ScalarVariables(t *testing.T) {
	for _, q := range []string{
		`topk($limit, requests_total)`,
		`topk(${limit}, sum by (svc) (rate(m[$__rate_interval])))`,
		`quantile_over_time($q, m[5m])`,
		`histogram_quantile($q, sum by (le) (rate(h_bucket[5m])))`,
		`topk($limit, $metric)`,
		`m > $threshold`,
		`label_replace(m, "dst", "$1", "src", "(.*)")`,
	} {
		if err := CheckPromQL(q); err != nil {
			t.Errorf("%q: %v", q, err)
		}
	}
	if CheckPromQL(`topk($limit, `) == nil {
		t.Error("an incomplete query parsed")
	}
	// The change builder offsets the selector, not the scalar.
	if got := BuildChangeExpr(`topk($limit, m)`, ChangeAbsolute, "1h"); got != `topk($limit, m) - topk($limit, m offset 1h)` {
		t.Errorf("change of topk = %q", got)
	}
}

func TestJSNumber(t *testing.T) {
	for in, want := range map[float64]string{90: "90", 90.5: "90.5", -0.2: "-0.2", 1e21: "1e+21", 1e-7: "1e-7", 0.000001: "0.000001", 123456789012: "123456789012"} {
		if got := JSNumber(in); got != want {
			t.Errorf("JSNumber(%v) = %q, want %q", in, got, want)
		}
	}
}

func TestValidate_Combinations(t *testing.T) {
	f := func(v float64) *float64 { return &v }
	cases := []struct {
		name string
		spec Spec
		want string
	}{
		{"anomaly lt", Spec{Detection: Detection{Type: TypeAnomaly, Algorithm: AnomalyBasic}, Condition: Condition{Operator: OpLT, Threshold: f(1)}}, `anomaly detection only supports "gt"`},
		{"outliers threshold", Spec{Detection: Detection{Type: TypeOutliers}, Condition: Condition{Threshold: f(1)}}, "outliers detection has no threshold"},
		{"recovery on change", Spec{Detection: Detection{Type: TypeChange}, Condition: Condition{Threshold: f(1), Recovery: f(0)}}, "only threshold detection has a recovery threshold"},
		{"zero on forecast", Spec{Detection: Detection{Type: TypeForecast, Algorithm: ForecastLinear}, NoDataState: EvaluateAsZero, Condition: Condition{Threshold: f(1)}}, `"EvaluateAsZero" is only available`},
		{"warning gte", Spec{Condition: Condition{Operator: OpGTE, Threshold: f(1)}, Warning: &Warning{Threshold: 1}}, "warning tier is only available"},
		{"seasonal 7d", Spec{Detection: Detection{Type: TypeForecast, Algorithm: ForecastSeasonal, Duration: "7d"}, Condition: Condition{Threshold: f(1)}}, "seasonal forecasts offer"},
		{"linear seasonality", Spec{Detection: Detection{Type: TypeForecast, Algorithm: ForecastLinear, Seasonality: Daily}, Condition: Condition{Threshold: f(1)}}, "only seasonal forecasts have a seasonality"},
		{"agile window", Spec{Detection: Detection{Type: TypeAnomaly, Algorithm: AnomalyAgile, AnomalyWindow: "5m"}, Condition: Condition{Threshold: f(1)}}, "only the basic and robust algorithms"},
		{"basic seasonality", Spec{Detection: Detection{Type: TypeAnomaly, Algorithm: AnomalyBasic, Seasonality: Daily}, Condition: Condition{Threshold: f(1)}}, "only the robust and agile-robust"},
		{"bad interval", Spec{Detection: Detection{Type: TypeForecast, Algorithm: ForecastSeasonal, Seasonality: Hourly, Interval: "1h"}, Condition: Condition{Threshold: f(1)}}, "hourly seasonal forecast offers"},
		{"no threshold", Spec{}, "condition.threshold: required"},
		{"bad query", Spec{Stream: Metrics{Query: "sum(rate(m[5m])"}, Condition: Condition{Threshold: f(1)}}, "doesn't parse"},
		{"reserved annotation", Spec{Annotations: map[string]string{"summary": "x"}, Condition: Condition{Threshold: f(1)}}, `annotations: "summary" is reserved: the alert editor sets it from the alert's own settings; use summary`},
		{"empty annotation key", Spec{Annotations: map[string]string{"": "x"}, Condition: Condition{Threshold: f(1)}}, "annotations: a key can't be empty"},
		{"unshiftable change", Spec{Stream: Metrics{Query: "m offset $o"}, Detection: Detection{Type: TypeChange}, Condition: Condition{Threshold: f(1)}}, "can't add 1h to the offset $o"},
	}
	for _, c := range cases {
		if c.spec.Stream == nil {
			c.spec.Stream = Metrics{Query: "m"}
		}
		errs := c.spec.Validate()
		var all []string
		for _, e := range errs {
			all = append(all, e.Error())
		}
		if !strings.Contains(strings.Join(all, "\n"), c.want) {
			t.Errorf("%s: errors %q, want one containing %q", c.name, all, c.want)
		}
	}
	ok := Spec{Stream: Metrics{Query: "m"}, Condition: Condition{Threshold: f(1)}}
	if errs := ok.Validate(); len(errs) != 0 {
		t.Errorf("valid spec: %v", errs)
	}
}

func fixtureRule(t *testing.T, name string) Rule {
	t.Helper()
	for _, f := range loadFixtures(t) {
		if f.Name == name {
			var r Rule
			if err := json.Unmarshal(f.Expected.Main, &r); err != nil {
				t.Fatal(err)
			}
			return r
		}
	}
	t.Fatalf("no fixture %s", name)
	return Rule{}
}

// Import refuses settings that don't write query A back as stored.
func TestImport_RefusesQueriesItWouldRewrite(t *testing.T) {
	// A seasonal forecast whose band (2, for gt) doesn't follow its operator.
	r := fixtureRule(t, "forecast_seasonal_daily")
	conds, _ := r.query("C").Model["conditions"].([]any)
	entry, _ := conds[0].(map[string]any)
	ev, _ := entry["evaluator"].(map[string]any)
	ev["type"] = OpLT
	if _, err := FromRules(r, nil, ReadOptions{IntervalSecs: 60, MinStepSecs: 15}); err == nil || !strings.Contains(err.Error(), "isn't what the editor writes") {
		t.Errorf("band against operator: %v", err)
	}
	// Evaluate-as-zero marked, but query A has no default_zero().
	r = fixtureRule(t, "threshold_basic")
	r.NoDataState, r.Annotations["defaultZero"] = "OK", "true"
	if _, err := FromRules(r, nil, ReadOptions{IntervalSecs: 60, MinStepSecs: 15}); err == nil || !strings.Contains(err.Error(), "isn't what the editor writes") {
		t.Errorf("defaultZero without wrapper: %v", err)
	}
	// The untouched rules import.
	for _, name := range []string{"forecast_seasonal_daily", "threshold_basic", "threshold_evaluate_as_zero"} {
		if _, err := FromRules(fixtureRule(t, name), nil, ReadOptions{IntervalSecs: 60, MinStepSecs: 15}); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// Every threshold JSNumber writes into an anomaly's math reads back.
func TestImport_AnomalyThresholdNotation(t *testing.T) {
	for _, v := range []float64{20, 0.5, 1e-7, -2.5e-8, 1e21, 1.5e+22, 123456789} {
		s := Spec{UID: "u", Title: "t", FolderUID: "f", Stream: Metrics{Query: "m"},
			Detection: Detection{Type: TypeAnomaly, Algorithm: AnomalyAgile}, Condition: Condition{Threshold: &v}}
		main, _, err := BuildRules(s, Datasource{UID: "ds", Type: "prometheus", MinStepSecs: 15})
		if err != nil {
			t.Fatal(err)
		}
		got, err := FromRules(main, nil, ReadOptions{IntervalSecs: 60, MinStepSecs: 15})
		if err != nil {
			t.Errorf("%v: %v", v, err)
			continue
		}
		if got.Condition.Threshold == nil || *got.Condition.Threshold != v {
			t.Errorf("%v read back as %v", v, got.Condition.Threshold)
		}
	}
}

// A literal the regex accepts but float64 can't hold is an import problem,
// not a silently missing threshold.
func TestImport_AnomalyThresholdOutOfRange(t *testing.T) {
	v := 20.0
	s := Spec{UID: "u", Title: "t", FolderUID: "f", Stream: Metrics{Query: "m"},
		Detection: Detection{Type: TypeAnomaly, Algorithm: AnomalyAgile}, Condition: Condition{Threshold: &v}}
	main, _, err := BuildRules(s, Datasource{UID: "ds", Type: "prometheus", MinStepSecs: 15})
	if err != nil {
		t.Fatal(err)
	}
	d := main.query("D")
	d.Model["expression"] = "$B / $C * 100 > 1e999"
	if _, err := FromRules(main, nil, ReadOptions{IntervalSecs: 60, MinStepSecs: 15}); err == nil || !strings.Contains(err.Error(), "isn't a finite number") {
		t.Fatalf("err = %v", err)
	}
}

func TestValidate_WarningContactPoints(t *testing.T) {
	f := 1.0
	for cp, want := range map[string]string{"team": "is also a custom label", "kfuse_policy": "reserved", "kfuse_policy_group": "reserved"} {
		s := Spec{Stream: Metrics{Query: "m"}, Condition: Condition{Threshold: &f}, Labels: map[string]string{"team": "sre"},
			Warning: &Warning{Threshold: 1, ContactPoints: []string{cp}}}
		var all []string
		for _, e := range s.Validate() {
			all = append(all, e.Error())
		}
		joined := strings.Join(all, "\n")
		if !strings.Contains(joined, `warning.contact_points: "`+cp+`"`) || !strings.Contains(joined, want) {
			t.Errorf("%s: %q", cp, all)
		}
	}
}

func apmSpec(kpi string, native bool, anomaly bool) Spec {
	f := 10.0
	s := Spec{UID: "u", Title: "t", FolderUID: "f", Window: "5m", EvaluateEvery: "1m",
		Stream:    APM{Service: APMService{Name: "checkout", Labels: map[string]string{"namespace": "prod"}, Hash: "h"}, KPI: kpi, NativeHistogram: native},
		Condition: Condition{Operator: OpGT, Threshold: &f}}
	if anomaly {
		s.Detection = Detection{Type: TypeAnomaly, Algorithm: AnomalyAgile}
	}
	return s
}

// An APM rule on the other histogram family than the install's imports,
// threshold or anomaly (whose wrapper import strips before probing).
func TestImport_APMOtherHistogramFamily(t *testing.T) {
	for _, anomaly := range []bool{false, true} {
		for _, kpi := range []string{"latency-p99", KPIApdex} {
			main, _, err := BuildRules(apmSpec(kpi, true, anomaly), Datasource{UID: "kfuse-ds", Type: "prometheus", MinStepSecs: 15})
			if err != nil {
				t.Fatal(err)
			}
			got, err := FromRules(main, nil, ReadOptions{IntervalSecs: 60, MinStepSecs: 15, NativeHistogram: false})
			if err != nil {
				t.Errorf("%s anomaly=%v: %v", kpi, anomaly, err)
				continue
			}
			if a, _ := got.Stream.(APM); !a.NativeHistogram {
				t.Errorf("%s anomaly=%v: read back on the classic family", kpi, anomaly)
			}
		}
	}
}

// A service name with a quote or backslash is escaped in the query (firebird
// writes it raw, which doesn't parse, or reads as another name).
func TestAPM_ServiceNameEscaped(t *testing.T) {
	for name, want := range map[string]string{`pay\bments`: `service_name="pay\\bments"`, `pay"ments`: `service_name="pay\"ments"`} {
		s := apmSpec(KPIRequestsPerSecond, false, false)
		a, _ := s.Stream.(APM)
		a.Service.Name = name
		s.Stream = a
		expr, err := a.KPIExpr(60)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(expr, want) {
			t.Errorf("%q: expr %q lacks %s", name, expr, want)
		}
		if err := CheckPromQL(expr); err != nil {
			t.Errorf("%q: %v", name, err)
		}
		main, _, err := BuildRules(s, Datasource{UID: "kfuse-ds", Type: "prometheus", MinStepSecs: 15})
		if err != nil {
			t.Fatal(err)
		}
		got, err := FromRules(main, nil, ReadOptions{IntervalSecs: 60, MinStepSecs: 15})
		if err != nil {
			t.Errorf("%q: import: %v", name, err)
		} else if ga, _ := got.Stream.(APM); ga.Service.Name != name {
			t.Errorf("%q: imported as %q", name, ga.Service.Name)
		}
	}
}

func TestAPM_Validate(t *testing.T) {
	s := apmSpec(KPIRequestsPerSecond, false, false)
	a, _ := s.Stream.(APM)
	a.Service.Labels = map[string]string{"k8s.namespace": "prod"}
	s.Stream = a
	// Accepted as the editor accepts it: the query drops the label, extraData keeps it.
	if errs := s.Validate(); len(errs) != 0 {
		t.Errorf("errors: %q", errs)
	}
	if q, _ := a.KPIExpr(60); strings.Contains(q, "k8s") {
		t.Errorf("query matches on an invalid label name: %s", q)
	}
	if extra := a.ExtraAnnotations(&s)["extraData"]; !strings.Contains(extra, `"k8s.namespace":"prod"`) {
		t.Errorf("extraData lost the label: %s", extra)
	}
	for kpi, uses := range map[string]bool{"latency-p50": true, "latency-p99": true, KPIApdex: true, "latency-avg": false,
		"latency-min": false, "latency-max": false, KPIRequestsPerSecond: false, KPIErrorsPerSecond: false, KPIErrorPercent: false} {
		if UsesHistogramFamily(kpi) != uses {
			t.Errorf("UsesHistogramFamily(%s) = %v", kpi, !uses)
		}
		// The claim is about the query: the family changes it exactly for these KPIs.
		classic, _ := APM{Service: APMService{Name: "x"}, KPI: kpi}.KPIExpr(60)
		native, _ := APM{Service: APMService{Name: "x"}, KPI: kpi, NativeHistogram: true}.KPIExpr(60)
		if (classic != native) != uses {
			t.Errorf("%s: family changes the query = %v", kpi, classic != native)
		}
	}
}

// The baked-timestamp normalization applies to GraphQL streams only: in a
// metrics query the same text is query text, and a change to it is drift.
func TestDiff_TimestampNormalizedForGraphQLStreamsOnly(t *testing.T) {
	f := 1.0
	build := func(query string) Rule {
		main, _, err := BuildRules(Spec{UID: "u", Title: "t", FolderUID: "f", Stream: Metrics{Query: query}, Condition: Condition{Threshold: &f}},
			Datasource{UID: "ds", Type: "prometheus", MinStepSecs: 15})
		if err != nil {
			t.Fatal(err)
		}
		return main
	}
	a := build(`up{note="timestamp: \"2026-01-01T00:00:00.000Z\""}`)
	b := build(`up{note="timestamp: \"2027-01-01T00:00:00.000Z\""}`)
	if d := Diff(a, b); len(d) == 0 {
		t.Error("a metrics query's timestamp text change wasn't drift")
	}
	ev := Spec{UID: "u", Title: "t", FolderUID: "f", Stream: Events{}, Condition: Condition{Threshold: &f}, QueryTimestamp: "2026-01-01T00:00:00.000Z"}
	e1, _, _ := BuildRules(ev, Datasource{UID: "ds", Type: "prometheus", MinStepSecs: 15})
	ev.QueryTimestamp = "2027-01-01T00:00:00.000Z"
	e2, _, _ := BuildRules(ev, Datasource{UID: "ds", Type: "prometheus", MinStepSecs: 15})
	if d := Diff(e1, e2); len(d) != 0 {
		t.Errorf("an events rule's baked timestamp was drift: %v", d)
	}
}

// An events rule whose query A runs elsewhere than the events datasource is refused.
func TestImport_EventsDatasourceChecked(t *testing.T) {
	f := 1.0
	main, _, err := BuildRules(Spec{UID: "u", Title: "t", FolderUID: "f", Window: "5m", EvaluateEvery: "1m", Stream: Events{}, Condition: Condition{Threshold: &f}},
		Datasource{UID: "kfuse-events-ds", Type: "prometheus", MinStepSecs: 15})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := FromRules(main, nil, ReadOptions{IntervalSecs: 60, MinStepSecs: 15, DatasourceUID: "kfuse-events-ds"}); err != nil {
		t.Fatalf("on its datasource: %v", err)
	}
	if _, err := FromRules(main, nil, ReadOptions{IntervalSecs: 60, MinStepSecs: 15, DatasourceUID: "other"}); err == nil || !strings.Contains(err.Error(), "not KfuseEventsAlertsDatasource") {
		t.Errorf("datasourceUid elsewhere: %v", err)
	}
	// The model's datasource counts too, when it names one.
	main.Data[0].Model["datasource"] = map[string]any{"type": "prometheus", "uid": "other"}
	if _, err := FromRules(main, nil, ReadOptions{IntervalSecs: 60, MinStepSecs: 15, DatasourceUID: "kfuse-events-ds"}); err == nil ||
		!strings.Contains(err.Error(), `names datasource "other" in its model`) {
		t.Errorf("model datasource elsewhere: %v", err)
	}
	// The legacy editor writes the model's datasource without a uid.
	main.Data[0].Model["datasource"] = map[string]any{"type": "prometheus"}
	if _, err := FromRules(main, nil, ReadOptions{IntervalSecs: 60, MinStepSecs: 15, DatasourceUID: "kfuse-events-ds"}); err != nil {
		t.Errorf("legacy model datasource without a uid: %v", err)
	}
}

// Every control character is escaped in a GraphQL string.
func TestEscapeGraphQLValue_ControlCharacters(t *testing.T) {
	got := escapeGraphQLValue("a\bb\fc\x01d\x1fe\"\\\n\r\t")
	want := `a\bb\fc\u0001d\u001Fe\"\\\n\r\t`
	if got != want {
		t.Errorf("got %s, want %s", got, want)
	}
	expr, _ := Events{Filters: []Filter{{Attribute: "reason", Operator: FilterEq, Values: []string{"x\by"}}}}.Expr(&Spec{Window: "5m"}, 60)
	if !strings.Contains(expr, `value: \"x\\by\"`) {
		t.Errorf("events query: %s", expr)
	}
}

// Traces rules are refused on another datasource and with a detection other
// than threshold, which the traces editor doesn't offer.
func TestImport_TracesChecks(t *testing.T) {
	f := 1.0
	main, _, err := BuildRules(Spec{UID: "u", Title: "t", FolderUID: "f", Window: "5m", EvaluateEvery: "1m", Stream: Traces{}, Condition: Condition{Threshold: &f}},
		Datasource{UID: "kfuse-trace-ds", Type: "prometheus", MinStepSecs: 15})
	if err != nil {
		t.Fatal(err)
	}
	opts := ReadOptions{IntervalSecs: 60, MinStepSecs: 15, DatasourceUID: "kfuse-trace-ds"}
	if _, err := FromRules(main, nil, opts); err != nil {
		t.Fatalf("threshold on its datasource: %v", err)
	}
	if _, err := FromRules(main, nil, ReadOptions{IntervalSecs: 60, MinStepSecs: 15, DatasourceUID: "other"}); err == nil || !strings.Contains(err.Error(), "not KfuseTraceAlertsDatasource") {
		t.Errorf("datasource elsewhere: %v", err)
	}
	main.Annotations["alertType"] = "outliers"
	if _, err := FromRules(main, nil, opts); err == nil || !strings.Contains(err.Error(), "threshold detection only") {
		t.Errorf("outliers: %v", err)
	}
}

// A RUM rule whose extraData has no searchBarState chips (legacy's) reads
// its filters from the flat maps, as rumFilterToQueryFilters does.
func TestImport_RumFiltersFromLegacyMaps(t *testing.T) {
	var f fixture
	for _, fx := range loadFixtures(t) {
		if fx.Name == "rum_filters_all_ops" {
			f = fx
		}
	}
	main, _, err := BuildRules(f.spec(t), f.datasource())
	if err != nil {
		t.Fatal(err)
	}
	// Empty queries[0]'s chips, keeping the document's key order.
	extra := main.Annotations["extraData"]
	start := strings.Index(extra, `"searchBarState":{"filters":[`) + len(`"searchBarState":{"filters":[`)
	end := strings.Index(extra, `]},"visualizeAs"`)
	main.Annotations["extraData"] = extra[:start] + extra[end:]
	s, err := FromRules(main, nil, ReadOptions{IntervalSecs: 60, DatasourceUID: "kfuse-rum-ds"})
	if err != nil {
		t.Fatal(err)
	}
	r, _ := s.Stream.(Rum)
	want := []Filter{
		{Attribute: "browser.name", Operator: "=", Values: []string{"Chrome", "Firefox"}},
		{Attribute: "geo.country", Operator: "!=", Values: []string{"US", "CA"}},
		{Attribute: "view.url_path", Operator: "=~", Values: []string{"/checkout.*", "a OR b"}},
	}
	if len(r.Filters) != 8 || !reflect.DeepEqual(r.Filters[:2], want[:2]) || r.Filters[5].Values[0] != "1500.5" || r.Filters[6].Values[0] != "10000" {
		t.Errorf("filters = %+v", r.Filters)
	}
}

// Numbers print as JavaScript prints them; RUM escapes every control character.
func TestRum_NumbersAndEscaping(t *testing.T) {
	for in, want := range map[string]string{"1500.50": "1500.5", "1e4": "10000", "1e21": "1e+21", "-0": "0", "0.0000001": "1e-7", "+5": "5", ".5": "0.5"} {
		n, ok := jsParseFloat(in)
		if !ok || jsNumber(n).String() != want {
			t.Errorf("%s -> %v %s, want %s", in, ok, jsNumber(n).String(), want)
		}
	}
	for _, in := range []string{"1e400", "Infinity", "abc", ""} {
		if _, ok := jsParseFloat(in); ok {
			t.Errorf("%q read as a finite number", in)
		}
	}
	got := rumFilterQuery(rumFilterMapsOf(chips([]Filter{{Attribute: "view.name", Operator: "=", Values: []string{"a\x1bb"}}})), "")
	if !strings.Contains(got, `value: "a\u001Bb"`) {
		t.Errorf("control character not escaped: %s", got)
	}
	errs := Rum{Filters: []Filter{{Attribute: "view.loading_time", Operator: ">=", Values: []string{"1e400"}}}}.Validate(&Spec{Detection: Detection{Type: TypeThreshold}})
	if len(errs) != 1 || !strings.Contains(errs[0].Error(), "out of range") {
		t.Errorf("1e400: %v", errs)
	}
}

// An events rule the editor wrote but no configuration can say (several
// queries, a limit the builder doesn't offer) isn't imported.
func TestImport_EventsRefusesWhatNoConfigSays(t *testing.T) {
	f := 1.0
	main, _, err := BuildRules(Spec{UID: "u", Title: "t", FolderUID: "f", Window: "5m", EvaluateEvery: "1m", Stream: Events{}, Condition: Condition{Threshold: &f}},
		Datasource{UID: "kfuse-events-ds", Type: "prometheus", MinStepSecs: 15})
	if err != nil {
		t.Fatal(err)
	}
	opts := ReadOptions{IntervalSecs: 60, MinStepSecs: 15, DatasourceUID: "kfuse-events-ds"}
	var extra map[string]any
	if err := json.Unmarshal([]byte(main.Annotations["extraData"]), &extra); err != nil {
		t.Fatal(err)
	}
	edit := func(fn func(e map[string]any)) Rule {
		e, _ := deepCopyAny(extra).(map[string]any)
		fn(e)
		b, _ := json.Marshal(e)
		r := main
		r.Annotations = map[string]string{}
		for k, v := range main.Annotations {
			r.Annotations[k] = v
		}
		r.Annotations["extraData"] = string(b)
		return r
	}
	two := edit(func(e map[string]any) { qs, _ := e["queries"].([]any); e["queries"] = append(qs, qs[0]) })
	if _, err := FromRules(two, nil, opts); err == nil || !strings.Contains(err.Error(), "several queries or a formula") {
		t.Errorf("two queries: %v", err)
	}
	limit := edit(func(e map[string]any) {
		qs, _ := e["queries"].([]any)
		q, _ := qs[0].(map[string]any)
		q["limitToValue"] = 7
	})
	if _, err := FromRules(limit, nil, opts); err == nil || !strings.Contains(err.Error(), "isn't one the provider writes") {
		t.Errorf("limit 7: %v", err)
	}
}

func deepCopyAny(v any) any {
	b, _ := json.Marshal(v)
	var out any
	_ = json.Unmarshal(b, &out)
	return out
}

// Custom annotations, the ones the editor's Custom annotations field holds,
// read back from a rule and are written again, on the warning rule too, so a
// rule carrying them imports without drift.
func TestImport_CustomAnnotations(t *testing.T) {
	threshold := 90.0
	spec := Spec{UID: "u", Title: "t", FolderUID: "f", Stream: Metrics{Query: "up"}, Window: "5m", EvaluateEvery: "1m",
		NoDataState: "OK", ExecErrState: "Error",
		Condition:   Condition{Operator: OpGT, Threshold: &threshold},
		Warning:     &Warning{Threshold: 80},
		Annotations: map[string]string{"impact": "checkout is degraded", "kube_namespace": "{{ .Labels.kube_namespace }}", "Alert1": ""}}
	ds := Datasource{UID: "ds", Type: "prometheus", MinStepSecs: 15}
	main, w, err := BuildRules(spec, ds)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range []*Rule{&main, w} {
		for k, v := range spec.Annotations {
			if got, ok := r.Annotations[k]; !ok || got != v {
				t.Errorf("rule %s: annotation %q = %q, want %q", r.UID, k, got, v)
			}
		}
	}
	read, err := FromRules(main, w, ReadOptions{IntervalSecs: 60, MinStepSecs: 15, DatasourceUID: "ds"})
	if err != nil {
		t.Fatal(err)
	}
	if !sameStrings(read.Annotations, spec.Annotations) {
		t.Errorf("read annotations %v, want %v", read.Annotations, spec.Annotations)
	}
	rebuilt, rw, err := BuildRules(read, ds)
	if err != nil {
		t.Fatal(err)
	}
	if d := append(Diff(rebuilt, main), Diff(*rw, *w)...); len(d) > 0 {
		t.Errorf("drift after a round trip: %v", d)
	}
	// The editor's own keys aren't custom annotations.
	for k := range read.Annotations {
		if ReservedAnnotations[k] {
			t.Errorf("reserved annotation %q read as custom", k)
		}
	}
}
