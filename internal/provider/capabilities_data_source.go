package provider

import (
	"context"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

var (
	_ datasource.DataSource              = &CapabilitiesDataSource{}
	_ datasource.DataSourceWithConfigure = &CapabilitiesDataSource{}
)

// NewCapabilitiesDataSource returns the kloudfuse_capabilities data source.
func NewCapabilitiesDataSource() datasource.DataSource {
	return &CapabilitiesDataSource{}
}

// CapabilitiesDataSource reports what the install supports.
type CapabilitiesDataSource struct {
	client *client.Client
}

// CapabilitiesDataSourceModel is the data source's state.
type CapabilitiesDataSourceModel struct {
	ID           types.String `tfsdk:"id"`
	KfuseVersion types.String `tfsdk:"kfuse_version"`
	APIVersion   types.Int64  `tfsdk:"api_version"`
	Features     types.List   `tfsdk:"features"`
	Resources    types.List   `tfsdk:"resources"`
}

var capabilityAttrTypes = map[string]attr.Type{
	"type":           types.StringType,
	"kind":           types.StringType,
	"schema_version": types.Int64Type,
	"available":      types.BoolType,
	"reason":         types.StringType,
}

func (d *CapabilitiesDataSource) Metadata(ctx context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_capabilities"
}

func (d *CapabilitiesDataSource) Schema(ctx context.Context, req datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "What the Kloudfuse install supports: its release, and which resource types and data " +
			"sources are available (some depend on streams enabled in the install). The provider checks this itself " +
			"before planning each resource; use the data source for your own conditions.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				MarkdownDescription: "Always `capabilities`.",
				Computed:            true,
			},
			"kfuse_version": schema.StringAttribute{
				MarkdownDescription: "Kloudfuse release, e.g. `4.4.0`.",
				Computed:            true,
			},
			"api_version": schema.Int64Attribute{
				MarkdownDescription: "Version of the capabilities report itself.",
				Computed:            true,
			},
			"features": schema.ListAttribute{
				MarkdownDescription: "Optional server features. Informational: the provider confirms features that " +
					"matter for safety with the service that implements them.",
				ElementType: types.StringType,
				Computed:    true,
			},
			"resources": schema.ListNestedAttribute{
				MarkdownDescription: "Terraform types the install knows about.",
				Computed:            true,
				NestedObject: schema.NestedAttributeObject{
					Attributes: map[string]schema.Attribute{
						"type": schema.StringAttribute{
							MarkdownDescription: "Terraform type, e.g. `kloudfuse_team`.",
							Computed:            true,
						},
						"kind": schema.StringAttribute{
							MarkdownDescription: "`resource` or `data_source`.",
							Computed:            true,
						},
						"schema_version": schema.Int64Attribute{
							MarkdownDescription: "Server-side contract version for this type.",
							Computed:            true,
						},
						"available": schema.BoolAttribute{
							MarkdownDescription: "Whether it can be used on this install.",
							Computed:            true,
						},
						"reason": schema.StringAttribute{
							MarkdownDescription: "Why it's unavailable, when it is.",
							Computed:            true,
						},
					},
				},
			},
		},
	}
}

func (d *CapabilitiesDataSource) Configure(ctx context.Context, req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) {
	if req.ProviderData == nil {
		return
	}
	c, ok := req.ProviderData.(*client.Client)
	if !ok {
		resp.Diagnostics.AddError("Unexpected provider data",
			fmt.Sprintf("Expected *client.Client, got %T. Please report this issue.", req.ProviderData))
		return
	}
	d.client = c
}

func (d *CapabilitiesDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	caps, err := d.client.GetCapabilities(ctx)
	if err != nil {
		resp.Diagnostics.AddError("Failed to read Kloudfuse capabilities", err.Error())
		return
	}

	features := make([]attr.Value, 0, len(caps.Features))
	for _, f := range caps.Features {
		features = append(features, types.StringValue(f))
	}
	featureList, diags := types.ListValue(types.StringType, features)
	resp.Diagnostics.Append(diags...)

	objType := types.ObjectType{AttrTypes: capabilityAttrTypes}
	res := make([]attr.Value, 0, len(caps.Resources))
	for _, r := range caps.Resources {
		reason := types.StringNull()
		if r.Reason != nil {
			reason = types.StringValue(*r.Reason)
		}
		obj, d := types.ObjectValue(capabilityAttrTypes, map[string]attr.Value{
			"type":           types.StringValue(r.Type),
			"kind":           types.StringValue(r.Kind),
			"schema_version": types.Int64Value(int64(r.SchemaVersion)),
			"available":      types.BoolValue(r.Available),
			"reason":         reason,
		})
		resp.Diagnostics.Append(d...)
		res = append(res, obj)
	}
	resList, diags := types.ListValue(objType, res)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	state := CapabilitiesDataSourceModel{
		ID:           types.StringValue("capabilities"),
		KfuseVersion: types.StringValue(caps.KfuseVersion),
		APIVersion:   types.Int64Value(int64(caps.APIVersion)),
		Features:     featureList,
		Resources:    resList,
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}
