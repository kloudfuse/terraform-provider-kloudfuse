package provider

import (
	"context"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"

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

// parsePeriod is a period's length, and false when s isn't a period.
func parsePeriod(s string) (time.Duration, bool) {
	m := periodPattern.FindStringSubmatch(s)
	if s == "" || m == nil {
		return 0, false
	}
	units := []time.Duration{24 * time.Hour, time.Hour, time.Minute, time.Second}
	var total time.Duration
	for i, unit := range units {
		if m[i+1] == "" {
			continue
		}
		n, err := strconv.ParseInt(m[i+1], 10, 32)
		if err != nil || time.Duration(n) > (math.MaxInt64-total)/unit {
			return 0, false
		}
		total += time.Duration(n) * unit
	}
	return total, true
}

// formatPeriod is d as a period, in days, hours, minutes and seconds ("0d"
// for zero).
func formatPeriod(d time.Duration) string {
	if d <= 0 {
		return "0d"
	}
	var b strings.Builder
	for _, u := range []struct {
		len  time.Duration
		name string
	}{{24 * time.Hour, "d"}, {time.Hour, "h"}, {time.Minute, "m"}, {time.Second, "s"}} {
		if n := d / u.len; n > 0 {
			fmt.Fprintf(&b, "%d%s", n, u.name)
			d %= u.len
		}
	}
	return b.String()
}

// objectStoreAgeUnits are the age units config-mgmt-service stores, with
// their lengths, longest first.
var objectStoreAgeUnits = []struct {
	unit string
	len  time.Duration
}{
	{"YEARS", 365 * 24 * time.Hour}, {"MONTHS", 30 * 24 * time.Hour}, {"WEEKS", 7 * 24 * time.Hour},
	{"DAYS", 24 * time.Hour}, {"HOURS", time.Hour}, {"MINUTES", time.Minute}, {"SECONDS", time.Second},
}

// ageFromPeriod is a period as the age config-mgmt-service takes: a whole
// number of the longest of days, hours, minutes and seconds that divides it
// (the units a period is written in). False when s isn't a period or the
// number doesn't fit a GraphQL Int.
func ageFromPeriod(s string) (client.ObjectStoreAge, bool) {
	d, ok := parsePeriod(s)
	if !ok {
		return client.ObjectStoreAge{}, false
	}
	for _, u := range objectStoreAgeUnits[3:] {
		if d%u.len == 0 {
			n := int64(d / u.len)
			return client.ObjectStoreAge{Value: n, Unit: u.unit}, n <= math.MaxInt32
		}
	}
	return client.ObjectStoreAge{}, false // unreachable: a period is whole seconds
}

// ageLength is an age's length; false for a unit config-mgmt-service
// doesn't store, or an overflow.
func ageLength(a client.ObjectStoreAge) (time.Duration, bool) {
	for _, u := range objectStoreAgeUnits {
		if u.unit == a.Unit {
			if a.Value < 0 || time.Duration(a.Value) > math.MaxInt64/u.len {
				return 0, false
			}
			return time.Duration(a.Value) * u.len, true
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
	if d, ok := ageLength(*a); ok {
		return formatPeriod(d)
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
