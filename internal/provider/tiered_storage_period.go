package provider

import (
	"context"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types/basetypes"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// Pinot period strings, the ages of a Tiered Storage policy: days, hours,
// minutes and seconds, each optional, in that order ("7d", "1d12h", "90m").
// config-mgmt-service compares them by length, so "168h" over a stored "7d"
// changes nothing and the stored text stays; PeriodValue does the same, so
// that plans no change.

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

// periodValidator requires a period longer than zero.
type periodValidator struct{}

func (periodValidator) Description(context.Context) string {
	return "must be a period such as 7d, 1d12h or 90m, longer than zero"
}

func (v periodValidator) MarkdownDescription(ctx context.Context) string { return v.Description(ctx) }

func (periodValidator) ValidateString(_ context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	d, ok := parsePeriod(req.ConfigValue.ValueString())
	if !ok || d <= 0 {
		resp.Diagnostics.AddAttributeError(req.Path, "Invalid period",
			fmt.Sprintf("%q isn't a period longer than zero. Use days, hours, minutes and seconds, each optional, in that "+
				"order, for example 7d, 1d12h or 90m.", req.ConfigValue.ValueString()))
	}
}

// PeriodType is a string type for a period whose values are equal when they
// are the same length.
type PeriodType struct {
	basetypes.StringType
}

var (
	_ basetypes.StringTypable                    = PeriodType{}
	_ basetypes.StringValuableWithSemanticEquals = PeriodValue{}
)

func (t PeriodType) Equal(o attr.Type) bool {
	_, ok := o.(PeriodType)
	return ok
}

func (t PeriodType) String() string { return "PeriodType" }

func (t PeriodType) ValueFromString(_ context.Context, in basetypes.StringValue) (basetypes.StringValuable, diag.Diagnostics) {
	return PeriodValue{StringValue: in}, nil
}

func (t PeriodType) ValueFromTerraform(ctx context.Context, in tftypes.Value) (attr.Value, error) {
	v, err := t.StringType.ValueFromTerraform(ctx, in)
	if err != nil {
		return nil, err
	}
	sv, ok := v.(basetypes.StringValue)
	if !ok {
		return nil, fmt.Errorf("unexpected value type %T", v)
	}
	return PeriodValue{StringValue: sv}, nil
}

func (t PeriodType) ValueType(context.Context) attr.Value { return PeriodValue{} }

// PeriodValue is a value of PeriodType.
type PeriodValue struct {
	basetypes.StringValue
}

func (v PeriodValue) Type(context.Context) attr.Type { return PeriodType{} }

func (v PeriodValue) Equal(o attr.Value) bool {
	other, ok := o.(PeriodValue)
	return ok && v.StringValue.Equal(other.StringValue)
}

// StringSemanticEquals reports whether the two periods are the same length;
// text that isn't a period compares as text.
func (v PeriodValue) StringSemanticEquals(_ context.Context, newValuable basetypes.StringValuable) (bool, diag.Diagnostics) {
	newValue, ok := newValuable.(PeriodValue)
	if !ok {
		return false, nil
	}
	return samePeriod(v.ValueString(), newValue.ValueString()), nil
}

func samePeriod(a, b string) bool {
	da, okA := parsePeriod(a)
	db, okB := parsePeriod(b)
	if !okA || !okB {
		return a == b
	}
	return da == db
}

// NewPeriodValue wraps a string.
func NewPeriodValue(s string) PeriodValue {
	return PeriodValue{StringValue: basetypes.NewStringValue(s)}
}

// NewPeriodNull is a null period.
func NewPeriodNull() PeriodValue {
	return PeriodValue{StringValue: basetypes.NewStringNull()}
}

// samePeriodKeepsState plans the prior state's spelling when the configured
// period is the same length, so a policy imported (or saved on the page) as
// 7d under a configuration that says 168h plans no change.
type samePeriodKeepsState struct{}

func (samePeriodKeepsState) Description(context.Context) string {
	return "Keeps the stored spelling of a period of the same length."
}

func (m samePeriodKeepsState) MarkdownDescription(ctx context.Context) string {
	return m.Description(ctx)
}

func (samePeriodKeepsState) PlanModifyString(_ context.Context, req planmodifier.StringRequest, resp *planmodifier.StringResponse) {
	if req.StateValue.IsNull() || req.StateValue.IsUnknown() || req.PlanValue.IsNull() || req.PlanValue.IsUnknown() {
		return
	}
	if req.StateValue.ValueString() != req.PlanValue.ValueString() && samePeriod(req.StateValue.ValueString(), req.PlanValue.ValueString()) {
		resp.PlanValue = req.StateValue
	}
}
