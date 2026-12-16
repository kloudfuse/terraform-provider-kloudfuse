package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64default"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringdefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

var (
	_ resource.Resource                   = &TieredStoragePolicyResource{}
	_ resource.ResourceWithConfigure      = &TieredStoragePolicyResource{}
	_ resource.ResourceWithImportState    = &TieredStoragePolicyResource{}
	_ resource.ResourceWithModifyPlan     = &TieredStoragePolicyResource{}
	_ resource.ResourceWithValidateConfig = &TieredStoragePolicyResource{}
)

// Defaults of a stream without a stored policy (config-mgmt-service
// migration 020's column defaults).
const (
	tieredStorageDefaultMinAge   = "7d"
	tieredStorageDefaultMaxTasks = 4
	tieredStorageModeLocal       = "LOCAL"
	// tieredStorageUpdatedAtKey is the private state key of the stored
	// policy's updatedAt, sent back as expectedUpdatedAt ("" for a stream
	// without a stored policy, which sends expectNew instead).
	tieredStorageUpdatedAtKey = "updated_at"
)

// NewTieredStoragePolicyResource returns the kloudfuse_tiered_storage_policy resource.
func NewTieredStoragePolicyResource() resource.Resource { return &TieredStoragePolicyResource{} }

// TieredStoragePolicyResource manages one stream's object store policy in
// config-mgmt-service: which tier the stream's segments in an age window
// move to, and whether its queries read the object store copy.
type TieredStoragePolicyResource struct {
	client *client.Client
}

// TieredStoragePolicyResourceModel is the resource's state.
type TieredStoragePolicyResourceModel struct {
	ID                  types.String `tfsdk:"id"`
	Stream              types.String `tfsdk:"stream"`
	TargetMode          types.String `tfsdk:"target_mode"`
	MinAge              PeriodValue  `tfsdk:"min_age"`
	MaxAge              PeriodValue  `tfsdk:"max_age"`
	MaxTasks            types.Int64  `tfsdk:"max_tasks"`
	Paused              types.Bool   `tfsdk:"paused"`
	QueryUseObjectStore types.Bool   `tfsdk:"query_use_object_store"`
	Enabled             types.Bool   `tfsdk:"enabled"`
	Managed             types.Bool   `tfsdk:"managed"`
}

func (r *TieredStoragePolicyResource) Metadata(ctx context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_tiered_storage_policy"
}

func (r *TieredStoragePolicyResource) Schema(ctx context.Context, req resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "A stream's Tiered Storage policy: which tier the stream's segments move to once they're in " +
			"an age window, and whether its queries read the object store copy. This is a stream's card on the Tiered " +
			"Storage page. Every stream has a policy (the defaults until one is saved), so declare one resource per " +
			"stream you manage; changing `stream` replaces it. While Terraform manages a stream's policy it's locked: " +
			"the Tiered Storage page can't change it. Destroying the resource stops managing the policy, removes the " +
			"lock and leaves the policy as it is; nothing moves back. Creating it fails if the stream already has a " +
			"saved policy that differs from the configuration, or if another configuration manages it; import it " +
			"instead. Object store must be on for the stream (`global.<stream>.objectstore.enabled` in the Helm " +
			"chart): on a stream where it's off, only a policy that starts no work (no `target_mode`, or " +
			"`paused = true`) can be saved.",
		Attributes: map[string]schema.Attribute{
			"managed": managedAttribute(),
			"id": schema.StringAttribute{
				MarkdownDescription: "The stream, and the import ID.",
				Computed:            true,
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"stream": schema.StringAttribute{
				MarkdownDescription: "The stream: `LOGS`, `LOGS_VIEWS`, `METRICS`, `TRACES`, `EVENTS`, `RUM` or `AGENTIC`. " +
					"Changing it replaces the resource.",
				Required:      true,
				Validators:    []validator.String{stringvalidator.OneOf(client.ObjectStoreStreams...)},
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"target_mode": schema.StringAttribute{
				MarkdownDescription: "Where segments in the age window go: `LOCAL` (server disk only; \"Server disk\" " +
					"on the Tiered Storage page), `BOTH` (server disk and the object store) or `OBJECTSTORE` (the object " +
					"store only; servers read it through their cache). Unset: nothing moves. Segments outside the window " +
					"stay where they are.",
				Optional:   true,
				Validators: []validator.String{stringvalidator.OneOf(client.ObjectStoreModes...)},
			},
			"min_age": schema.StringAttribute{
				MarkdownDescription: "The window's lower bound: segments younger than this don't move. A period: days, " +
					"hours, minutes and seconds, each optional, in that order (`7d`, `1d12h`, `90m`). Periods of the same " +
					"length are equal (`168h` is `7d`). Defaults to `" + tieredStorageDefaultMinAge + "`.",
				Optional:      true,
				Computed:      true,
				CustomType:    PeriodType{},
				Default:       stringdefault.StaticString(tieredStorageDefaultMinAge),
				Validators:    []validator.String{periodValidator{}},
				PlanModifiers: []planmodifier.String{samePeriodKeepsState{}},
			},
			"max_age": schema.StringAttribute{
				MarkdownDescription: "The window's upper bound: segments older than this don't move. A period, longer " +
					"than `min_age`. Unset: no upper bound.",
				Optional:      true,
				CustomType:    PeriodType{},
				Validators:    []validator.String{periodValidator{}},
				PlanModifiers: []planmodifier.String{samePeriodKeepsState{}},
			},
			"max_tasks": schema.Int64Attribute{
				MarkdownDescription: "How many segment moves the Pinot controller runs at once for the stream. At least " +
					"1; defaults to 4.",
				Optional:   true,
				Computed:   true,
				Default:    int64default.StaticInt64(tieredStorageDefaultMaxTasks),
				Validators: []validator.Int64{int64validator.AtLeast(1)},
			},
			"paused": schema.BoolAttribute{
				MarkdownDescription: "Stops new moves for the stream, keeping the rest of the policy. Defaults to `false`.",
				Optional:            true,
				Computed:            true,
				Default:             booldefault.StaticBool(false),
			},
			"query_use_object_store": schema.BoolAttribute{
				MarkdownDescription: "Whether the stream's queries read the object store copy of segments that have " +
					"both (`BOTH`). Off, they read the server copy; segments only in the object store are always read " +
					"from it. Defaults to `true`.",
				Optional: true,
				Computed: true,
				Default:  booldefault.StaticBool(true),
			},
			"enabled": schema.BoolAttribute{
				MarkdownDescription: "Whether object store is on for the stream (`global.<stream>.objectstore.enabled` " +
					"in the Helm chart). Read from the install.",
				Computed: true,
			},
		},
	}
}

func (r *TieredStoragePolicyResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var data TieredStoragePolicyResourceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &data)...)
	if resp.Diagnostics.HasError() || data.MaxAge.IsNull() || data.MaxAge.IsUnknown() || data.MinAge.IsUnknown() {
		return
	}
	minAge := tieredStorageDefaultMinAge
	if !data.MinAge.IsNull() {
		minAge = data.MinAge.ValueString()
	}
	lo, okLo := parsePeriod(minAge)
	hi, okHi := parsePeriod(data.MaxAge.ValueString())
	if okLo && okHi && hi <= lo {
		resp.Diagnostics.AddAttributeError(path.Root("max_age"), "max_age must be longer than min_age",
			fmt.Sprintf("max_age %q isn't longer than min_age %q.", data.MaxAge.ValueString(), minAge))
	}
}

func (r *TieredStoragePolicyResource) Configure(ctx context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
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

// ModifyPlan plans enabled from the install, refuses a policy that would
// start work on a stream whose object store is off, and warns before moving
// segments back to server disk.
func (r *TieredStoragePolicyResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() {
		return
	}
	requirePlanAvailable(ctx, r.client, "kloudfuse_tiered_storage_policy", req, resp)
	// Nothing to check for a plan that leaves the resource as it is, including
	// one requirePlanAvailable emptied (a re-lock while the type is
	// unavailable): the policy API may not be there to read.
	if resp.Diagnostics.HasError() || (!req.State.Raw.IsNull() && resp.Plan.Raw.Equal(req.State.Raw)) {
		return
	}
	var plan TieredStoragePolicyResourceModel
	resp.Diagnostics.Append(resp.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() || plan.Stream.IsUnknown() {
		return
	}
	live, err := r.client.GetObjectStorePolicy(ctx, plan.Stream.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Failed to read the Tiered Storage policies", err.Error())
		return
	}
	if live == nil {
		resp.Diagnostics.AddAttributeError(path.Root("stream"), "Unknown stream",
			fmt.Sprintf("This Kloudfuse release doesn't list a Tiered Storage policy for stream %s.", plan.Stream.ValueString()))
		return
	}
	resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("enabled"), live.Enabled)...)

	if plan.TargetMode.IsUnknown() || plan.Paused.IsUnknown() || plan.MinAge.IsUnknown() || plan.MaxAge.IsUnknown() ||
		plan.MaxTasks.IsUnknown() || plan.QueryUseObjectStore.IsUnknown() {
		return
	}
	// A plan whose policy is what's stored (only the lock changes, or nothing
	// is saved yet but it matches) starts no work, and the server accepts it
	// on a stream whose object store is off.
	if samePolicy(live, plan.input()) {
		return
	}
	if !live.Enabled && !plan.TargetMode.IsNull() && !plan.Paused.ValueBool() {
		resp.Diagnostics.AddAttributeError(path.Root("target_mode"), "Object store is off for this stream",
			fmt.Sprintf("Object store is off for stream %s (global.%s.objectstore.enabled in the Helm chart), so nothing "+
				"would move it. Turn it on in the chart first, or save a policy that starts no work: leave target_mode "+
				"unset, or set paused = true.", plan.Stream.ValueString(), client.ObjectStoreStreamKey(plan.Stream.ValueString())))
		return
	}
	if plan.TargetMode.ValueString() == tieredStorageModeLocal && !plan.Paused.ValueBool() &&
		(live.TargetMode == nil || *live.TargetMode != tieredStorageModeLocal) {
		resp.Diagnostics.AddAttributeWarning(path.Root("target_mode"), "Segments move back to server disk",
			fmt.Sprintf("With target_mode = LOCAL, stream %s's segments in the age window that are in the object store "+
				"are copied back to the Pinot servers' disks, oldest first, and only where a segment fits. Check that the "+
				"servers have room for them; the Tiered Storage page shows the disk each server has.", plan.Stream.ValueString()))
	}
}

// input is the plan as setObjectStorePolicy's input, without the
// concurrency check.
func (m *TieredStoragePolicyResourceModel) input() client.ObjectStorePolicyInput {
	in := client.ObjectStorePolicyInput{
		Stream:              m.Stream.ValueString(),
		MinAge:              m.MinAge.ValueString(),
		MaxTasks:            m.MaxTasks.ValueInt64(),
		Paused:              m.Paused.ValueBool(),
		QueryUseObjectStore: m.QueryUseObjectStore.ValueBool(),
	}
	if !m.TargetMode.IsNull() {
		v := m.TargetMode.ValueString()
		in.TargetMode = &v
	}
	if !m.MaxAge.IsNull() {
		v := m.MaxAge.ValueString()
		in.MaxAge = &v
	}
	return in
}

// set fills the model from a stored policy.
func (m *TieredStoragePolicyResourceModel) set(p *client.ObjectStorePolicy) {
	m.ID = types.StringValue(p.Stream)
	m.Stream = types.StringValue(p.Stream)
	m.TargetMode = types.StringPointerValue(p.TargetMode)
	m.MinAge = NewPeriodValue(p.MinAge)
	m.MaxAge = NewPeriodNull()
	if p.MaxAge != nil {
		m.MaxAge = NewPeriodValue(*p.MaxAge)
	}
	m.MaxTasks = types.Int64Value(p.MaxTasks)
	m.Paused = types.BoolValue(p.Paused)
	m.QueryUseObjectStore = types.BoolValue(p.QueryUseObjectStore)
	m.Enabled = types.BoolValue(p.Enabled)
}

// samePolicy reports whether the stored policy holds every value of in,
// ages compared by length, as config-mgmt-service compares them.
func samePolicy(p *client.ObjectStorePolicy, in client.ObjectStorePolicyInput) bool {
	sameOpt := func(a, b *string, eq func(string, string) bool) bool {
		if a == nil || b == nil {
			return a == b
		}
		return eq(*a, *b)
	}
	exact := func(a, b string) bool { return a == b }
	return p.Stream == in.Stream &&
		sameOpt(p.TargetMode, in.TargetMode, exact) &&
		samePeriod(p.MinAge, in.MinAge) &&
		sameOpt(p.MaxAge, in.MaxAge, samePeriod) &&
		p.MaxTasks == in.MaxTasks &&
		p.Paused == in.Paused &&
		p.QueryUseObjectStore == in.QueryUseObjectStore
}

// saveUpdatedAt keeps the stored policy's updatedAt for the next update's
// concurrency check.
func saveUpdatedAt(ctx context.Context, priv privateSetter, p *client.ObjectStorePolicy, diags *diag.Diagnostics) {
	v := ""
	if p.UpdatedAt != nil {
		v = *p.UpdatedAt
	}
	b, _ := json.Marshal(v)
	diags.Append(priv.SetKey(ctx, tieredStorageUpdatedAtKey, b)...)
}

func (r *TieredStoragePolicyResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan TieredStoragePolicyResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	stream := plan.Stream.ValueString()
	key := client.ObjectStoreStreamKey(stream)
	if refuseIfLocked(ctx, r.client, client.ManagedTypeObjectStorePolicy, key,
		fmt.Sprintf("Tiered Storage policy of stream %s", stream), stream, &resp.Diagnostics) {
		return
	}
	in := plan.input()
	expectNew := true
	in.ExpectNew = &expectNew
	saved, err := r.client.SetObjectStorePolicy(ctx, in)
	if err != nil && client.IsGraphQLConflict(err) {
		// The stream already has a saved policy: take it over only when it is
		// already what the configuration says (as after a create whose
		// response was lost); otherwise it's someone else's and is imported.
		live, readErr := r.client.GetObjectStorePolicy(ctx, stream)
		if readErr != nil {
			resp.Diagnostics.AddError("Failed to read the Tiered Storage policy", readErr.Error())
			return
		}
		if live == nil || !samePolicy(live, in) {
			resp.Diagnostics.AddError("Stream already has a Tiered Storage policy",
				fmt.Sprintf("Stream %s already has a saved Tiered Storage policy%s that differs from this configuration "+
					"(saved on the Tiered Storage page, or by another configuration). Creating this resource would "+
					"overwrite it. To manage it with Terraform, import it, then change it in the configuration: "+
					"terraform import <address> %s", stream, savedBy(live), stream))
			return
		}
		saved, err = live, nil
	}
	if err != nil {
		resp.Diagnostics.AddError("Failed to save the Tiered Storage policy", tieredStorageWriteError(err))
		return
	}
	plan.set(saved)
	saveUpdatedAt(ctx, resp.Private, saved, &resp.Diagnostics)
	plan.Managed = lockAfterCreate(ctx, r.client, client.ManagedTypeObjectStorePolicy, key, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

// savedBy is " (saved by X at T)" for a stored policy, "" otherwise.
func savedBy(p *client.ObjectStorePolicy) string {
	if p == nil || p.UpdatedAt == nil {
		return ""
	}
	by := "someone"
	if p.UpdatedBy != nil && *p.UpdatedBy != "" {
		by = *p.UpdatedBy
	}
	return fmt.Sprintf(" (saved by %s at %s)", by, *p.UpdatedAt)
}

func (r *TieredStoragePolicyResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state TieredStoragePolicyResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	live, err := r.client.GetObjectStorePolicy(ctx, state.Stream.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Failed to read the Tiered Storage policy", err.Error())
		return
	}
	if live == nil {
		resp.State.RemoveResource(ctx)
		return
	}
	state.set(live)
	saveUpdatedAt(ctx, resp.Private, live, &resp.Diagnostics)
	state.Managed = readLocked(ctx, r.client, client.ManagedTypeObjectStorePolicy, client.ObjectStoreStreamKey(live.Stream), &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *TieredStoragePolicyResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan TieredStoragePolicyResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	in := plan.input()
	raw, diags := req.Private.GetKey(ctx, tieredStorageUpdatedAtKey)
	resp.Diagnostics.Append(diags...)
	var updatedAt string
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &updatedAt)
	}
	// The policy as last read: an update after someone else saved it (another
	// configuration, or the page while the lock was detached) fails instead of
	// overwriting what the plan never showed.
	if updatedAt != "" {
		in.ExpectedUpdatedAt = &updatedAt
	} else if raw != nil {
		expectNew := true
		in.ExpectNew = &expectNew
	}
	saved, err := r.client.SetObjectStorePolicy(ctx, in)
	if err != nil {
		if client.IsGraphQLConflict(err) {
			resp.Diagnostics.AddError("Tiered Storage policy changed since the plan",
				fmt.Sprintf("Stream %s's policy was saved by someone else after Terraform last read it, so this apply "+
					"didn't overwrite it. Run terraform plan to see the change, then apply again: %s",
					plan.Stream.ValueString(), err))
			return
		}
		resp.Diagnostics.AddError("Failed to save the Tiered Storage policy", tieredStorageWriteError(err))
		return
	}
	plan.set(saved)
	saveUpdatedAt(ctx, resp.Private, saved, &resp.Diagnostics)
	plan.Managed = lockObject(ctx, r.client, client.ManagedTypeObjectStorePolicy, client.ObjectStoreStreamKey(saved.Stream), &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

// Delete stops managing the policy: it removes the lock and leaves the
// policy as it is.
func (r *TieredStoragePolicyResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state TieredStoragePolicyResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	key := client.ObjectStoreStreamKey(state.Stream.ValueString())
	if err := r.client.DetachManagedObject(ctx, client.ManagedTypeObjectStorePolicy, key); err != nil {
		// An error keeps the resource in state so the next destroy retries.
		resp.Diagnostics.AddError("Failed to remove the Tiered Storage policy's Managed by Terraform marker",
			fmt.Sprintf("Stream %s's marker in user-mgmt-service couldn't be removed, so the Tiered Storage page still "+
				"can't change its policy. Run destroy again to retry: %s", state.Stream.ValueString(),
				markerErrorDetail(client.ManagedTypeObjectStorePolicy, err)))
	}
}

// ImportState takes the stream, in any case.
func (r *TieredStoragePolicyResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	stream := strings.ToUpper(strings.TrimSpace(req.ID))
	valid := false
	for _, s := range client.ObjectStoreStreams {
		valid = valid || s == stream
	}
	if !valid {
		resp.Diagnostics.AddError("Invalid import ID",
			fmt.Sprintf("Import a stream's policy by the stream, one of %s; got %q.", strings.Join(client.ObjectStoreStreams, ", "), req.ID))
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), stream)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("stream"), stream)...)
}

// tieredStorageWriteError is err's message; the lock refusal says what to do.
func tieredStorageWriteError(err error) string {
	if client.IsConfigManagedByTerraform(err) {
		return err.Error() + " (locked as Managed by Terraform, but this request didn't carry the provider's " +
			"managed-by header; please report this issue.)"
	}
	return err.Error()
}
