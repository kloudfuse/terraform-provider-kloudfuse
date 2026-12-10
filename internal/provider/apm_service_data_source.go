package provider

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/prometheus/common/model"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

var (
	_ datasource.DataSource              = &APMServiceDataSource{}
	_ datasource.DataSourceWithConfigure = &APMServiceDataSource{}
)

// NewAPMServiceDataSource returns the kloudfuse_apm_service data source.
func NewAPMServiceDataSource() datasource.DataSource { return &APMServiceDataSource{} }

// APMServiceDataSource finds one APM service by name (and labels), as the
// alert editor's service picker lists them.
type APMServiceDataSource struct {
	client *client.Client
}

type apmServiceDataModel struct {
	ID          types.String `tfsdk:"id"`
	Name        types.String `tfsdk:"name"`
	MatchLabels types.Map    `tfsdk:"match_labels"`
	Labels      types.Map    `tfsdk:"labels"`
	Hash        types.String `tfsdk:"hash"`
	Lookback    types.String `tfsdk:"lookback"`
}

func (d *APMServiceDataSource) Metadata(ctx context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_apm_service"
}

func (d *APMServiceDataSource) Schema(ctx context.Context, req datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Finds one APM service, for an APM alert (`kloudfuse_alert`'s `apm.service`). A service " +
			"is its name plus the labels it registered under (two `checkout` services in different namespaces are " +
			"two services): give `match_labels` when the name alone matches more than one. Traced databases are " +
			"not listed.\n\n" +
			"The lookup covers services that reported within `lookback` (the last hour by default, as the alert " +
			"editor's service picker does), and fails when the service isn't found, which fails every plan, apply " +
			"and destroy of the configuration, including for unrelated resources. For a long-lived alert, write the " +
			"service out in the alert instead (`service = { name = ..., labels = { ... }, hash = ... }`, the values " +
			"this data source reads), or widen `lookback` for a service that reports rarely.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{Computed: true, MarkdownDescription: "Same as `hash`."},
			"name": schema.StringAttribute{
				Required:            true,
				MarkdownDescription: "Service name.",
			},
			"match_labels": schema.MapAttribute{
				Optional:    true,
				ElementType: types.StringType,
				MarkdownDescription: "Labels the service must have, with these values, to tell same-named services " +
					"apart, e.g. `{ namespace = \"prod\" }`. Must narrow the match to exactly one service.",
			},
			"labels": schema.MapAttribute{
				Computed:            true,
				ElementType:         types.StringType,
				MarkdownDescription: "All the labels that identify the service; an alert on it matches on every one.",
			},
			"lookback": schema.StringAttribute{
				Optional: true,
				MarkdownDescription: "How far back to look for the service, e.g. `24h` or `7d` (a Prometheus duration, " +
					"at least `1m`). Defaults to `1h`, the alert editor's window.",
			},
			"hash": schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "The service's hash, which the alert editors key their service picker by.",
			},
		},
	}
}

func (d *APMServiceDataSource) Configure(ctx context.Context, req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) {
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

func describeLabels(labels map[string]string) string {
	if len(labels) == 0 {
		return "no labels"
	}
	keys := make([]string, 0, len(labels))
	for k := range labels {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s=%q", k, labels[k]))
	}
	return "{" + strings.Join(parts, ", ") + "}"
}

func (d *APMServiceDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	requireAvailable(ctx, d.client, "kloudfuse_apm_service", kindDataSource, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	var m apmServiceDataModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &m)...)
	if resp.Diagnostics.HasError() {
		return
	}
	want := map[string]string{}
	if !m.MatchLabels.IsNull() {
		resp.Diagnostics.Append(m.MatchLabels.ElementsAs(ctx, &want, false)...)
	}
	window := client.APMServicesWindow
	if !m.Lookback.IsNull() && !m.Lookback.IsUnknown() {
		dur, err := model.ParseDuration(m.Lookback.ValueString())
		if err != nil || time.Duration(dur) < time.Minute {
			resp.Diagnostics.AddAttributeError(path.Root("lookback"), "Invalid lookback",
				fmt.Sprintf("%q isn't a duration of at least 1m, e.g. 24h or 7d.", m.Lookback.ValueString()))
			return
		}
		window = time.Duration(dur)
	}
	within := "in the last " + model.Duration(window).String()
	services, err := d.client.ListAPMServices(ctx, time.Now(), window)
	if err != nil {
		resp.Diagnostics.AddError("Failed to list APM services", err.Error())
		return
	}
	name := m.Name.ValueString()
	var named, matched []client.APMService
	for _, s := range services {
		if s.Name != name {
			continue
		}
		named = append(named, s)
		ok := true
		for k, v := range want {
			if got, has := s.Labels[k]; !has || got != v {
				ok = false
			}
		}
		if ok {
			matched = append(matched, s)
		}
	}
	candidates := func(list []client.APMService) string {
		var lines []string
		for _, s := range list {
			lines = append(lines, "  "+describeLabels(s.Labels))
		}
		return strings.Join(lines, "\n")
	}
	switch {
	case len(named) == 0:
		resp.Diagnostics.AddError("APM service not found",
			fmt.Sprintf("No APM service named %q reported %s. Check the name, or that the service is sending traces; "+
				"widen lookback for a service that reports rarely, or write the service out in the alert "+
				"(service = { name, labels, hash }) so the configuration doesn't depend on it reporting.", name, within))
		return
	case len(matched) == 0:
		resp.Diagnostics.AddError("APM service not found",
			fmt.Sprintf("No APM service named %q with labels %s reported %s. Services named %q:\n%s",
				name, describeLabels(want), within, name, candidates(named)))
		return
	case len(matched) > 1:
		resp.Diagnostics.AddError("APM service is ambiguous",
			fmt.Sprintf("%d APM services named %q match (services that reported %s); set match_labels "+
				"to pick one. Candidates:\n%s", len(matched), name, within, candidates(matched)))
		return
	}
	s := matched[0]
	m.ID, m.Hash = types.StringValue(s.Hash), types.StringValue(s.Hash)
	m.Labels = stringMapOf(s.Labels)
	resp.Diagnostics.Append(resp.State.Set(ctx, &m)...)
}
