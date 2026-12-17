package provider

import (
	"context"
	"fmt"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringdefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

var (
	_ resource.Resource                   = &LogParserSettingsResource{}
	_ resource.ResourceWithConfigure      = &LogParserSettingsResource{}
	_ resource.ResourceWithImportState    = &LogParserSettingsResource{}
	_ resource.ResourceWithModifyPlan     = &LogParserSettingsResource{}
	_ resource.ResourceWithValidateConfig = &LogParserSettingsResource{}
)

// logParserSettingsID is the singleton's id and import ID, the name of its marker.
const logParserSettingsID = client.LogParserSettingsMarkerName

func NewLogParserSettingsResource() resource.Resource { return &LogParserSettingsResource{} }

// LogParserSettingsResource manages the admin parser settings, outside the
// pipeline list: rows of TRUNCATE, LIMIT_FACETS, AUTO_EXTRACT and the
// core-field settings (LOG_LEVEL, TIMESTAMP, SOURCE), each with its own
// conditions.
type LogParserSettingsResource struct {
	client *client.Client
}

// LogParserSettingsResourceModel is the resource's state.
type LogParserSettingsResourceModel struct {
	ID       types.String `tfsdk:"id"`
	Settings types.List   `tfsdk:"settings"`
	Managed  types.Bool   `tfsdk:"managed"`
}

// settingKind is a kind of setting row whose arguments are a table of fields,
// as a rule type's are: its attribute, its one-of input key and its __typename.
// truncate and limit_facets are written out below instead, for their
// validators and default.
type settingKind struct {
	tf, input, typename, desc string
	fields                    []argField
}

var settingKinds = []settingKind{
	{tf: "auto_extract", input: "autoExtract", typename: "AutoExtractArguments", fields: ruleFields("auto_extract"),
		desc: "Configure the automatic extraction of the log line (JSON, logfmt, key=value), before every pipeline."},
	{tf: "log_level", input: "logLevel", typename: "LogLevelSettingArguments",
		desc: "Detect the level of a log no pipeline step gave one, after every pipeline. A field left unset comes from the Default row, then the built-in default.",
		fields: []argField{
			{tf: "level_sources", api: "levelSources", kind: argObjects, minItems: 1, desc: "Where to look, in order (AGENT, LABEL, FACET, MESSAGE when unset).",
				objFields: []argField{
					{tf: "kind", api: "kind", required: true, oneOf: []string{"AGENT", "LABEL", "FACET", "MESSAGE"},
						desc: "AGENT (the level the agent reported), LABEL, FACET or MESSAGE."},
					{tf: "name", api: "name", serverDefault: true,
						desc: "LABEL or FACET: the one field to read (bare name). Unset reads any level-keyed one."},
				}},
			{tf: "words", api: "words", kind: argObjects, serverDefault: true, desc: "Extra words in the log line that mean a level.",
				objFields: []argField{
					{tf: "token", api: "token", required: true, fold: true, desc: "The word, without spaces or `=`. Matched without case."},
					{tf: "level", api: "level", required: true, oneOf: levels, desc: "The level it means."},
				}},
			{tf: "default_level", api: "defaultLevel", oneOf: levels, desc: "The level when nothing in `level_sources` yields one (INFO when unset)."},
			{tf: "lookahead_bytes", api: "lookaheadBytes", kind: argInt, positive: true, desc: "How far into the log line to look for a level word (50 when unset)."},
		}},
	{tf: "timestamp", input: "timestamp", typename: "TimestampSettingArguments",
		desc: "Parse the values SET_TIMESTAMP steps read, and detect the timestamp of a log they don't decide, after every pipeline. " +
			"A field left unset comes from the Default row, then the built-in default.",
		fields: []argField{
			{tf: "timestamp_sources", api: "timestampSources", kind: argStrings, oneOf: []string{"AGENT", "LABEL", "FACET", "MESSAGE", "INGEST"},
				minItems: 1, desc: "Where to detect, in order, for a log no write decided (AGENT, LABEL, FACET, MESSAGE, INGEST when unset). INGEST always resolves, so put it last."},
			{tf: "formats", api: "formats", kind: argStrings, serverDefault: true, desc: "Joda-Time formats, or `epoch`, `epochMillis`, `ISO8601`. They beat the built-in formats."},
			{tf: "max_past_ms", api: "maxPastMs", kind: argInt, nonNegative: true, desc: "How old a timestamp may be (one hour when unset; 0 disables the bound)."},
			{tf: "max_future_ms", api: "maxFutureMs", kind: argInt, nonNegative: true, desc: "How far ahead a timestamp may be (one hour when unset; 0 disables the bound)."},
			{tf: "max_cached_formats", api: "maxCachedFormats", kind: argInt, nonNegative: true, desc: "Default row only. How many formats a source may learn before its full scan stops (2 when unset; 0 for no cache)."},
			{tf: "max_detection_events", api: "maxDetectionEvents", kind: argInt, nonNegative: true, desc: "Default row only. How many logs of a source may reach the full scan (100000 when unset; 0 for no limit)."},
			{tf: "max_unproductive_scans", api: "maxUnproductiveScans", kind: argInt, nonNegative: true, desc: "Default row only. How many scans that find nothing a source may run before its full scan stops (256 when unset; 0 for no limit)."},
		}},
	{tf: "source", input: "source", typename: "SourceSettingArguments",
		desc:   "The source of a log whose source is still empty or `unknown` after every pipeline.",
		fields: []argField{{tf: "default_source", api: "defaultSource", required: true, desc: "The source."}}},
}

// ruleFields is the rule type tf's fields.
func ruleFields(tf string) []argField {
	for _, t := range ruleTypes {
		if t.tf == tf {
			return t.fields
		}
	}
	return nil
}

// settingKindNames is every kind's attribute, for messages.
var settingKindNames = func() string {
	names := []string{"truncate", "limit_facets"}
	for _, k := range settingKinds {
		names = append(names, k.tf)
	}
	return strings.Join(names[:len(names)-1], ", ") + " and " + names[len(names)-1]
}()

var (
	truncateAttrTypes    = map[string]attr.Type{"max_bytes": types.Int64Type}
	limitFacetsAttrTypes = map[string]attr.Type{"max": types.Int64Type, "scope": types.StringType}
	settingAttrTypes     = func() map[string]attr.Type {
		out := map[string]attr.Type{
			"conditions":   types.ListType{ElemType: conditionType},
			"truncate":     types.ObjectType{AttrTypes: truncateAttrTypes},
			"limit_facets": types.ObjectType{AttrTypes: limitFacetsAttrTypes},
		}
		for _, k := range settingKinds {
			out[k.tf] = types.ObjectType{AttrTypes: fieldAttrTypes(k.fields)}
		}
		return out
	}()
	settingObjType = types.ObjectType{AttrTypes: settingAttrTypes}
)

func (r *LogParserSettingsResource) Metadata(ctx context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_log_parser_settings"
}

func (r *LogParserSettingsResource) Schema(ctx context.Context, req resource.SchemaRequest, resp *resource.SchemaResponse) {
	setting := map[string]schema.Attribute{
		"conditions": conditionsSchema("The conditions, ANDed, that select the logs the setting applies to. `[]` (the default) matches every log."),
		"truncate": schema.SingleNestedAttribute{Optional: true, MarkdownDescription: "Cut the log line, before every pipeline.",
			Attributes: map[string]schema.Attribute{
				"max_bytes": schema.Int64Attribute{Optional: true, MarkdownDescription: "The most bytes a line keeps; 0 disables truncation. Unset (`truncate = {}`) is the built-in 100 KiB.",
					Validators: []validator.Int64{int64validator.AtLeast(0)}},
			}},
		"limit_facets": schema.SingleNestedAttribute{Optional: true, MarkdownDescription: "Keep at most `max` facets, after every pipeline.",
			Attributes: map[string]schema.Attribute{
				"max": schema.Int64Attribute{Required: true, MarkdownDescription: "The most facets.",
					Validators: []validator.Int64{int64validator.AtLeast(0)}},
				"scope": schema.StringAttribute{Optional: true, Computed: true, Default: stringdefault.StaticString("EXTRACTION"),
					MarkdownDescription: "`EXTRACTION` (the default) caps the facets a log keeps; `FINGERPRINT` caps those in its fingerprint.",
					Validators:          []validator.String{stringvalidator.OneOf("EXTRACTION", "FINGERPRINT")}},
			}},
	}
	for _, k := range settingKinds {
		attrs := map[string]schema.Attribute{}
		for _, f := range k.fields {
			attrs[f.tf] = f.schemaAttr()
		}
		setting[k.tf] = schema.SingleNestedAttribute{Optional: true, MarkdownDescription: k.desc, Attributes: attrs}
	}
	resp.Schema = schema.Schema{
		MarkdownDescription: "The admin log parser settings: one per install, outside the pipeline list. Each kind of setting " +
			"is an ordered list of rows: its Default row is its first when that has no conditions. Of a kind's rows that match " +
			"a log, the last one wins as a whole, a field it leaves unset coming from the Default row, and settings win over a " +
			"pipeline's. TRUNCATE and AUTO_EXTRACT apply before every pipeline, and their conditions read the log as it arrived " +
			"(its labels and the agent's facets). LIMIT_FACETS, LOG_LEVEL, TIMESTAMP and SOURCE apply after every pipeline, to " +
			"the log as the pipelines left it; the last three decide what no pipeline step wrote.\n\nCreating it is refused " +
			"while settings already exist (import them: `terraform import kloudfuse_log_parser_settings.this default`), and " +
			"destroying it removes every setting.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{Computed: true, MarkdownDescription: "Always `" + logParserSettingsID + "`, and the import ID.",
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()}},
			"managed": managedAttribute(),
			"settings": schema.ListNestedAttribute{
				Required:            true,
				MarkdownDescription: "The settings, in order: of a kind's rows that match a log, the last one wins. Each sets exactly one of " + settingKindNames + ".",
				NestedObject:        schema.NestedAttributeObject{Attributes: setting},
			},
		},
	}
}

// ValidateConfig requires exactly one kind per setting.
func (r *LogParserSettingsResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var m LogParserSettingsResourceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &m)...)
	if resp.Diagnostics.HasError() || m.Settings.IsUnknown() || m.Settings.IsNull() {
		return
	}
	// timestampSeen: a TIMESTAMP row came before; only the first, when it has no conditions, is the Default row.
	timestampSeen := false
	for i, e := range m.Settings.Elements() {
		o, ok := e.(types.Object)
		if !ok || o.IsUnknown() {
			continue
		}
		if ts := tfObject(o.Attributes()["timestamp"]); !ts.IsNull() && !ts.IsUnknown() {
			conds := tfList(o.Attributes()["conditions"])
			defaultRow := !timestampSeen && (conds.IsNull() || len(conds.Elements()) == 0)
			timestampSeen = true
			for _, f := range []string{"max_cached_formats", "max_detection_events", "max_unproductive_scans"} {
				if v := ts.Attributes()[f]; !defaultRow && !v.IsNull() && !v.IsUnknown() && !conds.IsUnknown() {
					resp.Diagnostics.AddAttributeError(path.Root("settings").AtListIndex(i).AtName("timestamp").AtName(f),
						"Default row only", f+" is the TIMESTAMP Default row's only: the first timestamp row, with no conditions.")
				}
			}
		}
		set, unknown := 0, false
		for _, k := range settingKindAttrs() {
			switch v := o.Attributes()[k]; {
			case v.IsUnknown():
				unknown = true
			case !v.IsNull():
				set++
			}
		}
		at := path.Root("settings").AtListIndex(i)
		validateConditions(tfList(o.Attributes()["conditions"]), at.AtName("conditions"), &resp.Diagnostics)
		if unknown {
			continue
		}
		if set != 1 {
			resp.Diagnostics.AddAttributeError(at, "Set one kind", "Each setting sets exactly one of "+settingKindNames+".")
			continue
		}
		validateSettingKind(o, at, &resp.Diagnostics)
	}
}

func (r *LogParserSettingsResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() {
		return
	}
	requirePlanAvailable(ctx, r.client, "kloudfuse_log_parser_settings", req, resp)
}

func (r *LogParserSettingsResource) Configure(ctx context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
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

// validateSettingKind checks a row's arguments as the API does, for the kinds whose rules a field table can't
// say.
func validateSettingKind(o types.Object, at path.Path, diags *diag.Diagnostics) {
	for tf, what := range map[string]string{"auto_extract": "AUTO_EXTRACT", "log_level": "LOG_LEVEL", "timestamp": "TIMESTAMP"} {
		if k := tfObject(o.Attributes()[tf]); !k.IsNull() && !k.IsUnknown() {
			requireOneArg(k.Attributes(), at.AtName(tf), what, diags)
		}
	}
	if k := tfObject(o.Attributes()["log_level"]); !k.IsNull() && !k.IsUnknown() {
		a, kat := k.Attributes(), at.AtName("log_level")
		seen := map[string]bool{}
		for i, e := range tfList(a["level_sources"]).Elements() {
			src := tfObject(e).Attributes()
			kind, name := tfString(src["kind"]), tfString(src["name"])
			if kind.IsUnknown() || name.IsUnknown() {
				continue
			}
			key := kind.ValueString()
			if n := strings.TrimSpace(name.ValueString()); n != "" {
				if key != "LABEL" && key != "FACET" {
					diags.AddAttributeError(kat.AtName("level_sources").AtListIndex(i).AtName("name"), "Not a named source",
						"Only LABEL and FACET name one field; "+key+" takes no name.")
				}
				validateBareName(name, kat.AtName("level_sources").AtListIndex(i).AtName("name"), diags)
				key += "/" + n
			}
			if seen[key] {
				diags.AddAttributeError(kat.AtName("level_sources").AtListIndex(i), "Listed twice", "Each level source is listed once.")
			}
			seen[key] = true
		}
		seen = map[string]bool{}
		for i, e := range tfList(a["words"]).Elements() {
			tok := tfString(tfObject(e).Attributes()["token"])
			if tok.IsUnknown() {
				continue
			}
			t := strings.ToLower(strings.TrimSpace(tok.ValueString()))
			switch {
			case t == "" || strings.ContainsAny(t, "= \t\r\n"):
				diags.AddAttributeError(kat.AtName("words").AtListIndex(i).AtName("token"), "Not a word", "A word is not empty, and has no spaces and no `=`.")
			case seen[t]:
				diags.AddAttributeError(kat.AtName("words").AtListIndex(i).AtName("token"), "Listed twice", "Each word is listed once, compared without case.")
			}
			seen[t] = true
		}
	}
	if k := tfObject(o.Attributes()["timestamp"]); !k.IsNull() && !k.IsUnknown() {
		a, kat := k.Attributes(), at.AtName("timestamp")
		srcs := tfList(a["timestamp_sources"]).Elements()
		seen := map[string]bool{}
		for i, e := range srcs {
			v := tfString(e)
			if v.IsUnknown() {
				continue
			}
			if seen[v.ValueString()] {
				diags.AddAttributeError(kat.AtName("timestamp_sources").AtListIndex(i), "Listed twice", "Each source is listed once.")
			}
			seen[v.ValueString()] = true
			if v.ValueString() == "INGEST" && i != len(srcs)-1 {
				diags.AddAttributeError(kat.AtName("timestamp_sources").AtListIndex(i), "INGEST must be last", "INGEST always resolves, so it must be last.")
			}
		}
		for i, e := range tfList(a["formats"]).Elements() {
			if v := tfString(e); !v.IsUnknown() && (strings.TrimSpace(v.ValueString()) == "" || strings.ContainsAny(v.ValueString(), "\r\n")) {
				diags.AddAttributeError(kat.AtName("formats").AtListIndex(i), "Not a format", "A format is one line, not empty.")
			}
		}
	}
	if k := tfObject(o.Attributes()["source"]); !k.IsNull() && !k.IsUnknown() {
		if v := tfString(k.Attributes()["default_source"]); !v.IsUnknown() && strings.TrimSpace(v.ValueString()) == "" {
			diags.AddAttributeError(at.AtName("source").AtName("default_source"), "Empty source", "default_source must not be empty.")
		}
	}
}

// settingKindAttrs is every kind's attribute name.
func settingKindAttrs() []string {
	out := []string{"truncate", "limit_facets"}
	for _, k := range settingKinds {
		out = append(out, k.tf)
	}
	return out
}

func (m *LogParserSettingsResourceModel) input() []client.ParserSettingInput {
	out := []client.ParserSettingInput{}
	for _, e := range m.Settings.Elements() {
		a := tfObject(e).Attributes()
		in := client.ParserSettingInput{Conditions: conditionsToAPI(tfList(a["conditions"]))}
		// None or several set: Arguments stays nil, and writeSettings refuses it.
		args := map[string]any{}
		if t := tfObject(a["truncate"]); !t.IsNull() {
			trunc := map[string]any{}
			if v := tfInt64(t.Attributes()["max_bytes"]); !v.IsNull() {
				trunc["maxBytes"] = v.ValueInt64()
			}
			args["truncate"] = trunc
		}
		if l := tfObject(a["limit_facets"]); !l.IsNull() {
			la := l.Attributes()
			args["limitFacets"] = map[string]any{"max": tfInt64(la["max"]).ValueInt64(), "scope": tfString(la["scope"]).ValueString()}
		}
		for _, k := range settingKinds {
			if o := tfObject(a[k.tf]); !o.IsNull() {
				args[k.input] = fieldsToAPI(k.fields, o.Attributes())
			}
		}
		if len(args) == 1 {
			in.Arguments = args
		}
		out = append(out, in)
	}
	return out
}

// settingsValue is the stored settings as the settings attribute. prior is the
// state it replaces, which keeps an explicit zero of a field the API returns
// as zero when unset. raw counts the stored rows the typed form can't show
// (RawArguments): they read as setting no kind.
func settingsValue(have []client.ParserSetting, prior types.List) (list types.List, raw int) {
	var priors []attr.Value
	if !prior.IsNull() && !prior.IsUnknown() {
		priors = prior.Elements()
	}
	elems := make([]attr.Value, 0, len(have))
	for i, s := range have {
		vals := map[string]attr.Value{
			"conditions":   conditionsFromAPI(s.Conditions),
			"truncate":     types.ObjectNull(truncateAttrTypes),
			"limit_facets": types.ObjectNull(limitFacetsAttrTypes),
		}
		for _, k := range settingKinds {
			vals[k.tf] = types.ObjectNull(fieldAttrTypes(k.fields))
		}
		num := func(k string) attr.Value {
			if n, ok := s.Arguments[k].(float64); ok {
				return types.Int64Value(int64(n))
			}
			return types.Int64Null()
		}
		switch s.Arguments["__typename"] {
		case "TruncateArguments":
			vals["truncate"] = types.ObjectValueMust(truncateAttrTypes, map[string]attr.Value{"max_bytes": num("maxBytes")})
		case "LimitFacetsArguments":
			scope, _ := s.Arguments["scope"].(string)
			vals["limit_facets"] = types.ObjectValueMust(limitFacetsAttrTypes, map[string]attr.Value{"max": num("max"), "scope": types.StringValue(scope)})
		default:
			known := false
			for _, k := range settingKinds {
				if s.Arguments["__typename"] != k.typename {
					continue
				}
				var pa map[string]attr.Value
				if i < len(priors) {
					if po, ok := tfObject(priors[i]).Attributes()[k.tf].(types.Object); ok && !po.IsNull() && !po.IsUnknown() {
						pa = po.Attributes()
					}
				}
				vals[k.tf], known = fieldsFromAPI(k.fields, s.Arguments, pa), true
			}
			if !known {
				raw++
			}
		}
		elems = append(elems, types.ObjectValueMust(settingAttrTypes, vals))
	}
	return types.ListValueMust(settingObjType, elems), raw
}

func (r *LogParserSettingsResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan LogParserSettingsResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if refuseIfLocked(ctx, r.client, client.ManagedTypeLogParserSettings, client.LogParserSettingsMarkerName, "list of log parser settings", logParserSettingsID, &resp.Diagnostics) {
		return
	}
	have, err := r.client.GetParserSettings(ctx)
	if err != nil {
		resp.Diagnostics.AddError("Failed to read the log parser settings", err.Error())
		return
	}
	if len(have) > 0 {
		resp.Diagnostics.AddError("Log parser settings already exist",
			fmt.Sprintf("There are %d log parser setting(s), made outside this Terraform configuration. Creating this "+
				"resource would replace them. Import them instead: terraform import <address> %s", len(have), logParserSettingsID))
		return
	}
	if !r.writeSettings(ctx, plan.input(), &resp.Diagnostics) {
		r.keepPartialCreate(ctx, plan, resp)
		return
	}
	plan.ID = types.StringValue(logParserSettingsID)
	plan.Managed = lockAfterCreate(ctx, r.client, client.ManagedTypeLogParserSettings, client.LogParserSettingsMarkerName, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

// keepPartialCreate saves, after a create whose write failed, the settings the server holds anyway (the write
// may have committed before its response was lost), and locks them: Terraform marks the resource tainted, so
// the next apply writes the configuration again, instead of refusing to create over settings it wrote itself.
func (r *LogParserSettingsResource) keepPartialCreate(ctx context.Context, plan LogParserSettingsResourceModel, resp *resource.CreateResponse) {
	have, err := r.client.GetParserSettings(ctx)
	if err != nil {
		resp.Diagnostics.AddError("Settings may have been written",
			fmt.Sprintf("The write failed and the settings couldn't be read back (%s), so any it wrote aren't in state. "+
				"Once Kloudfuse answers, import them (terraform import <address> %s) or remove them, then apply again.", err, logParserSettingsID))
		return
	}
	if len(have) == 0 {
		return
	}
	plan.ID = types.StringValue(logParserSettingsID)
	plan.Settings, _ = settingsValue(have, plan.Settings)
	plan.Managed = lockAfterCreate(ctx, r.client, client.ManagedTypeLogParserSettings, client.LogParserSettingsMarkerName, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *LogParserSettingsResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state LogParserSettingsResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	have, err := r.client.GetParserSettings(ctx)
	if err != nil {
		resp.Diagnostics.AddError("Failed to read the log parser settings", err.Error())
		return
	}
	state.ID = types.StringValue(logParserSettingsID)
	var raw int
	state.Settings, raw = settingsValue(have, state.Settings)
	if raw > 0 {
		resp.Diagnostics.AddWarning("Log parser settings Terraform can't show",
			fmt.Sprintf("%d stored log parser setting(s) are in a form Terraform can't show, so they read as setting no kind. "+
				"The next apply replaces them with this configuration's settings.", raw))
	}
	state.Managed = readLocked(ctx, r.client, client.ManagedTypeLogParserSettings, client.LogParserSettingsMarkerName, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *LogParserSettingsResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan LogParserSettingsResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if !r.writeSettings(ctx, plan.input(), &resp.Diagnostics) {
		return
	}
	plan.ID = types.StringValue(logParserSettingsID)
	plan.Managed = lockObject(ctx, r.client, client.ManagedTypeLogParserSettings, client.LogParserSettingsMarkerName, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

// writeSettings writes the settings, refusing one that sets no kind.
func (r *LogParserSettingsResource) writeSettings(ctx context.Context, in []client.ParserSettingInput, diags *diag.Diagnostics) bool {
	for i, s := range in {
		if s.Arguments == nil {
			diags.AddAttributeError(path.Root("settings").AtListIndex(i), "Set one kind",
				"Each setting sets exactly one of "+settingKindNames+".")
			return false
		}
	}
	if _, err := r.client.SetParserSettings(ctx, in); err != nil {
		diags.AddError("Failed to write the log parser settings", err.Error())
		return false
	}
	return true
}

// Delete removes every setting and the lock.
func (r *LogParserSettingsResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	if _, err := r.client.SetParserSettings(ctx, nil); err != nil {
		resp.Diagnostics.AddError("Failed to remove the log parser settings", err.Error())
		return
	}
	if err := r.client.DetachManagedObject(ctx, client.ManagedTypeLogParserSettings, client.LogParserSettingsMarkerName); err != nil {
		resp.Diagnostics.AddWarning("Failed to remove the log parser settings' Managed by Terraform marker",
			fmt.Sprintf("The settings were removed, but their marker in user-mgmt-service wasn't, so they still can't "+
				"be changed outside Terraform: %s", err))
	}
}

// ImportState takes the singleton's id, "default".
func (r *LogParserSettingsResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	if req.ID != logParserSettingsID {
		resp.Diagnostics.AddError("Invalid import ID", fmt.Sprintf("Import with the ID %q.", logParserSettingsID))
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), logParserSettingsID)...)
}
