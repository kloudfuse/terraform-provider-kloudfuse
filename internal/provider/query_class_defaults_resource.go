package provider

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

var (
	_ resource.Resource                   = &QueryClassDefaultsResource{}
	_ resource.ResourceWithModifyPlan     = &QueryClassDefaultsResource{}
	_ resource.ResourceWithConfigure      = &QueryClassDefaultsResource{}
	_ resource.ResourceWithImportState    = &QueryClassDefaultsResource{}
	_ resource.ResourceWithValidateConfig = &QueryClassDefaultsResource{}
)

const classDefaultsID = "class-defaults"

var defaultClasses = []string{client.QueryClassInteractive, client.QueryClassMachine, client.QueryClassScheduled}

// NewQueryClassDefaultsResource returns the kloudfuse_query_class_defaults
// resource.
func NewQueryClassDefaultsResource() resource.Resource {
	return &QueryClassDefaultsResource{}
}

// QueryClassDefaultsResource manages the cluster-wide query priority and
// timeout defaults. There is one per install.
type QueryClassDefaultsResource struct {
	client *client.Client
}

// QueryClassDefaultsResourceModel is the resource's state.
type QueryClassDefaultsResourceModel struct {
	ID      types.String `tfsdk:"id"`
	Slots   types.Set    `tfsdk:"slots"`
	Managed types.Bool   `tfsdk:"managed"`
}

func (r *QueryClassDefaultsResource) Metadata(ctx context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_query_class_defaults"
}

func (r *QueryClassDefaultsResource) Schema(ctx context.Context, req resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "The cluster-wide query priority and timeout defaults: the floor of the resolution chain, " +
			"used when no user, team or service account row applies. There is one per install, so declare this resource " +
			"once. It owns all rows: rows not listed are removed, except the `*` row of each class, which can't be removed " +
			"and so must be listed for `interactive`, `machine` and `scheduled`. While Terraform manages them, the " +
			"defaults are locked: the Global Query Priorities page can't change them. Destroying the resource stops " +
			"managing the defaults, removes the lock and leaves the current values in place. Creating it fails if " +
			"they're already locked, that is, managed by another configuration, workspace or provider alias, or if " +
			"the defaults were changed since install, in the UI or by another configuration (unless they already " +
			"match the configuration); import them instead. Kloudfuse upgrades that retune the shipped defaults " +
			"don't count as a change.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				MarkdownDescription: "Always `" + classDefaultsID + "`.",
				Computed:            true,
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"slots": querySlotsAttribute("Rows by class and stream. Both `priority` and `timeout_ms` are required.",
				defaultClasses, true),
			"managed": managedAttribute(),
		},
	}
}

func (r *QueryClassDefaultsResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var data QueryClassDefaultsResourceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &data)...)
	if resp.Diagnostics.HasError() || data.Slots.IsUnknown() {
		return
	}
	if k, dup := duplicateSlot(ctx, data.Slots, &resp.Diagnostics); dup {
		resp.Diagnostics.AddAttributeError(path.Root("slots"), "Duplicate slot",
			fmt.Sprintf("Class and stream %s are listed more than once.", k))
		return
	}
	var models []QuerySlotModel
	resp.Diagnostics.Append(data.Slots.ElementsAs(ctx, &models, false)...)
	hasWildcard := map[string]bool{}
	for _, m := range models {
		if m.Class.IsUnknown() || m.Stream.IsUnknown() {
			return
		}
		if m.Stream.ValueString() == client.QueryStreamAll {
			hasWildcard[m.Class.ValueString()] = true
		}
	}
	var missing []string
	for _, c := range defaultClasses {
		if !hasWildcard[c] {
			missing = append(missing, c)
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		resp.Diagnostics.AddAttributeError(path.Root("slots"), "Missing \"*\" rows",
			fmt.Sprintf("Each class needs a stream = \"*\" row, which the server never removes; missing for: %s.",
				strings.Join(missing, ", ")))
	}
}

// ModifyPlan refuses to plan the resource if the install reports it as
// unavailable. Destroy plans are always allowed.
func (r *QueryClassDefaultsResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() {
		return
	}
	requirePlanAvailable(ctx, r.client, "kloudfuse_query_class_defaults", req, resp)
}

func (r *QueryClassDefaultsResource) Configure(ctx context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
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

func (r *QueryClassDefaultsResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan QueryClassDefaultsResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	plan.ID = types.StringValue(classDefaultsID)
	// A marker already on the defaults means another configuration (or
	// workspace, or provider alias) manages them.
	if refuseIfLocked(ctx, r.client, client.ManagedTypeQueryClassDefaults, client.QueryClassDefaultsMarkerName,
		"query class defaults", classDefaultsID, &resp.Diagnostics) {
		return
	}
	// Not locked until lockAfterCreate: the state saved before that has
	// managed false, not unknown.
	plan.Managed = types.BoolValue(false)
	saved := func() bool {
		resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
		return !resp.Diagnostics.HasError()
	}
	r.apply(ctx, &plan, true, saved, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	plan.Managed = lockAfterCreate(ctx, r.client, client.ManagedTypeQueryClassDefaults, client.QueryClassDefaultsMarkerName, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *QueryClassDefaultsResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state QueryClassDefaultsResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	have, err := r.client.GetClassDefaults(ctx)
	if err != nil {
		resp.Diagnostics.AddError("Failed to read class defaults", err.Error())
		return
	}
	state.ID = types.StringValue(classDefaultsID)
	state.Slots = slotsToSet(slotsFromAPI(have), &resp.Diagnostics)
	state.Managed = readLocked(ctx, r.client, client.ManagedTypeQueryClassDefaults, client.QueryClassDefaultsMarkerName, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *QueryClassDefaultsResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan QueryClassDefaultsResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	saved := func() bool {
		resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
		return !resp.Diagnostics.HasError()
	}
	r.apply(ctx, &plan, false, saved, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	plan.Managed = lockObject(ctx, r.client, client.ManagedTypeQueryClassDefaults, client.QueryClassDefaultsMarkerName, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

// Delete stops managing the defaults: they always exist, so only the lock
// is removed.
func (r *QueryClassDefaultsResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	if err := r.client.DetachManagedObject(ctx, client.ManagedTypeQueryClassDefaults, client.QueryClassDefaultsMarkerName); err != nil {
		// An error keeps the resource in state so the next destroy retries.
		resp.Diagnostics.AddError("Failed to remove the class defaults' Managed by Terraform marker",
			fmt.Sprintf("The class defaults' marker in user-mgmt-service couldn't be removed, so the Global Query "+
				"Priorities page still can't change them. Run destroy again to retry: %s",
				markerErrorDetail(client.ManagedTypeQueryClassDefaults, err)))
	}
}

func (r *QueryClassDefaultsResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	if req.ID != classDefaultsID {
		resp.Diagnostics.AddError("Invalid import ID", fmt.Sprintf("Import with the ID %q.", classDefaultsID))
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), classDefaultsID)...)
}

// classDefaultsCustomized reports whether anyone has written the class
// defaults through the API (the UI, another configuration) since install.
// UMS records the writer of every API write in updated_by, while the rows
// its migrations seed or retune have none, and only the "*" rows are seeded.
// Unlike comparing against the shipped values, this keeps working when a
// later release retunes them.
func classDefaultsCustomized(have client.QuerySlots) bool {
	for _, streams := range have {
		for stream, slot := range streams {
			if stream != client.QueryStreamAll || slot.UpdatedBy != "" {
				return true
			}
		}
	}
	return false
}

func sameSlots(a, b map[slotKey]slotValue) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if w, ok := b[k]; !ok || w != v {
			return false
		}
	}
	return true
}

// apply makes the class defaults exactly the planned slots. "*" rows can't
// be deleted; they are always in config (see ValidateConfig) and are
// rewritten in place when they change.
//
// The defaults always exist, so create can't refuse existing rows the way
// other resources do. It refuses defaults someone has written since install
// (in the UI, or with another configuration) instead of silently
// overwriting them, unless they already match the plan.
func (r *QueryClassDefaultsResource) apply(ctx context.Context, plan *QueryClassDefaultsResourceModel, create bool, saved func() bool, diags *diag.Diagnostics) {
	have, err := r.client.GetClassDefaults(ctx)
	if err != nil {
		diags.AddError("Failed to read class defaults", err.Error())
		return
	}
	want := slotsFromSet(ctx, plan.Slots, diags)
	if diags.HasError() {
		return
	}
	if create && classDefaultsCustomized(have) && !sameSlots(slotsFromAPI(have), want) {
		diags.AddError("Class defaults already customized",
			fmt.Sprintf("The query class defaults were changed since install (in the UI, or with another configuration), and creating this "+
				"resource would overwrite them. To manage them, import them with: terraform import <address> %q. "+
				"If a failed apply of this resource left it tainted, run terraform untaint <address> instead.", classDefaultsID))
		return
	}
	wildcard := func(k slotKey) bool { return k.stream == client.QueryStreamAll }
	deletes, writes := slotUpdates(want, slotsFromAPI(have), wildcard)
	// Save the planned state before the first write: a PUT can take effect
	// and still return an error (lost response), or the delete PUT can
	// succeed and the write PUT fail. Either way the resource is then tracked
	// (tainted) and the next apply reconciles, instead of orphaning rows.
	if (len(deletes) > 0 || len(writes) > 0) && !saved() {
		return
	}
	for _, u := range []client.QuerySlotsUpdate{deletes, writes} {
		if len(u) == 0 {
			continue
		}
		if err := r.client.UpdateClassDefaults(ctx, u); err != nil {
			diags.AddError("Failed to update class defaults", err.Error())
			return
		}
	}
	got, err := r.client.GetClassDefaults(ctx)
	if err != nil {
		diags.AddError("Failed to read class defaults after update", err.Error())
		return
	}
	plan.Slots = slotsToSet(slotsFromAPI(got), diags)
}
