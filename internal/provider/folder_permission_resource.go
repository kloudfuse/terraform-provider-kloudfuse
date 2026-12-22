package provider

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

var (
	_ resource.Resource                   = &FolderPermissionResource{}
	_ resource.ResourceWithConfigure      = &FolderPermissionResource{}
	_ resource.ResourceWithImportState    = &FolderPermissionResource{}
	_ resource.ResourceWithModifyPlan     = &FolderPermissionResource{}
	_ resource.ResourceWithValidateConfig = &FolderPermissionResource{}
)

var permissionLevels = map[string]int{"View": client.PermissionView, "Edit": client.PermissionEdit, "Admin": client.PermissionAdmin}

func permissionName(level int) string {
	for name, l := range permissionLevels {
		if l == level {
			return name
		}
	}
	return fmt.Sprint(level)
}

// Grafana's role grants for a new top-level folder, restored on destroy. A
// new nested folder gets none: it inherits its parent's permissions. (Both
// also get an Admin grant for the creating user, which isn't restored.)
var topLevelFolderPermissions = []client.FolderPermissionItem{
	{Role: "Editor", Permission: client.PermissionEdit},
	{Role: "Viewer", Permission: client.PermissionView},
}

// NewFolderPermissionResource returns the kloudfuse_folder_permission resource.
func NewFolderPermissionResource() resource.Resource {
	return &FolderPermissionResource{}
}

// FolderPermissionResource manages who can view, edit and administer a folder.
type FolderPermissionResource struct {
	client *client.Client
}

// FolderPermissionResourceModel is the resource's state.
type FolderPermissionResourceModel struct {
	ID          types.String `tfsdk:"id"`
	FolderUID   types.String `tfsdk:"folder_uid"`
	Permissions types.Set    `tfsdk:"permissions"`
	Managed     types.Bool   `tfsdk:"managed"`
}

// PermissionModel is one grant.
type PermissionModel struct {
	Role       types.String `tfsdk:"role"`
	Team       types.String `tfsdk:"team"`
	User       types.String `tfsdk:"user"`
	Permission types.String `tfsdk:"permission"`
}

var permissionAttrTypes = map[string]attr.Type{
	"role": types.StringType, "team": types.StringType, "user": types.StringType, "permission": types.StringType,
}

func (r *FolderPermissionResource) Metadata(ctx context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_folder_permission"
}

func (r *FolderPermissionResource) Schema(ctx context.Context, req resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Who can view, edit and administer a folder (and the dashboards in it). The resource owns " +
			"the folder's direct permissions: grants not listed are removed, including Grafana's defaults for new " +
			"top-level folders (Editor role: Edit, Viewer role: View) unless you list them. Permissions inherited " +
			"from parent folders aren't part of it. While managed, the folder's permissions can't be changed in the " +
			"UI (the folder itself still can, unless it's a kloudfuse_folder). Destroying the resource restores " +
			"Grafana's defaults for the folder's position (a top-level folder gets the Editor and Viewer grants back; " +
			"a nested folder gets no direct grants, so it inherits from its parent) and unlocks them. Teams are named " +
			"by team name and users by email or login; the provider looks up their ids.",
		Attributes: map[string]schema.Attribute{
			"managed": managedAttribute(),
			"id": schema.StringAttribute{
				MarkdownDescription: "Same as `folder_uid`.",
				Computed:            true,
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"folder_uid": schema.StringAttribute{
				MarkdownDescription: "uid of the folder.",
				Required:            true,
				PlanModifiers:       []planmodifier.String{stringplanmodifier.RequiresReplace()},
				Validators:          []validator.String{stringvalidator.LengthAtLeast(1), noSlash()},
			},
			"permissions": schema.SetNestedAttribute{
				MarkdownDescription: "Grants. Each names exactly one of `role`, `team` or `user`. `[]` leaves only admins.",
				Required:            true,
				NestedObject: schema.NestedAttributeObject{
					Attributes: map[string]schema.Attribute{
						"role": schema.StringAttribute{
							MarkdownDescription: "`Viewer` or `Editor`: everyone with that role. (Admins have full access to every folder; a grant to " +
								"the Admin role, which the API accepts, isn't read and is dropped by the next apply.)",
							Optional:   true,
							Validators: []validator.String{stringvalidator.OneOf("Viewer", "Editor")},
						},
						"team": schema.StringAttribute{
							MarkdownDescription: "Team name, e.g. `kloudfuse_team.sre.name`.",
							Optional:            true,
							Validators:          []validator.String{stringvalidator.LengthAtLeast(1)},
						},
						"user": schema.StringAttribute{
							MarkdownDescription: "User email or login (lowercase), e.g. `alice@example.com` or `admin` (whose email is " +
								"`admin@localhost`); it reads back as written. The user must have signed in.",
							Optional:   true,
							Validators: []validator.String{stringvalidator.RegexMatches(userEmailRE, "must be a lowercase email address, or a local user's username"), notDotSegment()},
						},
						"permission": schema.StringAttribute{
							MarkdownDescription: "`View`, `Edit` or `Admin`.",
							Required:            true,
							Validators:          []validator.String{stringvalidator.OneOf("View", "Edit", "Admin")},
						},
					},
				},
			},
		},
	}
}

func (r *FolderPermissionResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var data FolderPermissionResourceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &data)...)
	if resp.Diagnostics.HasError() || data.Permissions.IsNull() || data.Permissions.IsUnknown() {
		return
	}
	var perms []PermissionModel
	resp.Diagnostics.Append(data.Permissions.ElementsAs(ctx, &perms, false)...)
	seen := map[string]bool{}
	for _, p := range perms {
		if p.Role.IsUnknown() || p.Team.IsUnknown() || p.User.IsUnknown() {
			continue
		}
		set := 0
		for _, v := range []types.String{p.Role, p.Team, p.User} {
			if !v.IsNull() {
				set++
			}
		}
		if set != 1 {
			resp.Diagnostics.AddAttributeError(path.Root("permissions"), "Invalid grant",
				"Each permission names exactly one of role, team or user.")
			return
		}
		k := grantKey(p)
		if seen[k] {
			resp.Diagnostics.AddAttributeError(path.Root("permissions"), "Duplicate grant",
				fmt.Sprintf("%s is listed more than once; give it a single permission.", k))
			return
		}
		seen[k] = true
	}
}

func grantKey(p PermissionModel) string {
	switch {
	case !p.Role.IsNull():
		return "role " + p.Role.ValueString()
	case !p.Team.IsNull():
		return "team " + p.Team.ValueString()
	default:
		return "user " + strings.ToLower(p.User.ValueString())
	}
}

func (r *FolderPermissionResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() {
		return
	}
	requirePlanAvailable(ctx, r.client, "kloudfuse_folder_permission", req, resp)
}

func (r *FolderPermissionResource) Configure(ctx context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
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

func (r *FolderPermissionResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan FolderPermissionResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	plan.ID = plan.FolderUID
	r.apply(ctx, &plan, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	plan.Managed = lockAfterCreate(ctx, r.client, client.ManagedTypeFolderPermission, plan.FolderUID.ValueString(), &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *FolderPermissionResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state FolderPermissionResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if !r.readInto(ctx, &state, &resp.Diagnostics) {
		if !resp.Diagnostics.HasError() {
			resp.State.RemoveResource(ctx)
		}
		return
	}
	state.Managed = readLocked(ctx, r.client, client.ManagedTypeFolderPermission, state.FolderUID.ValueString(), &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *FolderPermissionResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan FolderPermissionResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	r.apply(ctx, &plan, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	plan.Managed = lockObject(ctx, r.client, client.ManagedTypeFolderPermission, plan.FolderUID.ValueString(), &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *FolderPermissionResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state FolderPermissionResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	uid := state.FolderUID.ValueString()
	// Restore Grafana's defaults for where the folder is now: role grants for
	// a top-level folder, none (inherit from the parent) for a nested one.
	// Granting Editor/Viewer on a child of a restricted folder would open it.
	f, err := r.client.GetFolder(ctx, uid)
	switch {
	case err == nil:
		defaults := []client.FolderPermissionItem{}
		if f.ParentUID == "" {
			defaults = topLevelFolderPermissions
		}
		err = r.client.SetFolderPermissions(ctx, uid, defaults)
		if err != nil && !client.IsNotFound(err) {
			resp.Diagnostics.AddError("Failed to restore default folder permissions", err.Error())
			return
		}
	case !client.IsNotFound(err):
		resp.Diagnostics.AddError("Failed to restore default folder permissions", err.Error())
		return
	}
	// The folder stays, so its permissions stop being Terraform-managed:
	// remove the edit-lock marker so they can be changed in the UI again.
	if err := r.client.DetachManagedObject(ctx, client.ManagedTypeFolderPermission, uid); err != nil {
		resp.Diagnostics.AddError("Failed to unlock folder permissions",
			"Default permissions were restored, but the \"Managed by Terraform\" lock couldn't be removed: "+
				err.Error()+". An admin can detach it in the UI.")
	}
}

func (r *FolderPermissionResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("folder_uid"), req.ID)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), req.ID)...)
}

// apply resolves team names and user emails to Grafana ids, replaces the
// folder's permissions, and reads them back.
func (r *FolderPermissionResource) apply(ctx context.Context, plan *FolderPermissionResourceModel, diags *diag.Diagnostics) {
	var perms []PermissionModel
	diags.Append(plan.Permissions.ElementsAs(ctx, &perms, false)...)
	if diags.HasError() {
		return
	}
	// Re-check now that every value is known: validation skips grants with
	// unknown values at plan time.
	for _, p := range perms {
		n := 0
		for _, v := range []types.String{p.Role, p.Team, p.User} {
			if !v.IsNull() && v.ValueString() != "" {
				n++
			}
		}
		if n != 1 {
			diags.AddAttributeError(path.Root("permissions"), "Invalid grant",
				"Each permission names exactly one of role, team or user.")
			return
		}
	}
	items := make([]client.FolderPermissionItem, 0, len(perms))
	for _, p := range perms {
		item := client.FolderPermissionItem{Permission: permissionLevels[p.Permission.ValueString()]}
		switch {
		case !p.Role.IsNull():
			item.Role = p.Role.ValueString()
		case !p.Team.IsNull():
			t, err := r.client.GetTeam(ctx, p.Team.ValueString())
			if err != nil {
				if client.IsNotFound(err) {
					diags.AddAttributeError(path.Root("permissions"), "Unknown team", fmt.Sprintf("No team named %q.", p.Team.ValueString()))
					return
				}
				diags.AddError("Failed to look up team", err.Error())
				return
			}
			item.TeamID = t.LocalGrafanaID
		default:
			u, err := r.client.GetUser(ctx, p.User.ValueString())
			if err != nil {
				if client.IsNotFound(err) {
					diags.AddAttributeError(path.Root("permissions"), "Unknown user",
						fmt.Sprintf("No Kloudfuse user with email or login %q. Users appear after their first sign-in.", p.User.ValueString()))
					return
				}
				diags.AddError("Failed to look up user", err.Error())
				return
			}
			item.UserID = u.LocalGrafanaID
		}
		items = append(items, item)
	}
	if err := r.client.SetFolderPermissions(ctx, plan.FolderUID.ValueString(), items); err != nil {
		if client.IsNotFound(err) {
			diags.AddAttributeError(path.Root("folder_uid"), "Unknown folder", fmt.Sprintf("No folder with uid %q.", plan.FolderUID.ValueString()))
			return
		}
		diags.AddError("Failed to set folder permissions", err.Error())
		return
	}
	r.readInto(ctx, plan, diags)
}

// readInto reads the folder's direct (not inherited) permissions. Returns
// false (without an error) if the folder doesn't exist.
func (r *FolderPermissionResource) readInto(ctx context.Context, m *FolderPermissionResourceModel, diags *diag.Diagnostics) bool {
	uid := m.FolderUID.ValueString()
	if uid == "" {
		uid = m.ID.ValueString()
	}
	perms, err := r.client.GetFolderPermissions(ctx, uid)
	if err != nil {
		if client.IsNotFound(err) {
			return false
		}
		diags.AddError("Failed to read folder permissions", err.Error())
		return false
	}
	// Users configured by login (e.g. "admin") stay as written; others read
	// back as their email.
	configured := map[string]bool{}
	if !m.Permissions.IsNull() && !m.Permissions.IsUnknown() {
		var prior []PermissionModel
		if d := m.Permissions.ElementsAs(ctx, &prior, false); !d.HasError() {
			for _, p := range prior {
				if !p.User.IsNull() && !p.User.IsUnknown() {
					configured[strings.ToLower(p.User.ValueString())] = true
				}
			}
		}
	}
	type row struct {
		key string
		v   attr.Value
	}
	var rows []row
	for _, p := range perms {
		if p.Inherited {
			continue
		}
		// A grant to the Admin role (Grafana's API accepts one) adds nothing:
		// admins have full access to every folder, and the UI shows the row
		// locked. It isn't read, so a folder with one imports; the next apply
		// writes the list without it, which changes no one's access.
		if p.Role == "Admin" {
			continue
		}
		role, team, user := types.StringNull(), types.StringNull(), types.StringNull()
		switch {
		case p.Role != "":
			role = types.StringValue(p.Role)
		case p.TeamID != 0:
			team = types.StringValue(p.Team)
		case p.UserID != 0:
			email, login := strings.ToLower(p.UserEmail), strings.ToLower(p.UserLogin)
			if email == "" || (login != "" && configured[login] && !configured[email]) {
				email = login
			}
			user = types.StringValue(email)
		default:
			continue
		}
		obj, d := types.ObjectValue(permissionAttrTypes, map[string]attr.Value{
			"role": role, "team": team, "user": user, "permission": types.StringValue(permissionName(p.Permission)),
		})
		diags.Append(d...)
		rows = append(rows, row{fmt.Sprint(role, team, user), obj})
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].key < rows[j].key })
	vals := make([]attr.Value, 0, len(rows))
	for _, r := range rows {
		vals = append(vals, r.v)
	}
	set, d := types.SetValue(types.ObjectType{AttrTypes: permissionAttrTypes}, vals)
	diags.Append(d...)
	m.ID, m.FolderUID = types.StringValue(uid), types.StringValue(uid)
	m.Permissions = set
	return true
}
