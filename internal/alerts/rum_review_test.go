package alerts

import (
	"encoding/json"
	"strings"
	"testing"
)

// measure and group_by are written into the query unescaped (as the editor
// writes them), so any character that breaks a GraphQL string is refused.
func TestRum_FieldNamesRefuseControlCharacters(t *testing.T) {
	for _, name := range []string{"view.\bname", "view.\tname", "view.\x00name", "a\"b", "a\\b"} {
		s := Spec{Title: "t", FolderUID: "f", Stream: Rum{EventType: "VIEW", GroupBy: []string{name}},
			Detection: Detection{Type: TypeThreshold}, Condition: Condition{Operator: "gt", Threshold: ptr(1.0)}}
		var hit bool
		for _, err := range s.Validate() {
			if strings.Contains(err.Error(), "can't be a measure or group-by") {
				hit = true
			}
		}
		if !hit {
			t.Errorf("group_by %q accepted", name)
		}
	}
}

// An imported limit direction other than top or bottom is refused, not
// silently read as top.
func TestImport_RumLimitDirectionChecked(t *testing.T) {
	for _, f := range loadFixtures(t) {
		if f.Name != "rum_group_count" {
			continue
		}
		for _, where := range []string{`"limitTo":"top"`} {
			var main Rule
			if err := json.Unmarshal(f.Expected.Main, &main); err != nil {
				t.Fatal(err)
			}
			extra := main.Annotations["extraData"]
			if !strings.Contains(extra, where) {
				t.Fatalf("fixture's extraData has no %s", where)
			}
			main.Annotations["extraData"] = strings.ReplaceAll(extra, where, `"limitTo":"left"`)
			_, err := FromRules(main, nil, ReadOptions{IntervalSecs: 60, DatasourceUID: f.datasource().UID})
			if err == nil || !strings.Contains(err.Error(), `"left", isn't top or bottom`) {
				t.Fatalf("import with limitTo left: %v", err)
			}
		}
		return
	}
	t.Fatal("fixture rum_group_count not found")
}

// Several =~ values join into one " OR " chip; a value ending in " OR"
// would split back differently and is refused. A value that
// holds " OR " itself splits into the same alternatives and is kept.
func TestRum_RegexValuesSplitBack(t *testing.T) {
	refused := func(values ...string) bool {
		s := Spec{Title: "t", FolderUID: "f", Stream: Rum{EventType: "VIEW",
			Filters: []Filter{{Attribute: "view.name", Operator: FilterRegex, Values: values}}},
			Detection: Detection{Type: TypeThreshold}, Condition: Condition{Operator: "gt", Threshold: ptr(1.0)}}
		for _, err := range s.Validate() {
			if strings.Contains(err.Error(), "remove the trailing OR") {
				return true
			}
		}
		return false
	}
	for _, v := range [][]string{{"x OR", "y"}, {"a", "b OR", "c"}} {
		if !refused(v...) {
			t.Errorf("%q accepted", v)
		}
	}
	for _, v := range [][]string{{"x OR"}, {"a OR b", "c"}, {"a", "b"}, {"x", "OR y"}} {
		if refused(v...) {
			t.Errorf("%q refused", v)
		}
	}
}
