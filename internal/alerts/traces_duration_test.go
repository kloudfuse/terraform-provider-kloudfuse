package alerts

import (
	"strings"
	"testing"
)

func TestDurationToNs_Range(t *testing.T) {
	for _, c := range []struct {
		raw  string
		want int64
		ok   bool
	}{
		{"500ms", 500_000_000, true},
		{"9223372036854775807ns", 0, false}, // rounds to 2^63 as a float64
		{"10000000000000000000ns", 0, false},
		{"1" + strings.Repeat("0", 300) + "h", 0, false}, // finite amount, product overflows to +Inf
		{"2562047h", 2562047 * 3_600_000_000_000, true},  // just under the int64 limit
	} {
		got, ok := durationToNs(c.raw, "duration_ns")
		if ok != c.ok || (ok && got != c.want) {
			t.Errorf("durationToNs(%q) = %d, %v; want %d, %v", c.raw, got, ok, c.want, c.ok)
		}
	}
}
