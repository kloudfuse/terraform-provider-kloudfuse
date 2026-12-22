package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/mapdefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/setdefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringdefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/alerts"
	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

var (
	_ resource.Resource                   = &AlertResource{}
	_ resource.ResourceWithConfigure      = &AlertResource{}
	_ resource.ResourceWithImportState    = &AlertResource{}
	_ resource.ResourceWithModifyPlan     = &AlertResource{}
	_ resource.ResourceWithValidateConfig = &AlertResource{}
)

// NewAlertResource returns the kloudfuse_alert resource.
func NewAlertResource() resource.Resource { return &AlertResource{} }

// AlertResource manages an alert rule written exactly as the Kloudfuse alert
// editor writes it (internal/alerts), so it reopens in the editor. Each
// alert lives in a rule group of its own, tf_<uid>, with its warning child.
type AlertResource struct {
	client *client.Client
}

// AlertResourceModel is the resource's state.
type AlertResourceModel struct {
	ID            types.String         `tfsdk:"id"`
	UID           types.String         `tfsdk:"uid"`
	WarningUID    types.String         `tfsdk:"warning_uid"`
	Title         types.String         `tfsdk:"title"`
	Folder        types.String         `tfsdk:"folder"`
	Metrics       *AlertMetricsModel   `tfsdk:"metrics"`
	Logs          *AlertLogsModel      `tfsdk:"logs"`
	APM           *AlertAPMModel       `tfsdk:"apm"`
	Events        *AlertEventsModel    `tfsdk:"events"`
	Traces        *AlertTracesModel    `tfsdk:"traces"`
	Rum           *AlertRumModel       `tfsdk:"rum"`
	Change        *AlertChangeModel    `tfsdk:"change"`
	Outliers      *AlertOutliersModel  `tfsdk:"outliers"`
	Forecast      *AlertForecastModel  `tfsdk:"forecast"`
	Anomaly       *AlertAnomalyModel   `tfsdk:"anomaly"`
	Condition     *AlertConditionModel `tfsdk:"condition"`
	Window        types.String         `tfsdk:"window"`
	EvaluateEvery types.String         `tfsdk:"evaluate_every"`
	NoDataState   types.String         `tfsdk:"no_data_state"`
	ExecErrState  types.String         `tfsdk:"exec_err_state"`
	Warning       *AlertWarningModel   `tfsdk:"warning"`
	ContactPoints types.Set            `tfsdk:"contact_points"`
	Labels        types.Map            `tfsdk:"labels"`
	Annotations   types.Map            `tfsdk:"annotations"`
	Summary       types.String         `tfsdk:"summary"`
	Description   types.String         `tfsdk:"description"`
	RunbookURL    types.String         `tfsdk:"runbook_url"`
	IsPaused      types.Bool           `tfsdk:"is_paused"`
	InSync        types.Bool           `tfsdk:"in_sync"`
	Managed       types.Bool           `tfsdk:"managed"`

	NotificationSettings        *AlertNotificationSettingsModel `tfsdk:"notification_settings"`
	MissingSeriesEvalsToResolve types.Int64                     `tfsdk:"missing_series_evals_to_resolve"`
}

// AlertNotificationSettingsModel is Grafana's simplified routing.
type AlertNotificationSettingsModel struct {
	Receiver            types.String `tfsdk:"receiver"`
	GroupBy             types.List   `tfsdk:"group_by"`
	GroupWait           types.String `tfsdk:"group_wait"`
	GroupInterval       types.String `tfsdk:"group_interval"`
	RepeatInterval      types.String `tfsdk:"repeat_interval"`
	MuteTimeIntervals   types.List   `tfsdk:"mute_time_intervals"`
	ActiveTimeIntervals types.List   `tfsdk:"active_time_intervals"`
}

// AlertFilterModel is one filter block, shared by the GraphQL streams.
type AlertFilterModel struct {
	Attribute types.String `tfsdk:"attribute"`
	Operator  types.String `tfsdk:"operator"`
	Values    types.List   `tfsdk:"values"`
}

// AlertEventsModel is the events stream block.
type AlertEventsModel struct {
	Filters     []AlertFilterModel `tfsdk:"filter"`
	GroupBy     types.List         `tfsdk:"group_by"`
	CountUnique types.String       `tfsdk:"count_unique"`
	Limit       types.Object       `tfsdk:"limit"`
	RollUp      types.String       `tfsdk:"roll_up"`
}

// AlertTracesModel is the traces stream block.
type AlertTracesModel struct {
	SpanFilter types.String       `tfsdk:"span_filter"`
	Filters    []AlertFilterModel `tfsdk:"filter"`
	Aggregate  types.String       `tfsdk:"aggregate"`
	Measure    types.String       `tfsdk:"measure"`
	GroupBy    types.List         `tfsdk:"group_by"`
	ErrorsOnly types.Bool         `tfsdk:"errors_only"`
	Limit      types.Object       `tfsdk:"limit"`
	RollUp     types.String       `tfsdk:"roll_up"`
}

// AlertRumModel is the RUM stream block.
type AlertRumModel struct {
	Application types.String       `tfsdk:"application"`
	EventType   types.String       `tfsdk:"event_type"`
	Filters     []AlertFilterModel `tfsdk:"filter"`
	Aggregate   types.String       `tfsdk:"aggregate"`
	Measure     types.String       `tfsdk:"measure"`
	GroupBy     types.List         `tfsdk:"group_by"`
	Limit       types.Object       `tfsdk:"limit"`
	RollUp      types.String       `tfsdk:"roll_up"`
}

// limitAttrTypes is a GraphQL stream's top/bottom-N limit.
var limitAttrTypes = map[string]attr.Type{"direction": types.StringType, "count": types.Int64Type}

// alertFilterBlock is the filter block the GraphQL streams share; each
// stream validates its own operators.
func alertFilterBlock(operators []string, extra string) schema.ListNestedBlock {
	desc := "A filter. Filters AND together; the values of one filter OR (for `!=` and `!~`, " +
		"exclude them all). Operators: " + "`" + strings.Join(operators, "`, `") + "`."
	if slices.Contains(operators, "exists") {
		desc += " `exists` and `not_exists` test that the attribute is present and take no values."
	}
	if slices.Contains(operators, "search") {
		desc += " `search` and `not_search` match text anywhere in the message and name no attribute: each of " +
			"their values is its own search, so several `search` values must all match (they AND, like separate " +
			"search chips in the editor) and `not_search` excludes each."
	}
	attrDesc := "The attribute (facet or label) to filter on."
	if slices.Contains(operators, "search") {
		attrDesc += " Not set for `search`/`not_search`."
	}
	valuesDesc := "The values to match (one or more)."
	if slices.Contains(operators, "exists") {
		valuesDesc = "The values to match (one or more), or none for `exists`/`not_exists`."
	}
	if slices.Contains(operators, ">=") {
		valuesDesc += " Exactly one for `>=`/`<=`."
	}
	return schema.ListNestedBlock{
		MarkdownDescription: desc + extra,
		NestedObject: schema.NestedBlockObject{
			Attributes: map[string]schema.Attribute{
				"attribute": schema.StringAttribute{
					MarkdownDescription: attrDesc,
					Optional:            true,
				},
				"operator": schema.StringAttribute{
					MarkdownDescription: "The operator.",
					Required:            true,
					Validators:          []validator.String{oneOf(operators)},
				},
				"values": schema.ListAttribute{
					MarkdownDescription: valuesDesc,
					ElementType:         types.StringType,
					Optional:            true,
				},
			},
		},
	}
}

// filtersOf reads filter blocks, adding their values to vals (the unknown check).
func filtersOf(ctx context.Context, blocks []AlertFilterModel, vals []attr.Value, diags *diag.Diagnostics) ([]alerts.Filter, []attr.Value) {
	var out []alerts.Filter
	for _, f := range blocks {
		vals = append(vals, f.Attribute, f.Operator, f.Values)
		filter := alerts.Filter{Attribute: strVal(f.Attribute), Operator: strVal(f.Operator)}
		if !unknown(f.Values) && !f.Values.IsNull() {
			diags.Append(f.Values.ElementsAs(ctx, &filter.Values, false)...)
		}
		out = append(out, filter)
	}
	return out, vals
}

// limitOf reads a limit object (nil when null or unknown).
func limitOf(o types.Object) *alerts.EventsLimit {
	if unknown(o) || o.IsNull() {
		return nil
	}
	l := &alerts.EventsLimit{}
	if d, ok := o.Attributes()["direction"].(types.String); ok {
		l.Direction = strVal(d)
	}
	if c, ok := o.Attributes()["count"].(types.Int64); ok {
		l.Count = int(c.ValueInt64())
	}
	return l
}

// filterModels writes filter blocks.
func filterModels(filters []alerts.Filter) []AlertFilterModel {
	var out []AlertFilterModel
	for _, f := range filters {
		values := types.ListNull(types.StringType)
		if len(f.Values) > 0 {
			values = stringListOf(f.Values)
		}
		out = append(out, AlertFilterModel{Attribute: optionalString(f.Attribute), Operator: types.StringValue(f.Operator), Values: values})
	}
	return out
}

// AlertAPMModel is the APM stream block.
type AlertAPMModel struct {
	Service         types.Object `tfsdk:"service"`
	KPI             types.String `tfsdk:"kpi"`
	Filters         types.Map    `tfsdk:"filters"`
	NativeHistogram types.Bool   `tfsdk:"native_histogram"`
}

// apmServiceAttrTypes is apm.service's object type: what
// kloudfuse_apm_service returns, less its other attributes.
var apmServiceAttrTypes = map[string]attr.Type{
	"name":   types.StringType,
	"labels": types.MapType{ElemType: types.StringType},
	"hash":   types.StringType,
}

// AlertLogsModel is the logs stream block.
type AlertLogsModel struct {
	Query types.String `tfsdk:"query"`
}

// AlertMetricsModel is the metrics stream block.
type AlertMetricsModel struct {
	Query types.String `tfsdk:"query"`
}

// AlertChangeModel is the change detection block.
type AlertChangeModel struct {
	Type      types.String `tfsdk:"type"`
	CompareTo types.String `tfsdk:"compare_to"`
}

// AlertOutliersModel is the outliers detection block.
type AlertOutliersModel struct {
	Tolerance types.String `tfsdk:"tolerance"`
}

// AlertForecastModel is the forecast detection block.
type AlertForecastModel struct {
	Algorithm   types.String `tfsdk:"algorithm"`
	Duration    types.String `tfsdk:"duration"`
	Seasonality types.String `tfsdk:"seasonality"`
	Interval    types.String `tfsdk:"interval"`
}

// AlertAnomalyModel is the anomaly detection block.
type AlertAnomalyModel struct {
	Algorithm   types.String `tfsdk:"algorithm"`
	Bound       types.String `tfsdk:"bound"`
	Band        types.String `tfsdk:"band"`
	Window      types.String `tfsdk:"window"`
	Seasonality types.String `tfsdk:"seasonality"`
}

// AlertConditionModel is the condition block.
type AlertConditionModel struct {
	Reducer           types.String  `tfsdk:"reducer"`
	Operator          types.String  `tfsdk:"operator"`
	Threshold         types.Float64 `tfsdk:"threshold"`
	RecoveryThreshold types.Float64 `tfsdk:"recovery_threshold"`
}

// AlertWarningModel is the warning tier block.
type AlertWarningModel struct {
	Threshold         types.Float64 `tfsdk:"threshold"`
	RecoveryThreshold types.Float64 `tfsdk:"recovery_threshold"`
	ContactPoints     types.Set     `tfsdk:"contact_points"`
}

func (r *AlertResource) Metadata(ctx context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_alert"
}

var alertUIDRE = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)

func oneOf(values []string) validator.String { return stringvalidator.OneOf(values...) }

func (r *AlertResource) Schema(ctx context.Context, req resource.SchemaRequest, resp *resource.SchemaResponse) {
	durations := func(list []string) string { return "`" + strings.Join(list, "`, `") + "`" }
	resp.Schema = schema.Schema{
		MarkdownDescription: "An alert rule, written exactly as the Kloudfuse alert editor writes it, so it can be " +
			"opened and inspected in the editor. The query comes from exactly one stream block: `metrics` (PromQL), " +
			"`logs` (FuseQL), `apm` (a service KPI), `events` (event counts), `traces` (span aggregates) or `rum` " +
			"(RUM event aggregates), " +
			"and is evaluated by one detection method: threshold (no detection block), `change`, `outliers`, " +
			"`forecast` or `anomaly`. Each alert lives in a rule group of its own, `tf_<uid>`, together with its " +
			"warning rule; `evaluate_every` is that group's interval. Contact points are selected by label " +
			"(`<name>=\"true\"`), which is how a `kloudfuse_contact_point`'s route matches.",
		Attributes: map[string]schema.Attribute{
			"managed": managedAttribute(),
			"id": schema.StringAttribute{
				MarkdownDescription: "Same as `uid`.",
				Computed:            true,
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"uid": schema.StringAttribute{
				MarkdownDescription: "The alert rule's uid. Generated if not set; changing it creates a new alert.",
				Optional:            true,
				Computed:            true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
					stringplanmodifier.RequiresReplaceIfConfigured(),
				},
				Validators: []validator.String{
					stringvalidator.LengthBetween(1, 38),
					stringvalidator.RegexMatches(alertUIDRE, "may contain only letters, digits, \"-\" and \"_\""),
				},
			},
			"warning_uid": schema.StringAttribute{
				MarkdownDescription: "The warning rule's uid (`<uid>-w` for a warning Terraform created); null without a `warning` block.",
				Computed:            true,
			},
			"title": schema.StringAttribute{
				MarkdownDescription: "The alert's title. The warning rule is titled `<title> [Warning]`.",
				Required:            true,
				Validators:          []validator.String{stringvalidator.LengthAtLeast(1)},
			},
			"folder": schema.StringAttribute{
				MarkdownDescription: "uid of the folder the alert is stored in. Changing it moves the alert.",
				Required:            true,
				Validators:          []validator.String{stringvalidator.LengthAtLeast(1), noSlash()},
			},
			"window": schema.StringAttribute{
				MarkdownDescription: "How far back each evaluation looks (the editor's \"Over the last\"): " + durations(alerts.Windows) + ".",
				Optional:            true,
				Computed:            true,
				Default:             stringdefault.StaticString("5m"),
				Validators:          []validator.String{oneOf(alerts.Windows)},
			},
			"evaluate_every": schema.StringAttribute{
				MarkdownDescription: "How often the alert is evaluated (the rule group's interval): " + durations(alerts.EvalIntervals) + ".",
				Optional:            true,
				Computed:            true,
				Default:             stringdefault.StaticString("1m"),
				Validators:          []validator.String{oneOf(alerts.EvalIntervals)},
			},
			"no_data_state": schema.StringAttribute{
				MarkdownDescription: "State when the query returns no data: `NoData`, `Alerting`, `OK`, `KeepLast`, or " +
					"`EvaluateAsZero` (threshold and outliers only: missing points count as 0).",
				Optional:   true,
				Computed:   true,
				Default:    stringdefault.StaticString("NoData"),
				Validators: []validator.String{oneOf(alerts.NoDataStates)},
			},
			"exec_err_state": schema.StringAttribute{
				MarkdownDescription: "State when the query fails: `Error`, `Alerting`, `OK` or `KeepLast`.",
				Optional:            true,
				Computed:            true,
				Default:             stringdefault.StaticString("Error"),
				Validators:          []validator.String{oneOf(alerts.ExecErrStates)},
			},
			"contact_points": schema.SetAttribute{
				MarkdownDescription: "Names of the contact points to notify. Each becomes the label `<name>=\"true\"`.",
				ElementType:         types.StringType,
				Optional:            true,
				Computed:            true,
				Default:             setdefault.StaticValue(types.SetValueMust(types.StringType, []attr.Value{})),
			},
			"labels": schema.MapAttribute{
				MarkdownDescription: "Custom labels, attached to every alert the rule raises.",
				ElementType:         types.StringType,
				Optional:            true,
				Computed:            true,
				Default:             mapdefault.StaticValue(types.MapValueMust(types.StringType, map[string]attr.Value{})),
			},
			"annotations": schema.MapAttribute{
				MarkdownDescription: "Custom annotations, carried into notifications: the alert editor's **Custom annotations**. " +
					"The keys the editor sets itself are reserved; `summary`, `description` and `runbook_url` have attributes of their own.",
				ElementType: types.StringType,
				Optional:    true,
				Computed:    true,
				Default:     mapdefault.StaticValue(types.MapValueMust(types.StringType, map[string]attr.Value{})),
			},
			"summary": schema.StringAttribute{
				MarkdownDescription: "One-line summary shown first on the alert and in notifications.",
				Optional:            true,
			},
			"description": schema.StringAttribute{
				MarkdownDescription: "Longer description of the alert.",
				Optional:            true,
			},
			"runbook_url": schema.StringAttribute{
				MarkdownDescription: "Link to the runbook.",
				Optional:            true,
			},
			"is_paused": schema.BoolAttribute{
				MarkdownDescription: "Pause evaluation (the warning rule pauses with it).",
				Optional:            true,
				Computed:            true,
				Default:             booldefault.StaticBool(false),
			},
			"notification_settings": schema.SingleNestedAttribute{
				MarkdownDescription: "Grafana's simplified routing: the alert notifies `receiver` directly and the " +
					"notification policy tree is skipped, so while this is set the `contact_points` labels don't route " +
					"it. The alert editor writes it for a rule that names a direct receiver; import reads it so the " +
					"first apply keeps that routing. The warning rule inherits it, unless `warning.contact_points` " +
					"names anything other than this receiver alone. The durations are Prometheus durations " +
					"(`30s`, `5m`, `1h30m`, `1d`) compared by value: Grafana reads them back in canonical form " +
					"(`24h` as `1d`, `90m` as `1h30m`), which isn't a change.",
				Optional: true,
				Attributes: map[string]schema.Attribute{
					"receiver": schema.StringAttribute{
						MarkdownDescription: "Name of the contact point to notify.",
						Required:            true,
						Validators:          []validator.String{stringvalidator.LengthAtLeast(1)},
					},
					"group_by": schema.ListAttribute{
						MarkdownDescription: "Labels to group notifications by.",
						ElementType:         types.StringType,
						Optional:            true,
					},
					"group_wait": schema.StringAttribute{
						MarkdownDescription: "How long to wait before the first notification of a group, e.g. `30s`.",
						Optional:            true,
					},
					"group_interval": schema.StringAttribute{
						MarkdownDescription: "How long to wait before notifying about new alerts in a group, e.g. `5m`.",
						Optional:            true,
					},
					"repeat_interval": schema.StringAttribute{
						MarkdownDescription: "How long to wait before repeating a notification, e.g. `4h`.",
						Optional:            true,
					},
					"mute_time_intervals": schema.ListAttribute{
						MarkdownDescription: "Names of mute timings during which notifications are muted.",
						ElementType:         types.StringType,
						Optional:            true,
					},
					"active_time_intervals": schema.ListAttribute{
						MarkdownDescription: "Names of mute timings outside of which notifications are muted.",
						ElementType:         types.StringType,
						Optional:            true,
					},
				},
			},
			"missing_series_evals_to_resolve": schema.Int64Attribute{
				MarkdownDescription: "How many consecutive evaluations a series must be missing before its alert " +
					"resolves (the editor's \"Missing series evaluations to resolve\"). Grafana's default, 2, when not set.",
				Optional:   true,
				Validators: []validator.Int64{int64validator.AtLeast(1)},
			},
			"in_sync": schema.BoolAttribute{
				MarkdownDescription: "Whether the rules in Grafana are the ones this configuration writes. Reads " +
					"`false` when the query, detection, condition or warning tier was changed outside Terraform " +
					"(for example in the alert editor); the next apply writes them back. An alert imported from the " +
					"alert editor always reads `false` at first: the first apply moves it and its warning rule into " +
					"the rule group `tf_<uid>`.",
				Computed:      true,
				PlanModifiers: []planmodifier.Bool{planManagedTrue{}},
			},
		},
		Blocks: map[string]schema.Block{
			"metrics": schema.SingleNestedBlock{
				MarkdownDescription: "The metrics stream: a PromQL query on the Kloudfuse metrics datasource (an alert has exactly " +
					"one stream block). Grafana variables such as `$__rate_interval` are allowed.",
				Attributes: map[string]schema.Attribute{
					"query": schema.StringAttribute{
						MarkdownDescription: "The PromQL query, without detection wrappers.",
						Optional:            true,
					},
				},
			},
			"logs": schema.SingleNestedBlock{
				MarkdownDescription: "The logs stream: a FuseQL query on the Kloudfuse logs datasource (KfuseQLDatasource). " +
					"Detection (outliers, forecast, anomaly) is appended to it as a pipe stage, and `timeslice auto` is " +
					"replaced with the bucket the alert's `window` calls for, as the alert editor does. LogQL isn't " +
					"supported.\n\n" +
					"Refused at plan time for logs: a query holding a detection stage (`outlier`, `anomaly`, `predict`), a " +
					"backslash outside quotes (the escaped form older UIs stored; write the query unescaped), `change` " +
					"detection, anomaly algorithms other than `basic` and `agile`, `anomaly.band` other than `both`, a query ending in a " +
					"comment when detection appends a stage to it, and `EvaluateAsZero` " +
					"states. The provider doesn't parse FuseQL grammar: syntax errors are reported by Grafana or the logs " +
					"query service when the alert is written or evaluated.",
				Attributes: map[string]schema.Attribute{
					"query": schema.StringAttribute{
						MarkdownDescription: "The FuseQL query, without a detection stage, e.g. " +
							"`level=\"error\" | timeslice 1m | count by (_timeslice)`.",
						Optional: true,
					},
				},
			},
			"apm": schema.SingleNestedBlock{
				MarkdownDescription: "The APM stream: one service's KPI (request rate, errors, latency, apdex), composed " +
					"into PromQL over the span metrics as the alert editor composes it from its service and metric " +
					"pickers. Threshold and anomaly detection only.",
				Attributes: map[string]schema.Attribute{
					"service": schema.ObjectAttribute{
						MarkdownDescription: "The service: `{ name = \"checkout\", labels = { namespace = \"prod\" }, hash = " +
							"\"...\" }`, its name, all its identifying labels and its hash, as the alert editor's service " +
							"picker lists them. Writing it out is the form to use for a long-lived alert. A " +
							"`kloudfuse_apm_service` data source can fill it instead (`service = " +
							"data.kloudfuse_apm_service.checkout`; its other attributes are dropped), but that lookup fails, " +
							"and with it every plan of the configuration, once the service hasn't reported within the data " +
							"source's `lookback`. The alert matches on the name and every label (a label whose name isn't a " +
							"valid PromQL label name, such as `k8s.namespace`, can't be matched on and is left out of the " +
							"query, as the editor does); the hash is what the editors key their service picker by (left " +
							"empty, the editor finds the service by name only when the name is unique, so the plan warns).",
						Optional:       true,
						AttributeTypes: apmServiceAttrTypes,
					},
					"kpi": schema.StringAttribute{
						MarkdownDescription: "The metric the alert watches: " + "`" + strings.Join(alerts.APMKPIs, "`, `") + "`. " +
							"`errors-per-second` has no code in the annotation the editors reopen an APM alert from, so such an " +
							"alert opens in the editors only as a raw query, and can't be imported.",
						Optional:   true,
						Validators: []validator.String{oneOf(alerts.APMKPIs)},
					},
					"filters": schema.MapAttribute{
						MarkdownDescription: "Extra label filters, e.g. `{ span_name = \"GET /api/orders\" }`. A filter with " +
							"an empty value is kept for the editors but adds no matcher.",
						ElementType: types.StringType,
						Optional:    true,
					},
					"native_histogram": schema.BoolAttribute{
						MarkdownDescription: "Read latency from the native histogram family (`edge_latency`) rather than " +
							"`edge_latency_bucket`. Defaults to the install's own setting (`apm.useNativeHistogram` in its " +
							"platform config), which is read only for the KPIs that depend on it: the latency percentiles and " +
							"`apdex`. A query on the family the install doesn't emit returns nothing.",
						Optional: true,
					},
				},
			},
			"traces": schema.SingleNestedBlock{
				MarkdownDescription: "The traces stream: an aggregate of the spans matching the filters (a count, or a duration " +
					"statistic), per group, as the traces query builder composes it. Threshold detection only. To watch " +
					"one APM service, filter on `service_name` (or `service_hash`).\n\n" +
					"The aggregate is per time bucket, not over the whole window: the rule runs as a range query over " +
					"`window` at the step the alert editor picks for it (20s for a window up to 1h15m, longer for " +
					"longer windows), and trace-query-service aggregates each step-sized bucket. `condition.reducer` " +
					"then reduces the window's buckets to one value: for a count, use `sum` to alert on the number of " +
					"spans in the window (the default, `last`, reads only the latest bucket); for a percentile, `max` " +
					"or `min` says whether any bucket or every bucket crossed the threshold.",
				Attributes: map[string]schema.Attribute{
					"span_filter": schema.StringAttribute{
						MarkdownDescription: "Which spans count: `all_spans` (default), `root_span` or `service_entry_span`.",
						Optional:            true,
						Validators:          []validator.String{oneOf(alerts.SpanFilters)},
					},
					"aggregate": schema.StringAttribute{
						MarkdownDescription: "`count` (default), or `avg`, `sum`, `min`, `max`, `p50`, `p75`, `p90`, `p95`, `p99` of " +
							"`measure`.",
						Optional:   true,
						Validators: []validator.String{oneOf(alerts.TraceAggregates)},
					},
					"measure": schema.StringAttribute{
						MarkdownDescription: "What the aggregate is of: `duration_ns` (the only numeric measure) for every aggregate " +
							"but `count`; with `count`, an attribute makes it a distinct count of that attribute.",
						Optional: true,
					},
					"group_by": schema.ListAttribute{
						MarkdownDescription: "Attributes to aggregate per value of, e.g. `[\"span_name\"]`.",
						ElementType:         types.StringType,
						Optional:            true,
					},
					"errors_only": schema.BoolAttribute{
						MarkdownDescription: "Count error spans only: the APM Errors chart's query, which \"create alert\" on that " +
							"chart hands over. It takes only filters (`=`, `!=`, `=~`, `!~`).",
						Optional: true,
					},
					"limit": schema.ObjectAttribute{
						MarkdownDescription: "The top or bottom N groups: `{ direction = \"top\" | \"bottom\", count = 5 | 10 | 25 | 50 }`. " +
							"Kept for the editors; the alert evaluates every group.",
						AttributeTypes: limitAttrTypes,
						Optional:       true,
					},
					"roll_up": schema.StringAttribute{
						MarkdownDescription: "The builder's bucket width (`" + strings.Join(alerts.RollUps, "`, `") + "`; `auto`, the " +
							"default, sizes it from the window), kept for the editors. It doesn't change what the alert " +
							"evaluates: at evaluation trace-query-service replaces it with the rule's step.",
						Optional:   true,
						Validators: []validator.String{oneOf(alerts.RollUps)},
					},
				},
				Blocks: map[string]schema.Block{
					"filter": alertFilterBlock(alerts.TracesFilterOperators, " `>=` and `<=` bound the span duration: the attribute "+
						"is `duration_ns` or `duration_ms`, with one value, a number in its unit or with `ns`, `us`, `ms`, `s`, `m` "+
						"or `h`. Attributes starting with `$.` are JSON paths. A `=~` pattern must match the whole value, except "+
						"on a `$.` attribute whose key has a type suffix (`$.hc_attributes.['k:STRING']`), which "+
						"trace-query-service matches unanchored when schemaless attributes are on. Several `=~` values are written "+
						"as one pattern, `(a)|(b)`, which the editor shows as one chip: trace-query-service ANDs separate "+
						"regex chips, which is what the editor writes for several values."),
				},
			},
			"rum": schema.SingleNestedBlock{
				MarkdownDescription: "The RUM stream: an aggregate of one application's RUM events of one type (a count, a " +
					"distinct count, or a statistic of a numeric measure), per group, as the RUM query builder composes it. " +
					"Threshold detection only. Alerts started from a RUM performance chart (error, crash, slow-render or " +
					"frozen-frame rate) aren't supported.\n\n" +
					"The aggregate is per time bucket, not over the whole window: the rule runs as a range query over " +
					"`window` at the step the alert editor picks for it (20s for a window up to 1h15m, longer for " +
					"longer windows), and rum-query-service aggregates each step-sized bucket. `condition.reducer` " +
					"then reduces the window's buckets to one value: for a count, use `sum` to alert on the number of " +
					"events in the window (the default, `last`, reads only the latest bucket).",
				Attributes: map[string]schema.Attribute{
					"application": schema.StringAttribute{
						MarkdownDescription: "The RUM application's id, e.g. `data.kloudfuse_rum_application.web.id`. Unset: every application.",
						Optional:            true,
					},
					"event_type": schema.StringAttribute{
						MarkdownDescription: "`" + strings.Join(alerts.RumEventTypes, "`, `") + "`. Unset: `VIEW`.",
						Optional:            true,
						Validators:          []validator.String{oneOf(alerts.RumEventTypes)},
					},
					"aggregate": schema.StringAttribute{
						MarkdownDescription: "`count` (default), `distinctcount` (of `measure`), or `avg`, `sum`, `min`, `max`, `p50`, " +
							"`p75`, `p90`, `p95`, `p99` of a numeric `measure`.",
						Optional:   true,
						Validators: []validator.String{oneOf(alerts.RumAggregates)},
					},
					"measure": schema.StringAttribute{
						MarkdownDescription: "The field the aggregate is of, e.g. `view.loading_time` (numeric) or `session.id` " +
							"(for `distinctcount`). RUM durations are in nanoseconds.",
						Optional: true,
					},
					"group_by": schema.ListAttribute{
						MarkdownDescription: "Fields to aggregate per value of, e.g. `[\"view.url_path\"]`.",
						ElementType:         types.StringType,
						Optional:            true,
					},
					"limit": schema.ObjectAttribute{
						MarkdownDescription: "The top or bottom N values of each group-by field, ranked by the aggregate: " +
							"`{ direction = \"top\" | \"bottom\", count = 5 | 10 | 25 | 50 }`. Unset: top 10, as the builder does.",
						AttributeTypes: limitAttrTypes,
						Optional:       true,
					},
					"roll_up": schema.StringAttribute{
						MarkdownDescription: "The builder's bucket width (`" + strings.Join(alerts.RollUps, "`, `") + "`; `auto`, the " +
							"default, sizes it from the window), kept for the editors. It doesn't change what the alert " +
							"evaluates: at evaluation rum-query-service replaces it with the rule's step.",
						Optional:   true,
						Validators: []validator.String{oneOf(alerts.RollUps)},
					},
				},
				Blocks: map[string]schema.Block{
					"filter": alertFilterBlock(alerts.RumFilterOperators, " `>=` and `<=` bound a numeric measure (such as "+
						"`view.loading_time`) with one number (durations in nanoseconds). `=` values are alternatives (OR), `!=` values are all excluded; "+
						"an attribute takes `=` or `!=`, not both. Several `=~` values are alternatives (OR): they are written as one "+
						"chip, `a OR b`, whose ` OR `-separated parts the query ORs, as the editor does (separate `=~` chips, which "+
						"the editor's form writes one per value, AND). In an `=~` value, ` OR ` likewise separates alternatives, so "+
						"one of several values can't end in ` OR`; a "+
						"`!~` value can't contain ` OR `."),
				},
			},
			"events": schema.SingleNestedBlock{
				MarkdownDescription: "The events stream: a count of the events matching the filters (or a distinct count " +
					"of a field), per group, as the events query builder composes it. Threshold detection only.\n\n" +
					"The count is per time bucket, not over the whole window: the rule runs as a range query over " +
					"`window` at the step the alert editor picks for it (20s for a window up to 1h15m, longer for " +
					"longer windows), and events-query-service counts each step-sized bucket. `condition.reducer` " +
					"then reduces the window's buckets to one value: use `sum` to alert on the number of events in " +
					"the window. The default, `last`, reads only the latest bucket. (With `count_unique`, `sum` " +
					"counts a value once for every bucket it appears in.)",
				Attributes: map[string]schema.Attribute{
					"group_by": schema.ListAttribute{
						MarkdownDescription: "Fields to count per value of, e.g. `[\"host\"]`; none counts all matching events together.",
						ElementType:         types.StringType,
						Optional:            true,
					},
					"count_unique": schema.StringAttribute{
						MarkdownDescription: "Count the distinct values of this field instead of the events.",
						Optional:            true,
					},
					"limit": schema.ObjectAttribute{
						MarkdownDescription: "The top or bottom N groups: `{ direction = \"top\" | \"bottom\", count = 5 | 10 | 25 | 50 }`. " +
							"Defaults to the top 5, as the builder does.",
						AttributeTypes: limitAttrTypes,
						Optional:       true,
					},
					"roll_up": schema.StringAttribute{
						MarkdownDescription: "The builder's \"roll up every\" (`" + strings.Join(alerts.RollUps, "`, `") + "`), kept " +
							"for the editors. It doesn't change what the alert evaluates: at evaluation the events query " +
							"service buckets by the rule's step instead.",
						Optional:   true,
						Validators: []validator.String{oneOf(alerts.RollUps)},
					},
				},
				Blocks: map[string]schema.Block{
					"filter": alertFilterBlock(alerts.EventsFilterOperators, " `*~`, `**` and `~*` are starts with, contains and ends with."),
				},
			},
			"change": schema.SingleNestedBlock{
				MarkdownDescription: "Change detection: alert on the difference between now and `compare_to` ago.",
				Attributes: map[string]schema.Attribute{
					"type": schema.StringAttribute{
						MarkdownDescription: "`change` (absolute) or `change_percent` (relative; 0.1 is 10%).",
						Optional:            true, Computed: true,
						Default:    stringdefault.StaticString(alerts.ChangeAbsolute),
						Validators: []validator.String{oneOf([]string{alerts.ChangeAbsolute, alerts.ChangePercent})},
					},
					"compare_to": schema.StringAttribute{
						MarkdownDescription: "How far back to compare: " + durations(alerts.ChangePeriods) + ".",
						Optional:            true, Computed: true,
						Default:    stringdefault.StaticString("1h"),
						Validators: []validator.String{oneOf(alerts.ChangePeriods)},
					},
				},
			},
			"outliers": schema.SingleNestedBlock{
				MarkdownDescription: "Outlier detection (DBSCAN): alert when a series departs from its peers. The " +
					"condition has no threshold.",
				Attributes: map[string]schema.Attribute{
					"tolerance": schema.StringAttribute{
						MarkdownDescription: "DBSCAN tolerance: " + durations(alerts.OutlierTolerances) + ".",
						Optional:            true, Computed: true,
						Default:    stringdefault.StaticString("0.6"),
						Validators: []validator.String{oneOf(alerts.OutlierTolerances)},
					},
				},
			},
			"forecast": schema.SingleNestedBlock{
				MarkdownDescription: "Forecast detection: alert when the projected value crosses the threshold within `duration`.",
				Attributes: map[string]schema.Attribute{
					"algorithm": schema.StringAttribute{
						MarkdownDescription: "`linear` or `seasonal`. Required.",
						Optional:            true,
						Validators:          []validator.String{oneOf([]string{alerts.ForecastLinear, alerts.ForecastSeasonal})},
					},
					"duration": schema.StringAttribute{
						MarkdownDescription: "Forecast horizon. Linear: " + durations(alerts.LinearForecastDurations) +
							"; seasonal: " + durations(alerts.SeasonalForecastDurations) + ".",
						Optional: true, Computed: true,
						Default: stringdefault.StaticString("1d"),
					},
					"seasonality": schema.StringAttribute{
						MarkdownDescription: "Seasonal only: `hourly`, `daily` (default) or `weekly`.",
						Optional:            true,
						Validators:          []validator.String{oneOf(alerts.Seasonalities)},
					},
					"interval": schema.StringAttribute{
						MarkdownDescription: "Seasonal only: the spacing of the points fitted. Hourly: `5m`, `10m` " +
							"(default); daily: `10m`, `20m` (default), `30m`; weekly: `30m`, `1h` (default), `90m`.",
						Optional: true,
					},
				},
			},
			"anomaly": schema.SingleNestedBlock{
				MarkdownDescription: "Anomaly detection: alert when more than `condition.threshold` percent of the " +
					"window's points fall outside the expected band.",
				Attributes: map[string]schema.Attribute{
					"algorithm": schema.StringAttribute{
						MarkdownDescription: "`basic` (rolling quantile), `agile` (SARIMA), `robust` (seasonal decompose) " +
							"or `agile-robust` (Prophet). Required.",
						Optional:   true,
						Validators: []validator.String{oneOf(alerts.AnomalyAlgorithms)},
					},
					"bound": schema.StringAttribute{
						MarkdownDescription: "Width of the expected band in standard deviations: `1`, `2` or `3`.",
						Optional:            true, Computed: true,
						Default:    stringdefault.StaticString("1"),
						Validators: []validator.String{oneOf(alerts.AnomalyBounds)},
					},
					"band": schema.StringAttribute{
						MarkdownDescription: "Which side counts: `both`, `upper` or `lower`.",
						Optional:            true, Computed: true,
						Default:    stringdefault.StaticString(alerts.BandBoth),
						Validators: []validator.String{oneOf(alerts.AnomalyBands)},
					},
					"window": schema.StringAttribute{
						MarkdownDescription: "`basic` and `robust` only: how much history counts as normal (default `5m`): " +
							durations(alerts.AnomalyWindows) + ".",
						Optional:   true,
						Validators: []validator.String{oneOf(alerts.AnomalyWindows)},
					},
					"seasonality": schema.StringAttribute{
						MarkdownDescription: "`robust` and `agile-robust` only: `hourly` (default), `daily` or `weekly`.",
						Optional:            true,
						Validators:          []validator.String{oneOf(alerts.Seasonalities)},
					},
				},
			},
			"condition": schema.SingleNestedBlock{
				MarkdownDescription: "When the alert fires. Required.",
				Attributes: map[string]schema.Attribute{
					"reducer": schema.StringAttribute{
						MarkdownDescription: "How each series' points reduce to one value: `last`, `mean`, `median`, " +
							"`min`, `max`, `sum` or `count`. Defaults to `last`; for an APM threshold alert, which can't use " +
							"`last`, to the alert editor's choice: `min` for `gt`/`gte`, `max` for `lt`/`lte`, so the whole " +
							"window has to cross the threshold. Not used by anomaly detection, which allows only the default.",
						Optional: true, Computed: true,
						Validators: []validator.String{oneOf(alerts.Reducers)},
					},
					"operator": schema.StringAttribute{
						MarkdownDescription: "`gt`, `lt`, `gte` or `lte`. Anomaly detection supports only `gt`.",
						Optional:            true, Computed: true,
						Default:    stringdefault.StaticString(alerts.OpGT),
						Validators: []validator.String{oneOf(alerts.Operators)},
					},
					"threshold": schema.Float64Attribute{
						MarkdownDescription: "The threshold. Required, except for outliers detection, which has none. " +
							"For anomaly detection, the percentage of anomalous points.",
						Optional: true,
					},
					"recovery_threshold": schema.Float64Attribute{
						MarkdownDescription: "Threshold detection only: the alert resolves only once the value crosses back past this.",
						Optional:            true,
					},
				},
			},
			"warning": schema.SingleNestedBlock{
				MarkdownDescription: "A warning tier: a second rule, `<title> [Warning]`, with a less severe threshold: lower " +
					"than the alert's for `gt`, higher for `lt`. Threshold detection with operator `gt` or `lt` only.",
				Attributes: map[string]schema.Attribute{
					"threshold": schema.Float64Attribute{
						MarkdownDescription: "The warning threshold, less severe than the alert's: lower for `gt`, higher for `lt`. Required in the block.",
						Optional:            true,
					},
					"recovery_threshold": schema.Float64Attribute{
						MarkdownDescription: "The warning's recovery threshold.",
						Optional:            true,
					},
					"contact_points": schema.SetAttribute{
						MarkdownDescription: "Contact points for the warning; the alert's own when not set.",
						ElementType:         types.StringType,
						Optional:            true,
					},
				},
			},
		},
	}
}

func (r *AlertResource) Configure(ctx context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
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

// --- model <-> spec ---

func strVal(s types.String) string {
	if s.IsNull() || s.IsUnknown() {
		return ""
	}
	return s.ValueString()
}

func floatPtr(f types.Float64) *float64 {
	if f.IsNull() || f.IsUnknown() {
		return nil
	}
	v := f.ValueFloat64()
	return &v
}

// unknown reports whether any of the values is unknown.
// unknown reports whether any value is unknown, or is a collection holding
// an unknown element (a set or map built from references to resources not
// created yet, e.g. contact_points = [kloudfuse_contact_point.x.name]).
func unknown(values ...attr.Value) bool {
	for _, v := range values {
		if v == nil {
			continue
		}
		if v.IsUnknown() {
			return true
		}
		var elems []attr.Value
		switch c := v.(type) {
		case types.Set:
			elems = c.Elements()
		case types.List:
			elems = c.Elements()
		case types.Map:
			for _, e := range c.Elements() {
				elems = append(elems, e)
			}
		case types.Object:
			// e.g. apm.service = { name = some_resource.x.name, ... }
			for _, e := range c.Attributes() {
				elems = append(elems, e)
			}
		}
		if unknown(elems...) {
			return true
		}
	}
	return false
}

// spec builds the alert spec. ok is false when a value it needs is unknown.
func (m *AlertResourceModel) spec(ctx context.Context, diags *diag.Diagnostics) (alerts.Spec, bool) {
	vals := []attr.Value{m.UID, m.Title, m.Folder, m.Window, m.EvaluateEvery, m.NoDataState, m.ExecErrState,
		m.ContactPoints, m.Labels, m.Annotations, m.Summary, m.Description, m.RunbookURL, m.IsPaused}
	s := alerts.Spec{
		UID:           strVal(m.UID),
		WarningUID:    strVal(m.WarningUID),
		Title:         strVal(m.Title),
		FolderUID:     strVal(m.Folder),
		Window:        strVal(m.Window),
		EvaluateEvery: strVal(m.EvaluateEvery),
		NoDataState:   strVal(m.NoDataState),
		ExecErrState:  strVal(m.ExecErrState),
		Summary:       strVal(m.Summary),
		Description:   strVal(m.Description),
		RunbookURL:    strVal(m.RunbookURL),
		IsPaused:      m.IsPaused.ValueBool(),
		ContactPoints: sortedStrings(ctx, m.ContactPoints, diags),
		Labels:        map[string]string{},
	}
	if !unknown(m.Labels) && !m.Labels.IsNull() {
		diags.Append(m.Labels.ElementsAs(ctx, &s.Labels, false)...)
	}
	if !unknown(m.Annotations) && !m.Annotations.IsNull() {
		diags.Append(m.Annotations.ElementsAs(ctx, &s.Annotations, false)...)
	}
	if m.Metrics != nil {
		vals = append(vals, m.Metrics.Query)
		if !m.Metrics.Query.IsNull() {
			s.Stream = alerts.Metrics{Query: strVal(m.Metrics.Query)}
		}
	}
	if m.Logs != nil {
		vals = append(vals, m.Logs.Query)
		if !m.Logs.Query.IsNull() {
			s.Stream = alerts.Logs{Query: strVal(m.Logs.Query)}
		}
	}
	if r := m.Rum; r != nil {
		vals = append(vals, r.Application, r.EventType, r.Aggregate, r.Measure, r.GroupBy, r.Limit, r.RollUp)
		ru := alerts.Rum{Application: strVal(r.Application), EventType: strVal(r.EventType), Aggregate: strVal(r.Aggregate),
			Measure: strVal(r.Measure), RollUp: strVal(r.RollUp)}
		ru.Filters, vals = filtersOf(ctx, r.Filters, vals, diags)
		if !unknown(r.GroupBy) && !r.GroupBy.IsNull() {
			diags.Append(r.GroupBy.ElementsAs(ctx, &ru.GroupBy, false)...)
		}
		ru.Limit = limitOf(r.Limit)
		s.Stream = ru
	}
	if t := m.Traces; t != nil {
		vals = append(vals, t.SpanFilter, t.Aggregate, t.Measure, t.GroupBy, t.ErrorsOnly, t.Limit, t.RollUp)
		tr := alerts.Traces{SpanFilter: strVal(t.SpanFilter), Aggregate: strVal(t.Aggregate), Measure: strVal(t.Measure),
			ErrorsOnly: t.ErrorsOnly.ValueBool(), RollUp: strVal(t.RollUp)}
		tr.Filters, vals = filtersOf(ctx, t.Filters, vals, diags)
		if !unknown(t.GroupBy) && !t.GroupBy.IsNull() {
			diags.Append(t.GroupBy.ElementsAs(ctx, &tr.GroupBy, false)...)
		}
		if !unknown(t.Limit) && !t.Limit.IsNull() {
			tr.Limit = &alerts.EventsLimit{}
			if d, ok := t.Limit.Attributes()["direction"].(types.String); ok {
				tr.Limit.Direction = strVal(d)
			}
			if c, ok := t.Limit.Attributes()["count"].(types.Int64); ok {
				tr.Limit.Count = int(c.ValueInt64())
			}
		}
		s.Stream = tr
	}
	if e := m.Events; e != nil {
		vals = append(vals, e.GroupBy, e.CountUnique, e.Limit, e.RollUp)
		ev := alerts.Events{CountUnique: strVal(e.CountUnique), RollUp: strVal(e.RollUp)}
		for _, f := range e.Filters {
			vals = append(vals, f.Attribute, f.Operator, f.Values)
			filter := alerts.Filter{Attribute: strVal(f.Attribute), Operator: strVal(f.Operator)}
			if !unknown(f.Values) && !f.Values.IsNull() {
				diags.Append(f.Values.ElementsAs(ctx, &filter.Values, false)...)
			}
			ev.Filters = append(ev.Filters, filter)
		}
		if !unknown(e.GroupBy) && !e.GroupBy.IsNull() {
			diags.Append(e.GroupBy.ElementsAs(ctx, &ev.GroupBy, false)...)
		}
		if !unknown(e.Limit) && !e.Limit.IsNull() {
			if d, ok := e.Limit.Attributes()["direction"].(types.String); ok {
				ev.Limit.Direction = strVal(d)
			}
			if c, ok := e.Limit.Attributes()["count"].(types.Int64); ok {
				ev.Limit.Count = int(c.ValueInt64())
			}
		}
		s.Stream = ev
	}
	if a := m.APM; a != nil {
		vals = append(vals, a.Service, a.KPI, a.Filters, a.NativeHistogram)
		apm := alerts.APM{KPI: strVal(a.KPI), NativeHistogram: a.NativeHistogram.ValueBool(), Filters: map[string]string{}}
		if !unknown(a.Service) && !a.Service.IsNull() {
			attrs := a.Service.Attributes()
			if v, ok := attrs["name"].(types.String); ok {
				apm.Service.Name = strVal(v)
			}
			if v, ok := attrs["hash"].(types.String); ok {
				apm.Service.Hash = strVal(v)
			}
			apm.Service.Labels = map[string]string{}
			if v, ok := attrs["labels"].(types.Map); ok && !v.IsNull() {
				diags.Append(v.ElementsAs(ctx, &apm.Service.Labels, false)...)
			}
		}
		if !unknown(a.Filters) && !a.Filters.IsNull() {
			diags.Append(a.Filters.ElementsAs(ctx, &apm.Filters, false)...)
		}
		s.Stream = apm
	}
	s.Detection.Type = alerts.TypeThreshold
	switch {
	case m.Change != nil:
		vals = append(vals, m.Change.Type, m.Change.CompareTo)
		s.Detection = alerts.Detection{Type: alerts.TypeChange, ChangeType: strVal(m.Change.Type), CompareTo: strVal(m.Change.CompareTo)}
	case m.Outliers != nil:
		vals = append(vals, m.Outliers.Tolerance)
		s.Detection = alerts.Detection{Type: alerts.TypeOutliers, Tolerance: strVal(m.Outliers.Tolerance)}
	case m.Forecast != nil:
		f := m.Forecast
		vals = append(vals, f.Algorithm, f.Duration, f.Seasonality, f.Interval)
		s.Detection = alerts.Detection{Type: alerts.TypeForecast, Algorithm: strVal(f.Algorithm), Duration: strVal(f.Duration),
			Seasonality: strVal(f.Seasonality), Interval: strVal(f.Interval)}
	case m.Anomaly != nil:
		a := m.Anomaly
		vals = append(vals, a.Algorithm, a.Bound, a.Band, a.Window, a.Seasonality)
		s.Detection = alerts.Detection{Type: alerts.TypeAnomaly, Algorithm: strVal(a.Algorithm), Bound: strVal(a.Bound),
			Band: strVal(a.Band), AnomalyWindow: strVal(a.Window), Seasonality: strVal(a.Seasonality)}
	}
	if c := m.Condition; c != nil {
		vals = append(vals, c.Reducer, c.Operator, c.Threshold, c.RecoveryThreshold)
		s.Condition = alerts.Condition{Reducer: strVal(c.Reducer), Operator: strVal(c.Operator),
			Threshold: floatPtr(c.Threshold), Recovery: floatPtr(c.RecoveryThreshold)}
	}
	if n := m.NotificationSettings; n != nil {
		vals = append(vals, n.Receiver, n.GroupBy, n.GroupWait, n.GroupInterval, n.RepeatInterval, n.MuteTimeIntervals, n.ActiveTimeIntervals)
		s.NotificationSettings = &alerts.NotificationSettings{
			Receiver: strVal(n.Receiver), GroupBy: listStrings(ctx, n.GroupBy, diags),
			GroupWait: strVal(n.GroupWait), GroupInterval: strVal(n.GroupInterval), RepeatInterval: strVal(n.RepeatInterval),
			MuteTimeIntervals: listStrings(ctx, n.MuteTimeIntervals, diags), ActiveTimeIntervals: listStrings(ctx, n.ActiveTimeIntervals, diags),
		}
	}
	vals = append(vals, m.MissingSeriesEvalsToResolve)
	if v := m.MissingSeriesEvalsToResolve; !v.IsNull() && !v.IsUnknown() {
		n := v.ValueInt64()
		s.MissingSeriesEvalsToResolve = &n
	}
	if w := m.Warning; w != nil {
		vals = append(vals, w.Threshold, w.RecoveryThreshold, w.ContactPoints)
		s.Warning = &alerts.Warning{Threshold: w.Threshold.ValueFloat64(), Recovery: floatPtr(w.RecoveryThreshold),
			ContactPoints: setStrings(ctx, w.ContactPoints, diags)}
		sort.Strings(s.Warning.ContactPoints)
	}
	return s, !unknown(vals...)
}

// listStrings returns a list's known elements; nil when null or unknown.
func listStrings(ctx context.Context, l types.List, diags *diag.Diagnostics) []string {
	if l.IsNull() || unknown(l) {
		return nil
	}
	var out []string
	diags.Append(l.ElementsAs(ctx, &out, false)...)
	return out
}

// optionalList is a list of ss, null when empty.
func optionalList(ss []string) types.List {
	if len(ss) == 0 {
		return types.ListNull(types.StringType)
	}
	vals := make([]attr.Value, len(ss))
	for i, v := range ss {
		vals[i] = types.StringValue(v)
	}
	return types.ListValueMust(types.StringType, vals)
}

func optionalString(s string) types.String {
	if s == "" {
		return types.StringNull()
	}
	return types.StringValue(s)
}

func optionalFloat(f *float64) types.Float64 {
	if f == nil {
		return types.Float64Null()
	}
	return types.Float64Value(*f)
}

func stringListOf(ss []string) types.List {
	vals := make([]attr.Value, 0, len(ss))
	for _, v := range ss {
		vals = append(vals, types.StringValue(v))
	}
	return types.ListValueMust(types.StringType, vals)
}

func stringMapOf(m map[string]string) types.Map {
	vals := make(map[string]attr.Value, len(m))
	for k, v := range m {
		vals[k] = types.StringValue(v)
	}
	return types.MapValueMust(types.StringType, vals)
}

// fromSpec sets every spec attribute from s (import). Detection settings
// equal to their editor default are left unset when the schema has no
// default for them, so a configuration that omits them matches.
// nativeDefault is the install's APM histogram family.
func (m *AlertResourceModel) fromSpec(s alerts.Spec, nativeDefault bool) {
	m.ID, m.UID = types.StringValue(s.UID), types.StringValue(s.UID)
	m.WarningUID = types.StringNull()
	if s.Warning != nil {
		m.WarningUID = types.StringValue(s.WarningUID)
	}
	m.Title, m.Folder = types.StringValue(s.Title), types.StringValue(s.FolderUID)
	m.Window, m.EvaluateEvery = types.StringValue(s.Window), types.StringValue(s.EvaluateEvery)
	m.NoDataState, m.ExecErrState = types.StringValue(s.NoDataState), types.StringValue(s.ExecErrState)
	m.ContactPoints = stringSetOf(s.ContactPoints)
	m.Labels = stringMapOf(s.Labels)
	m.Annotations = stringMapOf(s.Annotations)
	m.Summary, m.Description, m.RunbookURL = optionalString(s.Summary), optionalString(s.Description), optionalString(s.RunbookURL)
	m.IsPaused = types.BoolValue(s.IsPaused)
	m.NotificationSettings = nil
	if n := s.NotificationSettings; n != nil {
		m.NotificationSettings = &AlertNotificationSettingsModel{
			Receiver: types.StringValue(n.Receiver), GroupBy: optionalList(n.GroupBy),
			GroupWait: optionalString(n.GroupWait), GroupInterval: optionalString(n.GroupInterval), RepeatInterval: optionalString(n.RepeatInterval),
			MuteTimeIntervals: optionalList(n.MuteTimeIntervals), ActiveTimeIntervals: optionalList(n.ActiveTimeIntervals),
		}
	}
	m.MissingSeriesEvalsToResolve = types.Int64Null()
	if v := s.MissingSeriesEvalsToResolve; v != nil {
		m.MissingSeriesEvalsToResolve = types.Int64Value(*v)
	}
	m.Metrics, m.Logs, m.APM, m.Events, m.Traces, m.Rum = nil, nil, nil, nil, nil, nil
	switch q := s.Stream.(type) {
	case alerts.Rum:
		ru := &AlertRumModel{Application: optionalString(q.Application), EventType: optionalString(q.EventType),
			Aggregate: optionalString(q.Aggregate), Measure: optionalString(q.Measure), GroupBy: types.ListNull(types.StringType),
			Limit: types.ObjectNull(limitAttrTypes), RollUp: optionalString(q.RollUp)}
		ru.Filters = filterModels(q.Filters)
		if len(q.GroupBy) > 0 {
			ru.GroupBy = stringListOf(q.GroupBy)
		}
		if q.Limit != nil {
			ru.Limit = types.ObjectValueMust(limitAttrTypes, map[string]attr.Value{
				"direction": types.StringValue(q.Limit.Direction), "count": types.Int64Value(int64(q.Limit.Count))})
		}
		m.Rum = ru
	case alerts.Traces:
		tr := &AlertTracesModel{SpanFilter: optionalString(q.SpanFilter), Aggregate: types.StringNull(), Measure: optionalString(q.Measure),
			GroupBy: types.ListNull(types.StringType), ErrorsOnly: types.BoolNull(), Limit: types.ObjectNull(limitAttrTypes), RollUp: optionalString(q.RollUp)}
		if q.Aggregate != "" && q.Aggregate != "count" {
			tr.Aggregate = types.StringValue(q.Aggregate)
		}
		if q.ErrorsOnly {
			tr.ErrorsOnly = types.BoolValue(true)
		}
		tr.Filters = filterModels(q.Filters)
		if len(q.GroupBy) > 0 {
			tr.GroupBy = stringListOf(q.GroupBy)
		}
		if q.Limit != nil {
			tr.Limit = types.ObjectValueMust(limitAttrTypes, map[string]attr.Value{
				"direction": types.StringValue(q.Limit.Direction), "count": types.Int64Value(int64(q.Limit.Count))})
		}
		m.Traces = tr
	case alerts.Events:
		ev := &AlertEventsModel{GroupBy: types.ListNull(types.StringType), CountUnique: optionalString(q.CountUnique),
			Limit: types.ObjectNull(limitAttrTypes), RollUp: types.StringNull()}
		for _, f := range q.Filters {
			values := types.ListNull(types.StringType)
			if len(f.Values) > 0 {
				values = stringListOf(f.Values)
			}
			ev.Filters = append(ev.Filters, AlertFilterModel{Attribute: optionalString(f.Attribute), Operator: types.StringValue(f.Operator), Values: values})
		}
		if len(q.GroupBy) > 0 {
			ev.GroupBy = stringListOf(q.GroupBy)
		}
		if (q.Limit.Direction != "top" || q.Limit.Count != 5) && q.Limit.Count != 0 {
			ev.Limit = types.ObjectValueMust(limitAttrTypes, map[string]attr.Value{
				"direction": types.StringValue(q.Limit.Direction), "count": types.Int64Value(int64(q.Limit.Count))})
		}
		if q.RollUp != "" && q.RollUp != "auto" {
			ev.RollUp = types.StringValue(q.RollUp)
		}
		m.Events = ev
	case alerts.APM:
		filters := types.MapNull(types.StringType)
		if len(q.Filters) > 0 {
			filters = stringMapOf(q.Filters)
		}
		m.APM = &AlertAPMModel{
			Service: types.ObjectValueMust(apmServiceAttrTypes, map[string]attr.Value{
				"name": types.StringValue(q.Service.Name), "labels": stringMapOf(q.Service.Labels), "hash": types.StringValue(q.Service.Hash),
			}),
			KPI: types.StringValue(q.KPI), Filters: filters, NativeHistogram: types.BoolNull(),
		}
		// An alert on the install's own histogram family, or on a KPI that
		// doesn't depend on it, leaves it unset.
		if alerts.UsesHistogramFamily(q.KPI) && q.NativeHistogram != nativeDefault {
			m.APM.NativeHistogram = types.BoolValue(q.NativeHistogram)
		}
	case alerts.Metrics:
		m.Metrics = &AlertMetricsModel{Query: types.StringValue(q.Query)}
	case alerts.Logs:
		m.Logs = &AlertLogsModel{Query: types.StringValue(q.Query)}
	}
	m.Change, m.Outliers, m.Forecast, m.Anomaly = nil, nil, nil, nil
	d := s.Detection
	switch d.Type {
	case alerts.TypeChange:
		m.Change = &AlertChangeModel{Type: types.StringValue(d.ChangeType), CompareTo: types.StringValue(d.CompareTo)}
	case alerts.TypeOutliers:
		m.Outliers = &AlertOutliersModel{Tolerance: types.StringValue(d.Tolerance)}
	case alerts.TypeForecast:
		season := d.Seasonality
		if season == alerts.Daily {
			season = ""
		}
		m.Forecast = &AlertForecastModel{Algorithm: types.StringValue(d.Algorithm), Duration: types.StringValue(d.Duration),
			Seasonality: optionalString(season), Interval: optionalString(d.Interval)}
	case alerts.TypeAnomaly:
		window, season := d.AnomalyWindow, d.Seasonality
		if window == "5m" {
			window = ""
		}
		if season == alerts.Hourly {
			season = ""
		}
		m.Anomaly = &AlertAnomalyModel{Algorithm: types.StringValue(d.Algorithm), Bound: types.StringValue(d.Bound),
			Band: types.StringValue(d.Band), Window: optionalString(window), Seasonality: optionalString(season)}
	}
	c := s.Condition
	m.Condition = &AlertConditionModel{Reducer: types.StringValue(c.Reducer), Operator: types.StringValue(c.Operator),
		Threshold: optionalFloat(c.Threshold), RecoveryThreshold: optionalFloat(c.Recovery)}
	m.Warning = nil
	if w := s.Warning; w != nil {
		cps := types.SetNull(types.StringType)
		if len(w.ContactPoints) > 0 {
			cps = stringSetOf(w.ContactPoints)
		}
		m.Warning = &AlertWarningModel{Threshold: types.Float64Value(w.Threshold), RecoveryThreshold: optionalFloat(w.Recovery), ContactPoints: cps}
	}
}

// --- validation and planning ---

func (r *AlertResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var m AlertResourceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &m)...)
	if resp.Diagnostics.HasError() {
		return
	}
	metricsSet, logsSet, apmSet := m.Metrics != nil, m.Logs != nil, m.APM != nil
	streams := 0
	for _, set := range []bool{metricsSet, logsSet, apmSet, m.Events != nil, m.Traces != nil, m.Rum != nil} {
		if set {
			streams++
		}
	}
	switch {
	case streams > 1:
		resp.Diagnostics.AddError("Conflicting stream blocks",
			"An alert has exactly one stream block: metrics, logs, apm, events, traces or rum.")
	case streams == 0:
		resp.Diagnostics.AddAttributeError(path.Root("metrics"), "Missing stream block",
			"An alert needs exactly one stream block: metrics { query = \"...\" }, logs { query = \"...\" }, apm { service = ..., kpi = \"...\" } events { ... }, traces { ... } or rum { ... }.")
	case apmSet && m.APM.Service.IsNull():
		resp.Diagnostics.AddAttributeError(path.Root("apm").AtName("service"), "Missing service",
			"Set apm.service, e.g. service = data.kloudfuse_apm_service.checkout.")
	case apmSet && m.APM.KPI.IsNull():
		resp.Diagnostics.AddAttributeError(path.Root("apm").AtName("kpi"), "Missing KPI", "Set apm.kpi, e.g. kpi = \"latency-p99\".")
	case metricsSet && m.Metrics.Query.IsNull():
		resp.Diagnostics.AddAttributeError(path.Root("metrics").AtName("query"), "Missing query", "Set the metrics query.")
	case logsSet && m.Logs.Query.IsNull():
		resp.Diagnostics.AddAttributeError(path.Root("logs").AtName("query"), "Missing query", "Set the logs query.")
	}
	if apmSet && !m.APM.Service.IsNull() && !unknown(m.APM.Service) {
		if h, ok := m.APM.Service.Attributes()["hash"].(types.String); ok && h.ValueString() == "" {
			resp.Diagnostics.AddAttributeWarning(path.Root("apm").AtName("service"), "APM service without a hash",
				"apm.service has no hash. The Kloudfuse alert editor finds the service by name when exactly one service "+
					"has that name; otherwise it opens this alert without the service selected. Use the kloudfuse_apm_service "+
					"data source, or set the hash.")
		}
	}
	if apmSet && !m.APM.KPI.IsNull() && !m.APM.KPI.IsUnknown() && !alerts.HasExtraData(m.APM.KPI.ValueString()) {
		resp.Diagnostics.AddAttributeWarning(path.Root("apm").AtName("kpi"), "errors-per-second alerts open only as a raw query",
			"The annotation the Kloudfuse alert editors reopen an APM alert's service and metric pickers from has no code "+
				"for errors per second, so this alert opens there only as a raw query (as one made in the editor does), and "+
				"it can't be imported. error-percent has one.")
	}
	// The editor carries a fixed band into a logs anomaly stage; the setting does nothing there.
	// The default, "both", is allowed: state holds it, so generated configuration writes it.
	if logsSet && m.Anomaly != nil && !m.Anomaly.Band.IsNull() && !m.Anomaly.Band.IsUnknown() && m.Anomaly.Band.ValueString() != alerts.BandBoth {
		resp.Diagnostics.AddAttributeError(path.Root("anomaly").AtName("band"), "Band not used by logs anomaly detection",
			"A logs anomaly alert uses the band the alert editor fixes for logs; remove anomaly.band.")
	}
	if m.Condition == nil {
		resp.Diagnostics.AddAttributeError(path.Root("condition"), "Missing condition block",
			"An alert needs a condition block, e.g. condition { operator = \"gt\" threshold = 90 }.")
	}
	var detections []string
	for name, set := range map[string]bool{"change": m.Change != nil, "outliers": m.Outliers != nil, "forecast": m.Forecast != nil, "anomaly": m.Anomaly != nil} {
		if set {
			detections = append(detections, name)
		}
	}
	sort.Strings(detections)
	if len(detections) > 1 {
		resp.Diagnostics.AddError("Conflicting detection blocks",
			fmt.Sprintf("At most one detection block may be set (none means threshold); found %s.", strings.Join(detections, ", ")))
	}
	if m.Forecast != nil && m.Forecast.Algorithm.IsNull() {
		resp.Diagnostics.AddAttributeError(path.Root("forecast").AtName("algorithm"), "Missing forecast algorithm",
			"Set algorithm to \"linear\" or \"seasonal\".")
	}
	if m.Anomaly != nil && m.Anomaly.Algorithm.IsNull() {
		resp.Diagnostics.AddAttributeError(path.Root("anomaly").AtName("algorithm"), "Missing anomaly algorithm",
			"Set algorithm to \"basic\", \"agile\", \"robust\" or \"agile-robust\".")
	}
	// The default, "last", is allowed: state holds it for every alert, so
	// `terraform plan -generate-config-out` writes it for anomaly alerts too.
	if m.Anomaly != nil && m.Condition != nil && !m.Condition.Reducer.IsNull() && !m.Condition.Reducer.IsUnknown() &&
		m.Condition.Reducer.ValueString() != "last" {
		resp.Diagnostics.AddAttributeError(path.Root("condition").AtName("reducer"), "Reducer not used by anomaly detection",
			"Anomaly detection counts anomalous points (a sum over a count); remove condition.reducer.")
	}
	if m.Warning != nil && m.Warning.Threshold.IsNull() {
		resp.Diagnostics.AddAttributeError(path.Root("warning").AtName("threshold"), "Missing warning threshold",
			"A warning block needs a threshold.")
	}
	if !m.Labels.IsNull() && !unknown(m.Labels) {
		var labels map[string]string
		resp.Diagnostics.Append(m.Labels.ElementsAs(ctx, &labels, false)...)
		cps := setStrings(ctx, m.ContactPoints, &resp.Diagnostics)
		for k := range labels {
			if k == "kfuse_policy" || k == "kfuse_policy_group" {
				resp.Diagnostics.AddAttributeError(path.Root("labels"), "Reserved label",
					fmt.Sprintf("The label %q is reserved for Kloudfuse's notification policies.", k))
			}
			for _, cp := range cps {
				if cp == k {
					resp.Diagnostics.AddAttributeError(path.Root("labels"), "Label collides with a contact point",
						fmt.Sprintf("%q is a contact point, which is selected by the label %s=\"true\"; don't also set it in labels.", k, k))
				}
			}
		}
	}
	if resp.Diagnostics.HasError() {
		return
	}
	s, ok := m.spec(ctx, &resp.Diagnostics)
	if !ok || resp.Diagnostics.HasError() {
		return
	}
	for _, err := range s.Validate() {
		p, msg := specErrorPath(err)
		resp.Diagnostics.AddAttributeError(p, "Invalid alert configuration", msg)
	}
}

// specErrorPath maps "condition.threshold: message" to its attribute path.
func specErrorPath(err error) (path.Path, string) {
	attrPath, msg, ok := strings.Cut(err.Error(), ": ")
	if !ok || strings.ContainsAny(attrPath, " \"") {
		return path.Empty(), err.Error()
	}
	parts := strings.Split(attrPath, ".")
	var p path.Path
	for i, part := range parts {
		name, index := part, -1
		if open := strings.IndexByte(part, '['); open > 0 && strings.HasSuffix(part, "]") {
			if n, err := strconv.Atoi(part[open+1 : len(part)-1]); err == nil {
				name, index = part[:open], n
			}
		}
		if i == 0 {
			p = path.Root(name)
		} else {
			p = p.AtName(name)
		}
		if index >= 0 {
			p = p.AtListIndex(index)
		}
	}
	return p, msg
}

func (r *AlertResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() {
		return
	}
	requirePlanAvailable(ctx, r.client, "kloudfuse_alert", req, resp)
	var plan AlertResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if !plan.UID.IsUnknown() {
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("id"), plan.UID)...)
	}
	// The warning rule keeps its uid while the block stays.
	warningUID := types.StringNull()
	if plan.Warning != nil {
		var state AlertResourceModel
		if !req.State.Raw.IsNull() {
			resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
		}
		switch {
		case !req.State.Raw.IsNull() && state.UID.Equal(plan.UID) && !state.WarningUID.IsNull() && !state.WarningUID.IsUnknown():
			warningUID = state.WarningUID
		case req.State.Raw.IsNull() || plan.UID.IsUnknown():
			// Known at create: a warning rule left behind by a deleted main
			// rule is taken back with its own uid.
			warningUID = types.StringUnknown()
		default:
			warningUID = types.StringValue(alerts.WarningUID(plan.UID.ValueString()))
		}
	}
	resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("warning_uid"), warningUID)...)

	// An unset reducer: last, or for an APM threshold alert the editor's
	// choice for the operator.
	if plan.Condition != nil {
		var configured types.String
		resp.Diagnostics.Append(req.Config.GetAttribute(ctx, path.Root("condition").AtName("reducer"), &configured)...)
		if configured.IsNull() && !plan.Condition.Operator.IsUnknown() {
			reducer := "last"
			if plan.APM != nil && plan.Anomaly == nil {
				reducer = alerts.APMDefaultReducer(plan.Condition.Operator.ValueString())
			}
			resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("condition").AtName("reducer"), types.StringValue(reducer))...)
		}
	}
}

// resolveSpec is m.spec plus what the configuration leaves to the install:
// an APM alert's histogram family.
func (r *AlertResource) resolveSpec(ctx context.Context, m *AlertResourceModel, diags *diag.Diagnostics) alerts.Spec {
	s, _ := m.spec(ctx, diags)
	if a, isAPM := s.Stream.(alerts.APM); isAPM && m.APM != nil && m.APM.NativeHistogram.IsNull() && alerts.UsesHistogramFamily(a.KPI) {
		native, err := r.client.NativeHistogram(ctx)
		if err != nil {
			diags.AddError("Failed to read the install's APM histogram setting",
				err.Error()+". Set apm.native_histogram to say which latency histogram family this install emits.")
			return s
		}
		a.NativeHistogram = native
		s.Stream = a
	}
	return s
}

// --- CRUD ---

// alertRules are a spec's main rule and optional warning rule.
type alertRules struct {
	main    alerts.Rule
	warning *alerts.Rule
}

func (r *AlertResource) build(ctx context.Context, s alerts.Spec) (alertRules, error) {
	dsName := s.Stream.DatasourceName()
	ds, err := r.client.DatasourceByName(ctx, dsName)
	if err != nil {
		return alertRules{}, fmt.Errorf("looking up the %s datasource: %w", dsName, err)
	}
	main, warning, err := alerts.BuildRules(s, alerts.Datasource{UID: ds.UID, Type: ds.Type, MinStepSecs: ds.MinStepSecs()})
	if err != nil {
		return alertRules{}, err
	}
	return alertRules{main, warning}, nil
}

// writeGroup writes the alert's rule group, tf_<uid>, in its folder.
func (r *AlertResource) writeGroup(ctx context.Context, s alerts.Spec, rules alertRules) error {
	list := []alerts.Rule{rules.main}
	if rules.warning != nil {
		list = append(list, *rules.warning)
	}
	group := alerts.GroupName(s.UID)
	body := map[string]any{
		"title":     group,
		"folderUid": s.FolderUID,
		"interval":  alerts.IntervalSeconds(s.EvaluateEvery),
		"rules":     list,
	}
	return r.client.PutRuleGroup(ctx, s.FolderUID, group, body)
}

// getRule reads a rule by uid; nil when it doesn't exist.
func (r *AlertResource) getRule(ctx context.Context, uid string) (*alerts.Rule, error) {
	if uid == "" {
		return nil, nil
	}
	var rule alerts.Rule
	if err := r.client.GetAlertRuleInto(ctx, uid, &rule); err != nil {
		if client.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	return &rule, nil
}

// foreignRules returns the titles of the group's rules that aren't ours.
func foreignRules(g *client.RulerGroup, ours ...string) []string {
	var out []string
	if g == nil {
		return nil
	}
	for _, rule := range g.Rules {
		if !contains(ours, rule.GrafanaAlert.UID) {
			out = append(out, fmt.Sprintf("%q", rule.GrafanaAlert.Title))
		}
	}
	return out
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// queryExpr is a rule's query A expression.
func queryExpr(r *alerts.Rule) string {
	for _, q := range r.Data {
		if q.RefID == "A" {
			e, _ := q.Model["expr"].(string)
			return e
		}
	}
	return ""
}

// checkUIDsFree adds an error when a rule already uses one of the uids.
// orphanWarning returns this alert's warning rule left behind when its main
// rule was deleted outside Terraform: a rule whose parentRuleUid names uid,
// either at <uid>-w or in the alert's group tf_<uid> (an imported alert's
// warning keeps the random uid the UI gave it).
func (r *AlertResource) orphanWarning(ctx context.Context, uid, folderUID string) (*alerts.Rule, error) {
	w, err := r.getRule(ctx, alerts.WarningUID(uid))
	if err != nil {
		return nil, err
	}
	if w != nil && w.Annotations["parentRuleUid"] == uid {
		return w, nil
	}
	g, err := r.client.GetRulerGroup(ctx, folderUID, alerts.GroupName(uid))
	if err != nil || g == nil {
		return nil, err
	}
	for _, rule := range g.Rules {
		if rule.Annotations["parentRuleUid"] == uid && rule.GrafanaAlert.UID != uid {
			return r.getRule(ctx, rule.GrafanaAlert.UID)
		}
	}
	return nil, nil
}

func (r *AlertResource) checkUIDsFree(ctx context.Context, op string, diags *diag.Diagnostics, uids ...string) bool {
	for _, u := range uids {
		if u == "" {
			continue
		}
		existing, err := r.getRule(ctx, u)
		if err != nil {
			diags.AddError("Failed to "+op+" alert", err.Error())
			return false
		}
		if existing != nil {
			diags.AddError("Alert rule uid already in use",
				fmt.Sprintf("An alert rule with uid %q already exists (%q, in folder %q). Writing this alert would "+
					"overwrite it. To manage an existing alert with Terraform, import it: terraform import <address> <uid>; "+
					"otherwise pick another uid.", u, existing.Title, existing.FolderUID))
			return false
		}
	}
	return true
}

// checkGroupOwned adds an error when the alert's group, tf_<uid> in
// folderUID, holds a rule other than owned. A rule there whose
// parentRuleUid is uid is this alert's warning (one added in the alert
// editor has a uid of its own), and is owned too: the write replaces it.
func (r *AlertResource) checkGroupOwned(ctx context.Context, op, folderUID, uid string, owned []string, diags *diag.Diagnostics) bool {
	group := alerts.GroupName(uid)
	g, err := r.client.GetRulerGroup(ctx, folderUID, group)
	if err != nil {
		diags.AddError("Failed to "+op+" alert", err.Error())
		return false
	}
	if g != nil {
		owned = append([]string(nil), owned...)
		for _, rule := range g.Rules {
			if rule.Annotations["parentRuleUid"] == uid {
				owned = append(owned, rule.GrafanaAlert.UID)
			}
		}
	}
	if foreign := foreignRules(g, owned...); len(foreign) > 0 {
		diags.AddError("Rule group already in use",
			fmt.Sprintf("The rule group %q in folder %q already holds alert rules this alert doesn't own (%s), which "+
				"writing it would delete. Terraform keeps each alert in a group of its own; pick another uid or folder, "+
				"or move those rules.", group, folderUID, strings.Join(foreign, ", ")))
		return false
	}
	return true
}

// deleteRule deletes a rule if it exists. (The AlertProxy answers a delete
// of a missing rule with a 500, so existence is checked first.)
func (r *AlertResource) deleteRule(ctx context.Context, uid string) error {
	rule, err := r.getRule(ctx, uid)
	if err != nil || rule == nil {
		return err
	}
	return r.client.DeleteAlertRuleByUID(ctx, uid)
}

// removeRules takes the alert's rules out of a group: the whole group when
// only they are in it. Besides uids, a rule there whose parentRuleUid is
// parent is the alert's too: a warning added in the alert editor, which has
// a uid of its own the state doesn't know.
func (r *AlertResource) removeRules(ctx context.Context, folderUID, group, parent string, uids ...string) error {
	g, err := r.client.GetRulerGroup(ctx, folderUID, group)
	if err != nil || g == nil {
		return err
	}
	uids = append([]string(nil), uids...)
	for _, rule := range g.Rules {
		if rule.Annotations["parentRuleUid"] == parent && !contains(uids, rule.GrafanaAlert.UID) {
			uids = append(uids, rule.GrafanaAlert.UID)
		}
	}
	if len(foreignRules(g, uids...)) == 0 {
		return r.client.DeleteRuleGroup(ctx, folderUID, group)
	}
	for _, rule := range g.Rules {
		if contains(uids, rule.GrafanaAlert.UID) {
			if err := r.client.DeleteAlertRuleByUID(ctx, rule.GrafanaAlert.UID); err != nil {
				return err
			}
		}
	}
	return nil
}

func (r *AlertResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan AlertResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	// Pick the uid here when none is configured, as folders do.
	if plan.UID.IsUnknown() || plan.UID.IsNull() {
		plan.UID = types.StringValue(newFolderUID())
	}
	uid := plan.UID.ValueString()
	plan.ID = plan.UID
	// The group write would move or replace any rule already using one of
	// these uids, wherever it is, and delete whatever else the group holds:
	// a new alert owns none of them. The one exception is this alert's own
	// warning rule left behind when its main rule was deleted outside
	// Terraform (parentRuleUid names this uid): recreating the alert takes
	// it back, keeping its uid, or deletes it first when the configuration
	// no longer has a warning (before anything is saved, so a failed delete
	// is retried by the next apply rather than forgotten).
	// Read-only checks first: an orphan exists only when the main rule is
	// gone, so a live alert at this uid is refused before anything is
	// deleted.
	if !r.checkUIDsFree(ctx, "create", &resp.Diagnostics, uid) {
		return
	}
	orphan, err := r.orphanWarning(ctx, uid, plan.Folder.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Failed to create alert", err.Error())
		return
	}
	var owned []string
	if orphan != nil {
		owned = []string{orphan.UID}
	}
	switch {
	case plan.Warning != nil && orphan != nil:
		plan.WarningUID = types.StringValue(orphan.UID)
	case plan.Warning != nil:
		plan.WarningUID = types.StringValue(alerts.WarningUID(uid))
	default:
		plan.WarningUID = types.StringNull()
	}
	s := r.resolveSpec(ctx, &plan, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	warningToCheck := strVal(plan.WarningUID)
	if orphan != nil && warningToCheck == orphan.UID {
		warningToCheck = ""
	}
	if !r.checkUIDsFree(ctx, "create", &resp.Diagnostics, warningToCheck) ||
		!r.checkGroupOwned(ctx, "create", s.FolderUID, uid, owned, &resp.Diagnostics) {
		return
	}
	// Only now, with every check passed: a left-behind warning the
	// configuration no longer has is deleted before anything is saved, so a
	// failed delete is retried by the next apply rather than forgotten.
	if orphan != nil && plan.Warning == nil {
		if err := r.deleteRule(ctx, orphan.UID); err != nil {
			resp.Diagnostics.AddError("Failed to create alert",
				fmt.Sprintf("The warning rule %q left behind by the deleted alert couldn't be removed: %s", orphan.UID, err))
			return
		}
	}
	s.Created = client.AlertCreatedStamp(time.Now())
	s.QueryTimestamp = s.Created
	rules, err := r.build(ctx, s)
	if err != nil {
		resp.Diagnostics.AddError("Failed to create alert", err.Error())
		return
	}
	if err := r.writeGroup(ctx, s, rules); err != nil {
		// The group PUT is idempotent: after a lost response, the rule
		// either exists as written or not at all.
		created, gerr := r.getRule(ctx, uid)
		if !client.AmbiguousWrite(err) || gerr != nil || created == nil {
			resp.Diagnostics.AddError("Failed to create alert", err.Error())
			return
		}
	}
	plan.InSync = types.BoolValue(true)
	plan.Managed = r.lock(ctx, s.FolderUID, uid, strVal(plan.WarningUID), lockAfterCreate, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *AlertResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state AlertResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	uid := strVal(state.UID)
	if uid == "" {
		uid = strVal(state.ID)
	}
	main, err := r.getRule(ctx, uid)
	if err != nil {
		resp.Diagnostics.AddError("Failed to read alert", err.Error())
		return
	}
	if main == nil {
		resp.State.RemoveResource(ctx)
		return
	}
	importing := state.Title.IsNull()
	// Enforced only on import: an alert already managed that a newer editor
	// saved reads as out of sync, and the next apply writes this version
	// back, rather than failing every plan in the workspace.
	if err := alerts.CheckVersion(*main); err != nil {
		if importing {
			resp.Diagnostics.AddError("Unsupported alert rule", err.Error())
			return
		}
		resp.Diagnostics.AddWarning("Alert saved by a newer alert editor", err.Error()+
			". It reads as changed outside Terraform; the next apply writes it back as this provider writes it.")
	}
	var group struct {
		Interval int64         `json:"interval"`
		Rules    []alerts.Rule `json:"rules"`
	}
	if err := r.client.RuleGroupInto(ctx, main.FolderUID, main.RuleGroup, &group); err != nil && !client.IsNotFound(err) {
		resp.Diagnostics.AddError("Failed to read the alert's rule group", err.Error())
		return
	}

	var warning *alerts.Rule
	if importing {
		warning = alerts.FindWarningChild(group.Rules, uid)
	} else if w := strVal(state.WarningUID); w != "" {
		if warning, err = r.getRule(ctx, w); err != nil {
			resp.Diagnostics.AddError("Failed to read the alert's warning rule", err.Error())
			return
		}
	}

	userTrue := map[string]bool{}
	if !importing && !state.Labels.IsNull() && !state.Labels.IsUnknown() {
		var labels map[string]string
		resp.Diagnostics.Append(state.Labels.ElementsAs(ctx, &labels, false)...)
		for k, v := range labels {
			if v == "true" {
				userTrue[k] = true
			}
		}
	}
	// The stream's datasource: its minimum step reads a forecast's interval
	// back, and a logs rule on another datasource is LogQL.
	var minStep int64
	var dsUID string
	if stream := alerts.StreamFor(main.Annotations["ruleType"]); stream != nil {
		ds, err := r.client.DatasourceByName(ctx, stream.DatasourceName())
		if err != nil {
			resp.Diagnostics.AddError("Failed to read alert", fmt.Sprintf("looking up the %s datasource: %s", stream.DatasourceName(), err))
			return
		}
		minStep, dsUID = ds.MinStepSecs(), ds.UID
		if importing && stream.RuleType() == "logs" && alerts.QueryDatasourceUID(*main) != ds.UID {
			resp.Diagnostics.AddError("Can't import alert", fmt.Sprintf("Alert rule %q queries datasource %q, not %s: it is a "+
				"LogQL alert. The Kloudfuse alert editor no longer edits LogQL alerts, and the provider manages FuseQL logs alerts only.",
				uid, alerts.QueryDatasourceUID(*main), stream.DatasourceName()))
			return
		}
	}
	opts := alerts.ReadOptions{IntervalSecs: group.Interval, MinStepSecs: minStep, UserTrueLabels: userTrue, DatasourceUID: dsUID}
	if main.Annotations["ruleType"] == "apm" && alerts.UsesHistogramFamily(alerts.APMKPIOf(*main)) {
		// The configured family, else the install's.
		if !importing && state.APM != nil && !state.APM.NativeHistogram.IsNull() {
			opts.NativeHistogram = state.APM.NativeHistogram.ValueBool()
		} else {
			native, err := r.client.NativeHistogram(ctx)
			if err != nil {
				resp.Diagnostics.AddError("Failed to read alert", err.Error()+". Set apm.native_histogram to say which latency histogram family this install emits.")
				return
			}
			opts.NativeHistogram = native
		}
	}
	derived, derr := alerts.FromRules(*main, warning, opts)
	if importing {
		if derr != nil {
			resp.Diagnostics.AddError("Can't import alert", derr.Error())
			return
		}
		state.fromSpec(derived, opts.NativeHistogram)
	} else {
		r.mergeDrift(&state, derived, *main, group.Interval)
	}

	// In sync when the rules are what the state's spec writes.
	s := r.resolveSpec(ctx, &state, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	s.Created = main.Annotations["created"]
	s.QueryTimestamp = alerts.QueryTimestamp(queryExpr(main))
	rules, err := r.build(ctx, s)
	if err != nil {
		resp.Diagnostics.AddError("Failed to read alert", err.Error())
		return
	}
	drift := alerts.Diff(rules.main, *main)
	switch {
	case rules.warning != nil && warning == nil:
		drift = append(drift, "the warning rule is missing")
	case rules.warning != nil:
		drift = append(drift, alerts.Diff(*rules.warning, *warning)...)
	}
	if rules.warning == nil && alerts.FindWarningChild(group.Rules, uid) != nil {
		drift = append(drift, "a warning rule was added")
	}
	// The group's interval, even one evaluate_every can't name.
	if want := alerts.IntervalSeconds(strVal(state.EvaluateEvery)); main.RuleGroup == alerts.GroupName(uid) && group.Interval != want {
		drift = append(drift, fmt.Sprintf("rule group interval: want %ds, have %ds", want, group.Interval))
	}
	state.InSync = types.BoolValue(len(drift) == 0)
	switch {
	case len(drift) > 0 && importing:
		resp.Diagnostics.AddWarning(ImportRewriteSummary, importRewriteDetail(uid, drift))
	case len(drift) > 0:
		resp.Diagnostics.AddWarning("Alert changed outside Terraform",
			fmt.Sprintf("Alert %q differs from its configuration (%s). The next apply writes it back.", uid, strings.Join(drift, "; ")))
	}
	state.Managed = r.readLock(ctx, main.FolderUID, uid, strVal(state.WarningUID), &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

// mergeDrift copies into state the fields a change outside Terraform maps
// back to: title, folder, labels and contact points, the annotations
// (custom ones included),
// is_paused and evaluate_every. The rest shows up as in_sync = false.
func (r *AlertResource) mergeDrift(state *AlertResourceModel, server alerts.Spec, main alerts.Rule, intervalSecs int64) {
	state.Title = types.StringValue(main.Title)
	state.Folder = types.StringValue(main.FolderUID)
	state.IsPaused = types.BoolValue(main.IsPaused)
	cps, labels := server.ContactPoints, server.Labels
	if server.Labels == nil {
		// FromRules failed before reading labels: split them here.
		labels = map[string]string{}
		for k, v := range main.Labels {
			if k == "kfuse_policy" || k == "kfuse_policy_group" {
				continue
			}
			if v == "true" {
				cps = append(cps, k)
			} else {
				labels[k] = v
			}
		}
	}
	state.ContactPoints = stringSetOf(cps)
	state.Labels = stringMapOf(labels)
	custom := map[string]string{}
	for k, v := range main.Annotations {
		if !alerts.ReservedAnnotations[k] {
			custom[k] = v
		}
	}
	state.Annotations = stringMapOf(custom)
	ann := func(cur types.String, key string) types.String {
		v := main.Annotations[key]
		if v == "" && cur.IsNull() {
			return cur
		}
		return types.StringValue(v)
	}
	state.Summary = ann(state.Summary, "summary")
	state.Description = ann(state.Description, "description")
	state.RunbookURL = ann(state.RunbookURL, "runbook_url")
	every := ""
	for _, e := range alerts.EvalIntervals {
		if alerts.IntervalSeconds(e) == intervalSecs {
			every = e
		}
	}
	if every != "" {
		state.EvaluateEvery = types.StringValue(every)
	}
}

// buildKeepingQueryTime builds the rules for an update. A GraphQL stream's
// query keeps the time it was written while it is otherwise unchanged, and
// takes the time of this write when it changes or when there is no rule to
// keep it from (deleted since the plan read it).
func (r *AlertResource) buildKeepingQueryTime(ctx context.Context, s alerts.Spec, current *alerts.Rule, now time.Time) (alertRules, error) {
	s.QueryTimestamp = client.AlertCreatedStamp(now)
	if current == nil {
		return r.build(ctx, s)
	}
	if ts := alerts.QueryTimestamp(queryExpr(current)); ts != "" {
		s.QueryTimestamp = ts
	}
	rules, err := r.build(ctx, s)
	if err == nil && queryExpr(&rules.main) != queryExpr(current) {
		s.QueryTimestamp = client.AlertCreatedStamp(now)
		rules, err = r.build(ctx, s)
	}
	return rules, err
}

func (r *AlertResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state AlertResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	uid := plan.UID.ValueString()
	plan.ID = plan.UID
	s := r.resolveSpec(ctx, &plan, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	current, err := r.getRule(ctx, uid)
	if err != nil {
		resp.Diagnostics.AddError("Failed to update alert", err.Error())
		return
	}
	// The created stamp is kept, as the editor keeps it on an edit.
	s.Created = client.AlertCreatedStamp(time.Now())
	if current != nil && current.Annotations["created"] != "" {
		s.Created = current.Annotations["created"]
	}
	rules, err := r.buildKeepingQueryTime(ctx, s, current, time.Now())
	if err != nil {
		resp.Diagnostics.AddError("Failed to update alert", err.Error())
		return
	}
	ours := []string{uid}
	if w := strVal(state.WarningUID); w != "" {
		ours = append(ours, w)
	}
	// The write replaces the destination group and moves any rule using a
	// uid it names: only this alert's own rules may be there or use them.
	if w := strVal(plan.WarningUID); w != "" && !contains(ours, w) && !r.checkUIDsFree(ctx, "update", &resp.Diagnostics, w) {
		return
	}
	if !r.checkGroupOwned(ctx, "update", s.FolderUID, uid, ours, &resp.Diagnostics) {
		return
	}
	if err := r.writeGroup(ctx, s, rules); err != nil {
		resp.Diagnostics.AddError("Failed to update alert", err.Error())
		return
	}
	// A folder move (or a group change made in the editor) leaves the old
	// group behind when Grafana didn't move the rules with the write.
	if current != nil && (current.FolderUID != s.FolderUID || current.RuleGroup != alerts.GroupName(uid)) {
		if err := r.removeRules(ctx, current.FolderUID, current.RuleGroup, uid, ours...); err != nil {
			resp.Diagnostics.AddError("Failed to clean up the alert's previous rule group", err.Error())
			return
		}
	}
	// A warning rule that is no longer configured, wherever it is.
	if old := strVal(state.WarningUID); old != "" && old != strVal(plan.WarningUID) {
		if err := r.deleteRule(ctx, old); err != nil {
			resp.Diagnostics.AddError("Failed to delete the alert's warning rule", err.Error())
			return
		}
	}
	plan.InSync = types.BoolValue(true)
	plan.Managed = r.lock(ctx, s.FolderUID, uid, strVal(plan.WarningUID), lockObject, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *AlertResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state AlertResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	uid := state.UID.ValueString()
	ours := []string{uid}
	if w := strVal(state.WarningUID); w != "" {
		ours = append(ours, w)
	}
	main, err := r.getRule(ctx, uid)
	if err != nil {
		resp.Diagnostics.AddError("Failed to delete alert", err.Error())
		return
	}
	folder, group := strVal(state.Folder), alerts.GroupName(uid)
	if main != nil {
		folder, group = main.FolderUID, main.RuleGroup
	}
	if err := r.removeRules(ctx, folder, group, uid, ours...); err != nil {
		resp.Diagnostics.AddError("Failed to delete alert", err.Error())
		return
	}
	// Rules that were somewhere else (moved in the editor).
	for _, u := range ours {
		if err := r.deleteRule(ctx, u); err != nil {
			resp.Diagnostics.AddError("Failed to delete alert", err.Error())
			return
		}
	}
	// The markers go with the rules: user-mgmt-service unmarks deleted rules
	// and groups.
}

// alertLocks are the markers of an alert: its group, its rule and its
// warning rule.
func alertLocks(folderUID, uid, warningUID string) [][2]string {
	locks := [][2]string{
		{client.ManagedTypeAlertRuleGroup, client.AlertRuleGroupKey(folderUID, alerts.GroupName(uid))},
		{client.ManagedTypeAlertRule, uid},
	}
	if warningUID != "" {
		locks = append(locks, [2]string{client.ManagedTypeAlertRule, warningUID})
	}
	return locks
}

// lock sets the alert's markers with lockAfterCreate or lockObject. (The
// group write already marks them; this also covers an import, whose first
// apply locks it.) A folder move's old group marker is user-mgmt-service's
// to remove.
func (r *AlertResource) lock(ctx context.Context, folderUID, uid, warningUID string,
	set func(context.Context, *client.Client, string, string, *diag.Diagnostics) types.Bool, diags *diag.Diagnostics) types.Bool {
	for _, l := range alertLocks(folderUID, uid, warningUID) {
		if !set(ctx, r.client, l[0], l[1], diags).ValueBool() {
			return types.BoolValue(false)
		}
	}
	return types.BoolValue(true)
}

// readLock reports the alert as locked when its group and every rule are.
func (r *AlertResource) readLock(ctx context.Context, folderUID, uid, warningUID string, diags *diag.Diagnostics) types.Bool {
	for _, l := range alertLocks(folderUID, uid, warningUID) {
		locked := readLocked(ctx, r.client, l[0], l[1], diags)
		if !locked.ValueBool() {
			return locked
		}
	}
	return types.BoolValue(true)
}

func (r *AlertResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	if !alertUIDRE.MatchString(req.ID) || len(req.ID) > 40 {
		resp.Diagnostics.AddError("Invalid import ID", fmt.Sprintf("%q isn't an alert rule uid.", req.ID))
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("uid"), req.ID)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), req.ID)...)
}

// ImportRewriteSummary is the summary of the warning an import raises for an
// alert not stored exactly as the provider writes it; ImportRewriteDrift
// reads its detail.
const ImportRewriteSummary = "Imported alert will be rewritten by the next apply"

// importRewriteDrift starts the warning's machine-readable list of what
// differs: a JSON array, since a difference quotes values (a rule group
// name) that can hold any separator.
const importRewriteDrift = "\n\nWhat differs: "

func importRewriteDetail(uid string, drift []string) string {
	list, _ := json.Marshal(drift)
	return fmt.Sprintf("Alert %q isn't stored exactly as this provider writes it. The first apply rewrites it, "+
		"moving it and its warning rule into the rule group %q; an alert made in the alert editor always "+
		"differs at least in its rule group.", uid, alerts.GroupName(uid)) + importRewriteDrift + string(list)
}

// ImportRewriteDrift returns the alert uid an ImportRewriteSummary warning's
// detail names, and what it says differs, one entry per difference; ok is
// false when the detail isn't one. (Terraform gives the warning no resource
// address, so the uid, which is the import ID, is how to match it.)
func ImportRewriteDrift(detail string) (uid string, drift []string, ok bool) {
	const lead = "Alert "
	i := strings.Index(detail, " isn't stored exactly as this provider writes it.")
	j := strings.LastIndex(detail, importRewriteDrift)
	if !strings.HasPrefix(detail, lead) || i < len(lead) || j < i {
		return "", nil, false
	}
	uid, err := strconv.Unquote(detail[len(lead):i])
	if err != nil || json.Unmarshal([]byte(detail[j+len(importRewriteDrift):]), &drift) != nil || len(drift) == 0 {
		return "", nil, false
	}
	return uid, drift, true
}

// importRewriteStepRE matches a difference in a query's step, which the
// editor computes from the window and the datasource's minimum step.
var importRewriteStepRE = regexp.MustCompile(`^data\[\d+\]\.model\.(interval|intervalMs): `)

// ImportRewriteExpected reports whether drift, from ImportRewriteDrift, is
// only what the first apply is expected to change: the rule group, which
// every alert from the alert editor differs in, and the query step, which
// the editor has computed as the provider does since 2026-10 (firebird
// #805) and which saving the alert in it would change the same way. steps
// says whether the step is among them.
func ImportRewriteExpected(drift []string) (expected, steps bool) {
	for _, d := range drift {
		switch {
		case strings.HasPrefix(d, "ruleGroup: "):
		case importRewriteStepRE.MatchString(d):
			steps = true
		default:
			return false, false
		}
	}
	return len(drift) > 0, steps
}
