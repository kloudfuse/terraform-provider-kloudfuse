package alerts

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
)

// The fixtures in testdata/firebird were written by firebird itself: its
// alert editor's real submit (AlertCreateForm with the form stubbed to hand
// over these values), buildAlertProvisionPayload, buildWarningPayload and
// buildChangeExpr. They are the source of truth: when the Go output differs,
// the Go code is wrong. The generator is tools/alert-fixtures (make
// alert-fixtures FIREBIRD=<checkout>; see its README); testdata/firebird/
// FIREBIRD_COMMIT names the firebird commit they came from.

type fixtureTF struct {
	Title     string            `json:"title"`
	Folder    string            `json:"folder"`
	Stream    string            `json:"stream"`
	APM       *fixtureAPM       `json:"apm"`
	Events    *fixtureEvents    `json:"events"`
	Traces    *fixtureTraces    `json:"traces"`
	Rum       *fixtureRum       `json:"rum"`
	Query     string            `json:"query"`
	Detection map[string]any    `json:"detection"`
	Condition fixtureCondition  `json:"condition"`
	Window    string            `json:"window"`
	Every     string            `json:"evaluate_every"`
	NoData    string            `json:"no_data_state"`
	ExecErr   string            `json:"exec_err_state"`
	Warning   *fixtureWarning   `json:"warning"`
	CPs       []string          `json:"contact_points"`
	Labels    map[string]string `json:"labels"`
	Summary   string            `json:"summary"`
	Desc      string            `json:"description"`
	Runbook   string            `json:"runbook_url"`
	Paused    bool              `json:"is_paused"`
}

type fixtureAPM struct {
	Service struct {
		Name   string            `json:"name"`
		Labels map[string]string `json:"labels"`
		Hash   string            `json:"hash"`
	} `json:"service"`
	KPI             string            `json:"kpi"`
	Filters         map[string]string `json:"filters"`
	NativeHistogram bool              `json:"native_histogram"`
}

type fixtureEvents struct {
	Filters []struct {
		Attribute string   `json:"attribute"`
		Operator  string   `json:"operator"`
		Values    []string `json:"values"`
	} `json:"filters"`
	GroupBy     []string `json:"group_by"`
	CountUnique string   `json:"count_unique"`
	Limit       *struct {
		Direction string `json:"direction"`
		Count     int    `json:"count"`
	} `json:"limit"`
	RollUp string `json:"roll_up"`
}

type fixtureTraces struct {
	SpanFilter string `json:"span_filter"`
	Filters    []struct {
		Attribute string   `json:"attribute"`
		Operator  string   `json:"operator"`
		Values    []string `json:"values"`
	} `json:"filters"`
	Aggregate  string   `json:"aggregate"`
	Measure    string   `json:"measure"`
	GroupBy    []string `json:"group_by"`
	ErrorsOnly bool     `json:"errors_only"`
	Limit      *struct {
		Direction string `json:"direction"`
		Count     int    `json:"count"`
	} `json:"limit"`
	RollUp string `json:"roll_up"`
}

type fixtureRum struct {
	Application string `json:"application"`
	EventType   string `json:"event_type"`
	Filters     []struct {
		Attribute string   `json:"attribute"`
		Operator  string   `json:"operator"`
		Values    []string `json:"values"`
	} `json:"filters"`
	Aggregate string   `json:"aggregate"`
	Measure   string   `json:"measure"`
	GroupBy   []string `json:"group_by"`
	Limit     *struct {
		Direction string `json:"direction"`
		Count     int    `json:"count"`
	} `json:"limit"`
	RollUp string `json:"roll_up"`
	// SeriesOperation isn't in the schema: a performance-chart alert, which import refuses.
	SeriesOperation string `json:"series_operation"`
}

type fixtureCondition struct {
	Reducer   string   `json:"reducer"`
	Operator  string   `json:"operator"`
	Threshold *float64 `json:"threshold"`
	Recovery  *float64 `json:"recovery_threshold"`
}

type fixtureWarning struct {
	Threshold float64  `json:"threshold"`
	Recovery  *float64 `json:"recovery_threshold"`
	CPs       []string `json:"contact_points"`
}

type fixture struct {
	Name        string    `json:"name"`
	MinStepSecs int64     `json:"minStepSecs"`
	TF          fixtureTF `json:"tf"`
	Expected    struct {
		EvalInterval string          `json:"evalInterval"`
		Main         json.RawMessage `json:"main"`
		Warning      json.RawMessage `json:"warning"`
	} `json:"expected"`
}

func str(m map[string]any, k string) string { s, _ := m[k].(string); return s }

func (f fixture) spec(t *testing.T) Spec {
	t.Helper()
	tf := f.TF
	s := Spec{
		UID: "main-uid", WarningUID: "main-uid-w",
		Title: tf.Title, FolderUID: tf.Folder,
		Stream:        Metrics{Query: tf.Query},
		Condition:     Condition{Reducer: tf.Condition.Reducer, Operator: tf.Condition.Operator, Threshold: tf.Condition.Threshold, Recovery: tf.Condition.Recovery},
		Window:        tf.Window,
		EvaluateEvery: tf.Every,
		NoDataState:   tf.NoData,
		ExecErrState:  tf.ExecErr,
		ContactPoints: tf.CPs,
		Labels:        tf.Labels,
		Summary:       tf.Summary,
		Description:   tf.Desc,
		RunbookURL:    tf.Runbook,
		IsPaused:      tf.Paused,
	}
	if tf.Stream == "logs" {
		s.Stream = Logs{Query: tf.Query}
	}
	if e := tf.Events; e != nil {
		ev := Events{GroupBy: e.GroupBy, CountUnique: e.CountUnique, RollUp: e.RollUp}
		for _, f := range e.Filters {
			ev.Filters = append(ev.Filters, Filter{Attribute: f.Attribute, Operator: f.Operator, Values: f.Values})
		}
		if e.Limit != nil {
			ev.Limit = EventsLimit{Direction: e.Limit.Direction, Count: e.Limit.Count}
		}
		s.Stream = ev
	}
	if rf := tf.Rum; rf != nil {
		r := Rum{Application: rf.Application, EventType: rf.EventType, Aggregate: rf.Aggregate, Measure: rf.Measure, GroupBy: rf.GroupBy, RollUp: rf.RollUp}
		if r.EventType == "VIEW" {
			r.EventType = ""
		}
		if r.Aggregate == "count" {
			r.Aggregate = ""
		}
		for _, f := range rf.Filters {
			r.Filters = append(r.Filters, Filter{Attribute: f.Attribute, Operator: f.Operator, Values: f.Values})
		}
		if rf.Limit != nil {
			r.Limit = &EventsLimit{Direction: rf.Limit.Direction, Count: rf.Limit.Count}
		}
		s.Stream = r
	}
	if tr := tf.Traces; tr != nil {
		t := Traces{SpanFilter: tr.SpanFilter, Aggregate: tr.Aggregate, Measure: tr.Measure, GroupBy: tr.GroupBy, ErrorsOnly: tr.ErrorsOnly, RollUp: tr.RollUp}
		for _, f := range tr.Filters {
			t.Filters = append(t.Filters, Filter{Attribute: f.Attribute, Operator: f.Operator, Values: f.Values})
		}
		if tr.Limit != nil {
			t.Limit = &EventsLimit{Direction: tr.Limit.Direction, Count: tr.Limit.Count}
		}
		s.Stream = t
	}
	if a := tf.APM; a != nil {
		s.Stream = APM{Service: APMService{Name: a.Service.Name, Labels: a.Service.Labels, Hash: a.Service.Hash},
			KPI: a.KPI, Filters: a.Filters, NativeHistogram: a.NativeHistogram}
	}
	if d := tf.Detection; d != nil {
		s.Detection = Detection{
			Type:          str(d, "type"),
			ChangeType:    str(d, "change_type"),
			CompareTo:     str(d, "compare_to"),
			Tolerance:     str(d, "tolerance"),
			Algorithm:     str(d, "algorithm"),
			Seasonality:   str(d, "seasonality"),
			Duration:      str(d, "duration"),
			Interval:      str(d, "interval"),
			Bound:         str(d, "bound"),
			Band:          str(d, "band"),
			AnomalyWindow: str(d, "window"),
		}
	}
	if w := tf.Warning; w != nil {
		s.Warning = &Warning{Threshold: w.Threshold, Recovery: w.Recovery, ContactPoints: w.CPs}
	}
	// The created stamp is the time firebird ran; take it from the fixture.
	var main struct {
		Annotations map[string]string `json:"annotations"`
	}
	if err := json.Unmarshal(f.Expected.Main, &main); err != nil {
		t.Fatal(err)
	}
	s.Created = main.Annotations["created"]
	// The time firebird baked into a GraphQL stream's query A.
	var q struct {
		Data []struct {
			Model struct {
				Expr string `json:"expr"`
			} `json:"model"`
		} `json:"data"`
	}
	if err := json.Unmarshal(f.Expected.Main, &q); err == nil && len(q.Data) > 0 {
		s.QueryTimestamp = QueryTimestamp(q.Data[0].Model.Expr)
	}
	return s
}

// NativeHistogram is the cluster setting the generator ran the case with.
func (f fixture) NativeHistogram() bool { return f.TF.APM != nil && f.TF.APM.NativeHistogram }

// datasource is the one the generator's stub resolves for the stream.
func (f fixture) datasource() Datasource {
	if f.TF.Stream == "logs" {
		return Datasource{UID: "kfuseql-ds", Type: "loki", MinStepSecs: f.MinStepSecs}
	}
	if f.TF.Stream == "rum" {
		return Datasource{UID: "kfuse-rum-ds", Type: "prometheus", MinStepSecs: f.MinStepSecs}
	}
	if f.TF.Stream == "traces" {
		return Datasource{UID: "kfuse-trace-ds", Type: "prometheus", MinStepSecs: f.MinStepSecs}
	}
	if f.TF.Stream == "events" {
		return Datasource{UID: "kfuse-events-ds", Type: "prometheus", MinStepSecs: f.MinStepSecs}
	}
	return Datasource{UID: "kfuse-ds", Type: "prometheus", MinStepSecs: f.MinStepSecs}
}

func loadFixtures(t *testing.T) []fixture {
	t.Helper()
	paths, err := filepath.Glob("testdata/firebird/*.json")
	if err != nil {
		t.Fatal(err)
	}
	var out []fixture
	for _, p := range paths {
		if strings.HasSuffix(p, "change_exprs.json") {
			continue
		}
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		var f fixture
		if err := json.Unmarshal(b, &f); err != nil {
			t.Fatalf("%s: %v", p, err)
		}
		out = append(out, f)
	}
	if len(out) < 30 {
		t.Fatalf("only %d fixtures found", len(out))
	}
	return out
}

func asJSONValue(t *testing.T, v any) any {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var out any
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func rawValue(t *testing.T, raw json.RawMessage) any {
	t.Helper()
	var out any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// diffJSON lists the paths where two decoded JSON values differ.
func diffJSON(path string, a, b any) []string {
	am, aok := a.(map[string]any)
	bm, bok := b.(map[string]any)
	if aok && bok {
		keys := map[string]bool{}
		for k := range am {
			keys[k] = true
		}
		for k := range bm {
			keys[k] = true
		}
		var sorted []string
		for k := range keys {
			sorted = append(sorted, k)
		}
		sort.Strings(sorted)
		var out []string
		for _, k := range sorted {
			out = append(out, diffJSON(path+"."+k, am[k], bm[k])...)
		}
		return out
	}
	as, aok := a.([]any)
	bs, bok := b.([]any)
	if aok && bok && len(as) == len(bs) {
		var out []string
		for i := range as {
			out = append(out, diffJSON(path+"["+itoa(int64(i))+"]", as[i], bs[i])...)
		}
		return out
	}
	if !reflect.DeepEqual(a, b) {
		ab, _ := json.Marshal(a)
		bb, _ := json.Marshal(b)
		return []string{path + ": go " + string(ab) + " firebird " + string(bb)}
	}
	return nil
}

func TestParity_FirebirdFixtures(t *testing.T) {
	for _, f := range loadFixtures(t) {
		t.Run(f.Name, func(t *testing.T) {
			if f.TF.Rum != nil && f.TF.Rum.SeriesOperation != "" {
				return // not writable: TestImport_RoundTripsFirebirdFixtures checks the refusal
			}
			s := f.spec(t)
			errs := s.Validate()
			// = and != on one RUM facet: firebird runs both as !=, which the
			// provider refuses at plan time; the rule it writes still matches.
			// distinctcount without a measure: the editor writes a plain count, which
			// the provider refuses rather than accept with other semantics.
			refused := f.Name == "rum_eq_neq_same_facet" || f.Name == "rum_distinctcount_no_measure"
			if refused != (len(errs) > 0) {
				t.Fatalf("spec errors: %v (want refused: %v)", errs, refused)
			}
			main, warning, err := BuildRules(s, f.datasource())
			if err != nil {
				t.Fatal(err)
			}
			if got := s.withDefaults().EvaluateEvery; got != f.Expected.EvalInterval {
				t.Errorf("evaluate_every = %q, firebird %q", got, f.Expected.EvalInterval)
			}
			for _, d := range diffJSON("main", asJSONValue(t, main), rawValue(t, f.Expected.Main)) {
				t.Error(d)
			}
			wantWarning := rawValue(t, f.Expected.Warning)
			switch {
			case wantWarning == nil && warning != nil:
				t.Error("built a warning rule firebird doesn't write")
			case wantWarning != nil && warning == nil:
				t.Error("no warning rule; firebird writes one")
			case wantWarning != nil:
				for _, d := range diffJSON("warning", asJSONValue(t, warning), wantWarning) {
					t.Error(d)
				}
			}
		})
	}
}

func TestParity_ChangeExprs(t *testing.T) {
	b, err := os.ReadFile("testdata/firebird/change_exprs.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		Expr      string  `json:"expr"`
		Type      string  `json:"type"`
		Period    string  `json:"period"`
		Built     string  `json:"built"`
		Rejection *string `json:"rejection"`
	}
	if err := json.Unmarshal(b, &cases); err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		if got := BuildChangeExpr(c.Expr, c.Type, c.Period); got != c.Built {
			t.Errorf("BuildChangeExpr(%q, %s, %s)\n   go       %q\n   firebird %q", c.Expr, c.Type, c.Period, got, c.Built)
		}
		want := ""
		if c.Rejection != nil {
			want = *c.Rejection
		}
		got := ChangeExprRejection(c.Expr, c.Period)
		if (got == "") != (want == "") || (strings.Contains(want, "can't add") && got != want) {
			t.Errorf("ChangeExprRejection(%q, %s)\n   go       %q\n   firebird %q", c.Expr, c.Period, got, want)
		}
	}
}
