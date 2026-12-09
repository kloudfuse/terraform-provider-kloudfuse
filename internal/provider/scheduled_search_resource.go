package provider

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"
	// Time zone names in schedules are checked on hosts without a zone database too.
	_ "time/tzdata"

	"github.com/hashicorp/terraform-plugin-framework-validators/listvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-framework/types/basetypes"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

var (
	_ resource.Resource                   = &ScheduledSearchResource{}
	_ resource.ResourceWithConfigure      = &ScheduledSearchResource{}
	_ resource.ResourceWithImportState    = &ScheduledSearchResource{}
	_ resource.ResourceWithModifyPlan     = &ScheduledSearchResource{}
	_ resource.ResourceWithValidateConfig = &ScheduledSearchResource{}
)

var (
	// scheduledNameRE is logs-query-service's rule for scheduled search
	// and scheduled view names: a letter, then letters, digits, $ or _.
	scheduledNameRE = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9$_]*$`)
	// scheduledSearchEmailRE is logs-query-service's recipient check.
	scheduledSearchEmailRE = regexp.MustCompile(`^[^\s@]+@[^\s@]+\.[^\s@]+$`)

	scheduledSearchOperators = []string{"GT", "GTE", "LT", "LTE", "EQ"}
	scheduledSearchModes     = []string{"MERGE", "REPLACE"}

	scheduledThresholdAttrTypes = map[string]attr.Type{"operator": types.StringType, "value": types.Int64Type}
	scheduledEmailAttrTypes     = map[string]attr.Type{"recipients": types.ListType{ElemType: types.StringType}}
	scheduledLookupAttrTypes    = map[string]attr.Type{"table_name": types.StringType, "mode": types.StringType}
	scheduledContactAttrTypes   = map[string]attr.Type{
		"email":        types.ObjectType{AttrTypes: scheduledEmailAttrTypes},
		"lookup_table": types.ObjectType{AttrTypes: scheduledLookupAttrTypes},
	}
)

const scheduledNameRule = "must start with a letter, followed by letters, digits, $ and _"

// NewScheduledSearchResource returns the kloudfuse_scheduled_search resource.
func NewScheduledSearchResource() resource.Resource { return &ScheduledSearchResource{} }

// ScheduledSearchResource manages a scheduled search in logs-query-service.
type ScheduledSearchResource struct {
	client *client.Client
}

// ScheduledSearchResourceModel is the resource's state.
type ScheduledSearchResourceModel struct {
	ID              types.String `tfsdk:"id"`
	Name            types.String `tfsdk:"name"`
	Query           types.String `tfsdk:"query"`
	Schedule        types.String `tfsdk:"schedule"`
	TimeRangeOffset types.String `tfsdk:"time_range_offset"`
	Threshold       types.Object `tfsdk:"threshold"`
	ContactPoint    types.Object `tfsdk:"contact_point"`
	Folder          types.String `tfsdk:"folder"`
	Enabled         types.Bool   `tfsdk:"enabled"`
	CreatedAt       types.String `tfsdk:"created_at"`
	CreatedBy       types.String `tfsdk:"created_by"`
	Managed         types.Bool   `tfsdk:"managed"`
}

type scheduledThresholdModel struct {
	Operator types.String `tfsdk:"operator"`
	Value    types.Int64  `tfsdk:"value"`
}

type scheduledContactModel struct {
	Email       types.Object `tfsdk:"email"`
	LookupTable types.Object `tfsdk:"lookup_table"`
}

type scheduledEmailModel struct {
	Recipients types.List `tfsdk:"recipients"`
}

type scheduledLookupModel struct {
	TableName types.String `tfsdk:"table_name"`
	Mode      types.String `tfsdk:"mode"`
}

func (r *ScheduledSearchResource) Metadata(ctx context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_scheduled_search"
}

func (r *ScheduledSearchResource) Schema(ctx context.Context, req resource.SchemaRequest, resp *resource.SchemaResponse) {
	computedString := func(desc string) schema.StringAttribute {
		return schema.StringAttribute{
			MarkdownDescription: desc,
			Computed:            true,
			PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
		}
	}
	resp.Schema = schema.Schema{
		MarkdownDescription: "A scheduled search, as Logs > Scheduled Searches creates it: Kloudfuse runs a FuseQL " +
			"query on a cron schedule over a trailing time range, and e-mails the result or writes it to a lookup " +
			"table, optionally only when the row count passes a threshold. `name` can't be changed in place; " +
			"changing it replaces the scheduled search.",
		Attributes: map[string]schema.Attribute{
			"managed": managedAttribute(),
			"id":      computedString("The scheduled search's name, and the import ID."),
			"name": schema.StringAttribute{
				MarkdownDescription: "Name of the scheduled search, unique among scheduled searches: a letter, then " +
					"letters, digits, `$` and `_`. Changing it replaces the scheduled search.",
				Required:      true,
				Validators:    []validator.String{stringvalidator.RegexMatches(scheduledNameRE, scheduledNameRule)},
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"query": schema.StringAttribute{
				MarkdownDescription: "The FuseQL query to run, for example `level=\"error\" | count by (service)`.",
				Required:            true,
				Validators:          []validator.String{scheduledNotBlank{what: "a FuseQL query"}},
			},
			"schedule": schema.StringAttribute{
				MarkdownDescription: "When the search runs: a cron expression with a leading seconds field " +
					"(`second minute hour day-of-month month day-of-week`), for example `0 0 * * * *` for every hour " +
					"on the hour, or a descriptor such as `@daily` or `@every 6h`. It can't run more often than every " +
					"15 minutes.\n\nTimes are in the time zone of the logs-query-service process, which is UTC on a " +
					"standard install (its container sets no `TZ`). To use another, start with `CRON_TZ=<zone> ` " +
					"(or `TZ=<zone> `) and an IANA zone name, for example `CRON_TZ=Europe/Paris 0 0 9 * * MON-FRI`.",
				Required:   true,
				Validators: []validator.String{scheduledSearchCron{}},
			},
			"time_range_offset": schema.StringAttribute{
				MarkdownDescription: "How far back each run looks, as a duration such as `30m`, `1h` or `24h`. The " +
					"more often the search runs, the shorter it must be: up to 1 day for a search every 15 minutes, " +
					"7 days for up to hourly, 15 days for up to every 3 hours, 30 days for up to every 12 hours, and " +
					"90 days beyond.",
				Required:   true,
				Validators: []validator.String{scheduledSearchOffset{}},
			},
			"threshold": schema.SingleNestedAttribute{
				MarkdownDescription: "Deliver the result only when its row count passes this test. Without it (the " +
					"default), every run delivers.",
				Optional: true,
				Attributes: map[string]schema.Attribute{
					"operator": schema.StringAttribute{
						MarkdownDescription: "`GT` (>), `GTE` (>=), `LT` (<), `LTE` (<=) or `EQ` (=).",
						Required:            true,
						Validators:          []validator.String{stringvalidator.OneOf(scheduledSearchOperators...)},
					},
					"value": schema.Int64Attribute{
						MarkdownDescription: "The row count the result is compared with.",
						Required:            true,
					},
				},
			},
			"contact_point": schema.SingleNestedAttribute{
				MarkdownDescription: "Where each run's result goes: exactly one of `email` and `lookup_table`.",
				Required:            true,
				Attributes: map[string]schema.Attribute{
					"email": schema.SingleNestedAttribute{
						MarkdownDescription: "E-mail the result.",
						Optional:            true,
						Attributes: map[string]schema.Attribute{
							"recipients": schema.ListAttribute{
								MarkdownDescription: "E-mail addresses to send the result to. At least one.",
								Required:            true,
								ElementType:         types.StringType,
								Validators: []validator.List{
									listvalidator.SizeAtLeast(1),
									listvalidator.ValueStringsAre(stringvalidator.RegexMatches(scheduledSearchEmailRE, "must be an e-mail address")),
								},
							},
						},
					},
					"lookup_table": schema.SingleNestedAttribute{
						MarkdownDescription: "Write the result to a lookup table.",
						Optional:            true,
						Attributes: map[string]schema.Attribute{
							"table_name": schema.StringAttribute{
								MarkdownDescription: "Name of the lookup table the result is written to.",
								Required:            true,
								Validators:          []validator.String{scheduledNotBlank{what: "a lookup table name"}},
							},
							"mode": schema.StringAttribute{
								MarkdownDescription: "`MERGE` adds the result's rows to the table, `REPLACE` replaces the table's rows with them.",
								Required:            true,
								Validators:          []validator.String{stringvalidator.OneOf(scheduledSearchModes...)},
							},
						},
					},
				},
			},
			"folder": schema.StringAttribute{
				MarkdownDescription: "Uid of the folder the scheduled search is filed in, for example " +
					"`kloudfuse_folder.logs.uid`. `\"\"` is the root (General) folder, as in the UI.",
				Required:   true,
				Validators: []validator.String{logsFolderUID{}},
			},
			"enabled": schema.BoolAttribute{
				MarkdownDescription: "Whether the search runs on its schedule. `false` pauses it, as Pause in the UI " +
					"does. Defaults to `true`.",
				Optional: true,
				Computed: true,
				Default:  booldefault.StaticBool(true),
			},
			"created_at": computedString("When the scheduled search was created (RFC 3339)."),
			"created_by": computedString("Who created the scheduled search: the e-mail or login of the token's user."),
		},
	}
}

// scheduledNotBlank refuses a string that is empty or only whitespace.
type scheduledNotBlank struct{ what string }

func (v scheduledNotBlank) Description(context.Context) string { return "must not be blank" }

func (v scheduledNotBlank) MarkdownDescription(ctx context.Context) string { return v.Description(ctx) }

func (v scheduledNotBlank) ValidateString(_ context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	if strings.TrimSpace(req.ConfigValue.ValueString()) == "" {
		resp.Diagnostics.AddAttributeError(req.Path, "Missing "+req.Path.String(), "It must be "+v.what+", not blank.")
	}
}

// logsFolderUID refuses a folder uid with leading or trailing whitespace:
// logs-query-service trims it, so the stored uid wouldn't match the
// configuration.
type logsFolderUID struct{}

func (logsFolderUID) Description(context.Context) string {
	return "must not start or end with whitespace"
}

func (v logsFolderUID) MarkdownDescription(ctx context.Context) string { return v.Description(ctx) }

func (logsFolderUID) ValidateString(_ context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	if s := req.ConfigValue.ValueString(); s != strings.TrimSpace(s) {
		resp.Diagnostics.AddAttributeError(req.Path, "Invalid folder",
			fmt.Sprintf("%q starts or ends with whitespace, which Kloudfuse removes; use %q.", s, strings.TrimSpace(s)))
	}
}

// scheduledSearchCron checks the schedule's shape: six fields (seconds
// first), or a descriptor. logs-query-service parses it fully.
type scheduledSearchCron struct{}

func (scheduledSearchCron) Description(context.Context) string {
	return "must be a 6-field cron expression (seconds first) or a descriptor such as @daily"
}

func (v scheduledSearchCron) MarkdownDescription(ctx context.Context) string {
	return v.Description(ctx)
}

func (scheduledSearchCron) ValidateString(_ context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	s := req.ConfigValue.ValueString()
	// The cron parser only takes a descriptor at the very start, and
	// fails one with trailing whitespace.
	if s != strings.TrimSpace(s) {
		resp.Diagnostics.AddAttributeError(req.Path, "Invalid schedule",
			fmt.Sprintf("%q starts or ends with whitespace; use %q.", s, strings.TrimSpace(s)))
		return
	}
	// A leading CRON_TZ=<zone> or TZ=<zone> sets the time zone, as the
	// cron parser reads it: up to the first space (with none it panics).
	if strings.HasPrefix(s, "TZ=") || strings.HasPrefix(s, "CRON_TZ=") {
		zone, rest, ok := strings.Cut(s[strings.Index(s, "=")+1:], " ")
		if !ok || strings.TrimSpace(rest) == "" {
			resp.Diagnostics.AddAttributeError(req.Path, "Invalid schedule",
				fmt.Sprintf("%q has a time zone but no schedule after it; for example \"CRON_TZ=Europe/Paris 0 0 9 * * *\".", s))
			return
		}
		if zone == "" || strings.EqualFold(zone, "local") {
			resp.Diagnostics.AddAttributeError(req.Path, "Invalid schedule",
				fmt.Sprintf("%q: name an IANA time zone such as UTC or Europe/Paris.", s))
			return
		}
		if _, err := time.LoadLocation(zone); err != nil {
			resp.Diagnostics.AddAttributeError(req.Path, "Invalid schedule",
				fmt.Sprintf("%q: unknown time zone %q (an IANA name such as UTC or Europe/Paris).", s, zone))
			return
		}
		s = strings.TrimSpace(rest)
	}
	if strings.HasPrefix(s, "@") {
		return
	}
	if n := len(strings.Fields(s)); n != 6 {
		resp.Diagnostics.AddAttributeError(req.Path, "Invalid schedule",
			fmt.Sprintf("%q has %d fields; a scheduled search's cron expression has 6, starting with seconds "+
				"(second minute hour day-of-month month day-of-week), for example \"0 0 * * * *\" for hourly. "+
				"A descriptor such as @daily or \"@every 6h\" works too.", req.ConfigValue.ValueString(), n))
	}
}

// scheduledSearchOffset checks time_range_offset as logs-query-service
// does: a positive Go duration.
type scheduledSearchOffset struct{}

func (scheduledSearchOffset) Description(context.Context) string {
	return "must be a positive duration such as 30m or 1h"
}

func (v scheduledSearchOffset) MarkdownDescription(ctx context.Context) string {
	return v.Description(ctx)
}

func (scheduledSearchOffset) ValidateString(_ context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	s := req.ConfigValue.ValueString()
	d, err := time.ParseDuration(s)
	switch {
	case err != nil:
		resp.Diagnostics.AddAttributeError(req.Path, "Invalid time_range_offset",
			fmt.Sprintf("%q isn't a duration such as 30m, 1h or 24h (units: s, m, h): %s", s, err))
	case d <= 0:
		resp.Diagnostics.AddAttributeError(req.Path, "Invalid time_range_offset",
			fmt.Sprintf("%q: the time range offset must be positive.", s))
	}
}

func (r *ScheduledSearchResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var cp types.Object
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, path.Root("contact_point"), &cp)...)
	if resp.Diagnostics.HasError() || cp.IsNull() || cp.IsUnknown() {
		return
	}
	var m scheduledContactModel
	resp.Diagnostics.Append(cp.As(ctx, &m, basetypes.ObjectAsOptions{})...)
	if resp.Diagnostics.HasError() || m.Email.IsUnknown() || m.LookupTable.IsUnknown() {
		return
	}
	if m.Email.IsNull() == m.LookupTable.IsNull() {
		resp.Diagnostics.AddAttributeError(path.Root("contact_point"), "Invalid contact_point",
			"A scheduled search's contact_point needs exactly one of email and lookup_table.")
	}
}

func (r *ScheduledSearchResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() {
		return
	}
	requireAvailable(ctx, r.client, "kloudfuse_scheduled_search", kindResource, &resp.Diagnostics)
}

func (r *ScheduledSearchResource) Configure(ctx context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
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

// input is the scheduled search's create (and edit) input.
func (m *ScheduledSearchResourceModel) input(ctx context.Context, diags *diag.Diagnostics) client.ScheduledSearchInput {
	in := client.ScheduledSearchInput{
		Name:            m.Name.ValueString(),
		Query:           m.Query.ValueString(),
		TimeRangeOffset: m.TimeRangeOffset.ValueString(),
		Schedule:        m.Schedule.ValueString(),
		FolderUID:       m.Folder.ValueString(),
	}
	if !m.Threshold.IsNull() && !m.Threshold.IsUnknown() {
		var t scheduledThresholdModel
		diags.Append(m.Threshold.As(ctx, &t, basetypes.ObjectAsOptions{})...)
		in.Threshold = &client.ScheduledThreshold{Operator: t.Operator.ValueString(), Value: t.Value.ValueInt64()}
	}
	if !m.ContactPoint.IsNull() && !m.ContactPoint.IsUnknown() {
		var cp scheduledContactModel
		diags.Append(m.ContactPoint.As(ctx, &cp, basetypes.ObjectAsOptions{})...)
		if !cp.Email.IsNull() && !cp.Email.IsUnknown() {
			var e scheduledEmailModel
			diags.Append(cp.Email.As(ctx, &e, basetypes.ObjectAsOptions{})...)
			recipients := []string{}
			diags.Append(e.Recipients.ElementsAs(ctx, &recipients, false)...)
			in.ContactPoint.Email = &client.ScheduledEmail{Recipients: recipients}
		}
		if !cp.LookupTable.IsNull() && !cp.LookupTable.IsUnknown() {
			var l scheduledLookupModel
			diags.Append(cp.LookupTable.As(ctx, &l, basetypes.ObjectAsOptions{})...)
			in.ContactPoint.LookupTable = &client.ScheduledLookupTable{TableName: l.TableName.ValueString(), Mode: l.Mode.ValueString()}
		}
	}
	return in
}

// applyScheduledSearch copies a read scheduled search into m.
func (m *ScheduledSearchResourceModel) applyScheduledSearch(s *client.ScheduledSearch) {
	m.ID = types.StringValue(s.Name)
	m.Name = types.StringValue(s.Name)
	m.Query = types.StringValue(s.Query)
	m.Schedule = types.StringValue(s.Schedule)
	m.TimeRangeOffset = types.StringValue(s.TimeRangeOffset)
	m.Threshold = types.ObjectNull(scheduledThresholdAttrTypes)
	if s.Threshold != nil {
		m.Threshold = types.ObjectValueMust(scheduledThresholdAttrTypes, map[string]attr.Value{
			"operator": types.StringValue(s.Threshold.Operator), "value": types.Int64Value(s.Threshold.Value),
		})
	}
	email := types.ObjectNull(scheduledEmailAttrTypes)
	if e := s.ContactPoint.Email; e != nil {
		recipients := make([]attr.Value, 0, len(e.Recipients))
		for _, r := range e.Recipients {
			recipients = append(recipients, types.StringValue(r))
		}
		email = types.ObjectValueMust(scheduledEmailAttrTypes, map[string]attr.Value{
			"recipients": types.ListValueMust(types.StringType, recipients),
		})
	}
	lookup := types.ObjectNull(scheduledLookupAttrTypes)
	if l := s.ContactPoint.LookupTable; l != nil {
		lookup = types.ObjectValueMust(scheduledLookupAttrTypes, map[string]attr.Value{
			"table_name": types.StringValue(l.TableName), "mode": types.StringValue(l.Mode),
		})
	}
	m.ContactPoint = types.ObjectValueMust(scheduledContactAttrTypes, map[string]attr.Value{"email": email, "lookup_table": lookup})
	m.Folder = types.StringValue(s.FolderUID)
	m.Enabled = types.BoolValue(s.Status != client.ScheduledSearchPaused)
	m.applyCreated(s)
}

func (m *ScheduledSearchResourceModel) applyCreated(s *client.ScheduledSearch) {
	m.CreatedAt = types.StringValue(s.CreatedAt.UTC().Format(time.RFC3339))
	m.CreatedBy = types.StringValue(s.CreatedBy)
}

// scheduledWriteError is a logs-query-service write's error detail. The lock's
// refusal can only reach the provider if something on the way drops its
// managed-by header.
func scheduledWriteError(err error) string {
	if client.IsConfigManagedByTerraform(err) {
		return err.Error() + "\n\nThe object is locked as Managed by Terraform, and the request reached " +
			"logs-query-service without the provider's X-Kloudfuse-Managed-By header. Check that no proxy between " +
			"Terraform and Kloudfuse strips it."
	}
	return err.Error()
}

func (r *ScheduledSearchResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan ScheduledSearchResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	in := plan.input(ctx, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	s, err := r.client.CreateScheduledSearch(ctx, in)
	if err != nil {
		resp.Diagnostics.AddError("Failed to create scheduled search", scheduledWriteError(err))
		return
	}
	name := s.Name
	plan.ID = types.StringValue(name)
	plan.applyCreated(s)
	want := plan.Enabled.ValueBool()
	plan.Enabled = types.BoolValue(s.Status != client.ScheduledSearchPaused)
	if plan.Enabled.ValueBool() != want {
		// A failure is only a warning, saved as the state the search is in:
		// an error would taint the new search, and the next apply would
		// replace it instead of retrying the pause in place.
		if _, err := r.client.SetScheduledSearchEnabled(ctx, name, want); err != nil {
			resp.Diagnostics.AddWarning("Failed to pause the scheduled search",
				fmt.Sprintf("Scheduled search %q was created, but couldn't be paused, so it runs on its schedule. "+
					"The next apply retries. Error: %s", name, scheduledWriteError(err)))
		} else {
			plan.Enabled = types.BoolValue(want)
		}
	}
	plan.Managed = lockAfterCreate(ctx, r.client, client.ManagedTypeScheduledSearch, name, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *ScheduledSearchResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state ScheduledSearchResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	s, err := r.client.GetScheduledSearch(ctx, state.ID.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Failed to read scheduled search", err.Error())
		return
	}
	if s == nil || s.Name == "" {
		if goneFromState(ctx, r.client, client.ManagedTypeScheduledSearch, state.ID.ValueString(), "scheduled search",
			"logs-query-service answers the same for a scheduled search the token can't see (its folder's "+
				"permissions).", &resp.Diagnostics) {
			resp.State.RemoveResource(ctx)
		}
		return
	}
	state.applyScheduledSearch(s)
	state.Managed = readLocked(ctx, r.client, client.ManagedTypeScheduledSearch, s.Name, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

// scheduledSearchEdited reports whether plan changes anything
// editScheduledSearch writes.
func scheduledSearchEdited(plan, state *ScheduledSearchResourceModel) bool {
	return !plan.Query.Equal(state.Query) || !plan.Schedule.Equal(state.Schedule) ||
		!plan.TimeRangeOffset.Equal(state.TimeRangeOffset) || !plan.Threshold.Equal(state.Threshold) ||
		!plan.ContactPoint.Equal(state.ContactPoint) || !plan.Folder.Equal(state.Folder)
}

func (r *ScheduledSearchResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state ScheduledSearchResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	name := state.ID.ValueString()
	enabled := state.Enabled.ValueBool()
	// Only a change to the search itself is written: applying just the
	// lock (after an import or a detach) or a pause leaves it alone.
	if scheduledSearchEdited(&plan, &state) {
		in := plan.input(ctx, &resp.Diagnostics)
		if resp.Diagnostics.HasError() {
			return
		}
		in.Name = name
		s, err := r.client.EditScheduledSearch(ctx, in)
		if err != nil {
			resp.Diagnostics.AddError("Failed to update scheduled search", scheduledWriteError(err))
			return
		}
		enabled = s.Status != client.ScheduledSearchPaused
	}
	if want := plan.Enabled.ValueBool(); enabled != want {
		if _, err := r.client.SetScheduledSearchEnabled(ctx, name, want); err != nil {
			action := "resume"
			if !want {
				action = "pause"
			}
			resp.Diagnostics.AddError("Failed to "+action+" scheduled search", scheduledWriteError(err))
			// The edit stands; save the search as it is.
			plan.Enabled = types.BoolValue(enabled)
		}
	}
	plan.ID = state.ID
	plan.Managed = lockObject(ctx, r.client, client.ManagedTypeScheduledSearch, name, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *ScheduledSearchResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state ScheduledSearchResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	name := state.ID.ValueString()
	if err := r.client.DeleteScheduledSearch(ctx, name); err != nil {
		resp.Diagnostics.AddError("Failed to delete scheduled search", scheduledWriteError(err))
		return
	}
	if err := r.client.DetachManagedObject(ctx, client.ManagedTypeScheduledSearch, name); err != nil {
		resp.Diagnostics.AddWarning("Failed to remove the scheduled search's Managed by Terraform marker",
			fmt.Sprintf("Scheduled search %s was deleted, but its marker in user-mgmt-service wasn't removed: %s", name, err))
	}
}

// ImportState takes the scheduled search's name.
func (r *ScheduledSearchResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	if !scheduledNameRE.MatchString(req.ID) {
		resp.Diagnostics.AddError("Invalid import ID",
			fmt.Sprintf("Expected a scheduled search's name (a letter, then letters, digits, $ and _), got %q.", req.ID))
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), req.ID)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("name"), req.ID)...)
}
