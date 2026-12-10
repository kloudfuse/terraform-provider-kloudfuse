package provider

import (
	"context"
	"fmt"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

var (
	_ datasource.DataSource              = &RumApplicationDataSource{}
	_ datasource.DataSourceWithConfigure = &RumApplicationDataSource{}
)

// NewRumApplicationDataSource returns the kloudfuse_rum_application data source.
func NewRumApplicationDataSource() datasource.DataSource { return &RumApplicationDataSource{} }

// RumApplicationDataSource finds one RUM application by name, as the
// query builder's application picker lists them.
type RumApplicationDataSource struct {
	client *client.Client
}

type rumApplicationDataModel struct {
	ID   types.String `tfsdk:"id"`
	Name types.String `tfsdk:"name"`
	Type types.String `tfsdk:"type"`
}

func (d *RumApplicationDataSource) Metadata(ctx context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_rum_application"
}

func (d *RumApplicationDataSource) Schema(ctx context.Context, req datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Finds one RUM application by name, for a RUM alert (`kloudfuse_alert`'s `rum.application`, " +
			"which takes the application's id).",
		Attributes: map[string]schema.Attribute{
			"name": schema.StringAttribute{
				Required:            true,
				MarkdownDescription: "Application name, as RUM's application list shows it. Must match exactly one application.",
			},
			"id": schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "The application's id, which RUM queries filter on (`application.id`).",
			},
			"type": schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "The application's type, as the Kloudfuse UI shows it: `web`, `flutter`, `ios`, `android` or `react-native`. Applications created on older releases may carry other values.",
			},
		},
	}
}

func (d *RumApplicationDataSource) Configure(ctx context.Context, req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) {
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

func describeRumApps(apps []client.RumApplication) string {
	var lines []string
	for _, a := range apps {
		lines = append(lines, fmt.Sprintf("  %q (id %s, type %s)", a.Name, a.ID, a.Type))
	}
	return strings.Join(lines, "\n")
}

func (d *RumApplicationDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	requireAvailable(ctx, d.client, "kloudfuse_rum_application", kindDataSource, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	var m rumApplicationDataModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &m)...)
	if resp.Diagnostics.HasError() {
		return
	}
	apps, err := d.client.ListRumApplications(ctx)
	if err != nil {
		resp.Diagnostics.AddError("Failed to list RUM applications", err.Error())
		return
	}
	name := m.Name.ValueString()
	var matched []client.RumApplication
	for _, a := range apps {
		if a.Name == name {
			matched = append(matched, a)
		}
	}
	switch {
	case len(apps) == 0:
		resp.Diagnostics.AddError("RUM application not found",
			fmt.Sprintf("No RUM application named %q: this install has no RUM applications.", name))
		return
	case len(matched) == 0:
		resp.Diagnostics.AddError("RUM application not found",
			fmt.Sprintf("No RUM application named %q. Applications:\n%s", name, describeRumApps(apps)))
		return
	case len(matched) > 1:
		resp.Diagnostics.AddError("RUM application is ambiguous",
			fmt.Sprintf("%d RUM applications are named %q; rename one so the name picks one application, or set "+
				"rum.application to the id directly. Candidates:\n%s", len(matched), name, describeRumApps(matched)))
		return
	}
	m.ID, m.Type = types.StringValue(matched[0].ID), types.StringValue(matched[0].Type)
	resp.Diagnostics.Append(resp.State.Set(ctx, &m)...)
}
