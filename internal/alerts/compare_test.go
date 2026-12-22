package alerts

import (
	"encoding/json"
	"strings"
	"testing"
)

// cloneRule deep-copies r through JSON.
func cloneRule(t *testing.T, r Rule) Rule {
	t.Helper()
	b, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	var out Rule
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// What older editors stored differently, without changing what the alert
// evaluates or who it notifies, isn't drift; what does change that still is.
func TestDiff_EquivalentStorage(t *testing.T) {
	threshold := 90.0
	main, _, err := BuildRules(Spec{UID: "u", Title: "t", FolderUID: "f", Stream: Metrics{Query: "up"},
		Condition: Condition{Operator: OpGT, Threshold: &threshold}},
		Datasource{UID: "ds", Type: "prometheus", MinStepSecs: 15})
	if err != nil {
		t.Fatal(err)
	}
	node := func(r *Rule, ref string) map[string]any {
		for i := range r.Data {
			if r.Data[i].RefID == ref {
				return r.Data[i].Model
			}
		}
		t.Fatalf("no query %s", ref)
		return nil
	}
	for name, c := range map[string]struct {
		change func(r *Rule)
		drift  string // "" for none
	}{
		"older link template and editor state": {change: func(r *Rule) {
			r.Annotations[KfSourceAnnotation] = `{{ reReplaceAll pathPrefix "" externalURL }}/#/alerts/details/x`
			r.Annotations["extraData"] = `{"queries":[]}`
			r.Annotations["kfuseAlertVersion"] = "2.0.1"
			r.Annotations["every"] = "1m"
			r.Annotations["summary"] = ""
			r.Annotations["description"] = ""
		}},
		"classic leftovers on the reduce node": {change: func(r *Rule) {
			node(r, "B")["conditions"] = []any{map[string]any{"evaluator": map[string]any{"params": []any{0}, "type": "gt"}}}
		}},
		"datasource without its uid": {change: func(r *Rule) {
			ds, ok := node(r, "A")["datasource"].(map[string]any)
			if !ok {
				t.Fatal("query A has no datasource")
			}
			delete(ds, "uid")
		}},
		"hide unset": {change: func(r *Rule) { delete(node(r, "A"), "hide") }},
		"an older editor's math condition": {change: func(r *Rule) {
			c := node(r, "C")
			for k := range c {
				delete(c, k)
			}
			c["refId"], c["type"], c["expression"] = "C", "math", "$B>90"
		}},
		"the retired policy group annotation": {change: func(r *Rule) {
			r.Annotations["kfuse_policy_group_id"] = "kfp_561e2b347d08aa64"
		}},
		"no warning contact points, as []": {change: func(r *Rule) { r.Annotations[annotationWarnContact] = "[]" }},
		"a recovery threshold with no number": {change: func(r *Rule) {
			conds, ok := node(r, "C")["conditions"].([]any)
			if !ok || len(conds) != 1 {
				t.Fatal("query C has no condition")
			}
			cond, ok := conds[0].(map[string]any)
			if !ok {
				t.Fatal("query C's condition isn't an object")
			}
			cond["unloadEvaluator"] = map[string]any{"params": []any{nil}, "type": "gt"}
		}},
		// Still drift:
		"a recovery threshold": {change: func(r *Rule) {
			conds, ok := node(r, "C")["conditions"].([]any)
			if !ok || len(conds) != 1 {
				t.Fatal("query C has no condition")
			}
			cond, ok := conds[0].(map[string]any)
			if !ok {
				t.Fatal("query C's condition isn't an object")
			}
			cond["unloadEvaluator"] = map[string]any{"params": []any{80.0}, "type": "lt"}
		}, drift: "data[2].model.conditions"},
		"a custom annotation":    {change: func(r *Rule) { r.Annotations["impact"] = "checkout" }, drift: "annotations"},
		"warning contact points": {change: func(r *Rule) { r.Annotations[annotationWarnContact] = `["oncall"]` }, drift: "annotations"},
		"a different math condition": {change: func(r *Rule) {
			c := node(r, "C")
			c["type"], c["expression"] = "math", "$B > 80"
		}, drift: "data[2].model"},
		"a summary":        {change: func(r *Rule) { r.Annotations["summary"] = "CPU is high" }, drift: "annotations"},
		"a pending period": {change: func(r *Rule) { r.For = "5m" }, drift: "for"},
		"an editor version this package doesn't know": {change: func(r *Rule) {
			r.Annotations["kfuseAlertVersion"] = "9.9.9"
		}, drift: "annotations"},
		"a datasource of another type": {change: func(r *Rule) {
			node(r, "A")["datasource"] = map[string]any{"type": "loki"}
		}, drift: "data[0].model.datasource"},
	} {
		t.Run(name, func(t *testing.T) {
			actual := cloneRule(t, main)
			c.change(&actual)
			d := Diff(main, actual)
			switch {
			case c.drift == "" && len(d) > 0:
				t.Errorf("drift: %v", d)
			case c.drift != "" && (len(d) == 0 || !strings.HasPrefix(d[0], c.drift)):
				t.Errorf("want drift in %s, got %v", c.drift, d)
			}
		})
	}
}

// A math expression compares by its tokens: spaces between them don't
// matter, a space inside one does.
func TestDiff_MathExpressionTokens(t *testing.T) {
	rule := func(expr string) Rule {
		return Rule{UID: "u", Data: []Query{{RefID: "D", Model: map[string]any{"type": "math", "expression": expr}}}}
	}
	want := rule("$B / $C * 100 > 43")
	for expr, drift := range map[string]bool{
		"$B/$C * 100 > 43":    false,
		"$B / $C*100>43":      false,
		"$B / $C * 1 00 > 43": true,
		"$B / $C * 100 > 4 3": true,
		"$B / $C * 100 >= 43": true,
		"$B / $C * 100 > 44":  true,
	} {
		if got := len(Diff(want, rule(expr))) > 0; got != drift {
			t.Errorf("%q: drift %v, want %v", expr, got, drift)
		}
	}
}

// An older editor left the warning's contact points on the warning rule
// too; the editor keeps them on the main rule only, so on the warning rule
// they aren't drift.
func TestDiff_WarningContactsOnTheWarningRule(t *testing.T) {
	threshold, warn := 90.0, 80.0
	_, w, err := BuildRules(Spec{UID: "u", Title: "t", FolderUID: "f", Stream: Metrics{Query: "up"},
		Condition: Condition{Operator: OpGT, Threshold: &threshold},
		Warning:   &Warning{Threshold: warn, ContactPoints: []string{"oncall"}}},
		Datasource{UID: "ds", Type: "prometheus", MinStepSecs: 15})
	if err != nil {
		t.Fatal(err)
	}
	if w == nil {
		t.Fatal("no warning rule")
	}
	actual := cloneRule(t, *w)
	actual.Annotations[annotationWarnContact] = `["oncall"]`
	if d := Diff(*w, actual); len(d) > 0 {
		t.Errorf("drift: %v", d)
	}
}
