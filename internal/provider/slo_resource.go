package provider

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework-validators/float64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64default"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/setdefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/alerts"
	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

var (
	_ resource.Resource                   = &SLOResource{}
	_ resource.ResourceWithConfigure      = &SLOResource{}
	_ resource.ResourceWithImportState    = &SLOResource{}
	_ resource.ResourceWithModifyPlan     = &SLOResource{}
	_ resource.ResourceWithValidateConfig = &SLOResource{}
)

// SLO types the editor creates: Availability and Latency for an APM
// service, Custom from good and total SLI queries.
const (
	sloTypeAvailability = "Availability"
	sloTypeLatency      = "Latency"
	sloTypeCustom       = "Custom"
	// sloTypeMetrics is the editor's "Metrics" SLO: good over total events
	// from SLI queries, as Custom, filed in a metricSLO alert folder.
	sloTypeMetrics = "Metrics"
	// sloKfSourceKey is the annotation firebird adds to every SLO (its
	// getKfSourceAnnotation, under the key sanitizeAnnotationKey makes of
	// "Kloudfuse Source"). The provider adds it too, and keeps it out of state.
	sloKfSourceKey = "Kloudfuse_Source"
)

var (
	// sloLabelKeyRE is a label key as firebird saves it (sanitizeMapKey).
	sloLabelKeyRE = regexp.MustCompile(`^[a-z_][a-z0-9_]*$`)
	// sloAnnotationKeyRE is an annotation key as firebird saves it (sanitizeAnnotationKey).
	sloAnnotationKeyRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	// sloNameRE is the SLO editor's name rule (validateName).
	sloNameRE = regexp.MustCompile(`^[A-Za-z0-9_]+$`)
	// sloTemplateRE finds Go-template placeholders in an SLI query, across
	// lines too (a heredoc can split one).
	sloTemplateRE = regexp.MustCompile(`(?s)\{\{.*?\}\}`)
	// sloReservedLabels are stamped by trace-query-service on every alert
	// rule an SLO generates (firebird's SLO_RESERVED_LABEL_KEYS).
	sloReservedLabels = map[string]bool{"category": true, "slo_id": true, "slo_name": true, "slo_service": true, "slo_window": true}
)

// NewSLOResource returns the kloudfuse_slo resource.
func NewSLOResource() resource.Resource { return &SLOResource{} }

// SLOResource manages a service level objective in trace-query-service.
type SLOResource struct {
	client *client.Client
}

// SLOResourceModel is the resource's state.
type SLOResourceModel struct {
	ID               types.String  `tfsdk:"id"`
	Name             types.String  `tfsdk:"name"`
	Type             types.String  `tfsdk:"type"`
	Service          types.Object  `tfsdk:"service"`
	Matchers         types.String  `tfsdk:"matchers"`
	LatencyThreshold types.Float64 `tfsdk:"latency_threshold"`
	GoodEventsQuery  types.String  `tfsdk:"good_events_query"`
	TotalEventsQuery types.String  `tfsdk:"total_events_query"`
	Objective        types.Float64 `tfsdk:"objective"`
	TimeWindow       types.Int64   `tfsdk:"time_window"`
	Description      types.String  `tfsdk:"description"`
	Labels           types.Map     `tfsdk:"labels"`
	Annotations      types.Map     `tfsdk:"annotations"`
	ContactPoints    types.Set     `tfsdk:"contact_points"`
	Folder           types.String  `tfsdk:"folder"`
	AlertFolderUID   types.String  `tfsdk:"alert_folder_uid"`
	Managed          types.Bool    `tfsdk:"managed"`
}

func (r *SLOResource) Metadata(ctx context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_slo"
}

func (r *SLOResource) Schema(ctx context.Context, req resource.SchemaRequest, resp *resource.SchemaResponse) {
	replace := []planmodifier.String{stringplanmodifier.RequiresReplace()}
	resp.Schema = schema.Schema{
		MarkdownDescription: "A service level objective, as the SLO editor creates it: an availability or latency " +
			"objective for an APM service, or a custom objective from good and total event SLI queries, over a 1, 7 or " +
			"30 day window. Kloudfuse generates the SLO's alert rules (in a folder of their own) and owns them: " +
			"`kloudfuse_alert` can't manage them. `name`, `type`, `service` and `time_window` can't be changed in " +
			"place; changing one replaces the SLO, which resets its error budget history.",
		Attributes: map[string]schema.Attribute{
			"managed": managedAttribute(),
			"id": schema.StringAttribute{
				MarkdownDescription: "The SLO's id, and its import ID.",
				Computed:            true,
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"name": schema.StringAttribute{
				MarkdownDescription: "Name: letters, digits and underscores, as the SLO editor requires. Changing it replaces the SLO.",
				Required:            true,
				Validators:          []validator.String{stringvalidator.RegexMatches(sloNameRE, "must be letters, digits and underscores only, as in the SLO editor")},
				PlanModifiers:       replace,
			},
			"type": schema.StringAttribute{
				MarkdownDescription: "`Availability` (the share of requests without errors) or `Latency` (the share faster " +
					"than `latency_threshold`) for an APM `service`, or `Custom` or `Metrics` (good over total events, from the " +
					"two SLI queries; the editor's two names for it, filed in different alert folders). Changing it replaces the SLO.",
				Required:      true,
				Validators:    []validator.String{stringvalidator.OneOf(sloTypeAvailability, sloTypeLatency, sloTypeCustom, sloTypeMetrics)},
				PlanModifiers: replace,
			},
			"service": schema.ObjectAttribute{
				MarkdownDescription: "For `Availability` and `Latency`: the APM service, usually a `kloudfuse_apm_service` " +
					"data source (`service = data.kloudfuse_apm_service.checkout`). Its `name` and `hash` are used. " +
					"Changing it replaces the SLO.",
				Optional:       true,
				AttributeTypes: apmServiceAttrTypes,
				PlanModifiers:  []planmodifier.Object{sloServiceReplace{}},
			},
			"matchers": schema.StringAttribute{
				MarkdownDescription: "For `Availability` and `Latency`: extra filters on the service's spans, as the editor " +
					"writes them, for example `span_name=\"POST /checkout\"`.",
				Optional: true,
			},
			"latency_threshold": schema.Float64Attribute{
				MarkdownDescription: "For `Latency`: the duration, in milliseconds, above which a request counts as bad.",
				Optional:            true,
				Validators:          []validator.Float64{float64validator.AtLeast(0)},
			},
			"good_events_query": schema.StringAttribute{
				MarkdownDescription: "For `Custom` and `Metrics`: the PromQL query for good events. Write each range as " +
					"`[{{.time_window}}]`, exactly, which Kloudfuse replaces with the window it evaluates (as the SLO editor does with a range you type).",
				Optional: true,
			},
			"total_events_query": schema.StringAttribute{
				MarkdownDescription: "For `Custom` and `Metrics`: the PromQL query for total events, with each range as `[{{.time_window}}]`.",
				Optional:            true,
			},
			"objective": schema.Float64Attribute{
				MarkdownDescription: "The objective, as a percentage above 0 and below 100, for example `99.9`.",
				Required:            true,
			},
			"time_window": schema.Int64Attribute{
				MarkdownDescription: "The window, in days: `7` (the default) or `30`, or `1` where short windows are " +
					"enabled (Kloudfuse would store `1` as `7` elsewhere, so the provider refuses it there). Changing it " +
					"replaces the SLO, deleting the old one first; Kloudfuse doesn't report whether short windows are " +
					"enabled, so a change to `1` on an install without them deletes the SLO and then fails the create " +
					"(the plan warns).",
				Optional:      true,
				Computed:      true,
				Default:       int64default.StaticInt64(7),
				Validators:    []validator.Int64{int64validator.OneOf(1, 7, 30)},
				PlanModifiers: []planmodifier.Int64{int64planmodifier.RequiresReplace()},
			},
			"description": schema.StringAttribute{
				MarkdownDescription: "Description.",
				Optional:            true,
			},
			"labels": schema.MapAttribute{
				MarkdownDescription: "Labels added to the SLO's alert rules. Keys are lowercase letters, digits and " +
					"underscores, not starting with a digit (the form the editor saves them in). `category`, `slo_id`, " +
					"`slo_name`, `slo_service`, `slo_window` and keys starting with `kf_` or `__` are reserved.",
				Optional:    true,
				ElementType: types.StringType,
			},
			"annotations": schema.MapAttribute{
				MarkdownDescription: "Annotations added to the SLO's alert rules. Keys are letters, digits and underscores, " +
					"not starting with a digit. `" + sloKfSourceKey + "` is reserved: the provider sets it, as the editor does.",
				Optional:    true,
				ElementType: types.StringType,
			},
			"contact_points": schema.SetAttribute{
				MarkdownDescription: "Contact points the SLO's alerts notify, by name, for example " +
					"`kloudfuse_contact_point.oncall.name`.",
				Optional:    true,
				Computed:    true,
				ElementType: types.StringType,
				Default:     setdefault.StaticValue(types.SetValueMust(types.StringType, []attr.Value{})),
			},
			"folder": schema.StringAttribute{
				MarkdownDescription: "Uid of the folder to file the SLO in. Kloudfuse creates the SLO's alert folder " +
					"inside it (named after the service, or `customSLO` or `metricSLO`). Unset, the alert folder is at the root. " +
					"Needs folder mapping: where it's off, Kloudfuse files the alert folder at the root whatever is set, " +
					"and the provider refuses `folder`.",
				Optional: true,
			},
			"alert_folder_uid": schema.StringAttribute{
				MarkdownDescription: "Uid of the folder that holds the SLO's alert rules.",
				Computed:            true,
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
		},
	}
}

// sloServiceReplace replaces the SLO when its service hash changes; the
// name and labels a data source passes along don't count.
type sloServiceReplace struct{}

func (sloServiceReplace) Description(context.Context) string {
	return "Replaces the SLO when the service changes."
}

func (m sloServiceReplace) MarkdownDescription(ctx context.Context) string { return m.Description(ctx) }

func (sloServiceReplace) PlanModifyObject(ctx context.Context, req planmodifier.ObjectRequest, resp *planmodifier.ObjectResponse) {
	if req.State.Raw.IsNull() || req.Plan.Raw.IsNull() || req.PlanValue.IsUnknown() {
		return
	}
	if serviceHash(req.StateValue) != serviceHash(req.PlanValue) {
		resp.RequiresReplace = true
	}
}

// serviceHash is a service object's hash, or "" (null, unknown, or no hash).
func serviceHash(o types.Object) string {
	if o.IsNull() || o.IsUnknown() {
		return ""
	}
	if h, ok := o.Attributes()["hash"].(types.String); ok {
		return h.ValueString()
	}
	return ""
}

func serviceName(o types.Object) string {
	if o.IsNull() || o.IsUnknown() {
		return ""
	}
	if n, ok := o.Attributes()["name"].(types.String); ok {
		return n.ValueString()
	}
	return ""
}

func (r *SLOResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var m SLOResourceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &m)...)
	if resp.Diagnostics.HasError() || m.Type.IsUnknown() || m.Type.IsNull() {
		return
	}
	typ := m.Type.ValueString()
	set := func(v attr.Value) bool { return !v.IsNull() }
	// A blank string counts as missing: the input leaves empty fields out.
	need := func(p string, v attr.Value, why string) {
		if sv, ok := v.(types.String); ok && !sv.IsUnknown() && strings.TrimSpace(sv.ValueString()) == "" {
			resp.Diagnostics.AddAttributeError(path.Root(p), "Missing "+p, why)
			return
		}
		if v.IsNull() {
			resp.Diagnostics.AddAttributeError(path.Root(p), "Missing "+p, why)
		}
	}
	refuse := func(p string, v attr.Value, why string) {
		if set(v) {
			resp.Diagnostics.AddAttributeError(path.Root(p), "Unexpected "+p, why)
		}
	}
	switch typ {
	case sloTypeAvailability, sloTypeLatency:
		need("service", m.Service, typ+" SLOs are for an APM service: set service, for example to a kloudfuse_apm_service data source.")
		if !m.Service.IsNull() && !m.Service.IsUnknown() && serviceHash(m.Service) == "" {
			resp.Diagnostics.AddAttributeError(path.Root("service"), "Missing service hash",
				"An SLO keys its service by hash. Use a kloudfuse_apm_service data source, which sets it.")
		}
		refuse("good_events_query", m.GoodEventsQuery, "SLI queries are for Custom and Metrics SLOs.")
		refuse("total_events_query", m.TotalEventsQuery, "SLI queries are for Custom and Metrics SLOs.")
		if typ == sloTypeLatency {
			need("latency_threshold", m.LatencyThreshold, "A Latency SLO needs the duration, in milliseconds, above which a request counts as bad.")
		} else {
			refuse("latency_threshold", m.LatencyThreshold, "latency_threshold is for Latency SLOs.")
		}
	case sloTypeCustom, sloTypeMetrics:
		need("good_events_query", m.GoodEventsQuery, "A "+typ+" SLO needs good and total event SLI queries.")
		need("total_events_query", m.TotalEventsQuery, "A "+typ+" SLO needs good and total event SLI queries.")
		refuse("service", m.Service, typ+" SLOs are defined by their SLI queries, not an APM service.")
		refuse("matchers", m.Matchers, "matchers filter an APM service's spans; "+typ+" SLOs have none.")
		refuse("latency_threshold", m.LatencyThreshold, "latency_threshold is for Latency SLOs.")
		for p, v := range map[string]types.String{"good_events_query": m.GoodEventsQuery, "total_events_query": m.TotalEventsQuery} {
			if bad := sloUnknownPlaceholder(v); bad != "" {
				resp.Diagnostics.AddAttributeError(path.Root(p), "Unknown placeholder",
					fmt.Sprintf("%s: Kloudfuse fills only {{.time_window}}, written exactly so, and would leave this in the query.", bad))
			}
		}
	}
	// trace-query-service refuses an objective of 0 or 100 (GetSLOAlertExpr).
	if !m.Objective.IsNull() && !m.Objective.IsUnknown() {
		if o := m.Objective.ValueFloat64(); o <= 0 || o >= 100 {
			resp.Diagnostics.AddAttributeError(path.Root("objective"), "Invalid objective",
				fmt.Sprintf("%v: the objective must be above 0 and below 100.", o))
		}
	}
	if !m.Labels.IsNull() && !m.Labels.IsUnknown() {
		for k := range m.Labels.Elements() {
			switch {
			case !sloLabelKeyRE.MatchString(k):
				resp.Diagnostics.AddAttributeError(path.Root("labels").AtMapKey(k), "Invalid label key",
					fmt.Sprintf("%q: label keys are lowercase letters, digits and underscores, not starting with a digit.", k))
			case sloReservedLabels[k] || strings.HasPrefix(k, "kf_") || strings.HasPrefix(k, "__"):
				resp.Diagnostics.AddAttributeError(path.Root("labels").AtMapKey(k), "Reserved label key",
					fmt.Sprintf("%q is set by Kloudfuse on the SLO's alert rules.", k))
			}
		}
	}
	if !m.Annotations.IsNull() && !m.Annotations.IsUnknown() {
		for k := range m.Annotations.Elements() {
			switch {
			case !sloAnnotationKeyRE.MatchString(k):
				resp.Diagnostics.AddAttributeError(path.Root("annotations").AtMapKey(k), "Invalid annotation key",
					fmt.Sprintf("%q: annotation keys are letters, digits and underscores, not starting with a digit.", k))
			case k == sloKfSourceKey:
				resp.Diagnostics.AddAttributeError(path.Root("annotations").AtMapKey(k), "Reserved annotation key",
					fmt.Sprintf("%q is set by the provider, as the editor sets it.", k))
			}
		}
	}
}

func (r *SLOResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() {
		return
	}
	requirePlanAvailable(ctx, r.client, "kloudfuse_slo", req, resp)
	if req.State.Raw.IsNull() {
		return
	}
	var plan, state SLOResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	// The alert folder follows the parent folder; and one not known yet (its
	// folder couldn't be read) is read back after the edit.
	if !plan.Folder.Equal(state.Folder) || (state.AlertFolderUID.IsNull() && !req.Plan.Raw.Equal(req.State.Raw)) {
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("alert_folder_uid"), types.StringUnknown())...)
	}
	// Whether short windows are enabled is trace-query-service config that
	// no API reports, so a move to 1 can't be checked here, and the
	// replacement deletes the old SLO before the create can be refused.
	if plan.TimeWindow.ValueInt64() == 1 && !state.TimeWindow.IsNull() && state.TimeWindow.ValueInt64() != 1 {
		resp.Diagnostics.AddAttributeWarning(path.Root("time_window"), "Short SLO window not checked",
			fmt.Sprintf("Changing time_window from %d to 1 replaces the SLO: the existing SLO and its alert rules are "+
				"deleted first, and only then does Kloudfuse accept or refuse the 1-day window. If short windows aren't "+
				"enabled on this install, the create fails and the SLO stays deleted until time_window is set back. "+
				"Kloudfuse doesn't report that setting, so the provider can't check it at plan time.", state.TimeWindow.ValueInt64()))
	}
}

func (r *SLOResource) Configure(ctx context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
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

// input is the SLOInput for m, as firebird's SLO editor builds it.
func (m *SLOResourceModel) input(ctx context.Context, diags *diag.Diagnostics) client.SLOInput {
	in := client.SLOInput{
		Name:                m.Name.ValueString(),
		Type:                m.Type.ValueString(),
		ServiceName:         serviceName(m.Service),
		ServiceHash:         serviceHash(m.Service),
		Matchers:            m.Matchers.ValueString(),
		GoodEventsSLIQuery:  m.GoodEventsQuery.ValueString(),
		TotalEventsSLIQuery: m.TotalEventsQuery.ValueString(),
		Objective:           m.Objective.ValueFloat64(),
		Description:         m.Description.ValueString(),
		TimeWindow:          int(m.TimeWindow.ValueInt64()),
		Labels:              stringMap(ctx, m.Labels),
		Annotations:         stringMap(ctx, m.Annotations),
		ContactPoints:       setStrings(ctx, m.ContactPoints, diags),
		FolderUID:           m.Folder.ValueString(),
	}
	if !m.LatencyThreshold.IsNull() {
		v := m.LatencyThreshold.ValueFloat64()
		in.LatencyThreshold = &v
	}
	if in.Annotations == nil {
		in.Annotations = map[string]string{}
	}
	in.Annotations[sloKfSourceKey] = alerts.KfSourceTemplate
	sort.Strings(in.ContactPoints)
	return in
}

func stringMap(ctx context.Context, m types.Map) map[string]string {
	if m.IsNull() || m.IsUnknown() {
		return nil
	}
	out := map[string]string{}
	_ = m.ElementsAs(ctx, &out, false)
	return out
}

func (r *SLOResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan SLOResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	in := plan.input(ctx, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	slo, err := r.client.CreateSLO(ctx, in)
	if err != nil {
		resp.Diagnostics.AddError("Failed to create SLO", err.Error())
		return
	}
	plan.ID = types.StringValue(slo.ID)
	// createSLO answers the window it stored, which isn't always the one
	// asked for: without short windows, 1 is stored as 7.
	if int64(slo.TimeWindow) != plan.TimeWindow.ValueInt64() {
		if !r.rollback(ctx, slo.ID, &resp.Diagnostics, path.Root("time_window"), "SLO time window not supported",
			fmt.Sprintf("Kloudfuse stored time_window = %d as %d: short (1 day) windows aren't enabled on this install. "+
				"Use 7 or 30.", plan.TimeWindow.ValueInt64(), slo.TimeWindow)) {
			plan.TimeWindow = types.Int64Value(int64(slo.TimeWindow))
			plan.AlertFolderUID = types.StringNull()
			plan.Managed = types.BoolValue(false)
			resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
		}
		return
	}
	// createSLO's alertFolder is the alert folder's title, and it has no
	// folderUid: read the SLO back for the alert folder's uid, as the next
	// refresh will see it.
	readBack, ok := r.readBack(ctx, &plan, &resp.Diagnostics)
	if ok && !readBack.Folder.Equal(plan.Folder) {
		if !r.rollback(ctx, slo.ID, &resp.Diagnostics, path.Root("folder"), "SLO folder not supported", sloFolderIgnored(plan.Folder, readBack.Folder)) {
			readBack.Managed = types.BoolValue(false)
			resp.Diagnostics.Append(resp.State.Set(ctx, &readBack)...)
		}
		return
	}
	if ok {
		plan.AlertFolderUID = readBack.AlertFolderUID
	} else {
		plan.AlertFolderUID = types.StringNull()
	}
	plan.Managed = lockAfterCreate(ctx, r.client, client.ManagedTypeSLO, slo.ID, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

// readBack reads the SLO m names (after a create or edit) and returns m as
// the next refresh will see it, and whether it could; a failure is a warning.
func (r *SLOResource) readBack(ctx context.Context, m *SLOResourceModel, diags *diag.Diagnostics) (SLOResourceModel, bool) {
	got := *m
	slo, err := r.client.GetSLO(ctx, m.ID.ValueString())
	if err == nil && (slo == nil || slo.ID == "") {
		err = fmt.Errorf("getSLO returned no SLO")
	}
	if err != nil {
		diags.AddWarning("Couldn't read the SLO back",
			fmt.Sprintf("SLO %s was saved, but couldn't be read back for its alert folder uid, so alert_folder_uid "+
				"is unknown until the next refresh: %s", m.ID.ValueString(), err))
		return got, false
	}
	diags.Append(r.applySLO(ctx, &got, slo)...)
	return got, true
}

// rollback deletes an SLO just created that can't converge with its
// configuration, reports why, and returns whether the delete worked. If it
// didn't, the caller saves the SLO in state as it is: with the error,
// Terraform keeps it tainted and the next apply replaces it, instead of
// leaving an SLO and its alert rules that nothing tracks.
func (r *SLOResource) rollback(ctx context.Context, id string, diags *diag.Diagnostics, attr path.Path, summary, detail string) bool {
	err := r.client.DeleteSLO(ctx, id)
	if err != nil {
		detail += fmt.Sprintf(" Deleting the SLO it created (%s) failed too (%s), so it's saved in state as it is, "+
			"and the next apply replaces it.", id, err)
	} else {
		detail += " The SLO it created was deleted."
	}
	diags.AddAttributeError(attr, summary, detail)
	return err == nil
}

// sloFolderIgnored explains a folder Kloudfuse didn't file the SLO in.
func sloFolderIgnored(want, got types.String) string {
	where := "at the root"
	if !got.IsNull() && got.ValueString() != "" {
		where = "in folder " + got.ValueString()
	}
	return fmt.Sprintf("Kloudfuse filed the SLO's alert folder %s, not in folder %q: folder mapping is off on this "+
		"install, and it ignores folder. Remove folder from the configuration.", where, want.ValueString())
}

func (r *SLOResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state SLOResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	slo, err := r.client.GetSLO(ctx, state.ID.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Failed to read SLO", err.Error())
		return
	}
	if slo == nil {
		resp.State.RemoveResource(ctx)
		return
	}
	if slo.ID == "" {
		// trace-query-service answers an empty SLO, not NOT_FOUND, when SLOs
		// are disabled: that isn't a deleted SLO.
		resp.Diagnostics.AddError("Failed to read SLO",
			fmt.Sprintf("trace-query-service returned an empty SLO for %s: SLOs may be disabled on this install.", state.ID.ValueString()))
		return
	}
	resp.Diagnostics.Append(r.applySLO(ctx, &state, slo)...)
	state.Managed = readLocked(ctx, r.client, client.ManagedTypeSLO, slo.ID, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

// applySLO copies a read SLO into m, keeping m's own form where the server's
// means the same: the service object a data source passed (same hash), and
// empty maps or sets as configured.
func (r *SLOResource) applySLO(ctx context.Context, m *SLOResourceModel, slo *client.SLO) (diags diag.Diagnostics) {
	m.ID = types.StringValue(slo.ID)
	m.Name = types.StringValue(slo.Name)
	m.Type = types.StringValue(slo.Type)
	if slo.Service == nil || slo.Service.Hash == "" {
		m.Service = types.ObjectNull(apmServiceAttrTypes)
	} else if serviceHash(m.Service) != slo.Service.Hash {
		m.Service = types.ObjectValueMust(apmServiceAttrTypes, map[string]attr.Value{
			"name":   types.StringValue(slo.Service.Name),
			"labels": types.MapValueMust(types.StringType, map[string]attr.Value{}),
			"hash":   types.StringValue(slo.Service.Hash),
		})
	}
	// The input leaves empty strings out, so "" reads back as null: keep a
	// configured "".
	m.Matchers = keepEmpty(m.Matchers, optionalStringPtr(slo.Matchers))
	m.Description = keepEmpty(m.Description, optionalStringPtr(slo.Description))
	m.GoodEventsQuery = keepEmpty(m.GoodEventsQuery, optionalStringPtr(slo.GoodEventsSLIQuery))
	m.TotalEventsQuery = keepEmpty(m.TotalEventsQuery, optionalStringPtr(slo.TotalEventsSLIQuery))
	if slo.LatencyThreshold == nil {
		m.LatencyThreshold = types.Float64Null()
	} else {
		m.LatencyThreshold = types.Float64Value(*slo.LatencyThreshold)
	}
	m.Objective = types.Float64Value(slo.Objective)
	// An SLO saved before time windows has none (0), which trace-query-service
	// evaluates as 7 days.
	if slo.TimeWindow == 0 {
		m.TimeWindow = types.Int64Value(7)
	} else {
		m.TimeWindow = types.Int64Value(int64(slo.TimeWindow))
	}
	m.Labels = stringMapValue(m.Labels, slo.Labels, "")
	m.Annotations = stringMapValue(m.Annotations, slo.Annotations, sloKfSourceKey)
	cps := make([]attr.Value, 0, len(slo.ContactPoints))
	for _, cp := range slo.ContactPoints {
		cps = append(cps, types.StringValue(cp))
	}
	m.ContactPoints = types.SetValueMust(types.StringType, cps)

	// getSLO's folderUid is the SLO's own alert folder, which Kloudfuse
	// creates inside the configured folder.
	alertFolder := ""
	if slo.FolderUID != nil {
		alertFolder = *slo.FolderUID
	}
	if alertFolder == "" {
		// No folder information (the alert's folder couldn't be read): keep
		// what's in state. alertFolder is the folder's title, not its uid.
		if m.AlertFolderUID.IsUnknown() {
			m.AlertFolderUID = types.StringNull()
		}
		return diags
	}
	m.AlertFolderUID = types.StringValue(alertFolder)
	if !m.Folder.IsNull() && m.Folder.ValueString() == alertFolder {
		return diags
	}
	f, err := r.client.GetFolder(ctx, alertFolder)
	if err != nil {
		diags.AddWarning("Couldn't read the SLO's alert folder",
			fmt.Sprintf("Folder %s, which holds SLO %q's alert rules, couldn't be read, so changes to the SLO's folder aren't detected: %s", alertFolder, slo.Name, err))
		return diags
	}
	if f.ParentUID == "" {
		m.Folder = keepEmpty(m.Folder, types.StringNull())
	} else {
		m.Folder = types.StringValue(f.ParentUID)
	}
	return diags
}

// keepEmpty is server, or current when current is "" and server is null.
func keepEmpty(current, server types.String) types.String {
	if server.IsNull() && !current.IsNull() && !current.IsUnknown() && current.ValueString() == "" {
		return current
	}
	return server
}

func optionalStringPtr(s *string) types.String {
	if s == nil || *s == "" {
		return types.StringNull()
	}
	return types.StringValue(*s)
}

// stringMapValue is server as a string map, without the drop key; an empty
// one keeps current's form (null or empty).
func stringMapValue(current types.Map, server map[string]any, drop string) types.Map {
	vals := map[string]attr.Value{}
	for k, v := range server {
		if k == drop {
			continue
		}
		vals[k] = types.StringValue(fmt.Sprint(v))
	}
	if len(vals) == 0 && (current.IsNull() || len(current.Elements()) == 0) {
		if current.IsUnknown() {
			return types.MapNull(types.StringType)
		}
		return current
	}
	return types.MapValueMust(types.StringType, vals)
}

func (r *SLOResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state SLOResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	id := state.ID.ValueString()
	in := plan.input(ctx, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	// The window can't change in place (it replaces), and an SLO saved
	// before windows existed has 0 stored, which editSLO would refuse to
	// "change" to the 7 it's read as: leave it out.
	in.TimeWindow = 0
	if _, err := r.client.EditSLO(ctx, id, in); err != nil {
		resp.Diagnostics.AddError("Failed to update SLO", err.Error())
		return
	}
	plan.ID = state.ID
	// editSLO, like createSLO, answers the alert folder's title and no uid.
	readBack, ok := r.readBack(ctx, &plan, &resp.Diagnostics)
	if ok && !readBack.Folder.Equal(plan.Folder) {
		resp.Diagnostics.AddAttributeError(path.Root("folder"), "SLO folder not supported", sloFolderIgnored(plan.Folder, readBack.Folder))
		return
	}
	plan.AlertFolderUID = readBack.AlertFolderUID
	if plan.AlertFolderUID.IsUnknown() {
		plan.AlertFolderUID = types.StringNull()
	}
	plan.Managed = lockObject(ctx, r.client, client.ManagedTypeSLO, id, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *SLOResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state SLOResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	id := state.ID.ValueString()
	if err := r.client.DeleteSLO(ctx, id); err != nil {
		resp.Diagnostics.AddError("Failed to delete SLO", err.Error())
		return
	}
	if err := r.client.DetachManagedObject(ctx, client.ManagedTypeSLO, id); err != nil {
		resp.Diagnostics.AddWarning("Failed to remove the SLO's Managed by Terraform marker",
			fmt.Sprintf("SLO %s was deleted, but its marker in user-mgmt-service wasn't removed: %s", id, err))
	}
}

// ImportState takes the SLO's id.
func (r *SLOResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	if !validNameID(req.ID) || strings.TrimSpace(req.ID) != req.ID {
		resp.Diagnostics.AddError("Invalid import ID", fmt.Sprintf("Expected an SLO id, without \"/\" or surrounding whitespace, got %q.", req.ID))
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), req.ID)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("contact_points"), types.SetValueMust(types.StringType, []attr.Value{}))...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("time_window"), types.Int64Value(7))...)
}

// sloUnknownPlaceholder returns the first placeholder in q other than
// {{.time_window}}, which trace-query-service replaces literally (so a
// spaced or different one stays in the query and breaks it), or "".
func sloUnknownPlaceholder(q types.String) string {
	if q.IsNull() || q.IsUnknown() {
		return ""
	}
	for _, m := range sloTemplateRE.FindAllString(q.ValueString(), -1) {
		if m != "{{.time_window}}" {
			return m
		}
	}
	return ""
}
