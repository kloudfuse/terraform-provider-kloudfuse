package alerts

import "testing"

func TestUnescapeLineSeparators(t *testing.T) {
	for in, want := range map[string]string{
		`{"q":"a\u2028b\u2029c"}`: "{\"q\":\"a\u2028b\u2029c\"}",
		`{"q":"a\\u2028b"}`:       `{"q":"a\\u2028b"}`, // the text \u2028, not the character
		`{"q":"a\\\u2028b"}`:      "{\"q\":\"a\\\\\u2028b\"}",
		`{"q":"plain"}`:           `{"q":"plain"}`,
	} {
		if got := unescapeLineSeparators(in); got != want {
			t.Errorf("unescapeLineSeparators(%s) = %q, want %q", in, got, want)
		}
	}
}
