package provider

import (
	"reflect"
	"testing"
)

// The exporter reads the import warning back; its format and parser stay
// in step.
func TestImportRewriteDrift(t *testing.T) {
	move := `ruleGroup: want "tf_u", have "sre-alerts"`
	for _, drift := range [][]string{
		{move},
		{move, `data[0].model.expr: want "a", have "b"`},
		{"the warning rule is missing"},
		// A value can hold the separator a joined list would split on.
		{`ruleGroup: want "tf_u", have "sre; alerts"`},
	} {
		uid, got, ok := ImportRewriteDrift(importRewriteDetail(`u-1 "x"`, drift))
		if !ok || uid != `u-1 "x"` || !reflect.DeepEqual(got, drift) {
			t.Errorf("%v: got %q %v, %v", drift, uid, got, ok)
		}
	}
	if _, _, ok := ImportRewriteDrift("something else"); ok {
		t.Error("parsed a detail that isn't the warning's")
	}
	step := `data[0].model.interval: want "20s", have "15s"`
	for _, c := range []struct {
		drift           []string
		expected, steps bool
	}{
		{[]string{move}, true, false},
		{[]string{move, move}, true, false},
		{[]string{`ruleGroup: want "tf_u", have "sre; alerts"`}, true, false},
		{[]string{move, step, "data[0].model.intervalMs: want 20000, have 15000"}, true, true},
		{[]string{move, "rule group interval: want 60s, have 300s"}, false, false},
		{[]string{move, step, `for: want "0s", have "5m"`}, false, false},
		{[]string{"the warning rule is missing"}, false, false},
	} {
		_, parsed, _ := ImportRewriteDrift(importRewriteDetail("u", c.drift))
		if expected, steps := ImportRewriteExpected(parsed); expected != c.expected || steps != c.steps {
			t.Errorf("%v: got %v %v", c.drift, expected, steps)
		}
	}
}
