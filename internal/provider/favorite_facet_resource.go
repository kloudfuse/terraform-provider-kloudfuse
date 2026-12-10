package provider

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringdefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

var (
	_ resource.Resource                = &FavoriteFacetResource{}
	_ resource.ResourceWithConfigure   = &FavoriteFacetResource{}
	_ resource.ResourceWithImportState = &FavoriteFacetResource{}
	_ resource.ResourceWithModifyPlan  = &FavoriteFacetResource{}
)

// noFacetKeySepRE matches a string without "::".
var noFacetKeySepRE = regexp.MustCompile(`^(?s)(?:[^:]|:[^:])*:?$`)

// favoriteFacetKeySep separates the display name and the group in the id
// (and the marker key).
const favoriteFacetKeySep = "::"

// NewFavoriteFacetResource returns the kloudfuse_favorite_facet resource.
func NewFavoriteFacetResource() resource.Resource { return &FavoriteFacetResource{} }

// FavoriteFacetResource manages a favorite facet in logs-query-service.
type FavoriteFacetResource struct {
	client *client.Client
}

// FavoriteFacetResourceModel is the resource's state.
type FavoriteFacetResourceModel struct {
	ID          types.String `tfsdk:"id"`
	DisplayName types.String `tfsdk:"display_name"`
	Group       types.String `tfsdk:"group"`
	Facet       types.String `tfsdk:"facet"`
	Datatype    types.String `tfsdk:"datatype"`
	Source      types.String `tfsdk:"source"`
	Folder      types.String `tfsdk:"folder"`
	Managed     types.Bool   `tfsdk:"managed"`
}

func (r *FavoriteFacetResource) Metadata(ctx context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_favorite_facet"
}

func (r *FavoriteFacetResource) Schema(ctx context.Context, req resource.SchemaRequest, resp *resource.SchemaResponse) {
	notBlank := stringvalidator.LengthAtLeast(1)
	resp.Schema = schema.Schema{
		MarkdownDescription: "A favorite facet: a log facet pinned, under a display name, to a group in the logs " +
			"explorer's side bar. The display name and the group identify it; changing either (or the facet, or its " +
			"data type) replaces it.\n\n" +
			"Adding a favorite facet whose display name is taken in its group fails (Kloudfuse would keep the existing " +
			"one and ignore the new one): import it instead, with the ID `<display_name>::<group>`. The ID is split " +
			"at the last `::`, so a display name may contain `::` and a group may not.",
		Attributes: map[string]schema.Attribute{
			"managed": managedAttribute(),
			"id": schema.StringAttribute{
				MarkdownDescription: "`<display_name>::<group>`, the import ID.",
				Computed:            true,
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"display_name": schema.StringAttribute{
				MarkdownDescription: "The name the facet is shown under, unique within its group. Must not contain `/`. " +
					"Changing it replaces the favorite facet.",
				Required:      true,
				Validators:    []validator.String{notBlank, noSlash()},
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"group": schema.StringAttribute{
				MarkdownDescription: "The side bar group the facet is shown in; a group exists while it has facets. " +
					"`Recents` is refused: Kloudfuse fills that group itself with recently used facets, and prunes it. " +
					"Must not contain `/` or `::`. Changing it replaces the favorite facet.",
				Required: true,
				Validators: []validator.String{notBlank, noSlash(), stringvalidator.NoneOf(client.FavoriteFacetRecentsGroup),
					stringvalidator.RegexMatches(noFacetKeySepRE, "must not contain \"::\"")},
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"facet": schema.StringAttribute{
				MarkdownDescription: "The facet, as the logs explorer names it, for example `@kube.pod_name`. Changing " +
					"it replaces the favorite facet.",
				Required:      true,
				Validators:    []validator.String{notBlank},
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"datatype": schema.StringAttribute{
				MarkdownDescription: "The facet's data type, as the logs explorer reports it (for example `string`). " +
					"Changing it replaces the favorite facet.",
				Required:      true,
				Validators:    []validator.String{notBlank},
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"source": schema.StringAttribute{
				MarkdownDescription: "The log source the facet belongs to, if any. Defaults to `\"\"`.",
				Optional:            true,
				Computed:            true,
				Default:             stringdefault.StaticString(""),
			},
			"folder": schema.StringAttribute{
				MarkdownDescription: "Uid of the folder the favorite facet is filed in, for example " +
					"`kloudfuse_folder.logs.uid`. `\"\"` (the default) is the root folder. Moving it to another folder " +
					"is done in place; moving it to the root folder replaces it, as Kloudfuse can't move a favorite " +
					"facet there. Needs folder mapping on the install: without it, Kloudfuse doesn't keep the folder, " +
					"and only `\"\"` is stable.",
				Optional: true,
				Computed: true,
				Default:  stringdefault.StaticString(""),
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplaceIf(favoriteFacetToRoot,
					"Moving to the root folder replaces the favorite facet.", "Moving to the root folder replaces the favorite facet.")},
			},
		},
	}
}

// favoriteFacetToRoot plans a replacement for a move to the root folder:
// editFavoriteFacet takes newFolderUid "" as "no change".
func favoriteFacetToRoot(_ context.Context, req planmodifier.StringRequest, resp *stringplanmodifier.RequiresReplaceIfFuncResponse) {
	if req.StateValue.IsNull() || req.PlanValue.IsUnknown() || req.PlanValue.IsNull() {
		return
	}
	resp.RequiresReplace = req.PlanValue.ValueString() == "" && req.StateValue.ValueString() != ""
}

func (r *FavoriteFacetResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() {
		return
	}
	requirePlanAvailable(ctx, r.client, "kloudfuse_favorite_facet", req, &resp.Diagnostics)
}

func (r *FavoriteFacetResource) Configure(ctx context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	if req.ProviderData == nil {
		return
	}
	c, ok := req.ProviderData.(*client.Client)
	if !ok {
		resp.Diagnostics.AddError("Unexpected provider data",
			fmt.Sprintf("Expected *client.Client, got %T. Please report this issue.", req.ProviderData))
		return
	}
	r.client = c
}

func (r *FavoriteFacetResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan FavoriteFacetResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	dn, group := plan.DisplayName.ValueString(), plan.Group.ValueString()
	key := client.FavoriteFacetKey(dn, group)
	// The server answers an add over an existing facet with true and
	// changes nothing.
	existing, err := r.client.GetFavoriteFacet(ctx, dn, group)
	if err != nil {
		resp.Diagnostics.AddError("Failed to create favorite facet", err.Error())
		return
	}
	if existing != nil {
		resp.Diagnostics.AddError("Favorite facet already exists",
			fmt.Sprintf("Group %q already has a favorite facet named %q. Import it instead: terraform import <address> '%s'.", group, dn, key))
		return
	}
	if err := r.client.AddFavoriteFacet(ctx, client.FavoriteFacetInput{
		DisplayName: dn,
		Facet:       plan.Facet.ValueString(),
		DataType:    plan.Datatype.ValueString(),
		Group:       group,
		Source:      plan.Source.ValueString(),
		FolderUID:   plan.Folder.ValueString(),
	}); err != nil {
		resp.Diagnostics.AddError("Failed to create favorite facet", err.Error())
		return
	}
	plan.ID = types.StringValue(key)
	plan.Managed = lockAfterCreate(ctx, r.client, client.ManagedTypeFavoriteFacet, key, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *FavoriteFacetResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state FavoriteFacetResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	ff, err := r.client.GetFavoriteFacet(ctx, state.DisplayName.ValueString(), state.Group.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Failed to read favorite facet", err.Error())
		return
	}
	if ff == nil {
		if goneFromState(ctx, r.client, client.ManagedTypeFavoriteFacet, client.FavoriteFacetKey(state.DisplayName.ValueString(), state.Group.ValueString()),
			"favorite facet", "logs-query-service leaves a favorite facet out of its list when the token can't see "+
				"its folder (the folder's permissions).", &resp.Diagnostics) {
			resp.State.RemoveResource(ctx)
		}
		return
	}
	key := client.FavoriteFacetKey(ff.DisplayName, ff.Group)
	state.ID = types.StringValue(key)
	state.DisplayName = types.StringValue(ff.DisplayName)
	state.Group = types.StringValue(ff.Group)
	state.Facet = types.StringValue(ff.Name)
	state.Datatype = types.StringValue(ff.DataType)
	state.Source = types.StringValue(ff.Source)
	folder := ""
	if ff.FolderUID != nil {
		folder = *ff.FolderUID
	}
	state.Folder = types.StringValue(folder)
	state.Managed = readLocked(ctx, r.client, client.ManagedTypeFavoriteFacet, key, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *FavoriteFacetResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state FavoriteFacetResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	dn, group := state.DisplayName.ValueString(), state.Group.ValueString()
	key := client.FavoriteFacetKey(dn, group)
	var edit client.EditFavoriteFacetInput
	if s := plan.Source.ValueString(); s != state.Source.ValueString() {
		edit.NewSource = &s
	}
	if f := plan.Folder.ValueString(); f != state.Folder.ValueString() {
		if f == "" {
			// Planned as a replacement, unless the folder was unknown then.
			resp.Diagnostics.AddError("Can't move a favorite facet to the root folder in place",
				"Kloudfuse can't move a favorite facet to the root folder. Taint it (terraform apply -replace) to recreate it there.")
			return
		}
		edit.NewFolderUID = &f
	}
	if edit.NewSource != nil || edit.NewFolderUID != nil {
		if err := r.client.EditFavoriteFacet(ctx, dn, group, edit); err != nil {
			resp.Diagnostics.AddError("Failed to update favorite facet", err.Error())
			return
		}
	}
	plan.ID = types.StringValue(key)
	plan.Managed = lockObject(ctx, r.client, client.ManagedTypeFavoriteFacet, key, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *FavoriteFacetResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state FavoriteFacetResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	dn, group := state.DisplayName.ValueString(), state.Group.ValueString()
	key := client.FavoriteFacetKey(dn, group)
	if err := r.client.RemoveFavoriteFacet(ctx, dn, group); err != nil {
		resp.Diagnostics.AddError("Failed to delete favorite facet", err.Error())
		return
	}
	if err := r.client.DetachManagedObject(ctx, client.ManagedTypeFavoriteFacet, key); err != nil {
		resp.Diagnostics.AddWarning("Failed to remove the favorite facet's Managed by Terraform marker",
			fmt.Sprintf("Favorite facet %s was deleted, but its marker in user-mgmt-service wasn't removed: %s", key, err))
	}
}

// ImportState takes "<display_name>::<group>", split at the last "::": the
// display name may contain "::", the group may not.
func (r *FavoriteFacetResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	i := strings.LastIndex(req.ID, favoriteFacetKeySep)
	// No "/": the id is the marker key, a path segment that UMS routes
	// after decoding (bugzilla#1855).
	if i <= 0 || i+len(favoriteFacetKeySep) == len(req.ID) || strings.Contains(req.ID, "/") {
		resp.Diagnostics.AddError("Invalid import ID",
			fmt.Sprintf("Expected \"<display_name>::<group>\", with no \"/\" in either, got %q.", req.ID))
		return
	}
	dn, group := req.ID[:i], req.ID[i+len(favoriteFacetKeySep):]
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), req.ID)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("display_name"), dn)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("group"), group)...)
}
