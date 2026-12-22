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
	for _, c := range []struct {
		drift []string
		want  bool
	}{
		{[]string{move}, true},
		{[]string{move, move}, true},
		{[]string{`ruleGroup: want "tf_u", have "sre; alerts"`}, true},
		{[]string{move, "rule group interval: want 60s, have 300s"}, false},
		{[]string{"the warning rule is missing"}, false},
	} {
		_, parsed, _ := ImportRewriteDrift(importRewriteDetail("u", c.drift))
		if got := ImportRewriteOnlyMoves(parsed); got != c.want {
			t.Errorf("%v: got %v", c.drift, got)
		}
	}
}
