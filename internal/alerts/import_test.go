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
			s, err := FromRules(main, warning, IntervalSeconds(f.Expected.EvalInterval), userTrue)
			if err != nil {
				t.Fatal(err)
			}
			ds := Datasource{UID: "kfuse-ds", Type: "prometheus", MinStepSecs: f.MinStepSecs}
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
			if got.Stream != want.Stream || !reflect.DeepEqual(got.Detection, want.Detection) || !reflect.DeepEqual(got.Condition, want.Condition) {
				t.Errorf("spec differs:\n got  %+v %+v %+v\n want %+v %+v %+v", got.Stream, got.Detection, got.Condition, want.Stream, want.Detection, want.Condition)
			}
		})
	}
}

func TestImport_Refusals(t *testing.T) {
	base := func() Rule {
		return Rule{UID: "u", Annotations: map[string]string{"kfuseAlertVersion": KfuseAlertVersion, "ruleType": "metrics", "alertType": "threshold"}}
	}
	r := base()
	r.Annotations["kfuseAlertVersion"] = "2.1.0"
	if _, err := FromRules(r, nil, 60, nil); err == nil || !strings.Contains(err.Error(), "newer Kloudfuse release") {
		t.Errorf("unknown version: %v", err)
	}
	r = base()
	delete(r.Annotations, "kfuseAlertVersion")
	if _, err := FromRules(r, nil, 60, nil); err == nil || !strings.Contains(err.Error(), "wasn't written by the Kloudfuse alert editor") {
		t.Errorf("no version: %v", err)
	}
	r = base()
	r.Annotations["ruleType"] = "logs"
	if _, err := FromRules(r, nil, 60, nil); err == nil || !strings.Contains(err.Error(), "metrics alerts only") {
		t.Errorf("logs: %v", err)
	}
}

func TestStandIns_SameLength(t *testing.T) {
	for _, q := range []string{
		`rate(m[$__rate_interval])`, `m offset $o`, `m * $__interval_ms`, `rate(m[${win}])[$__range:$__interval]`,
		`m{job="$job"}`, `${metric}_total`, `rate(m[[[w]]])`, `# $x
m`,
	} {
		sub, vars := standIns(q)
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
