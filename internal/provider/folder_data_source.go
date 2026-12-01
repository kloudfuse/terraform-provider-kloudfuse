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
	_ datasource.DataSource              = &FolderDataSource{}
	_ datasource.DataSourceWithConfigure = &FolderDataSource{}
)

// NewFolderDataSource returns the kloudfuse_folder data source.
func NewFolderDataSource() datasource.DataSource {
	return &FolderDataSource{}
}

// FolderDataSource looks up a folder by title.
type FolderDataSource struct {
	client *client.Client
}

// FolderDataSourceModel is the data source's state.
type FolderDataSourceModel struct {
	Title     types.String `tfsdk:"title"`
	ParentUID types.String `tfsdk:"parent_uid"`
	UID       types.String `tfsdk:"uid"`
	ID        types.Int64  `tfsdk:"id"`
	URL       types.String `tfsdk:"url"`
}

func (d *FolderDataSource) Metadata(ctx context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_folder"
}

func (d *FolderDataSource) Schema(ctx context.Context, req datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Looks up a dashboard folder by its exact title. " +
			"Folder titles are unique under a parent, so set `parent_uid` when the same title exists under several parents.",
		Attributes: map[string]schema.Attribute{
			"title": schema.StringAttribute{
				MarkdownDescription: "Exact folder title (case-sensitive).",
				Required:            true,
			},
			"parent_uid": schema.StringAttribute{
				MarkdownDescription: "UID of the parent folder. Set it to narrow the lookup; " +
					"otherwise it is filled in from the folder found (empty for a top-level folder).",
				Optional: true,
				Computed: true,
			},
			"uid": schema.StringAttribute{
				MarkdownDescription: "Folder UID.",
				Computed:            true,
			},
			"id": schema.Int64Attribute{
				MarkdownDescription: "Numeric folder ID.",
				Computed:            true,
			},
			"url": schema.StringAttribute{
				MarkdownDescription: "Path of the folder page, relative to the install URL.",
				Computed:            true,
			},
		},
	}
}

func (d *FolderDataSource) Configure(ctx context.Context, req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) {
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

func (d *FolderDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var data FolderDataSourceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &data)...)
	if resp.Diagnostics.HasError() {
		return
	}

	requireAvailable(ctx, d.client, "kloudfuse_folder", kindDataSource, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}

	title := data.Title.ValueString()
	hits, err := d.client.SearchFolders(ctx, title)
	if err != nil {
		resp.Diagnostics.AddError("Failed to search folders", err.Error())
		return
	}

	wantParent := !data.ParentUID.IsNull() && !data.ParentUID.IsUnknown()
	var matches []client.SearchHit
	for _, h := range hits {
		if h.Type != "" && h.Type != "dash-folder" {
			continue
		}
		if h.Title != title {
			continue
		}
		if wantParent && h.FolderUID != data.ParentUID.ValueString() {
			continue
		}
		matches = append(matches, h)
	}

	switch len(matches) {
	case 0:
		where := ""
		if wantParent {
			where = fmt.Sprintf(" under parent %q", data.ParentUID.ValueString())
		}
		resp.Diagnostics.AddError("Folder not found", fmt.Sprintf("No folder titled %q%s.", title, where))
		return
	case 1:
	default:
		uids := make([]string, 0, len(matches))
		for _, m := range matches {
			uids = append(uids, fmt.Sprintf("%s (parent %q)", m.UID, m.FolderUID))
		}
		resp.Diagnostics.AddError("More than one folder found",
			fmt.Sprintf("%d folders are titled %q: %s. Set parent_uid to pick one.", len(matches), title, strings.Join(uids, ", ")))
		return
	}

	f := matches[0]
	data.UID = types.StringValue(f.UID)
	data.ID = types.Int64Value(f.ID)
	data.URL = types.StringValue(f.URL)
	data.ParentUID = types.StringValue(f.FolderUID)

	resp.Diagnostics.Append(resp.State.Set(ctx, &data)...)
}
