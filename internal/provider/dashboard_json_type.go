package provider

import (
	"context"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/types/basetypes"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

// DashboardJSONType is a string type for dashboard JSON whose values are
// equal when they describe the same dashboard: formatting, key order and
// Grafana-managed fields (id, version) don't matter, and uid only matters
// when both sides set it. The framework then keeps the prior value instead
// of planning a change for an equivalent one.
type DashboardJSONType struct {
	basetypes.StringType
}

var (
	_ basetypes.StringTypable                    = DashboardJSONType{}
	_ basetypes.StringValuableWithSemanticEquals = DashboardJSONValue{}
)

func (t DashboardJSONType) Equal(o attr.Type) bool {
	_, ok := o.(DashboardJSONType)
	return ok
}

func (t DashboardJSONType) String() string { return "DashboardJSONType" }

func (t DashboardJSONType) ValueFromString(_ context.Context, in basetypes.StringValue) (basetypes.StringValuable, diag.Diagnostics) {
	return DashboardJSONValue{StringValue: in}, nil
}

func (t DashboardJSONType) ValueFromTerraform(ctx context.Context, in tftypes.Value) (attr.Value, error) {
	v, err := t.StringType.ValueFromTerraform(ctx, in)
	if err != nil {
		return nil, err
	}
	sv, ok := v.(basetypes.StringValue)
	if !ok {
		return nil, fmt.Errorf("unexpected value type %T", v)
	}
	return DashboardJSONValue{StringValue: sv}, nil
}

func (t DashboardJSONType) ValueType(context.Context) attr.Value { return DashboardJSONValue{} }

// DashboardJSONValue is a value of DashboardJSONType.
type DashboardJSONValue struct {
	basetypes.StringValue
}

func (v DashboardJSONValue) Type(context.Context) attr.Type { return DashboardJSONType{} }

func (v DashboardJSONValue) Equal(o attr.Value) bool {
	other, ok := o.(DashboardJSONValue)
	return ok && v.StringValue.Equal(other.StringValue)
}

// StringSemanticEquals reports whether two dashboard JSON strings describe
// the same dashboard.
func (v DashboardJSONValue) StringSemanticEquals(_ context.Context, newValuable basetypes.StringValuable) (bool, diag.Diagnostics) {
	newValue, ok := newValuable.(DashboardJSONValue)
	if !ok {
		return false, nil
	}
	return dashboardJSONEquivalent(v.ValueString(), newValue.ValueString()), nil
}

func dashboardJSONEquivalent(a, b string) bool {
	ma, errA := parseDashboard(a)
	mb, errB := parseDashboard(b)
	if errA != nil || errB != nil {
		return a == b
	}
	_, ua := configuredUID(ma)
	_, ub := configuredUID(mb)
	keepUID := ua && ub
	na, errA := client.NormalizeDashboardJSON(ma, keepUID)
	nb, errB := client.NormalizeDashboardJSON(mb, keepUID)
	return errA == nil && errB == nil && na == nb
}

// NewDashboardJSONValue wraps a string.
func NewDashboardJSONValue(s string) DashboardJSONValue {
	return DashboardJSONValue{StringValue: basetypes.NewStringValue(s)}
}
