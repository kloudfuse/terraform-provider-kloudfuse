package provider

import (
	"context"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/schema/validator"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

// A tiering rule's "object store after": a period (days, hours, minutes and
// seconds, each optional, in that order: "7d", "1d12h", "90m", "0d") or
// "never". config-mgmt-service takes an age as a whole number of a unit and
// compares ages by length, so "168h" over a stored 7 DAYS changes nothing;
// the provider compares them the same way and keeps the spelling it last
// planned or read, so such a configuration plans no change.

// tieredStorageNever is the object_store_after of a rule whose data never
// moves (objectStoreAfter null).
const tieredStorageNever = "never"

var periodPattern = regexp.MustCompile(`^(?:(\d+)d)?(?:(\d+)h)?(?:(\d+)m)?(?:(\d+)s)?$`)

// Lengths are whole seconds in an int64, not time.Duration (which ends at
// about 292 years): a period's components are signed 32-bit, as are the
// server's age values, so 2147483647d (or 2147483647 YEARS) must still
// have a length.

const (
	secondsPerMinute int64 = 60
	secondsPerHour         = 60 * secondsPerMinute
	secondsPerDay          = 24 * secondsPerHour
)

// parsePeriod is a period's length in seconds, and false when s isn't a
// period (or a component doesn't fit a signed 32-bit integer).
func parsePeriod(s string) (int64, bool) {
	m := periodPattern.FindStringSubmatch(s)
	if s == "" || m == nil {
		return 0, false
	}
	units := []int64{secondsPerDay, secondsPerHour, secondsPerMinute, 1}
	var total int64
	for i, unit := range units {
		if m[i+1] == "" {
			continue
		}
		n, err := strconv.ParseInt(m[i+1], 10, 32)
		if err != nil {
			return 0, false
		}
		total += n * unit // at most 4 * 2^31 * 86400: no overflow
	}
	return total, true
}

// formatPeriod is a length in seconds as a period, in days, hours, minutes
// and seconds ("0d" for zero).
func formatPeriod(secs int64) string {
	if secs <= 0 {
		return "0d"
	}
	var b strings.Builder
	for _, u := range []struct {
		len  int64
		name string
	}{{secondsPerDay, "d"}, {secondsPerHour, "h"}, {secondsPerMinute, "m"}, {1, "s"}} {
		if n := secs / u.len; n > 0 {
			fmt.Fprintf(&b, "%d%s", n, u.name)
			secs %= u.len
		}
	}
	return b.String()
}

// objectStoreAgeUnits are the age units config-mgmt-service stores, with
// their lengths in seconds, longest first.
var objectStoreAgeUnits = []struct {
	unit string
	len  int64
}{
	{"YEARS", 365 * secondsPerDay}, {"MONTHS", 30 * secondsPerDay}, {"WEEKS", 7 * secondsPerDay},
	{"DAYS", secondsPerDay}, {"HOURS", secondsPerHour}, {"MINUTES", secondsPerMinute}, {"SECONDS", 1},
}

// ageFromPeriod is a period as the age config-mgmt-service takes: a whole
// number of the longest of days, hours, minutes and seconds that divides it
// (the units a period is written in). False when s isn't a period or the
// number doesn't fit a GraphQL Int (signed 32-bit).
func ageFromPeriod(s string) (client.ObjectStoreAge, bool) {
	secs, ok := parsePeriod(s)
	if !ok {
		return client.ObjectStoreAge{}, false
	}
	for _, u := range objectStoreAgeUnits[3:] {
		if secs%u.len == 0 {
			n := secs / u.len
			return client.ObjectStoreAge{Value: n, Unit: u.unit}, n <= math.MaxInt32
		}
	}
	return client.ObjectStoreAge{}, false // unreachable: SECONDS divides everything
}

// ageLength is an age's length in seconds; false for a unit
// config-mgmt-service doesn't store, a negative value, or an overflow.
func ageLength(a client.ObjectStoreAge) (int64, bool) {
	for _, u := range objectStoreAgeUnits {
		if u.unit == a.Unit {
			if a.Value < 0 || a.Value > math.MaxInt64/u.len {
				return 0, false
			}
			return a.Value * u.len, true
		}
	}
	return 0, false
}

// afterFromAge is a stored objectStoreAfter as object_store_after: a period,
// or "never" for nil. An age the provider can't read keeps its value and
// unit ("2 FORTNIGHTS"), which no configuration matches.
func afterFromAge(a *client.ObjectStoreAge) string {
	if a == nil {
		return tieredStorageNever
	}
	if secs, ok := ageLength(*a); ok {
		return formatPeriod(secs)
	}
	return fmt.Sprintf("%d %s", a.Value, a.Unit)
}

// sameAfter reports whether two object_store_after values are the same:
// both never, or periods of the same length. Text that is neither compares
// as text.
func sameAfter(a, b string) bool {
	da, okA := parsePeriod(a)
	db, okB := parsePeriod(b)
	if !okA || !okB {
		return a == b
	}
	return da == db
}

// objectStoreAfterValidator requires a period (zero or longer) or "never".
type objectStoreAfterValidator struct{}

func (objectStoreAfterValidator) Description(context.Context) string {
	return `must be a period such as 7d, 1d12h or 90m, or "never"`
}

func (v objectStoreAfterValidator) MarkdownDescription(ctx context.Context) string {
	return v.Description(ctx)
}

func (objectStoreAfterValidator) ValidateString(_ context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() || req.ConfigValue.ValueString() == tieredStorageNever {
		return
	}
	if _, ok := ageFromPeriod(req.ConfigValue.ValueString()); !ok {
		resp.Diagnostics.AddAttributeError(req.Path, "Invalid object_store_after",
			fmt.Sprintf("%q isn't a period or \"never\". Use days, hours, minutes and seconds, each optional, in that "+
				"order, for example 7d, 1d12h or 90m (0d moves data as soon as it's written), or \"never\" to keep the "+
				"data on Server disk.", req.ConfigValue.ValueString()))
	}
}
