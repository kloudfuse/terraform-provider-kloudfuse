package provider

import (
	"context"
	"fmt"
	"time"

	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

var (
	_ resource.Resource                = &ScheduledViewResource{}
	_ resource.ResourceWithConfigure   = &ScheduledViewResource{}
	_ resource.ResourceWithImportState = &ScheduledViewResource{}
	_ resource.ResourceWithModifyPlan  = &ScheduledViewResource{}
)

// NewScheduledViewResource returns the kloudfuse_scheduled_view resource.
func NewScheduledViewResource() resource.Resource { return &ScheduledViewResource{} }

// ScheduledViewResource manages a scheduled view in logs-query-service.
type ScheduledViewResource struct {
	client *client.Client
}

// ScheduledViewResourceModel is the resource's state.
type ScheduledViewResourceModel struct {
	ID        types.String `tfsdk:"id"`
	ViewName  types.String `tfsdk:"view_name"`
	Query     types.String `tfsdk:"query"`
	Folder    types.String `tfsdk:"folder"`
	StartTime types.String `tfsdk:"start_time"`
	Enabled   types.Bool   `tfsdk:"enabled"`
	CreatedAt types.String `tfsdk:"created_at"`
	Managed   types.Bool   `tfsdk:"managed"`
}

func (r *ScheduledViewResource) Metadata(ctx context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_scheduled_view"
}

func (r *ScheduledViewResource) Schema(ctx context.Context, req resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "A scheduled view, as Logs > Scheduled Views creates it: Kloudfuse evaluates a FuseQL " +
			"aggregation continuously, from `start_time` on, and stores the result as a view that queries can read " +
			"much faster than the raw logs (`view=<view_name>`). A view's query can't be edited: changing " +
			"`view_name`, `query` or `start_time` replaces the view, which evaluates again from `start_time`.\n\n" +
			"Destroying a view deletes only its definition. The results it already stored stay in Kloudfuse's " +
			"views table until that table's retention removes them, but can't be queried once the view is gone. A " +
			"replacement that keeps `view_name` (a new `query` or `start_time`) creates a view of the same name, and " +
			"queries of a view read the stored rows by name: rows the old query stored show alongside the new " +
			"view's for the time they cover. Give the view a new `view_name` along with a new query to keep the " +
			"two apart. To guard a view whose results take long to rebuild against an accidental destroy or " +
			"replacement, add `lifecycle { prevent_destroy = true }`.",
		Attributes: map[string]schema.Attribute{
			"managed": managedAttribute(),
			"id": schema.StringAttribute{
				MarkdownDescription: "The view name, and the import ID.",
				Computed:            true,
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"view_name": schema.StringAttribute{
				MarkdownDescription: "Name of the view, unique among scheduled views: a letter, then letters, digits, " +
					"`$` and `_`. Changing it replaces the view.",
				Required:      true,
				Validators:    []validator.String{stringvalidator.RegexMatches(scheduledNameRE, scheduledNameRule)},
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"query": schema.StringAttribute{
				MarkdownDescription: "The FuseQL query the view stores: a pipeline with an aggregation, for example " +
					"`source=\"nginx\" | timeslice 1m | count by (_timeslice, status)`. It can't read another view or " +
					"use a subquery. Kloudfuse dry-runs it on create, so a query that can't run is refused then. " +
					"Changing it replaces the view.",
				Required:      true,
				Validators:    []validator.String{scheduledNotBlank{what: "a FuseQL query"}},
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"folder": schema.StringAttribute{
				MarkdownDescription: "Uid of the folder the view is filed in, for example `kloudfuse_folder.logs.uid`. " +
					"`\"\"` is the root (General) folder, as in the UI. Changing it moves the view.",
				Required:   true,
				Validators: []validator.String{logsFolderUID{}},
			},
			"start_time": schema.StringAttribute{
				MarkdownDescription: "Time the view starts processing logs from, in RFC 3339 (for example " +
					"`2026-01-01T00:00:00Z`); an earlier time makes the view catch up on older logs first. " +
					"Defaults to the creation time, which is then read back into it. Changing it replaces the view.",
				Optional:   true,
				Computed:   true,
				Validators: []validator.String{scheduledViewStartTime{}},
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
					scheduledViewSameStart{},
					stringplanmodifier.RequiresReplace(),
				},
			},
			"enabled": schema.BoolAttribute{
				MarkdownDescription: "Whether the view is evaluated. `false` pauses it, as Pause in the UI does: it " +
					"keeps its results. A view stopped in the UI reads as `false` too, and `true` resumes it. Defaults to `true`.",
				Optional: true,
				Computed: true,
				Default:  booldefault.StaticBool(true),
			},
			"created_at": schema.StringAttribute{
				MarkdownDescription: "When the view was created (RFC 3339).",
				Computed:            true,
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
		},
	}
}

// scheduledViewStartTime checks start_time is RFC 3339.
type scheduledViewStartTime struct{}

func (scheduledViewStartTime) Description(context.Context) string {
	return "must be an RFC 3339 time such as 2026-01-01T00:00:00Z"
}

func (v scheduledViewStartTime) MarkdownDescription(ctx context.Context) string {
	return v.Description(ctx)
}

func (scheduledViewStartTime) ValidateString(_ context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	if _, err := time.Parse(time.RFC3339, req.ConfigValue.ValueString()); err != nil {
		resp.Diagnostics.AddAttributeError(req.Path, "Invalid start_time",
			fmt.Sprintf("%q isn't an RFC 3339 time such as 2026-01-01T00:00:00Z: %s", req.ConfigValue.ValueString(), err))
	}
}

// scheduledViewSameStart plans the state's start_time when the
// configuration writes the same instant differently (another offset, say),
// so that isn't a replacement.
type scheduledViewSameStart struct{}

func (scheduledViewSameStart) Description(context.Context) string {
	return "Keeps start_time when the configuration names the same instant."
}

func (m scheduledViewSameStart) MarkdownDescription(ctx context.Context) string {
	return m.Description(ctx)
}

func (scheduledViewSameStart) PlanModifyString(_ context.Context, req planmodifier.StringRequest, resp *planmodifier.StringResponse) {
	if req.StateValue.IsNull() || req.StateValue.IsUnknown() || req.PlanValue.IsNull() || req.PlanValue.IsUnknown() {
		return
	}
	if t, err := time.Parse(time.RFC3339, req.StateValue.ValueString()); err == nil && sameInstant(req.PlanValue, t) {
		resp.PlanValue = req.StateValue
	}
}

func (r *ScheduledViewResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() {
		return
	}
	requireAvailable(ctx, r.client, "kloudfuse_scheduled_view", kindResource, &resp.Diagnostics)
}

func (r *ScheduledViewResource) Configure(ctx context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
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

// sameInstant reports whether current is a known RFC 3339 time equal to t
// (to the microsecond, the server's precision).
func sameInstant(current types.String, t time.Time) bool {
	if current.IsNull() || current.IsUnknown() {
		return false
	}
	c, err := time.Parse(time.RFC3339, current.ValueString())
	return err == nil && c.Truncate(time.Microsecond).Equal(t.Truncate(time.Microsecond))
}

// applyStartTime sets start_time from the server's, keeping m's when it is
// the same instant written differently (another offset, say).
func (m *ScheduledViewResourceModel) applyStartTime(t *time.Time) {
	switch {
	case t == nil:
		if m.StartTime.IsUnknown() {
			m.StartTime = types.StringNull()
		}
	case !sameInstant(m.StartTime, *t):
		m.StartTime = types.StringValue(t.UTC().Format(time.RFC3339Nano))
	}
}

// applyScheduledView copies a read scheduled view into m.
func (m *ScheduledViewResourceModel) applyScheduledView(v *client.ScheduledView) {
	m.ID = types.StringValue(v.Name)
	m.ViewName = types.StringValue(v.Name)
	m.Query = types.StringValue(v.FuseQlQuery)
	m.Folder = types.StringValue(v.Folder())
	m.applyStartTime(v.StartTime)
	m.Enabled = types.BoolValue(v.Active)
	m.CreatedAt = types.StringValue(v.Created.UTC().Format(time.RFC3339))
}

func (r *ScheduledViewResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan ScheduledViewResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	name := plan.ViewName.ValueString()
	var start *time.Time
	if !plan.StartTime.IsNull() && !plan.StartTime.IsUnknown() {
		t, err := time.Parse(time.RFC3339, plan.StartTime.ValueString())
		if err != nil {
			resp.Diagnostics.AddAttributeError(path.Root("start_time"), "Invalid start_time", err.Error())
			return
		}
		start = &t
	}
	if err := r.client.CreateScheduledView(ctx, name, plan.Query.ValueString(), plan.Folder.ValueString(), start); err != nil {
		resp.Diagnostics.AddError("Failed to create scheduled view", scheduledWriteError(err))
		return
	}
	plan.ID = types.StringValue(name)
	plan.Managed = lockAfterCreate(ctx, r.client, client.ManagedTypeScheduledView, name, &resp.Diagnostics)
	// The follow-ups are warnings, as lockAfterCreate's: an error would
	// taint the view just created, and the next apply would replace it
	// (and its results) instead of retrying them in place.
	if !plan.Enabled.ValueBool() {
		if err := r.client.SetScheduledViewEnabled(ctx, name, false); err != nil {
			resp.Diagnostics.AddWarning("Failed to pause the scheduled view",
				fmt.Sprintf("Scheduled view %q was created, but couldn't be paused, so it is evaluated. The next "+
					"apply retries. Error: %s", name, scheduledWriteError(err)))
			plan.Enabled = types.BoolValue(true)
		}
	}
	// createScheduledView answers only true: read back what the server set.
	v, err := r.client.GetScheduledView(ctx, name)
	switch {
	case err != nil || v == nil:
		detail := "it wasn't found"
		if err != nil {
			detail = err.Error()
		}
		resp.Diagnostics.AddWarning("Couldn't read the new scheduled view",
			fmt.Sprintf("Scheduled view %q was created, but reading it back failed: %s. Its start_time and "+
				"created_at are read on the next refresh.", name, detail))
		plan.applyStartTime(nil)
		plan.CreatedAt = types.StringNull()
	default:
		// A configured start_time is kept as written; the next refresh
		// compares it with the server's.
		if plan.StartTime.IsUnknown() {
			plan.applyStartTime(v.StartTime)
		}
		plan.CreatedAt = types.StringValue(v.Created.UTC().Format(time.RFC3339))
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *ScheduledViewResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state ScheduledViewResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	v, err := r.client.GetScheduledView(ctx, state.ID.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Failed to read scheduled view", err.Error())
		return
	}
	if v == nil || v.Name == "" {
		if goneFromState(ctx, r.client, client.ManagedTypeScheduledView, state.ID.ValueString(), "scheduled view",
			"logs-query-service answers the same for a scheduled view the token can't see (its folder's "+
				"permissions).", &resp.Diagnostics) {
			resp.State.RemoveResource(ctx)
		}
		return
	}
	state.applyScheduledView(v)
	state.Managed = readLocked(ctx, r.client, client.ManagedTypeScheduledView, v.Name, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *ScheduledViewResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state ScheduledViewResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	name := state.ID.ValueString()
	plan.ID = state.ID
	if folder := plan.Folder.ValueString(); folder != state.Folder.ValueString() {
		if err := r.client.MoveScheduledView(ctx, name, folder); err != nil {
			resp.Diagnostics.AddError("Failed to move scheduled view", scheduledWriteError(err))
			return
		}
		// Releases before logs-query-service#1041 answer true without
		// keeping the folder when folder mapping is off: check it took.
		v, err := r.client.GetScheduledView(ctx, name)
		switch {
		case err != nil:
			resp.Diagnostics.AddError("Failed to read scheduled view", err.Error())
			return
		case v == nil:
			resp.Diagnostics.AddError("Scheduled view not found", fmt.Sprintf("Scheduled view %q was deleted while it was being moved.", name))
			return
		case v.Folder() != folder:
			resp.Diagnostics.AddError("Scheduled view not moved",
				fmt.Sprintf("logs-query-service accepted the move of scheduled view %q to folder %q, but the view is "+
					"still in folder %q. This logs-query-service release may not keep a view's folder without folder mapping; upgrade Kloudfuse.",
					name, folder, v.Folder()))
			plan.Folder = types.StringValue(v.Folder())
		}
	}
	if want := plan.Enabled.ValueBool(); want != state.Enabled.ValueBool() {
		if err := r.client.SetScheduledViewEnabled(ctx, name, want); err != nil {
			action := "resume"
			if !want {
				action = "pause"
			}
			resp.Diagnostics.AddError("Failed to "+action+" scheduled view", scheduledWriteError(err))
			plan.Enabled = state.Enabled
		}
	}
	plan.Managed = lockObject(ctx, r.client, client.ManagedTypeScheduledView, name, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *ScheduledViewResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state ScheduledViewResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	name := state.ID.ValueString()
	if err := r.client.DeleteScheduledView(ctx, name); err != nil {
		resp.Diagnostics.AddError("Failed to delete scheduled view", scheduledWriteError(err))
		return
	}
	if err := r.client.DetachManagedObject(ctx, client.ManagedTypeScheduledView, name); err != nil {
		resp.Diagnostics.AddWarning("Failed to remove the scheduled view's Managed by Terraform marker",
			fmt.Sprintf("Scheduled view %s was deleted, but its marker in user-mgmt-service wasn't removed: %s", name, err))
	}
}

// ImportState takes the view name.
func (r *ScheduledViewResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	if !scheduledNameRE.MatchString(req.ID) {
		resp.Diagnostics.AddError("Invalid import ID",
			fmt.Sprintf("Expected a scheduled view's name (a letter, then letters, digits, $ and _), got %q.", req.ID))
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), req.ID)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("view_name"), req.ID)...)
}
