package provider

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringdefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/alerts"
	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

var (
	_ resource.Resource                   = &SavedQueryResource{}
	_ resource.ResourceWithConfigure      = &SavedQueryResource{}
	_ resource.ResourceWithImportState    = &SavedQueryResource{}
	_ resource.ResourceWithModifyPlan     = &SavedQueryResource{}
	_ resource.ResourceWithValidateConfig = &SavedQueryResource{}
)

// NewSavedQueryResource returns the kloudfuse_saved_query resource.
func NewSavedQueryResource() resource.Resource { return &SavedQueryResource{} }

// SavedQueryResource manages a saved log query (a beffe workbook).
type SavedQueryResource struct {
	client *client.Client
}

// SavedQueryResourceModel is the resource's state.
type SavedQueryResourceModel struct {
	ID             types.String `tfsdk:"id"`
	Name           types.String `tfsdk:"name"`
	Folder         types.String `tfsdk:"folder"`
	Query          types.String `tfsdk:"query"`
	Mode           types.String `tfsdk:"mode"`
	View           types.String `tfsdk:"view"`
	AnalyticsLimit types.Int64  `tfsdk:"analytics_limit"`
	Managed        types.Bool   `tfsdk:"managed"`
}

func (r *SavedQueryResource) Metadata(ctx context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_saved_query"
}

func (r *SavedQueryResource) Schema(ctx context.Context, req resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "A saved log query, as the logs explorer saves it: a FuseQL query, the editor it opens " +
			"in, and the view it opens on. Saved queries are listed under *Logs > Saved queries*.",
		Attributes: map[string]schema.Attribute{
			"managed": managedAttribute(),
			"id": schema.StringAttribute{
				MarkdownDescription: "The saved query's id, and its import ID.",
				Computed:            true,
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"name": schema.StringAttribute{
				MarkdownDescription: "Display name. Names don't have to be unique.",
				Required:            true,
				Validators:          []validator.String{stringvalidator.LengthBetween(1, 128), stringvalidator.RegexMatches(nonBlankRE, "must not be blank")},
			},
			"folder": schema.StringAttribute{
				MarkdownDescription: "Uid of the folder the saved query is filed in, for example " +
					"`kloudfuse_folder.sre.uid`. Unset, it is outside any folder, visible to everyone. Needs folder " +
					"mapping and RBAC: where either is off, Kloudfuse ignores the folder, and the provider refuses it.",
				Optional:   true,
				Validators: []validator.String{stringvalidator.LengthAtLeast(1)},
			},
			"query": schema.StringAttribute{
				MarkdownDescription: "The FuseQL query, pipeline included, as the explorer's code editor shows it. " +
					"`timeslice auto` isn't allowed: the explorer replaces it with a bucket for the time range " +
					"before saving, so give the bucket, for example `timeslice 1m`. Leading and trailing " +
					"whitespace is ignored. The provider doesn't parse FuseQL: errors show when the query runs.",
				Required:      true,
				Validators:    []validator.String{stringvalidator.RegexMatches(nonBlankRE, "must not be blank")},
				PlanModifiers: []planmodifier.String{trimmedStringEqual{}},
			},
			"mode": schema.StringAttribute{
				MarkdownDescription: "Which editor the query opens in: `editor` (code, the default) or `builder`. " +
					"The builder opens a query it can show, and the code editor otherwise.",
				Optional:   true,
				Computed:   true,
				Default:    stringdefault.StaticString(savedQueryModeEditor),
				Validators: []validator.String{stringvalidator.OneOf(savedQueryModeEditor, savedQueryModeBuilder)},
			},
			"view": schema.StringAttribute{
				MarkdownDescription: "The view the query opens on: `logs` (the log list, the default), " +
					"`fingerprints`, or an analytics view: `table`, `timeseries`, `toplist`, `piechart` or `stat`. " +
					"Analytics views run the query as an aggregation and open in the code editor.",
				Optional:   true,
				Computed:   true,
				Default:    stringdefault.StaticString(savedQueryViewLogs),
				Validators: []validator.String{stringvalidator.OneOf(savedQueryViews...)},
			},
			"analytics_limit": schema.Int64Attribute{
				MarkdownDescription: "On an analytics view, how many series to show (the explorer's top N). " +
					"Unset, the explorer's default applies.",
				Optional:   true,
				Validators: []validator.Int64{int64validator.AtLeast(1)},
			},
		},
	}
}

func (r *SavedQueryResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var m SavedQueryResourceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &m)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if !m.Query.IsUnknown() && !m.Query.IsNull() && alerts.HasAutoRollup(m.Query.ValueString()) {
		resp.Diagnostics.AddAttributeError(path.Root("query"), "timeslice auto isn't allowed",
			"The explorer replaces `timeslice auto` with a bucket for its time range before saving a query; the logs "+
				"query service can't run it. Give the bucket, for example `timeslice 1m`.")
	}
	if m.View.IsUnknown() || m.Mode.IsUnknown() {
		return
	}
	view := m.View.ValueString()
	if m.View.IsNull() {
		view = savedQueryViewLogs
	}
	if savedQueryAnalyticsViews[view] && m.Mode.ValueString() == savedQueryModeBuilder {
		resp.Diagnostics.AddAttributeError(path.Root("mode"), "Analytics views open in the code editor",
			fmt.Sprintf("The %s view runs the query as an aggregation, which the explorer saves from its code "+
				"editor. Remove mode, or set it to \"editor\".", view))
	}
	if !m.AnalyticsLimit.IsNull() && !m.AnalyticsLimit.IsUnknown() && !savedQueryAnalyticsViews[view] {
		resp.Diagnostics.AddAttributeError(path.Root("analytics_limit"), "analytics_limit needs an analytics view",
			"analytics_limit applies to the table, timeseries, toplist, piechart and stat views.")
	}
}

func (r *SavedQueryResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() {
		return
	}
	requirePlanAvailable(ctx, r.client, "kloudfuse_saved_query", req, &resp.Diagnostics)
}

func (r *SavedQueryResource) Configure(ctx context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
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

// write is the create or edit body for m. current carries the row's other
// fields on an edit (the edit replaces the whole row).
func (m *SavedQueryResourceModel) write(current *client.SavedQuery) (client.SavedQueryWrite, error) {
	spec := m.spec()
	logsState, err := encodeLogsState(spec)
	if err != nil {
		return client.SavedQueryWrite{}, err
	}
	folder := m.Folder.ValueString()
	w := client.SavedQueryWrite{
		Name:       m.Name.ValueString(),
		LogsState:  logsState,
		IsFreeText: spec.Mode == savedQueryModeEditor,
		FolderUID:  &folder,
	}
	if current != nil {
		w.ID = current.ID
		w.FolderName = current.FolderName
		w.SubfolderName = current.SubfolderName
	} else if folder == "" {
		w.FolderUID = nil
	}
	return w, nil
}

func (m *SavedQueryResourceModel) spec() savedQuerySpec {
	return savedQuerySpec{
		Query:          m.Query.ValueString(),
		Mode:           m.Mode.ValueString(),
		View:           m.View.ValueString(),
		AnalyticsLimit: m.AnalyticsLimit.ValueInt64(),
	}
}

func (r *SavedQueryResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan SavedQueryResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	body, err := plan.write(nil)
	if err != nil {
		resp.Diagnostics.AddError("Failed to create saved query", err.Error())
		return
	}
	created, err := r.client.CreateSavedQuery(ctx, body)
	if err != nil {
		resp.Diagnostics.AddError("Failed to create saved query", err.Error())
		return
	}
	if created.ID == "" {
		resp.Diagnostics.AddError("Failed to create saved query", "The server didn't return the new saved query's id.")
		return
	}
	plan.ID = types.StringValue(created.ID)
	if msg := r.folderIgnored(ctx, created.ID, plan.Folder); msg != "" {
		err := r.client.DeleteSavedQuery(ctx, created.ID)
		if err == nil || client.IsNotFound(err) {
			resp.Diagnostics.AddAttributeError(path.Root("folder"), "Saved query folder not supported",
				msg+" The saved query it created was deleted.")
			return
		}
		// Saved as it is (at the root, unlocked) rather than left untracked:
		// with the error Terraform keeps it tainted, and the next apply
		// replaces it.
		resp.Diagnostics.AddAttributeError(path.Root("folder"), "Saved query folder not supported",
			msg+fmt.Sprintf(" Deleting the saved query it created (%s) failed too (%s), so it's saved in state as it is, "+
				"and the next apply replaces it.", created.ID, err))
		plan.Folder = types.StringNull()
		plan.Managed = types.BoolValue(false)
		resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
		return
	}
	plan.Managed = lockAfterCreate(ctx, r.client, client.ManagedTypeSavedQuery, created.ID, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *SavedQueryResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state SavedQueryResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	q, err := r.client.GetSavedQuery(ctx, state.ID.ValueString())
	if client.IsNotFound(err) {
		// beffe answers 404 too for a workbook in a folder the caller can no
		// longer see. A marked one can't have been deleted outside Terraform
		// (beffe refuses that, and an admin's detach removes the marker), so
		// it's still there: keep it rather than create a duplicate.
		marked, merr := r.client.IsManagedObject(ctx, client.ManagedTypeSavedQuery, state.ID.ValueString())
		if merr != nil {
			resp.Diagnostics.AddError("Failed to read saved query",
				fmt.Sprintf("Saved query %s wasn't found, and its Managed by Terraform marker couldn't be checked: %s", state.ID.ValueString(), merr))
			return
		}
		if marked {
			resp.Diagnostics.AddError("Saved query not visible",
				fmt.Sprintf("Saved query %s wasn't found, but it is still marked Managed by Terraform, so it wasn't deleted: "+
					"most likely its folder is no longer visible to this token. Restore the token's access to the folder; "+
					"if the saved query is really gone, remove it with terraform state rm.", state.ID.ValueString()))
			return
		}
		resp.State.RemoveResource(ctx)
		return
	}
	if err != nil {
		resp.Diagnostics.AddError("Failed to read saved query", err.Error())
		return
	}
	spec, err := decodeLogsState(q.LogsState, q.IsFreeText)
	if err != nil {
		resp.Diagnostics.AddError("Unsupported saved query",
			fmt.Sprintf("Saved query %q (%s) can't be managed with Terraform: %s.", q.Name, q.ID, err))
		return
	}
	state.ID = types.StringValue(q.ID)
	state.Name = types.StringValue(q.Name)
	if q.FolderUID != nil && *q.FolderUID != "" {
		state.Folder = types.StringValue(*q.FolderUID)
	} else {
		state.Folder = types.StringNull()
	}
	if strings.TrimSpace(state.Query.ValueString()) != spec.Query {
		state.Query = types.StringValue(spec.Query)
	}
	state.Mode = types.StringValue(spec.Mode)
	state.View = types.StringValue(spec.View)
	if spec.AnalyticsLimit > 0 {
		state.AnalyticsLimit = types.Int64Value(spec.AnalyticsLimit)
	} else {
		state.AnalyticsLimit = types.Int64Null()
	}
	state.Managed = readLocked(ctx, r.client, client.ManagedTypeSavedQuery, q.ID, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *SavedQueryResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state SavedQueryResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	id := state.ID.ValueString()
	current, err := r.client.GetSavedQuery(ctx, id)
	if err != nil {
		if client.IsNotFound(err) {
			err = fmt.Errorf("saved query %s no longer exists", id)
		}
		resp.Diagnostics.AddError("Failed to update saved query", err.Error())
		return
	}
	body, err := plan.write(current)
	if err != nil {
		resp.Diagnostics.AddError("Failed to update saved query", err.Error())
		return
	}
	if err := r.client.UpdateSavedQuery(ctx, body); err != nil {
		resp.Diagnostics.AddError("Failed to update saved query", err.Error())
		return
	}
	if !plan.Folder.Equal(state.Folder) {
		if msg := r.folderIgnored(ctx, id, plan.Folder); msg != "" {
			resp.Diagnostics.AddAttributeError(path.Root("folder"), "Saved query folder not supported", msg)
			return
		}
	}
	plan.ID = state.ID
	plan.Managed = lockObject(ctx, r.client, client.ManagedTypeSavedQuery, id, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

// folderIgnored reads back the saved query id after a write that set folder,
// and explains why when it isn't in that folder (beffe ignores folderUid with
// folder mapping or RBAC off), or returns "". There's no capability to check
// first, so the write tells.
func (r *SavedQueryResource) folderIgnored(ctx context.Context, id string, folder types.String) string {
	if folder.IsNull() || folder.IsUnknown() || folder.ValueString() == "" {
		return ""
	}
	q, err := r.client.GetSavedQuery(ctx, id)
	if err != nil || q.FolderUID != nil && *q.FolderUID != "" {
		return "" // filed, or not known: the next refresh shows where
	}
	return fmt.Sprintf("Kloudfuse didn't file the saved query in folder %q: folder mapping or RBAC is off on this install, "+
		"and it ignores folder. Remove folder from the configuration.", folder.ValueString())
}

func (r *SavedQueryResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state SavedQueryResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	id := state.ID.ValueString()
	if err := r.client.DeleteSavedQuery(ctx, id); err != nil && !client.IsNotFound(err) {
		resp.Diagnostics.AddError("Failed to delete saved query", err.Error())
		return
	}
	// The marker outlives the workbook otherwise. Nothing reads a deleted
	// workbook's marker, so failing to remove it is only a warning.
	if err := r.client.DetachManagedObject(ctx, client.ManagedTypeSavedQuery, id); err != nil {
		resp.Diagnostics.AddWarning("Failed to remove the saved query's Managed by Terraform marker",
			fmt.Sprintf("Saved query %s was deleted, but its marker in user-mgmt-service wasn't removed: %s", id, err))
	}
}

// ImportState takes the saved query's id.
func (r *SavedQueryResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	if !validNameID(req.ID) || strings.TrimSpace(req.ID) != req.ID {
		resp.Diagnostics.AddError("Invalid import ID", "Expected a saved query id, without \"/\" or surrounding whitespace, got "+
			fmt.Sprintf("%q.", req.ID))
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), req.ID)...)
}

// nonBlankRE matches a string with something other than whitespace.
var nonBlankRE = regexp.MustCompile(`\S`)

// trimmedStringEqual keeps the state value when the configured one differs
// only in leading and trailing whitespace (heredocs add a newline), since
// that is trimmed when written.
type trimmedStringEqual struct{}

func (trimmedStringEqual) Description(context.Context) string {
	return "Ignores leading and trailing whitespace."
}

func (m trimmedStringEqual) MarkdownDescription(ctx context.Context) string {
	return m.Description(ctx)
}

func (trimmedStringEqual) PlanModifyString(_ context.Context, req planmodifier.StringRequest, resp *planmodifier.StringResponse) {
	if req.StateValue.IsNull() || req.PlanValue.IsUnknown() || req.PlanValue.IsNull() {
		return
	}
	if strings.TrimSpace(req.StateValue.ValueString()) == strings.TrimSpace(req.PlanValue.ValueString()) {
		resp.PlanValue = req.StateValue
	}
}
