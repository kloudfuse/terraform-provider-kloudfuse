package export

import (
	"context"
	"math/big"
	"sync"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/defaults"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-framework/types/basetypes"
	"github.com/zclconf/go-cty/cty"

	kfprovider "github.com/kloudfuse/terraform-provider-kloudfuse/internal/provider"
)

// resourceSchema is what tidying needs from a resource type's schema: its
// attributes, and their defaults, by dotted path ("integration.type" for an
// attribute of the integration block).
type resourceSchema struct {
	attrs    map[string]bool
	defaults map[string]cty.Value
	// names are the attributes that can hold an object's name or ID: a
	// string, or a list or set of strings.
	names map[string]bool
}

var (
	schemasOnce sync.Once
	schemas     map[string]resourceSchema
)

// providerSchemas reads every resource's schema from the provider itself, so
// what tidying strips as a default is what the provider plans.
func providerSchemas() map[string]resourceSchema {
	schemasOnce.Do(func() {
		ctx := context.Background()
		p := kfprovider.New("export")()
		var pmeta provider.MetadataResponse
		p.Metadata(ctx, provider.MetadataRequest{}, &pmeta)
		schemas = map[string]resourceSchema{}
		for _, newResource := range p.Resources(ctx) {
			r := newResource()
			var meta resource.MetadataResponse
			r.Metadata(ctx, resource.MetadataRequest{ProviderTypeName: pmeta.TypeName}, &meta)
			var resp resource.SchemaResponse
			r.Schema(ctx, resource.SchemaRequest{}, &resp)
			rs := resourceSchema{attrs: map[string]bool{}, defaults: map[string]cty.Value{}, names: map[string]bool{}}
			collectSchema(ctx, rs, "", resp.Schema.Attributes, resp.Schema.Blocks)
			schemas[meta.TypeName] = rs
		}
	})
	return schemas
}

func collectSchema(ctx context.Context, rs resourceSchema, prefix string, attrs map[string]schema.Attribute, blocks map[string]schema.Block) {
	for name, a := range attrs {
		rs.attrs[prefix+name] = true
		switch a := a.(type) {
		case schema.StringAttribute:
			rs.names[prefix+name] = true
		case schema.ListAttribute:
			rs.names[prefix+name] = a.ElementType == types.StringType
		case schema.SetAttribute:
			rs.names[prefix+name] = a.ElementType == types.StringType
		}
		if v, ok := attributeDefault(ctx, a); ok {
			rs.defaults[prefix+name] = v
		}
	}
	for name, b := range blocks {
		rs.attrs[prefix+name] = true
		switch b := b.(type) {
		case schema.ListNestedBlock:
			collectSchema(ctx, rs, prefix+name+".", b.NestedObject.Attributes, b.NestedObject.Blocks)
		case schema.SetNestedBlock:
			collectSchema(ctx, rs, prefix+name+".", b.NestedObject.Attributes, b.NestedObject.Blocks)
		case schema.SingleNestedBlock:
			collectSchema(ctx, rs, prefix+name+".", b.Attributes, b.Blocks)
		}
	}
}

// attributeDefault returns an attribute's static default, for the types
// tidying compares.
func attributeDefault(ctx context.Context, a schema.Attribute) (cty.Value, bool) {
	var v attr.Value
	switch a := a.(type) {
	case schema.StringAttribute:
		if a.Default == nil {
			return cty.NilVal, false
		}
		var resp defaults.StringResponse
		a.Default.DefaultString(ctx, defaults.StringRequest{}, &resp)
		v = resp.PlanValue
	case schema.BoolAttribute:
		if a.Default == nil {
			return cty.NilVal, false
		}
		var resp defaults.BoolResponse
		a.Default.DefaultBool(ctx, defaults.BoolRequest{}, &resp)
		v = resp.PlanValue
	case schema.Int64Attribute:
		if a.Default == nil {
			return cty.NilVal, false
		}
		var resp defaults.Int64Response
		a.Default.DefaultInt64(ctx, defaults.Int64Request{}, &resp)
		v = resp.PlanValue
	case schema.Float64Attribute:
		if a.Default == nil {
			return cty.NilVal, false
		}
		var resp defaults.Float64Response
		a.Default.DefaultFloat64(ctx, defaults.Float64Request{}, &resp)
		v = resp.PlanValue
	case schema.ListAttribute:
		if a.Default == nil {
			return cty.NilVal, false
		}
		var resp defaults.ListResponse
		a.Default.DefaultList(ctx, defaults.ListRequest{}, &resp)
		v = resp.PlanValue
	case schema.SetAttribute:
		if a.Default == nil {
			return cty.NilVal, false
		}
		var resp defaults.SetResponse
		a.Default.DefaultSet(ctx, defaults.SetRequest{}, &resp)
		v = resp.PlanValue
	case schema.MapAttribute:
		if a.Default == nil {
			return cty.NilVal, false
		}
		var resp defaults.MapResponse
		a.Default.DefaultMap(ctx, defaults.MapRequest{}, &resp)
		v = resp.PlanValue
	default:
		return cty.NilVal, false
	}
	return toCty(v)
}

// toCty converts a primitive, or a list, set or map of them, to cty. Lists
// and sets become tuples and maps objects, as HCL literals evaluate.
func toCty(v attr.Value) (cty.Value, bool) {
	if v == nil || v.IsNull() || v.IsUnknown() {
		return cty.NilVal, false
	}
	switch v := v.(type) {
	case basetypes.StringValue:
		return cty.StringVal(v.ValueString()), true
	case basetypes.BoolValue:
		return cty.BoolVal(v.ValueBool()), true
	case basetypes.Int64Value:
		return cty.NumberIntVal(v.ValueInt64()), true
	case basetypes.Float64Value:
		return cty.NumberVal(new(big.Float).SetFloat64(v.ValueFloat64())), true
	case basetypes.ListValue:
		return elementsToTuple(v.Elements())
	case basetypes.SetValue:
		return elementsToTuple(v.Elements())
	case basetypes.MapValue:
		m := map[string]cty.Value{}
		for k, e := range v.Elements() {
			c, ok := toCty(e)
			if !ok {
				return cty.NilVal, false
			}
			m[k] = c
		}
		return cty.ObjectVal(m), true
	}
	return cty.NilVal, false
}

func elementsToTuple(elems []attr.Value) (cty.Value, bool) {
	out := make([]cty.Value, 0, len(elems))
	for _, e := range elems {
		c, ok := toCty(e)
		if !ok {
			return cty.NilVal, false
		}
		out = append(out, c)
	}
	if len(out) == 0 {
		return cty.EmptyTupleVal, true
	}
	return cty.TupleVal(out), true
}
