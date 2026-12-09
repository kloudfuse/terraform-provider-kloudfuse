package provider

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-framework-validators/listvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/setvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/listdefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringdefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
	prommodel "github.com/prometheus/common/model"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

var (
	_ resource.Resource                   = &MetricShapingRuleResource{}
	_ resource.ResourceWithConfigure      = &MetricShapingRuleResource{}
	_ resource.ResourceWithImportState    = &MetricShapingRuleResource{}
	_ resource.ResourceWithModifyPlan     = &MetricShapingRuleResource{}
	_ resource.ResourceWithValidateConfig = &MetricShapingRuleResource{}
)

// Source metric types, aggregations and label operations, as
// config-mgmt-service's enums name them.
const (
	shapingCounter          = "COUNTER"
	shapingGauge            = "GAUGE"
	shapingNativeHistogram  = "NATIVE_HISTOGRAM"
	shapingClassicHistogram = "CLASSIC_HISTOGRAM"

	shapingBy      = "BY"
	shapingWithout = "WITHOUT"

	shapingOpRegex    = "REGEX"
	shapingOpNotRegex = "NOT_REGEX"

	shapingMaxFilters        = 10
	shapingMaxFilterValueLen = 1024
	shapingMinInterval       = 10 * time.Second
	shapingMaxInterval       = time.Hour
)

var (
	shapingSourceTypes  = []string{shapingCounter, shapingGauge, shapingClassicHistogram, shapingNativeHistogram}
	shapingAggregations = []string{"SUM", "AVG", "MIN", "MAX", "COUNT", "P50", "P90", "P95", "P99"}
	shapingFilterOps    = []string{"EQUALS", "NOT_EQUALS", shapingOpRegex, shapingOpNotRegex}
	// shapingPercentiles are the aggregations only histograms have.
	shapingPercentiles = map[string]bool{"P50": true, "P90": true, "P95": true, "P99": true}
	// promMetricNameRE is a Prometheus metric name (the legacy scheme,
	// which config-mgmt-service and the rulemanager check).
	promMetricNameRE = regexp.MustCompile(`^[a-zA-Z_:][a-zA-Z0-9_:]*$`)
	// promLabelNameRE is a Prometheus label name (legacy scheme).
	promLabelNameRE = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)
	// shapingRuleIDRE is a rule id: config-mgmt-service mints UUIDs.
	shapingRuleIDRE = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

	shapingFilterAttrTypes = map[string]attr.Type{"label": types.StringType, "op": types.StringType, "value": types.StringType}
	shapingFilterType      = types.ObjectType{AttrTypes: shapingFilterAttrTypes}
)

// NewMetricShapingRuleResource returns the kloudfuse_metric_shaping_rule resource.
func NewMetricShapingRuleResource() resource.Resource { return &MetricShapingRuleResource{} }

// MetricShapingRuleResource manages a metric shaping rule in config-mgmt-service.
type MetricShapingRuleResource struct {
	client *client.Client
}

// MetricShapingRuleResourceModel is the resource's state.
type MetricShapingRuleResourceModel struct {
	ID                    types.String `tfsdk:"id"`
	DestinationMetricName types.String `tfsdk:"destination_metric_name"`
	SourceMetricName      types.String `tfsdk:"source_metric_name"`
	SourceMetricType      types.String `tfsdk:"source_metric_type"`
	Aggregations          types.Set    `tfsdk:"aggregations"`
	Labels                types.List   `tfsdk:"labels"`
	LabelOperation        types.String `tfsdk:"label_operation"`
	Filters               types.List   `tfsdk:"filters"`
	Folder                types.String `tfsdk:"folder"`
	Interval              types.String `tfsdk:"interval"`
	KeepOriginal          types.Bool   `tfsdk:"keep_original"`
	Enabled               types.Bool   `tfsdk:"enabled"`
	Managed               types.Bool   `tfsdk:"managed"`
}

type shapingFilterModel struct {
	Label types.String `tfsdk:"label"`
	Op    types.String `tfsdk:"op"`
	Value types.String `tfsdk:"value"`
}

func (r *MetricShapingRuleResource) Metadata(ctx context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_metric_shaping_rule"
}

func (r *MetricShapingRuleResource) Schema(ctx context.Context, req resource.SchemaRequest, resp *resource.SchemaResponse) {
	replace := []planmodifier.String{stringplanmodifier.RequiresReplace()}
	resp.Schema = schema.Schema{
		MarkdownDescription: "A metric shaping rule, as the Shaping Rules screen creates it: Kloudfuse rolls a " +
			"high-cardinality source metric up, by or without some labels, into one output metric per aggregation, " +
			"named `<destination_metric_name>:<aggregation>` (for example `http_requests:sum`). Unless " +
			"`keep_original` is set, the original series are dropped. `destination_metric_name`, " +
			"`source_metric_name` and `source_metric_type` can't be changed in place; changing one replaces the rule.",
		Attributes: map[string]schema.Attribute{
			"managed": managedAttribute(),
			"id": schema.StringAttribute{
				MarkdownDescription: "The rule's id (a UUID), and its import ID.",
				Computed:            true,
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"destination_metric_name": schema.StringAttribute{
				MarkdownDescription: "Base name of the output metrics, a Prometheus metric name. Each aggregation " +
					"records `<destination_metric_name>:<aggregation>`. Unique across rules. Changing it replaces the rule.",
				Required:      true,
				Validators:    []validator.String{stringvalidator.RegexMatches(promMetricNameRE, "must be a Prometheus metric name: letters, digits, underscores and colons, not starting with a digit")},
				PlanModifiers: replace,
			},
			"source_metric_name": schema.StringAttribute{
				MarkdownDescription: "The metric to roll up. Changing it replaces the rule.",
				Required:            true,
				Validators:          []validator.String{stringvalidator.RegexMatches(promMetricNameRE, "must be a Prometheus metric name: letters, digits, underscores and colons, not starting with a digit")},
				PlanModifiers:       replace,
			},
			"source_metric_type": schema.StringAttribute{
				MarkdownDescription: "The source metric's type: `COUNTER`, `GAUGE`, `CLASSIC_HISTOGRAM` or " +
					"`NATIVE_HISTOGRAM`. Changing it replaces the rule.",
				Required:      true,
				Validators:    []validator.String{stringvalidator.OneOf(shapingSourceTypes...)},
				PlanModifiers: replace,
			},
			"aggregations": schema.SetAttribute{
				MarkdownDescription: "Aggregations to record, one output metric each: `SUM`, `AVG`, `MIN`, `MAX` and " +
					"`COUNT` for counters and gauges; `SUM` and the percentiles `P50`, `P90`, `P95`, `P99` for classic " +
					"histograms; only the percentiles for native histograms.",
				Required:    true,
				ElementType: types.StringType,
				Validators: []validator.Set{
					setvalidator.SizeAtLeast(1),
					setvalidator.ValueStringsAre(stringvalidator.OneOf(shapingAggregations...)),
				},
			},
			"label_operation": schema.StringAttribute{
				MarkdownDescription: "`BY` keeps only the `labels` (aggregating the others away); `WITHOUT` drops the " +
					"`labels` and keeps the others. A histogram rule with `WITHOUT` needs a percentile aggregation, and " +
					"`SUM` of a classic histogram needs `BY`.",
				Required:   true,
				Validators: []validator.String{stringvalidator.OneOf(shapingBy, shapingWithout)},
			},
			"labels": schema.ListAttribute{
				MarkdownDescription: "Label names that `label_operation` keeps or drops. Empty (the default) with `BY` " +
					"aggregates every series into one.",
				Optional:    true,
				Computed:    true,
				ElementType: types.StringType,
				Default:     listdefault.StaticValue(types.ListValueMust(types.StringType, []attr.Value{})),
				Validators: []validator.List{
					listvalidator.UniqueValues(),
					listvalidator.ValueStringsAre(stringvalidator.RegexMatches(promLabelNameRE, "must be a Prometheus label name: letters, digits and underscores, not starting with a digit")),
				},
			},
			"filters": schema.ListNestedAttribute{
				MarkdownDescription: "Label matchers, all of which a series must match for the rule to apply to it. " +
					"Empty (the default), the rule applies to every series of the source metric. At most 10.",
				Optional: true,
				Computed: true,
				Default:  listdefault.StaticValue(types.ListValueMust(shapingFilterType, []attr.Value{})),
				Validators: []validator.List{
					listvalidator.SizeAtMost(shapingMaxFilters),
					listvalidator.UniqueValues(),
				},
				NestedObject: schema.NestedAttributeObject{
					Attributes: map[string]schema.Attribute{
						"label": schema.StringAttribute{
							MarkdownDescription: "Label name. Labels starting with `__`, and `le`, can't be filtered on.",
							Required:            true,
							Validators: []validator.String{
								stringvalidator.RegexMatches(promLabelNameRE, "must be a Prometheus label name: letters, digits and underscores, not starting with a digit"),
								stringvalidator.NoneOf("le"),
								stringvalidator.RegexMatches(regexp.MustCompile(`^(?:[^_]|_$|_[^_])`), "must not start with \"__\": those labels are reserved"),
							},
						},
						"op": schema.StringAttribute{
							MarkdownDescription: "`EQUALS` (`=`), `NOT_EQUALS` (`!=`), `REGEX` (`=~`) or `NOT_REGEX` (`!~`).",
							Required:            true,
							Validators:          []validator.String{stringvalidator.OneOf(shapingFilterOps...)},
						},
						"value": schema.StringAttribute{
							MarkdownDescription: "Value, or for `REGEX` and `NOT_REGEX` a fully anchored regex that " +
								"doesn't match the empty string (`.*` with `REGEX` excepted). An absent label counts as `\"\"`.",
							Required:   true,
							Validators: []validator.String{stringvalidator.LengthAtMost(shapingMaxFilterValueLen)},
						},
					},
				},
			},
			"folder": schema.StringAttribute{
				MarkdownDescription: "Uid of the folder that owns the rule, for example `kloudfuse_folder.metrics.uid`.",
				Required:            true,
				Validators:          []validator.String{stringvalidator.LengthAtLeast(1)},
			},
			"interval": schema.StringAttribute{
				MarkdownDescription: "Evaluation interval, a Prometheus duration from `10s` to `1h`. Defaults to `1m`.",
				Optional:            true,
				Computed:            true,
				Default:             stringdefault.StaticString("1m"),
			},
			"keep_original": schema.BoolAttribute{
				MarkdownDescription: "Keep the original series as well as the rollup. Defaults to `false`: the " +
					"original series are dropped. All enabled rules on one source metric must agree on it.",
				Optional: true,
				Computed: true,
				Default:  booldefault.StaticBool(false),
			},
			"enabled": schema.BoolAttribute{
				MarkdownDescription: "Whether the rule is evaluated. `false` pauses it, as Pause in the UI does. Defaults to `true`.",
				Optional:            true,
				Computed:            true,
				Default:             booldefault.StaticBool(true),
			},
		},
	}
}

func (r *MetricShapingRuleResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var m MetricShapingRuleResourceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &m)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if !m.Interval.IsNull() && !m.Interval.IsUnknown() {
		if msg := shapingIntervalProblem(m.Interval.ValueString()); msg != "" {
			resp.Diagnostics.AddAttributeError(path.Root("interval"), "Invalid interval", msg)
		}
	}
	if !m.Filters.IsNull() && !m.Filters.IsUnknown() {
		var filters []shapingFilterModel
		resp.Diagnostics.Append(m.Filters.ElementsAs(ctx, &filters, false)...)
		for i, f := range filters {
			if msg := shapingFilterRegexProblem(f); msg != "" {
				resp.Diagnostics.AddAttributeError(path.Root("filters").AtListIndex(i).AtName("value"), "Invalid filter regex", msg)
			}
		}
	}
	// The rulemanager's rules for which aggregations a source type has
	// (query-service synthesizeAggregationExpr skips the others), and
	// config-mgmt-service's histogram WITHOUT rule.
	if m.SourceMetricType.IsUnknown() || m.SourceMetricType.IsNull() || m.Aggregations.IsUnknown() || m.Aggregations.IsNull() {
		return
	}
	typ := m.SourceMetricType.ValueString()
	aggs := setStrings(ctx, m.Aggregations, &resp.Diagnostics)
	for _, a := range aggs {
		if a == "" {
			continue
		}
		var why string
		switch {
		case shapingPercentiles[a] && typ != shapingClassicHistogram && typ != shapingNativeHistogram:
			why = fmt.Sprintf("%s is a percentile, which only histograms have. A %s has SUM, AVG, MIN, MAX and COUNT.", a, typ)
		case !shapingPercentiles[a] && typ == shapingNativeHistogram:
			why = fmt.Sprintf("A native histogram has only percentile aggregations (P50, P90, P95, P99), not %s.", a)
		case !shapingPercentiles[a] && typ == shapingClassicHistogram && a != "SUM":
			why = fmt.Sprintf("A classic histogram has SUM and the percentiles; %s wouldn't keep its histogram shape.", a)
		}
		if why != "" {
			resp.Diagnostics.AddAttributeError(path.Root("aggregations"), "Aggregation not valid for "+typ, why)
		}
	}
	if m.LabelOperation.IsUnknown() || m.LabelOperation.ValueString() != shapingWithout {
		return
	}
	if typ != shapingClassicHistogram && typ != shapingNativeHistogram {
		return
	}
	hasPercentile, hasSum := false, false
	for _, a := range aggs {
		hasPercentile = hasPercentile || shapingPercentiles[a]
		hasSum = hasSum || a == "SUM"
	}
	if !hasPercentile {
		resp.Diagnostics.AddAttributeError(path.Root("label_operation"), "WITHOUT needs a percentile",
			"A histogram rule with label_operation WITHOUT needs at least one percentile aggregation (P50, P90, P95 or P99).")
	}
	if hasSum && typ == shapingClassicHistogram {
		resp.Diagnostics.AddAttributeError(path.Root("label_operation"), "SUM of a classic histogram needs BY",
			"SUM of a classic histogram must keep the le label, so it needs label_operation BY.")
	}
}

// shapingIntervalProblem is why s isn't a valid interval, or "".
func shapingIntervalProblem(s string) string {
	d, err := prommodel.ParseDuration(s)
	if err != nil {
		return fmt.Sprintf("%q isn't a Prometheus duration, such as 30s, 1m or 5m.", s)
	}
	if time.Duration(d) < shapingMinInterval || time.Duration(d) > shapingMaxInterval {
		return fmt.Sprintf("%q: the interval must be between 10s and 1h.", s)
	}
	return ""
}

// shapingFilterRegexProblem is why a REGEX or NOT_REGEX filter's value is
// refused (config-mgmt-service's validateMetricShapingRuleFilters), or "".
func shapingFilterRegexProblem(f shapingFilterModel) string {
	if f.Op.IsUnknown() || f.Value.IsUnknown() || f.Value.IsNull() {
		return ""
	}
	op, v := f.Op.ValueString(), f.Value.ValueString()
	if op != shapingOpRegex && op != shapingOpNotRegex {
		return ""
	}
	re, err := regexp.Compile("^(?s:" + v + ")$")
	if err != nil {
		return fmt.Sprintf("%q isn't a valid regex: %s", v, err)
	}
	if re.MatchString("") && (op != shapingOpRegex || v != ".*") {
		return fmt.Sprintf("%q matches the empty string, so it would match series without the label, which the "+
			"rollup can't select. Anchor it to non-empty values, or use EQUALS or NOT_EQUALS \"\".", v)
	}
	return ""
}

func (r *MetricShapingRuleResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() {
		return
	}
	requireAvailable(ctx, r.client, "kloudfuse_metric_shaping_rule", kindResource, &resp.Diagnostics)
}

func (r *MetricShapingRuleResource) Configure(ctx context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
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

// input is the rule's create (and, without the create-only fields, update) input.
func (m *MetricShapingRuleResourceModel) input(ctx context.Context, diags *diag.Diagnostics) client.MetricShapingRuleInput {
	in := client.MetricShapingRuleInput{
		DestinationMetricName: m.DestinationMetricName.ValueString(),
		SourceMetricName:      m.SourceMetricName.ValueString(),
		SourceMetricType:      m.SourceMetricType.ValueString(),
		Aggregations:          setStrings(ctx, m.Aggregations, diags),
		Labels:                []string{},
		LabelOperation:        m.LabelOperation.ValueString(),
		Filters:               []client.MetricShapingFilter{},
		FolderID:              m.Folder.ValueString(),
		Interval:              m.Interval.ValueString(),
		KeepOriginal:          m.KeepOriginal.ValueBool(),
	}
	// Aggregations in enum order, so requests are stable.
	order := map[string]int{}
	for i, a := range shapingAggregations {
		order[a] = i
	}
	sort.Slice(in.Aggregations, func(i, j int) bool { return order[in.Aggregations[i]] < order[in.Aggregations[j]] })
	if !m.Labels.IsNull() && !m.Labels.IsUnknown() {
		diags.Append(m.Labels.ElementsAs(ctx, &in.Labels, false)...)
	}
	if !m.Filters.IsNull() && !m.Filters.IsUnknown() {
		var fs []shapingFilterModel
		diags.Append(m.Filters.ElementsAs(ctx, &fs, false)...)
		for _, f := range fs {
			in.Filters = append(in.Filters, client.MetricShapingFilter{Label: f.Label.ValueString(), Op: f.Op.ValueString(), Value: f.Value.ValueString()})
		}
	}
	return in
}

// applyRule copies a read rule into m.
func applyRule(m *MetricShapingRuleResourceModel, rule *client.MetricShapingRule) {
	m.ID = types.StringValue(rule.ID)
	m.DestinationMetricName = types.StringValue(rule.DestinationMetricName)
	m.SourceMetricName = types.StringValue(rule.SourceMetricName)
	m.SourceMetricType = types.StringValue(rule.SourceMetricType)
	aggs := make([]attr.Value, 0, len(rule.Aggregations))
	for _, a := range rule.Aggregations {
		aggs = append(aggs, types.StringValue(a))
	}
	m.Aggregations = types.SetValueMust(types.StringType, aggs)
	labels := make([]attr.Value, 0, len(rule.Labels))
	for _, l := range rule.Labels {
		labels = append(labels, types.StringValue(l))
	}
	m.Labels = types.ListValueMust(types.StringType, labels)
	m.LabelOperation = types.StringValue(rule.LabelOperation)
	filters := make([]attr.Value, 0, len(rule.Filters))
	for _, f := range rule.Filters {
		filters = append(filters, types.ObjectValueMust(shapingFilterAttrTypes, map[string]attr.Value{
			"label": types.StringValue(f.Label), "op": types.StringValue(f.Op), "value": types.StringValue(f.Value),
		}))
	}
	m.Filters = types.ListValueMust(shapingFilterType, filters)
	m.Folder = types.StringValue(rule.FolderID)
	m.Interval = types.StringValue(rule.Interval)
	m.KeepOriginal = types.BoolValue(rule.KeepOriginal)
	m.Enabled = types.BoolValue(rule.Enabled)
}

// shapingWriteError is a write's error detail. The lock's refusal can only
// reach the provider if something on the way drops its managed-by header.
func shapingWriteError(err error) string {
	if client.IsConfigManagedByTerraform(err) {
		return err.Error() + "\n\nThe rule is locked as Managed by Terraform, and the request reached " +
			"config-mgmt-service without the provider's X-Kloudfuse-Managed-By header. Check that no proxy between " +
			"Terraform and Kloudfuse strips it."
	}
	return err.Error()
}

func (r *MetricShapingRuleResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan MetricShapingRuleResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	in := plan.input(ctx, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	// New rules are created enabled. A paused one is created keeping the
	// originals, so that until the pause lands it doesn't drop the source's
	// series, then paused, then given its own keep_original. Only when an
	// enabled rule on the source already drops them (keep_original = false)
	// must it agree with that rule: the server refuses enabled rules that
	// disagree.
	wantKeep := in.KeepOriginal
	if !plan.Enabled.ValueBool() {
		in.KeepOriginal = true
		other, err := r.client.EnabledMetricShapingRuleOnSource(ctx, in.SourceMetricName)
		if err != nil {
			resp.Diagnostics.AddError("Failed to list metric shaping rules", err.Error())
			return
		}
		if other != nil {
			in.KeepOriginal = other.KeepOriginal
		}
	}
	rule, err := r.client.CreateMetricShapingRule(ctx, in)
	if err != nil {
		resp.Diagnostics.AddError("Failed to create metric shaping rule", shapingWriteError(err))
		return
	}
	plan.ID = types.StringValue(rule.ID)
	// A failed follow-up is an error, and the rule must not stay live
	// against a plan that paused it: it's deleted again. Only if that fails
	// too is it saved as it is (tainted), for the next apply to replace.
	fail := func(summary, detail string) {
		err := r.client.DeleteMetricShapingRule(ctx, rule.ID)
		if err == nil {
			resp.Diagnostics.AddError(summary, detail+" The rule was deleted again; the next apply creates it.")
			return
		}
		resp.Diagnostics.AddError(summary, fmt.Sprintf("%s It couldn't be deleted again either (%s), so it's saved in "+
			"state as it is, and the next apply replaces it.", detail, shapingWriteError(err)))
		plan.Enabled = types.BoolValue(rule.Enabled)
		plan.KeepOriginal = types.BoolValue(rule.KeepOriginal)
		plan.Managed = types.BoolValue(false)
		resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
	}
	if !plan.Enabled.ValueBool() && rule.Enabled {
		paused, err := r.client.SetMetricShapingRuleEnabled(ctx, rule.ID, false)
		if err != nil {
			fail("Failed to pause the new metric shaping rule",
				fmt.Sprintf("Rule %s was created (the server creates rules enabled), but couldn't be paused: %s.", rule.ID, shapingWriteError(err)))
			return
		}
		if paused != nil {
			rule = paused
		}
	}
	if rule.KeepOriginal != wantKeep {
		in.KeepOriginal = wantKeep
		updated, err := r.client.UpdateMetricShapingRule(ctx, rule.ID, in)
		if err != nil {
			fail("Failed to set the new metric shaping rule's keep_original",
				fmt.Sprintf("Rule %s was created and paused, but keep_original couldn't be set: %s.", rule.ID, shapingWriteError(err)))
			return
		}
		if updated != nil {
			rule = updated
		}
	}
	plan.Managed = lockAfterCreate(ctx, r.client, client.ManagedTypeMetricShapingRule, rule.ID, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *MetricShapingRuleResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state MetricShapingRuleResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	var rule *client.MetricShapingRule
	var err error
	id := state.ID.ValueString()
	if name := state.DestinationMetricName.ValueString(); name != "" {
		// The lookup is by destination name (unique, and immutable); a rule
		// of that name with another id was made outside Terraform after this
		// one was deleted.
		rule, err = r.client.GetMetricShapingRule(ctx, name)
		if err == nil && rule != nil && id != "" && rule.ID != id {
			rule = nil
		}
	} else {
		// Imported by id.
		rule, err = r.client.FindMetricShapingRule(ctx, id)
	}
	if err != nil {
		resp.Diagnostics.AddError("Failed to read metric shaping rule", err.Error())
		return
	}
	if rule == nil || rule.ID == "" {
		resp.State.RemoveResource(ctx)
		return
	}
	applyRule(&state, rule)
	state.Managed = readLocked(ctx, r.client, client.ManagedTypeMetricShapingRule, rule.ID, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *MetricShapingRuleResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state MetricShapingRuleResourceModel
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
	enable := plan.Enabled.ValueBool()
	toggle := enable != state.Enabled.ValueBool()
	setEnabled := func() bool {
		if _, err := r.client.SetMetricShapingRuleEnabled(ctx, id, enable); err != nil {
			verb := "pause"
			if enable {
				verb = "resume"
			}
			resp.Diagnostics.AddError("Failed to "+verb+" metric shaping rule", shapingWriteError(err))
			return false
		}
		return true
	}
	// Only enabled rules must agree on keep_original, so pause before the
	// update and resume after it: a change that's valid only while paused
	// then goes through.
	if toggle && !enable && !setEnabled() {
		return
	}
	if _, err := r.client.UpdateMetricShapingRule(ctx, id, in); err != nil {
		resp.Diagnostics.AddError("Failed to update metric shaping rule", shapingWriteError(err))
		return
	}
	if toggle && enable && !setEnabled() {
		return
	}
	plan.ID = state.ID
	plan.Managed = lockObject(ctx, r.client, client.ManagedTypeMetricShapingRule, id, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *MetricShapingRuleResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state MetricShapingRuleResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	id := state.ID.ValueString()
	if err := r.client.DeleteMetricShapingRule(ctx, id); err != nil {
		resp.Diagnostics.AddError("Failed to delete metric shaping rule", shapingWriteError(err))
		return
	}
	if err := r.client.DetachManagedObject(ctx, client.ManagedTypeMetricShapingRule, id); err != nil {
		resp.Diagnostics.AddWarning("Failed to remove the metric shaping rule's Managed by Terraform marker",
			fmt.Sprintf("Metric shaping rule %s was deleted, but its marker in user-mgmt-service wasn't removed: %s", id, err))
	}
}

// ImportState takes the rule's id, or its destination metric name.
func (r *MetricShapingRuleResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	switch id := req.ID; {
	case shapingRuleIDRE.MatchString(id):
		resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), strings.ToLower(id))...)
	case promMetricNameRE.MatchString(id):
		resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("destination_metric_name"), id)...)
	default:
		resp.Diagnostics.AddError("Invalid import ID",
			fmt.Sprintf("Expected a metric shaping rule's id (a UUID) or its destination metric name, got %q.", req.ID))
	}
}
