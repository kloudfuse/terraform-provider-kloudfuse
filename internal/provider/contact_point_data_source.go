package provider

import (
	"context"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

var (
	_ datasource.DataSource              = &ContactPointDataSource{}
	_ datasource.DataSourceWithConfigure = &ContactPointDataSource{}
)

// NewContactPointDataSource returns the kloudfuse_contact_point data source.
func NewContactPointDataSource() datasource.DataSource { return &ContactPointDataSource{} }

// ContactPointDataSource looks a contact point up by name.
type ContactPointDataSource struct {
	client *client.Client
}

type contactPointDataModel struct {
	ID           types.String            `tfsdk:"id"`
	Name         types.String            `tfsdk:"name"`
	Integrations []contactPointDataEntry `tfsdk:"integrations"`
	MuteTimings  types.Set               `tfsdk:"mute_timings"`
	Routed       types.Bool              `tfsdk:"routed"`
}

type contactPointDataEntry struct {
	UID  types.String `tfsdk:"uid"`
	Type types.String `tfsdk:"type"`
}

func (d *ContactPointDataSource) Metadata(ctx context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_contact_point"
}

func (d *ContactPointDataSource) Schema(ctx context.Context, req datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Looks up a contact point by name, for example one created in the UI, so alerts can " +
			"reference it. Fails if it doesn't exist.",
		Attributes: map[string]schema.Attribute{
			"id":   schema.StringAttribute{Computed: true, MarkdownDescription: "Same as `name`."},
			"name": schema.StringAttribute{Required: true, MarkdownDescription: "Contact point name."},
			"integrations": schema.ListNestedAttribute{
				Computed:            true,
				MarkdownDescription: "Its integrations.",
				NestedObject: schema.NestedAttributeObject{Attributes: map[string]schema.Attribute{
					"uid":  schema.StringAttribute{Computed: true},
					"type": schema.StringAttribute{Computed: true},
				}},
			},
			"mute_timings": schema.SetAttribute{
				Computed: true, ElementType: types.StringType,
				MarkdownDescription: "Mute timings on its route.",
			},
			"routed": schema.BoolAttribute{
				Computed: true,
				MarkdownDescription: "Whether it has its route in the notification policy tree. A contact point " +
					"created through Grafana's own UI or API has none until it is saved once in the Kloudfuse UI, " +
					"so alert rules labelled for it don't reach it.",
			},
		},
	}
}

func (d *ContactPointDataSource) Configure(ctx context.Context, req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) {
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

func (d *ContactPointDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	requireAvailable(ctx, d.client, "kloudfuse_contact_point", kindDataSource, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	var m contactPointDataModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &m)...)
	if resp.Diagnostics.HasError() {
		return
	}
	name := m.Name.ValueString()
	ints, err := d.client.ListContactPointIntegrations(ctx, name)
	if err != nil {
		resp.Diagnostics.AddError("Failed to read contact point", err.Error())
		return
	}
	if len(ints) == 0 {
		resp.Diagnostics.AddError("Contact point not found", fmt.Sprintf("No contact point is named %q.", name))
		return
	}
	tree, err := d.client.GetPolicyTree(ctx)
	if err != nil {
		resp.Diagnostics.AddError("Failed to read the notification policy tree", err.Error())
		return
	}
	m.ID = types.StringValue(name)
	m.Integrations = nil
	for _, ci := range ints {
		m.Integrations = append(m.Integrations, contactPointDataEntry{UID: types.StringValue(ci.UID), Type: types.StringValue(ci.Type)})
	}
	route, ok := client.ContactPointRoute(tree, name)
	// Routed only when the route still has the shape that delivers: the label
	// matcher, this receiver, and continue.
	m.Routed = types.BoolValue(ok && client.RouteMatches(route, name, client.RouteMuteTimings(route)))
	if ok {
		m.MuteTimings = stringSetOf(client.RouteMuteTimings(route))
	} else {
		m.MuteTimings = stringSetOf(nil)
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &m)...)
}
