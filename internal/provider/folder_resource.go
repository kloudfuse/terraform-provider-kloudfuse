package provider

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringdefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

var (
	_ resource.Resource                = &FolderResource{}
	_ resource.ResourceWithConfigure   = &FolderResource{}
	_ resource.ResourceWithImportState = &FolderResource{}
	_ resource.ResourceWithModifyPlan  = &FolderResource{}
)

// NewFolderResource returns the kloudfuse_folder resource.
func NewFolderResource() resource.Resource {
	return &FolderResource{}
}

// FolderResource manages a dashboard folder.
type FolderResource struct {
	client *client.Client
}

// FolderResourceModel is the resource's state.
type FolderResourceModel struct {
	ID              types.String `tfsdk:"id"`
	UID             types.String `tfsdk:"uid"`
	Title           types.String `tfsdk:"title"`
	ParentFolderUID types.String `tfsdk:"parent_folder_uid"`
	URL             types.String `tfsdk:"url"`
	GrafanaID       types.Int64  `tfsdk:"grafana_id"`
	Managed         types.Bool   `tfsdk:"managed"`
}

func (r *FolderResource) Metadata(ctx context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_folder"
}

func (r *FolderResource) Schema(ctx context.Context, req resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "A dashboard folder. Titles are unique within a parent folder. Deleting a folder also " +
			"deletes the dashboards in it (Terraform removes dashboards that reference the folder first), and a " +
			"folder that still holds other Kloudfuse objects (saved views, scheduled searches, SLO alerts and the " +
			"like) can't be deleted until they are moved or removed.",
		Attributes: map[string]schema.Attribute{
			"managed": managedAttribute(),
			"id": schema.StringAttribute{
				MarkdownDescription: "Same as `uid`.",
				Computed:            true,
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"uid": schema.StringAttribute{
				MarkdownDescription: "Folder uid. Generated if not set; changing it creates a new folder.",
				Optional:            true,
				Computed:            true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
					stringplanmodifier.RequiresReplaceIfConfigured(),
				},
				Validators: []validator.String{stringvalidator.LengthBetween(1, 40), noSlash()},
			},
			"title": schema.StringAttribute{
				MarkdownDescription: "Folder title, unique within its parent.",
				Required:            true,
				Validators:          []validator.String{stringvalidator.LengthAtLeast(1)},
			},
			"parent_folder_uid": schema.StringAttribute{
				MarkdownDescription: "uid of the parent folder for a nested folder; empty for a top-level folder. " +
					"Changing it moves the folder.",
				Optional: true,
				Computed: true,
				Default:  stringdefault.StaticString(""),
			},
			"url": schema.StringAttribute{
				MarkdownDescription: "Path of the folder page. It ends in a slug of the title, so it changes when the folder is renamed.",
				Computed:            true,
				PlanModifiers:       []planmodifier.String{folderURLUnlessRenamed{}},
			},
			"grafana_id": schema.Int64Attribute{
				MarkdownDescription: "Grafana's numeric id for the folder.",
				Computed:            true,
				PlanModifiers:       []planmodifier.Int64{int64planmodifier.UseStateForUnknown()},
			},
		},
	}
}

// folderURLUnlessRenamed keeps the known url in the plan while the title stays
// the same. Grafana builds it as /dashboards/f/<uid>/<slug of title>
// (dashboards.GetFolderURL), so a rename leaves it unknown until the apply
// reads the new one. It has no parent in it, so a move keeps it.
type folderURLUnlessRenamed struct{}

func (folderURLUnlessRenamed) Description(context.Context) string {
	return "Keeps the prior url unless the title changes."
}

func (m folderURLUnlessRenamed) MarkdownDescription(ctx context.Context) string {
	return m.Description(ctx)
}

func (folderURLUnlessRenamed) PlanModifyString(ctx context.Context, req planmodifier.StringRequest, resp *planmodifier.StringResponse) {
	if req.StateValue.IsNull() || !req.PlanValue.IsUnknown() || req.ConfigValue.IsUnknown() {
		return
	}
	var planTitle, stateTitle types.String
	resp.Diagnostics.Append(req.Plan.GetAttribute(ctx, path.Root("title"), &planTitle)...)
	resp.Diagnostics.Append(req.State.GetAttribute(ctx, path.Root("title"), &stateTitle)...)
	if resp.Diagnostics.HasError() || !planTitle.Equal(stateTitle) {
		return
	}
	resp.PlanValue = req.StateValue
}

func (r *FolderResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() {
		return
	}
	requirePlanAvailable(ctx, r.client, "kloudfuse_folder", req, resp)
}

func (r *FolderResource) Configure(ctx context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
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

func (r *FolderResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan FolderResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	// Pick the uid here when none is configured, so a create whose response
	// is lost can still be found (and adopted) by uid.
	uid := ""
	if !plan.UID.IsUnknown() && !plan.UID.IsNull() {
		uid = plan.UID.ValueString()
	}
	if uid == "" {
		uid = newFolderUID()
	} else {
		// A configured uid may already exist; that's an import, not a
		// create. Checking first means any folder found after an ambiguous
		// failure below was created by this call.
		if _, err := r.client.GetFolder(ctx, uid); err == nil {
			resp.Diagnostics.AddAttributeError(path.Root("uid"), "Folder already exists",
				fmt.Sprintf("A folder with uid %q already exists. To manage it with Terraform, import it: "+
					"terraform import <address> %s", uid, uid))
			return
		} else if !client.IsNotFound(err) {
			resp.Diagnostics.AddError("Failed to create folder", err.Error())
			return
		}
	}
	f, err := r.client.CreateFolder(ctx, uid, plan.Title.ValueString(), plan.ParentFolderUID.ValueString())
	if err != nil {
		// Adopt only when the response may have been lost (transport error
		// or 5xx); the uid didn't exist before this call (generated, or
		// checked above). Anything else is an error.
		if !ambiguousFailure(err) {
			resp.Diagnostics.AddError("Failed to create folder", folderError(err, plan.Title.ValueString()))
			return
		}
		existing, gerr := r.client.GetFolder(ctx, uid)
		if gerr != nil || existing.Title != plan.Title.ValueString() || existing.ParentUID != plan.ParentFolderUID.ValueString() {
			resp.Diagnostics.AddError("Failed to create folder", folderError(err, plan.Title.ValueString()))
			return
		}
		f = existing // created, but the response was lost
	}
	plan.fromAPI(f)
	plan.Managed = lockAfterCreate(ctx, r.client, client.ManagedTypeFolder, f.UID, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *FolderResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state FolderResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	uid := state.UID.ValueString()
	if uid == "" {
		uid = state.ID.ValueString()
	}
	f, err := r.client.GetFolder(ctx, uid)
	if err != nil {
		if client.IsNotFound(err) {
			resp.State.RemoveResource(ctx)
			return
		}
		resp.Diagnostics.AddError("Failed to read folder", err.Error())
		return
	}
	state.fromAPI(f)
	state.Managed = readLocked(ctx, r.client, client.ManagedTypeFolder, f.UID, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *FolderResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state FolderResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	uid := state.UID.ValueString()

	moving := !plan.ParentFolderUID.Equal(state.ParentFolderUID)
	renaming := !plan.Title.Equal(state.Title)
	newTitle, oldTitle := plan.Title.ValueString(), state.Title.ValueString()
	newParent := plan.ParentFolderUID.ValueString()
	move := func(title string) bool {
		if err := r.client.MoveFolder(ctx, uid, newParent); err != nil {
			resp.Diagnostics.AddError("Failed to move folder", folderError(err, title))
			return false
		}
		return true
	}
	rename := func() bool {
		if _, err := r.client.UpdateFolderTitle(ctx, uid, newTitle); err != nil {
			resp.Diagnostics.AddError("Failed to rename folder", folderError(err, newTitle))
			return false
		}
		return true
	}
	switch {
	case moving && renaming:
		// Titles are unique per parent, so the order matters: rename first
		// (it collides only if the old parent has the new title), and if
		// that collides, move first (which collides only if the new parent
		// has the old title).
		if _, err := r.client.UpdateFolderTitle(ctx, uid, newTitle); err != nil {
			if !client.IsConflict(err) {
				resp.Diagnostics.AddError("Failed to rename folder", err.Error())
				return
			}
			if !move(oldTitle) || !rename() {
				return
			}
		} else if !move(newTitle) {
			return
		}
	case moving:
		if !move(newTitle) {
			return
		}
	case renaming:
		if !rename() {
			return
		}
	}
	f, err := r.client.GetFolder(ctx, uid)
	if err != nil {
		resp.Diagnostics.AddError("Failed to read folder after update", err.Error())
		return
	}
	plan.fromAPI(f)
	plan.Managed = lockObject(ctx, r.client, client.ManagedTypeFolder, f.UID, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *FolderResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state FolderResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if err := r.client.DeleteFolder(ctx, state.UID.ValueString()); err != nil && !client.IsNotFound(err) {
		if client.IsConflict(err) {
			resp.Diagnostics.AddError("Folder still holds Kloudfuse objects",
				fmt.Sprintf("Folder %q (%s) contains Kloudfuse objects such as saved views, scheduled searches or SLO "+
					"alerts. Move or delete them, then destroy the folder.", state.Title.ValueString(), state.UID.ValueString()))
			return
		}
		resp.Diagnostics.AddError("Failed to delete folder", err.Error())
	}
}

func (r *FolderResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("uid"), req.ID)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), req.ID)...)
}

func (m *FolderResourceModel) fromAPI(f *client.Folder) {
	m.ID = types.StringValue(f.UID)
	m.UID = types.StringValue(f.UID)
	m.Title = types.StringValue(f.Title)
	m.ParentFolderUID = types.StringValue(f.ParentUID)
	m.URL = types.StringValue(f.URL)
	m.GrafanaID = types.Int64Value(f.ID)
}

// folderError explains the folder proxy's duplicate-title 409.
func folderError(err error, title string) string {
	if client.IsConflict(err) && strings.Contains(strings.ToLower(err.Error()), "title already exists") {
		return fmt.Sprintf("A folder titled %q already exists in that parent folder. Titles must be unique within a "+
			"parent: pick another title, or import the existing folder with: terraform import <address> <uid>", title)
	}
	return err.Error()
}

// noSlash rejects "/" (UMS routes on the decoded path, bugzilla#1855).
func noSlash() validator.String {
	return stringvalidator.RegexMatches(noSlashRE, `must not contain "/"`)
}

var noSlashRE = regexp.MustCompile(`^[^/]*$`)

// newFolderUID returns a random uid in Grafana's style (14 lowercase
// alphanumerics).
func newFolderUID() string {
	const letters = "abcdefghijklmnopqrstuvwxyz0123456789"
	b := make([]byte, 14)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	for i := range b {
		b[i] = letters[int(b[i])%len(letters)]
	}
	return string(b)
}

// ambiguousFailure reports whether a write may have succeeded although it
// returned an error: no HTTP response, or a 5xx.
func ambiguousFailure(err error) bool {
	var apiErr *client.APIError
	if errors.As(err, &apiErr) {
		return apiErr.StatusCode >= 500
	}
	return true
}
