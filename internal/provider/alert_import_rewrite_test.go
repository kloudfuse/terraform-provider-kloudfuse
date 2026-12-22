package provider

import (
	"reflect"
	"strings"
	"testing"
)

// The exporter reads the import warning back; its format and parser stay
// in step.
func TestImportRewriteDrift(t *testing.T) {
	for _, drift := range [][]string{
		{"ruleGroup: want tf_u, have sre-alerts"},
		{"ruleGroup: want tf_u, have sre-alerts", `data[0].model.expr: want "a", have "b"`},
		{"the warning rule is missing"},
	} {
		uid, got, ok := ImportRewriteDrift(importRewriteDetail(`u-1 "x"`, drift))
		if !ok || uid != `u-1 "x"` || !reflect.DeepEqual(got, drift) {
			t.Errorf("%v: got %q %v, %v", drift, uid, got, ok)
		}
	}
	if _, _, ok := ImportRewriteDrift("something else"); ok {
		t.Error("parsed a detail that isn't the warning's")
	}
	for drift, want := range map[string]bool{
		"ruleGroup: want tf_u, have a":                                           true,
		"ruleGroup: want tf_u, have a; ruleGroup: want tf_u, have a":             true,
		"ruleGroup: want tf_u, have a; rule group interval: want 60s, have 300s": false,
		"the warning rule is missing":                                            false,
	} {
		_, parsed, _ := ImportRewriteDrift(importRewriteDetail("u", strings.Split(drift, "; ")))
		if got := ImportRewriteOnlyMoves(parsed); got != want {
			t.Errorf("%q: got %v", drift, got)
		}
	}
}
