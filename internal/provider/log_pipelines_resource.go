package provider

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/listvalidator"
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

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

var (
	_ resource.Resource                   = &LogPipelinesResource{}
	_ resource.ResourceWithConfigure      = &LogPipelinesResource{}
	_ resource.ResourceWithImportState    = &LogPipelinesResource{}
	_ resource.ResourceWithModifyPlan     = &LogPipelinesResource{}
	_ resource.ResourceWithValidateConfig = &LogPipelinesResource{}
)

// logPipelinesID is the singleton's id and import ID, the name of its marker.
const logPipelinesID = client.LogPipelinesMarkerName

func NewLogPipelinesResource() resource.Resource { return &LogPipelinesResource{} }

// LogPipelinesResource manages every log parser pipeline, in run order, as one
// resource: the order decides what each pipeline sees, and the API checks every
// write against the live set, so the provider sequences the writes itself.
type LogPipelinesResource struct {
	client *client.Client
}

// LogPipelinesResourceModel is the resource's state.
type LogPipelinesResourceModel struct {
	ID        types.String `tfsdk:"id"`
	Pipelines types.List   `tfsdk:"pipelines"`
	Managed   types.Bool   `tfsdk:"managed"`
}

// # Rule arguments
//
// Each rule type's arguments are a nested attribute built from a table of its
// fields, which also drives the conversion to and from the API's JSON. An
// unset field is null in state; a field the API always returns, even unset
// (serverDefault), reads as null when it holds its zero value and the
// configuration didn't set that zero explicitly.

type argKind int

const (
	argString argKind = iota
	argBool
	argInt
	argStrings
	argObjects // a list of objects of string fields
)

type argField struct {
	tf, api  string
	kind     argKind
	required bool
	// oneOf, when set, are the allowed values (of a string, or of each element of a list of strings).
	oneOf []string
	// objFields are an argObjects element's fields (all strings).
	objFields []argField
	// serverDefault: the API returns a zero value ("", false, []) when the field is unset.
	serverDefault bool
	// positive and nonNegative bound an argInt (> 0, >= 0), as the API does.
	positive, nonNegative bool
	// chars: each element of an argStrings is one character, not a comma or whitespace. words: each is one
	// word, with no comma or whitespace.
	chars, words bool
	// minItems is the fewest elements a list may have, when set.
	minItems int
	// fold: the API stores the value lowercased (a level word's token), so a configured value that differs only
	// in case is the same.
	fold bool
	desc string
}

// stores reports whether the API stores configured value cfg as stored: it trims a string (and lowercases a
// folded one) on the way in, so a configured value that differs only so is kept as configured, not read back
// as a change.
func (f argField) stores(cfg, stored string) bool {
	t := strings.TrimSpace(cfg)
	return cfg == stored || t == stored || (f.fold && strings.ToLower(t) == stored)
}

type ruleType struct {
	tf     string // the attribute name
	input  string // the one-of input key
	api    string // RuleType
	desc   string
	fields []argField
}

var (
	levels           = []string{"TRACE", "DEBUG", "INFO", "NOTICE", "WARN", "ERROR", "FATAL"}
	patternDefFields = []argField{
		{tf: "name", api: "name", required: true, desc: "The pattern's name, used as `%{NAME}`."},
		{tf: "pattern", api: "pattern", required: true, desc: "The regular expression."},
	}
	chainField = func(kinds []string) argField {
		valueDesc := "The facet or label name (bare, without `@` or `#`), or the literal value."
		if slices.Contains(kinds, "AGENT_SOURCE") {
			valueDesc += " Not set for AGENT_SOURCE."
		}
		return argField{tf: "chain", api: "chain", kind: argObjects, required: true, serverDefault: true, minItems: 1,
			desc: "Where to read the value from, in order; the first step that resolves wins. Resolved at the rule's position.",
			objFields: []argField{
				{tf: "kind", api: "kind", required: true, oneOf: kinds, desc: "What the step reads: " + strings.Join(kinds, ", ") + "."},
				{tf: "value", api: "value", serverDefault: true, desc: valueDesc},
			}}
	}
)

var ruleTypes = []ruleType{
	{tf: "grok", input: "grok", api: "GROK",
		desc: "Match grok patterns against the log line, or a facet, and add their captures as facets.",
		fields: []argField{
			{tf: "patterns", api: "patterns", kind: argStrings, required: true, desc: "Grok patterns, tried in order; the first that matches wins. In HCL, write `%%{` for grok's `%{`."},
			{tf: "facet", api: "facet", desc: "The facet to read (bare name). Unset reads the log line."},
			{tf: "pattern_definitions", api: "patternDefinitions", kind: argObjects, objFields: patternDefFields, serverDefault: true,
				desc: "Named patterns for this rule's `patterns`: a name and its regular expression. Visible to this rule only."},
		}},
	{tf: "dissect", input: "dissect", api: "DISSECT",
		desc: "Split the log line, or a facet, at fixed text and add the parts as facets.",
		fields: []argField{
			{tf: "tokenizer", api: "tokenizer", required: true, desc: "The dissect pattern, for example `%{client} - %{user}`. In HCL, write `%%{` for `%{`."},
			{tf: "facet", api: "facet", desc: "The facet to read (bare name). Unset reads the log line."},
			{tf: "pattern_definitions", api: "patternDefinitions", kind: argObjects, objFields: patternDefFields, serverDefault: true,
				desc: "Types for `%{field|NAME}` in this rule's `tokenizer`: a name and its regular expression. Visible to this rule only."},
		}},
	{tf: "logfmt", input: "logfmt", api: "LOGFMT",
		desc: "Read logfmt key=value pairs from the log line, or a facet, as facets.",
		fields: []argField{
			{tf: "facet", api: "facet", desc: "The facet to read (bare name). Unset reads the log line."},
			{tf: "max_facets", api: "maxFacets", kind: argInt, positive: true, desc: "The most facets this rule adds."},
		}},
	{tf: "auto_extract", input: "autoExtract", api: "AUTO_EXTRACT",
		desc: "Configure the automatic extraction of the log line (JSON, logfmt, key=value). It applies before every rule; " +
			"of several matching AUTO_EXTRACT rules, the last one decides each argument.",
		fields: []argField{
			{tf: "enabled", api: "enabled", kind: argBool, desc: "Automatic extraction."},
			{tf: "json", api: "json", kind: argBool, desc: "JSON extraction."},
			{tf: "logfmt", api: "logfmt", kind: argBool, desc: "logfmt extraction."},
			{tf: "kv", api: "kv", kind: argBool, desc: "key=value extraction."},
			{tf: "type_detection", api: "typeDetection", kind: argBool, desc: "Detect IPs, UUIDs, durations, numbers and sizes."},
			{tf: "json_depth", api: "jsonDepth", kind: argInt, positive: true, desc: "How deep to read nested JSON."},
			{tf: "max_facets", api: "maxFacets", kind: argInt, positive: true, desc: "The most automatic facets per log."},
			{tf: "max_log_line_length", api: "maxLogLineLength", kind: argInt, positive: true, desc: "A longer line gets no automatic facets."},
			{tf: "separators", api: "separators", kind: argStrings, chars: true, minItems: 1, desc: "Single characters between a key and its value."},
			{tf: "value_terminators", api: "valueTerminators", kind: argStrings, chars: true, desc: "Single characters that end a bare value; `[]` means whitespace only."},
			{tf: "expand_message", api: "expandMessage", kind: argBool, desc: "Read a message key's value as the log's text."},
			{tf: "message_keys", api: "messageKeys", kind: argStrings, words: true, minItems: 1, desc: "The keys that hold the message."},
		}},
	{tf: "transform", input: "transform", api: "TRANSFORM",
		desc: "Edit labels and facets: one op, SET, RENAME or REMOVE. Names carry their domain: `#label`, `@facet`; " +
			"a pattern is `#/re/` or `@/re/`, matched against whole names.",
		fields: []argField{
			{tf: "op", api: "op", required: true, oneOf: []string{"SET", "RENAME", "REMOVE"}, desc: "SET, RENAME or REMOVE."},
			{tf: "target", api: "target", serverDefault: true, desc: "SET: the label or facet to write."},
			{tf: "value", api: "value", desc: "SET: a template of literals, `${#label}`, `${@facet}` and, with `from` and `regex`, groups (`$1`). In HCL, write `$${` for `${`."},
			{tf: "from", api: "from", desc: "SET: the label or facet `regex` reads."},
			{tf: "regex", api: "regex", desc: "SET: must match all of `from`'s value, or nothing is written."},
			{tf: "case", api: "case", oneOf: []string{"LOWER", "UPPER"}, desc: "SET: LOWER or UPPER."},
			{tf: "if_absent", api: "ifAbsent", kind: argBool, serverDefault: true, desc: "SET: write only when the target is absent."},
			{tf: "match", api: "match", kind: argStrings, desc: "RENAME: the one name or pattern to move. REMOVE: the names and patterns to remove."},
			{tf: "to", api: "to", serverDefault: true, desc: "RENAME: the new name, which may use the pattern's groups."},
			{tf: "keep_source", api: "keepSource", kind: argBool, serverDefault: true, desc: "RENAME: keep the original."},
			{tf: "except", api: "except", kind: argStrings, desc: "REMOVE: remove everything else, in each domain these name. Kloudfuse no longer saves it: it is read from a pipeline saved before, which Terraform can keep unchanged, but a plan that would write a pipeline holding it is refused. Name what to remove in `match` instead."},
		}},
	{tf: "add_tag", input: "addTag", api: "ADD_TAG",
		desc:   "Add a tag, which a later pipeline's conditions read with `__kf_tags`.",
		fields: []argField{{tf: "tag", api: "tag", required: true, desc: "The tag."}}},
	{tf: "drop_log_line", input: "dropLogLine", api: "DROP_LOG_LINE",
		desc: "Drop every log the pipeline's conditions match. Write `drop_log_line = {}`."},
	{tf: "set_source", input: "setSource", api: "SET_SOURCE",
		desc: "Write the source, which is the final `source` label, at the rule's position. A later SET_SOURCE overrides it. " +
			"A log no step gives a source takes the `source` setting of `kloudfuse_log_parser_settings`.",
		fields: []argField{chainField([]string{"FACET", "LABEL", "LITERAL", "AGENT_SOURCE"})}},
	{tf: "set_log_level", input: "setLogLevel", api: "SET_LOG_LEVEL",
		desc: "Write the level at the rule's position: the first step of `chain` that is a level. A later write overrides it. " +
			"Detecting the level of a log no step gives one is the `log_level` setting of `kloudfuse_log_parser_settings`.",
		fields: []argField{chainField([]string{"FACET", "LABEL", "LITERAL"})}},
	{tf: "set_timestamp", input: "setTimestamp", api: "SET_TIMESTAMP",
		desc: "Read `chain`'s values at the rule's position, for the `timestamp` setting of `kloudfuse_log_parser_settings` " +
			"to parse after every pipeline: of these and DISSECT's `%{timestamp}` captures, the latest that parses within its " +
			"window wins. The formats, the window and the detection of a log they don't decide are that setting's.",
		fields: []argField{chainField([]string{"FACET", "LABEL", "LITERAL"})}},
}

// attrType is f's Terraform type.
func (f argField) attrType() attr.Type {
	switch f.kind {
	case argBool:
		return types.BoolType
	case argInt:
		return types.Int64Type
	case argStrings:
		return types.ListType{ElemType: types.StringType}
	case argObjects:
		return types.ListType{ElemType: types.ObjectType{AttrTypes: fieldAttrTypes(f.objFields)}}
	}
	return types.StringType
}

func fieldAttrTypes(fields []argField) map[string]attr.Type {
	out := make(map[string]attr.Type, len(fields))
	for _, f := range fields {
		out[f.tf] = f.attrType()
	}
	return out
}

// schemaAttr is f as a schema attribute.
func (f argField) schemaAttr() schema.Attribute {
	optional, required := !f.required, f.required
	switch f.kind {
	case argBool:
		return schema.BoolAttribute{Optional: optional, Required: required, MarkdownDescription: f.desc}
	case argInt:
		a := schema.Int64Attribute{Optional: optional, Required: required, MarkdownDescription: f.desc}
		switch {
		case f.positive:
			a.Validators = []validator.Int64{int64validator.AtLeast(1)}
		case f.nonNegative:
			a.Validators = []validator.Int64{int64validator.AtLeast(0)}
		}
		return a
	case argStrings:
		a := schema.ListAttribute{ElementType: types.StringType, Optional: optional, Required: required, MarkdownDescription: f.desc}
		switch {
		case f.oneOf != nil:
			a.Validators = append(a.Validators, listvalidator.ValueStringsAre(stringvalidator.OneOf(f.oneOf...)))
		case f.chars:
			a.Validators = append(a.Validators, listvalidator.ValueStringsAre(stringvalidator.RegexMatches(oneChar,
				"must be one character, not a comma or whitespace")))
		case f.words:
			a.Validators = append(a.Validators, listvalidator.ValueStringsAre(stringvalidator.RegexMatches(oneWord,
				"must be one word, with no comma or whitespace")))
		}
		if f.minItems > 0 {
			a.Validators = append(a.Validators, listvalidator.SizeAtLeast(f.minItems))
		}
		return a
	case argObjects:
		attrs := map[string]schema.Attribute{}
		for _, o := range f.objFields {
			attrs[o.tf] = o.schemaAttr()
		}
		a := schema.ListNestedAttribute{Optional: optional, Required: required, MarkdownDescription: f.desc,
			NestedObject: schema.NestedAttributeObject{Attributes: attrs}}
		if f.minItems > 0 {
			a.Validators = []validator.List{listvalidator.SizeAtLeast(f.minItems)}
		}
		return a
	}
	a := schema.StringAttribute{Optional: optional, Required: required, MarkdownDescription: f.desc}
	if f.oneOf != nil {
		a.Validators = []validator.String{stringvalidator.OneOf(f.oneOf...)}
	}
	return a
}

var (
	oneChar = regexp.MustCompile(`^[^,\s]$`)
	oneWord = regexp.MustCompile(`^[^,\s]+$`)
)

// toAPI is v (f's attribute value) in the API's JSON; ok is false for null.
func (f argField) toAPI(v attr.Value) (any, bool) {
	if v == nil || v.IsNull() || v.IsUnknown() {
		return nil, false
	}
	switch f.kind {
	case argBool:
		return tfBool(v).ValueBool(), true
	case argInt:
		return tfInt64(v).ValueInt64(), true
	case argStrings:
		out := []string{}
		for _, e := range tfList(v).Elements() {
			out = append(out, tfString(e).ValueString())
		}
		return out, true
	case argObjects:
		out := []map[string]any{}
		for _, e := range tfList(v).Elements() {
			out = append(out, fieldsToAPI(f.objFields, tfObject(e).Attributes()))
		}
		return out, true
	}
	return tfString(v).ValueString(), true
}

func fieldsToAPI(fields []argField, attrs map[string]attr.Value) map[string]any {
	out := map[string]any{}
	for _, f := range fields {
		if v, ok := f.toAPI(attrs[f.tf]); ok {
			out[f.api] = v
		}
	}
	return out
}

// Checked conversions of attribute values. The schema fixes each value's type, and a value of another
// type reads as its type's zero value, which is null.
func tfString(v attr.Value) types.String { s, _ := v.(types.String); return s }
func tfBool(v attr.Value) types.Bool     { b, _ := v.(types.Bool); return b }
func tfInt64(v attr.Value) types.Int64   { n, _ := v.(types.Int64); return n }
func tfList(v attr.Value) types.List     { l, _ := v.(types.List); return l }
func tfObject(v attr.Value) types.Object { o, _ := v.(types.Object); return o }

// isZero reports whether an API value is its type's zero ("", false, 0 elements).
func isZero(v any) bool {
	switch x := v.(type) {
	case string:
		return x == ""
	case bool:
		return !x
	case []any:
		return len(x) == 0
	}
	return false
}

// fromAPI is the API's JSON v as f's attribute value. prior is the value the
// configuration or state held (nil when none), which keeps an explicit zero of
// a serverDefault field.
func (f argField) fromAPI(v any, prior attr.Value) attr.Value {
	if v == nil || (f.serverDefault && isZero(v) && (prior == nil || prior.IsNull())) {
		return f.null()
	}
	switch f.kind {
	case argBool:
		b, _ := v.(bool)
		return types.BoolValue(b)
	case argInt:
		n, _ := v.(float64)
		return types.Int64Value(int64(n))
	case argStrings:
		var priors []attr.Value
		if l, ok := prior.(types.List); ok && !l.IsNull() && !l.IsUnknown() {
			priors = l.Elements()
		}
		var elems []attr.Value
		for i, e := range asSlice(v) {
			s, _ := e.(string)
			var p attr.Value
			if i < len(priors) {
				p = priors[i]
			}
			elems = append(elems, f.stringFromAPI(s, p))
		}
		return types.ListValueMust(types.StringType, elems)
	case argObjects:
		et := types.ObjectType{AttrTypes: fieldAttrTypes(f.objFields)}
		var priors []attr.Value
		if l, ok := prior.(types.List); ok && !l.IsNull() && !l.IsUnknown() {
			priors = l.Elements()
		}
		var elems []attr.Value
		for i, e := range asSlice(v) {
			m, _ := e.(map[string]any)
			var pa map[string]attr.Value
			if i < len(priors) {
				if o, ok := priors[i].(types.Object); ok && !o.IsNull() && !o.IsUnknown() {
					pa = o.Attributes()
				}
			}
			elems = append(elems, fieldsFromAPI(f.objFields, m, pa))
		}
		return types.ListValueMust(et, elems)
	}
	s, _ := v.(string)
	return f.stringFromAPI(s, prior)
}

// stringFromAPI is stored string s, or prior when the API stores prior as s (stores).
func (f argField) stringFromAPI(s string, prior attr.Value) types.String {
	if p, ok := prior.(types.String); ok && !p.IsNull() && !p.IsUnknown() && f.stores(p.ValueString(), s) {
		return p
	}
	return types.StringValue(s)
}

func (f argField) null() attr.Value {
	switch f.kind {
	case argBool:
		return types.BoolNull()
	case argInt:
		return types.Int64Null()
	case argStrings, argObjects:
		lt, _ := f.attrType().(types.ListType)
		return types.ListNull(lt.ElemType)
	}
	return types.StringNull()
}

func asSlice(v any) []any {
	s, _ := v.([]any)
	if s == nil {
		return []any{}
	}
	return s
}

func fieldsFromAPI(fields []argField, m map[string]any, prior map[string]attr.Value) types.Object {
	vals := map[string]attr.Value{}
	for _, f := range fields {
		var p attr.Value
		if prior != nil {
			p = prior[f.tf]
		}
		vals[f.tf] = f.fromAPI(m[f.api], p)
	}
	return types.ObjectValueMust(fieldAttrTypes(fields), vals)
}

// # Pipelines, rules and conditions as attributes

var (
	conditionAttrTypes = map[string]attr.Type{"matcher": types.StringType, "op": types.StringType, "value": types.StringType}
	conditionType      = types.ObjectType{AttrTypes: conditionAttrTypes}
	ruleAttrTypes      = func() map[string]attr.Type {
		out := map[string]attr.Type{"enabled": types.BoolType, "description": types.StringType}
		for _, t := range ruleTypes {
			out[t.tf] = types.ObjectType{AttrTypes: fieldAttrTypes(t.fields)}
		}
		return out
	}()
	ruleObjType         = types.ObjectType{AttrTypes: ruleAttrTypes}
	pipelineAttrTypes   = map[string]attr.Type{"name": types.StringType, "description": types.StringType, "enabled": types.BoolType, "conditions": types.ListType{ElemType: conditionType}, "rules": types.ListType{ElemType: ruleObjType}}
	pipelineObjType     = types.ObjectType{AttrTypes: pipelineAttrTypes}
	emptyConditionsList = types.ListValueMust(conditionType, []attr.Value{})
)

// conditionOps are the operators the API stores as written. It also takes other spellings (`not in`,
// `startswith`) but rewrites them, so they would read back as a change: only these are accepted.
var conditionOps = []string{"==", "!=", "=~", "!~", "contains", "!contains", "startsWith", "!startsWith", "endsWith", "!endsWith", "in", "!in"}

// tagsMatcher is the matcher of a pipeline's tags, which compares sets: only in and !in.
const tagsMatcher = "__kf_tags"

// validateConditions refuses an operator __kf_tags doesn't take.
func validateConditions(l types.List, at path.Path, diags *diag.Diagnostics) {
	if l.IsNull() || l.IsUnknown() {
		return
	}
	for i, e := range l.Elements() {
		c, ok := e.(types.Object)
		if !ok || c.IsUnknown() {
			continue
		}
		m, op := tfString(c.Attributes()["matcher"]), tfString(c.Attributes()["op"])
		if m.ValueString() == tagsMatcher && !op.IsUnknown() && op.ValueString() != "in" && op.ValueString() != "!in" {
			diags.AddAttributeError(at.AtListIndex(i).AtName("op"), "Not an operator of __kf_tags",
				fmt.Sprintf("__kf_tags compares sets of tags: use in or !in, not %q.", op.ValueString()))
		}
	}
}

// conditionsSchema is a list of conditions, ANDed; [] (the default) matches every log.
func conditionsSchema(desc string) schema.ListNestedAttribute {
	return schema.ListNestedAttribute{
		Optional: true, Computed: true, Default: listdefault.StaticValue(emptyConditionsList),
		MarkdownDescription: desc,
		NestedObject: schema.NestedAttributeObject{Attributes: map[string]schema.Attribute{
			"matcher": schema.StringAttribute{Required: true, MarkdownDescription: "`#label`, `@facet`, `%kf_msg` (the log line) or `__kf_tags`."},
			"op": schema.StringAttribute{Required: true, MarkdownDescription: "`==`, `!=`, `=~`, `!~`, `contains`, `!contains`, `startsWith`, " +
				"`!startsWith`, `endsWith`, `!endsWith`, `in` or `!in`; on `__kf_tags` only `in` and `!in`.",
				Validators: []validator.String{stringvalidator.OneOf(conditionOps...)}},
			"value": schema.StringAttribute{Required: true, MarkdownDescription: "The value compared with; for `in` and `!in`, a comma-separated list."},
		}},
	}
}

func (r *LogPipelinesResource) Metadata(ctx context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_log_pipelines"
}

func (r *LogPipelinesResource) Schema(ctx context.Context, req resource.SchemaRequest, resp *resource.SchemaResponse) {
	ruleAttrs := map[string]schema.Attribute{
		"enabled": schema.BoolAttribute{Optional: true, Computed: true, Default: booldefault.StaticBool(true),
			MarkdownDescription: "Whether the rule runs. Defaults to `true`. A disabled rule keeps its place."},
		"description": schema.StringAttribute{Optional: true, Computed: true, Default: stringdefault.StaticString(""),
			MarkdownDescription: "What the rule is for. The parsers ignore it."},
	}
	for _, t := range ruleTypes {
		attrs := map[string]schema.Attribute{}
		for _, f := range t.fields {
			attrs[f.tf] = f.schemaAttr()
		}
		ruleAttrs[t.tf] = schema.SingleNestedAttribute{Optional: true, Attributes: attrs,
			MarkdownDescription: "`" + t.api + "`: " + t.desc}
	}
	resp.Schema = schema.Schema{
		MarkdownDescription: "Every log parser pipeline, in run order: one per install. A log goes through the enabled pipelines " +
			"from top to bottom, and through each pipeline's rules in their order; each rule sees what the rules above it did. " +
			"The pipelines change live logs only for logs a parser selector sends to them, on installs where the ingester's " +
			"inline parser runs.\n\nCreating it is refused while pipelines already exist (import them: " +
			"`terraform import kloudfuse_log_pipelines.this default`), and destroying it deletes every pipeline. " +
			"Pipelines are matched to the server's by name, compared without case, so renaming one deletes it and creates " +
			"a new one, which loses its version history.\n\nThe API checks every write against the live pipelines, so an apply " +
			"creates new pipelines (disabled), disables pipelines from the bottom up, deletes, updates, moves them into order, " +
			"then enables them from the top down. When the list changes, enabled pipelines whose conditions read a tag " +
			"(`__kf_tags`), and those with an AUTO_EXTRACT rule whose conditions read a label or a facet, are disabled for " +
			"the apply too: logs pass them by for those seconds. If the apply fails partway, they are enabled again; an error " +
			"names any that can't be, which the next successful apply enables.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{Computed: true, MarkdownDescription: "Always `" + logPipelinesID + "`, and the import ID.",
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()}},
			"managed": managedAttribute(),
			"pipelines": schema.ListNestedAttribute{
				Required:            true,
				MarkdownDescription: "The pipelines, in run order.",
				NestedObject: schema.NestedAttributeObject{Attributes: map[string]schema.Attribute{
					"name": schema.StringAttribute{Required: true,
						MarkdownDescription: "Unique, compared without case. At most 256 characters, with no leading or trailing whitespace.",
						Validators: []validator.String{
							stringvalidator.LengthBetween(1, maxPipelineNameLen),
							stringvalidator.RegexMatches(trimmed, "must not start or end with whitespace (the API trims it, so the "+
								"pipeline would not match its configuration and would be deleted and created again on every apply)"),
							stringvalidator.NoneOfCaseInsensitive(parserSettingsName),
						}},
					"description": schema.StringAttribute{Optional: true, Computed: true, Default: stringdefault.StaticString(""),
						MarkdownDescription: "What the pipeline is for."},
					"enabled": schema.BoolAttribute{Optional: true, Computed: true, Default: booldefault.StaticBool(true),
						MarkdownDescription: "Whether the pipeline runs. Defaults to `true`."},
					"conditions": conditionsSchema("The conditions, ANDed, that select the logs the pipeline handles, " +
						"checked once when a log reaches it. `[]` (the default) matches every log."),
					"rules": schema.ListNestedAttribute{Required: true, MarkdownDescription: "The rules, in order. Each sets exactly one rule type.",
						NestedObject: schema.NestedAttributeObject{Attributes: ruleAttrs}},
				}},
			},
		},
	}
}

const (
	// maxPipelineNameLen is the API's limit on a pipeline name.
	maxPipelineNameLen = 256
	// parserSettingsName is the name the API keeps for the admin settings' row.
	parserSettingsName = "__parser_settings"
)

// trimmed matches a value with no leading or trailing whitespace.
var trimmed = regexp.MustCompile(`^(\S|\S[\s\S]*\S)$`)

// ValidateConfig checks, before any write, what the API would refuse partway
// through an apply: unique names, one rule type per rule, each rule type's
// arguments as the API checks them, and the operators __kf_tags takes.
func (r *LogPipelinesResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var m LogPipelinesResourceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &m)...)
	if resp.Diagnostics.HasError() || m.Pipelines.IsUnknown() || m.Pipelines.IsNull() {
		return
	}
	seen := map[string]int{}
	for i, pv := range m.Pipelines.Elements() {
		p, ok := pv.(types.Object)
		if !ok || p.IsUnknown() {
			continue
		}
		at := path.Root("pipelines").AtListIndex(i)
		if c, ok := p.Attributes()["conditions"].(types.List); ok {
			validateConditions(c, at.AtName("conditions"), &resp.Diagnostics)
		}
		if n, ok := p.Attributes()["name"].(types.String); ok && !n.IsUnknown() && !n.IsNull() {
			key := strings.ToLower(n.ValueString())
			if first, dup := seen[key]; dup {
				resp.Diagnostics.AddAttributeError(at.AtName("name"), "Duplicate pipeline name",
					fmt.Sprintf("Pipeline names are compared without case: %q is also pipeline %d's.", n.ValueString(), first))
			}
			seen[key] = i
		}
		rules, ok := p.Attributes()["rules"].(types.List)
		if !ok || rules.IsUnknown() || rules.IsNull() {
			continue
		}
		for j, rv := range rules.Elements() {
			rule, ok := rv.(types.Object)
			if !ok || rule.IsUnknown() {
				continue
			}
			validateRule(rule, at.AtName("rules").AtListIndex(j), &resp.Diagnostics)
		}
	}
}

func validateRule(rule types.Object, at path.Path, diags *diag.Diagnostics) {
	var set []string
	unknown := false
	for _, t := range ruleTypes {
		v := rule.Attributes()[t.tf]
		if v.IsUnknown() {
			unknown = true
		} else if !v.IsNull() {
			set = append(set, t.tf)
		}
	}
	if unknown {
		return
	}
	if len(set) != 1 {
		diags.AddAttributeError(at, "A rule sets exactly one rule type",
			fmt.Sprintf("This rule sets %d (%s). Set one of: %s.", len(set), strings.Join(set, ", "), ruleTypeNames()))
		return
	}
	o := tfObject(rule.Attributes()[set[0]])
	at = at.AtName(set[0])
	a := o.Attributes()
	switch set[0] {
	case "transform":
		validateTransform(o, at, diags)
	case "grok", "dissect", "logfmt":
		validateBareName(a["facet"], at.AtName("facet"), diags)
		if set[0] == "grok" {
			for i, e := range tfList(a["patterns"]).Elements() {
				if v := tfString(e); !v.IsUnknown() && (strings.TrimSpace(v.ValueString()) == "" || strings.ContainsAny(v.ValueString(), "\r\n")) {
					diags.AddAttributeError(at.AtName("patterns").AtListIndex(i), "Not a pattern", "A grok pattern is one line, not empty.")
				}
			}
		}
	case "auto_extract":
		requireOneArg(a, at, "AUTO_EXTRACT", diags)
	case "add_tag":
		if v := tfString(a["tag"]); !v.IsUnknown() && (strings.TrimSpace(v.ValueString()) == "" || strings.Contains(v.ValueString(), ",")) {
			diags.AddAttributeError(at.AtName("tag"), "Not a tag", "A tag is not empty and holds no comma (__kf_tags reads a comma-separated set).")
		}
	case "set_source", "set_log_level", "set_timestamp":
		validateChain(tfList(a["chain"]), at.AtName("chain"), set[0] == "set_source", diags)
	}
}

// requireOneArg refuses a setting or rule that sets none of its arguments (an empty list counts as unset).
func requireOneArg(a map[string]attr.Value, at path.Path, what string, diags *diag.Diagnostics) {
	for _, v := range a {
		if v.IsUnknown() {
			return
		}
		if l, ok := v.(types.List); ok && !l.IsNull() && len(l.Elements()) == 0 {
			continue
		}
		if !v.IsNull() {
			return
		}
	}
	diags.AddAttributeError(at, "Set an argument", what+" needs at least one argument; an empty list counts as unset.")
}

// validateBareName checks a facet or label name as the API does: not empty, no leading or trailing
// whitespace, no comma or line break, and no `@`, `#` or `%` prefix.
func validateBareName(v attr.Value, at path.Path, diags *diag.Diagnostics) {
	s, ok := v.(types.String)
	if !ok || s.IsNull() || s.IsUnknown() {
		return
	}
	switch n := s.ValueString(); {
	case !trimmed.MatchString(n):
		diags.AddAttributeError(at, "Not a name", "A name is not empty and has no leading or trailing whitespace.")
	case strings.ContainsAny(n, ",\r\n"):
		diags.AddAttributeError(at, "Not a name", "A name holds no comma or line break.")
	case strings.ContainsAny(n[:1], "@#%"):
		diags.AddAttributeError(at, "Not a name", "Give the name without its `@`, `#` or `%` prefix.")
	}
}

// validateChain checks each step of a chain as the API does.
func validateChain(l types.List, at path.Path, agentSource bool, diags *diag.Diagnostics) {
	if l.IsNull() || l.IsUnknown() {
		return
	}
	for i, e := range l.Elements() {
		st, ok := e.(types.Object)
		if !ok || st.IsUnknown() {
			continue
		}
		kind, value := tfString(st.Attributes()["kind"]), tfString(st.Attributes()["value"])
		if kind.IsUnknown() || value.IsUnknown() {
			continue
		}
		vat := at.AtListIndex(i).AtName("value")
		switch v := value.ValueString(); kind.ValueString() {
		case "FACET", "LABEL":
			if value.IsNull() {
				diags.AddAttributeError(vat, "Missing name", kind.ValueString()+" reads the facet or label value names.")
				continue
			}
			validateBareName(value, vat, diags)
		case "LITERAL":
			switch {
			case !trimmed.MatchString(v) || strings.ContainsAny(v, "\r\n"):
				diags.AddAttributeError(vat, "Not a literal", "A literal is one line, not empty, with no leading or trailing whitespace.")
			case v[0] == '@' || v[0] == '#':
				diags.AddAttributeError(vat, "Not a literal", "A literal can't start with `@` or `#`; read a facet or label with FACET or LABEL.")
			case agentSource && v == "field":
				diags.AddAttributeError(vat, "Reserved literal", "\"field\" means the agent's source; use AGENT_SOURCE.")
			}
		case "AGENT_SOURCE":
			if !value.IsNull() && v != "" {
				diags.AddAttributeError(vat, "AGENT_SOURCE takes no value", "Leave value out for AGENT_SOURCE.")
			}
		}
	}
}

func ruleTypeNames() string {
	names := make([]string, len(ruleTypes))
	for i, t := range ruleTypes {
		names[i] = t.tf
	}
	return strings.Join(names, ", ")
}

// transformOpFields are the fields each op takes, besides op (the API refuses the others).
var transformOpFields = map[string][]string{
	"SET":    {"target", "value", "from", "regex", "case", "if_absent"},
	"RENAME": {"match", "to", "keep_source"},
	"REMOVE": {"match", "except"},
}

func validateTransform(t types.Object, at path.Path, diags *diag.Diagnostics) {
	attrs := t.Attributes()
	op, ok := attrs["op"].(types.String)
	if !ok || op.IsUnknown() || op.IsNull() {
		return
	}
	allowed := map[string]bool{"op": true}
	for _, f := range transformOpFields[op.ValueString()] {
		allowed[f] = true
	}
	names := make([]string, 0, len(attrs))
	for n := range attrs {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		if v := attrs[n]; !allowed[n] && !v.IsNull() && !v.IsUnknown() {
			diags.AddAttributeError(at.AtName(n), "Not an argument of this op",
				fmt.Sprintf("%s takes %s; %s belongs to another op.", op.ValueString(), strings.Join(transformOpFields[op.ValueString()], ", "), n))
		}
	}
	set := func(n string) bool { return !attrs[n].IsNull() }
	for _, n := range []string{"target", "from", "to"} {
		validateRef(attrs[n], at.AtName(n), diags)
	}
	for _, n := range []string{"match", "except"} {
		for i, e := range tfList(attrs[n]).Elements() {
			validateRef(e, at.AtName(n).AtListIndex(i), diags)
		}
	}
	switch op.ValueString() {
	case "SET":
		if !set("target") {
			diags.AddAttributeError(at.AtName("target"), "Missing target", "SET needs a target (`#label` or `@facet`).")
		}
		if v := tfString(attrs["value"]); !v.IsUnknown() && v.ValueString() == "" {
			diags.AddAttributeError(at.AtName("value"), "Missing value", "SET needs a value, not empty.")
		}
		if set("from") != set("regex") {
			diags.AddAttributeError(at, "from and regex go together", "SET's regex is matched against from: set both or neither.")
		}
		if v := tfString(attrs["regex"]); !v.IsNull() && !v.IsUnknown() && v.ValueString() == "" {
			diags.AddAttributeError(at.AtName("regex"), "Empty regex", "regex must not be empty.")
		}
	case "RENAME":
		if !set("match") || !set("to") {
			diags.AddAttributeError(at, "Missing argument", "RENAME needs match (one name or pattern) and to.")
		} else if l, ok := attrs["match"].(types.List); ok && !l.IsUnknown() && len(l.Elements()) != 1 {
			diags.AddAttributeError(at.AtName("match"), "One name or pattern", "RENAME moves one name or pattern.")
		}
	case "REMOVE":
		if set("match") == set("except") {
			diags.AddAttributeError(at, "Set match or except", "REMOVE takes match or except, not both and not neither.")
		}
	}
}

// validateRef checks a TRANSFORM name: `#label` or `#/pattern/` for a label, `@facet` or `@/pattern/` for a facet.
func validateRef(v attr.Value, at path.Path, diags *diag.Diagnostics) {
	s, ok := v.(types.String)
	if !ok || s.IsNull() || s.IsUnknown() {
		return
	}
	if t := strings.TrimSpace(s.ValueString()); len(t) < 2 || (t[0] != '#' && t[0] != '@') || strings.ContainsAny(t, "\r\n") {
		diags.AddAttributeError(at, "Not a label or facet",
			fmt.Sprintf("%q: want #name or #/pattern/ for a label, @name or @/pattern/ for a facet, on one line.", s.ValueString()))
	}
}

// ModifyPlan refuses to plan the resource if the install reports it as
// unavailable. Destroy plans are always allowed.
func (r *LogPipelinesResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() {
		return
	}
	requirePlanAvailable(ctx, r.client, "kloudfuse_log_pipelines", req, resp)
	var plan, state LogPipelinesResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if !req.State.Raw.IsNull() {
		resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	}
	if resp.Diagnostics.HasError() {
		return
	}
	refuseExceptWrites(plan.Pipelines, state.Pipelines, &resp.Diagnostics)
}

// refuseExceptWrites refuses, at plan time, a pipeline that would be written (created, or its content
// changed) while it holds a TRANSFORM REMOVE with except: config-mgmt refuses saving one
// (TRANSFORM_EXCEPT_UNSUPPORTED) and would fail the apply partway. A pipeline saved with except before
// the API dropped it can stay as it is: its content isn't written, so it isn't refused.
func refuseExceptWrites(plan, state types.List, diags *diag.Diagnostics) {
	if plan.IsNull() || plan.IsUnknown() {
		return
	}
	stored := priorByName(state)
	for i, pv := range plan.Elements() {
		p, ok := pv.(types.Object)
		if !ok || p.IsNull() || p.IsUnknown() {
			continue
		}
		rules := tfList(p.Attributes()["rules"])
		if rules.IsUnknown() {
			continue
		}
		var at []int
		for j, rv := range rules.Elements() {
			r, ok := rv.(types.Object)
			if !ok || r.IsNull() || r.IsUnknown() {
				continue
			}
			if t := tfObject(r.Attributes()["transform"]); !t.IsNull() && !t.IsUnknown() {
				if e := t.Attributes()["except"]; e != nil && !e.IsNull() {
					at = append(at, j)
				}
			}
		}
		if len(at) == 0 {
			continue
		}
		name := tfString(p.Attributes()["name"])
		if name.IsUnknown() {
			continue
		}
		if st, ok := stored[strings.ToLower(name.ValueString())]; ok && pipelineToAPI(st).in.Equal(pipelineToAPI(p).in) {
			continue // unchanged: nothing is saved
		}
		for _, j := range at {
			diags.AddAttributeError(path.Root("pipelines").AtListIndex(i).AtName("rules").AtListIndex(j).AtName("transform").AtName("except"),
				exceptSummary, exceptDetail(name.ValueString()))
		}
	}
}

const exceptSummary = "Kloudfuse no longer takes except"

func exceptDetail(name string) string {
	return fmt.Sprintf("Pipeline %q would be saved, and Kloudfuse refuses saving a TRANSFORM REMOVE with except "+
		"(keep only these names). Name what to remove in match instead, or delete the rule. A pipeline "+
		"saved with except before can stay as it is, as long as its content doesn't change.", name)
}

// holdsExcept reports whether a pipeline to write has a TRANSFORM REMOVE with except.
func (w wantPipeline) holdsExcept() bool {
	return slices.ContainsFunc(w.in.Rules, func(r client.ParserPipelineRuleInput) bool {
		t, ok := r.Arguments["transform"].(map[string]any)
		_, has := t["except"]
		return ok && has
	})
}

func (r *LogPipelinesResource) Configure(ctx context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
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

// # Conversion

// wantPipeline is a configured pipeline: what to write, and whether it runs.
type wantPipeline struct {
	in      client.ParserPipelineInput
	enabled bool
}

func conditionsToAPI(l types.List) []client.ParserCondition {
	out := []client.ParserCondition{}
	for _, e := range l.Elements() {
		a := tfObject(e).Attributes()
		out = append(out, client.ParserCondition{Matcher: tfString(a["matcher"]).ValueString(),
			Op: tfString(a["op"]).ValueString(), Value: tfString(a["value"]).ValueString()})
	}
	return out
}

func conditionsFromAPI(cs []client.ParserCondition) types.List {
	elems := make([]attr.Value, 0, len(cs))
	for _, c := range cs {
		elems = append(elems, types.ObjectValueMust(conditionAttrTypes, map[string]attr.Value{
			"matcher": types.StringValue(c.Matcher), "op": types.StringValue(c.Op), "value": types.StringValue(c.Value)}))
	}
	return types.ListValueMust(conditionType, elems)
}

// pipelineToAPI is a pipelines element as what to write.
func pipelineToAPI(p types.Object) wantPipeline {
	a := p.Attributes()
	in := client.ParserPipelineInput{
		Name:        tfString(a["name"]).ValueString(),
		Description: tfString(a["description"]).ValueString(),
		Conditions:  conditionsToAPI(tfList(a["conditions"])),
		Rules:       []client.ParserPipelineRuleInput{},
	}
	for _, rv := range tfList(a["rules"]).Elements() {
		ra := tfObject(rv).Attributes()
		rule := client.ParserPipelineRuleInput{Enabled: tfBool(ra["enabled"]).ValueBool(),
			Description: tfString(ra["description"]).ValueString()}
		set := 0
		for _, t := range ruleTypes {
			if o, ok := ra[t.tf].(types.Object); ok && !o.IsNull() {
				rule.Arguments = map[string]any{t.input: fieldsToAPI(t.fields, o.Attributes())}
				set++
			}
		}
		if set != 1 {
			rule.Arguments = nil // refused before any write (apply)
		}
		in.Rules = append(in.Rules, rule)
	}
	return wantPipeline{in: in, enabled: tfBool(a["enabled"]).ValueBool()}
}

// errNotEditable is a pipeline the typed form can't show.
var errNotEditable = errors.New("not editable")

// unknownRuleTypeError is a rule type from a newer Kloudfuse release than this provider knows.
type unknownRuleTypeError struct{ typ string }

func (e unknownRuleTypeError) Error() string { return "unknown rule type " + e.typ }

// pipelineFromAPI is a server pipeline as a pipelines element. prior is the
// configured or stored element with the same name (null when none).
func pipelineFromAPI(p client.ParserPipeline, prior types.Object) (types.Object, error) {
	var priorRules []attr.Value
	if !prior.IsNull() && !prior.IsUnknown() {
		if l, ok := prior.Attributes()["rules"].(types.List); ok {
			priorRules = l.Elements()
		}
	}
	if !p.Editable {
		return types.Object{}, errNotEditable
	}
	rules := make([]attr.Value, 0, len(p.Rules))
	for i, rule := range p.Rules {
		if rule.Type == nil {
			return types.Object{}, errNotEditable
		}
		var priorRule map[string]attr.Value
		if i < len(priorRules) {
			if o, ok := priorRules[i].(types.Object); ok && !o.IsNull() {
				priorRule = o.Attributes()
			}
		}
		vals := map[string]attr.Value{"enabled": types.BoolValue(rule.Enabled), "description": trimmedFromAPI(rule.Description, priorRule["description"])}
		found := false
		for _, t := range ruleTypes {
			if t.api != *rule.Type {
				vals[t.tf] = types.ObjectNull(fieldAttrTypes(t.fields))
				continue
			}
			found = true
			var pa map[string]attr.Value
			if o, ok := priorRule[t.tf].(types.Object); ok && !o.IsNull() {
				pa = o.Attributes()
			}
			vals[t.tf] = fieldsFromAPI(t.fields, rule.Arguments, pa)
		}
		if !found {
			return types.Object{}, unknownRuleTypeError{*rule.Type}
		}
		rules = append(rules, types.ObjectValueMust(ruleAttrTypes, vals))
	}
	var priorDesc attr.Value
	if !prior.IsNull() && !prior.IsUnknown() {
		priorDesc = prior.Attributes()["description"]
	}
	return types.ObjectValueMust(pipelineAttrTypes, map[string]attr.Value{
		"name": types.StringValue(p.Name), "description": trimmedFromAPI(p.Description, priorDesc), "enabled": types.BoolValue(p.Enabled),
		"conditions": conditionsFromAPI(p.Conditions), "rules": types.ListValueMust(ruleObjType, rules),
	}), nil
}

// trimmedFromAPI is a description the API stores trimmed: the configured one (prior) when it trims to s, so
// a heredoc's final newline doesn't read back as a change.
func trimmedFromAPI(s string, prior attr.Value) types.String {
	return argField{}.stringFromAPI(s, prior)
}

// priorByName indexes a pipelines list by lowercased name.
func priorByName(l types.List) map[string]types.Object {
	out := map[string]types.Object{}
	if l.IsNull() || l.IsUnknown() {
		return out
	}
	for _, e := range l.Elements() {
		o, ok := e.(types.Object)
		if !ok || o.IsNull() || o.IsUnknown() {
			continue
		}
		if n, ok := o.Attributes()["name"].(types.String); ok {
			out[strings.ToLower(n.ValueString())] = o
		}
	}
	return out
}

// pipelinesValue is the server's pipelines as the pipelines attribute, keeping
// the explicit zeros of prior (the configuration or the stored state). A
// pipeline it can't show (a rule type this provider doesn't know, or a form the
// API shows only read-only) is an error when strict; otherwise it is a warning,
// and the pipeline keeps its element of prior, or is left out when prior has
// none, so a refresh (and so plan and destroy) still works. apply refuses to
// write over such a pipeline either way.
func pipelinesValue(have []client.ParserPipeline, prior types.List, strict bool, diags *diag.Diagnostics) types.List {
	byName := priorByName(prior)
	elems := make([]attr.Value, 0, len(have))
	for _, p := range have {
		pr, ok := byName[strings.ToLower(p.Name)]
		if !ok {
			pr = types.ObjectNull(pipelineAttrTypes)
		}
		v, err := pipelineFromAPI(p, pr)
		if err != nil {
			summary, detail := "Pipeline can't be managed by Terraform", notEditableDetail(p.Name)
			var unknown unknownRuleTypeError
			if errors.As(err, &unknown) {
				summary, detail = "Unknown rule type", unknownRuleTypeDetail(p.Name, unknown.typ)
			}
			if strict {
				diags.AddError(summary, detail)
				return types.ListNull(pipelineObjType)
			}
			kept := "Terraform keeps it in state as last applied and won't change it."
			if !ok {
				kept = "It isn't in Terraform's state."
			}
			diags.AddWarning(summary, detail+" "+kept)
			if ok {
				elems = append(elems, pr)
			}
			continue
		}
		elems = append(elems, v)
	}
	return types.ListValueMust(pipelineObjType, elems)
}

// unshownDetail explains refusing to delete pipeline p, which refresh left out of state because
// pipelineFromAPI couldn't show it (err).
func unshownDetail(p client.ParserPipeline, err error) string {
	why := notEditableDetail(p.Name)
	var unknown unknownRuleTypeError
	if errors.As(err, &unknown) {
		why = unknownRuleTypeDetail(p.Name, unknown.typ) + " After the upgrade a refresh shows it, and the plan " +
			"shows it being deleted unless the configuration adds it."
	}
	return fmt.Sprintf("Pipeline %q isn't in the configuration or in Terraform's state, and this provider can't "+
		"show it, so the plan doesn't say this apply would delete it. Nothing was changed. %s", p.Name, why)
}

// unknownRuleTypeDetail explains a pipeline with a rule type from a newer Kloudfuse release.
func unknownRuleTypeDetail(name, typ string) string {
	return fmt.Sprintf("Pipeline %q has a %s rule, which this provider version doesn't know. Upgrade the Kloudfuse "+
		"provider to change the pipelines.", name, typ)
}

// notEditableDetail explains a pipeline the typed form can't show.
func notEditableDetail(name string) string {
	return fmt.Sprintf("Pipeline %q has rules in a form the pipelines API can only show read-only (rule conditions, "+
		"tags on other rules, or tuning arguments). Recreate it with editable rules, or delete it, then try again. While "+
		"Terraform manages the pipelines the UI refuses that change: remove the resource from state "+
		"(terraform state rm) and have an admin detach the \"Managed by Terraform\" lock first.", name)
}

// readsTags reports whether conditions read __kf_tags.
func readsTags(conds []client.ParserCondition) bool {
	return slices.ContainsFunc(conds, func(c client.ParserCondition) bool { return c.Matcher == tagsMatcher })
}

// readsEarly reports whether a pipeline with these conditions, and an enabled AUTO_EXTRACT rule or not, has
// its AUTO_EXTRACT answered on the log as it arrived while its conditions read a label or a facet: the API
// refuses such a pipeline while a step above it can change what they read (the parser's checkEarlyFilters).
func readsEarly(conds []client.ParserCondition, autoExtract bool) bool {
	return autoExtract && slices.ContainsFunc(conds, func(c client.ParserCondition) bool {
		return strings.HasPrefix(c.Matcher, "#") || strings.HasPrefix(c.Matcher, "@") ||
			strings.HasPrefix(c.Value, "#") || strings.HasPrefix(c.Value, "@")
	})
}

// hasAutoExtract reports whether a server pipeline has an enabled AUTO_EXTRACT rule.
func hasAutoExtract(p client.ParserPipeline) bool {
	return slices.ContainsFunc(p.Rules, func(r client.ParserPipelineRule) bool {
		return r.Enabled && r.Type != nil && *r.Type == "AUTO_EXTRACT"
	})
}

// hasAutoExtract reports whether a configured pipeline has an enabled AUTO_EXTRACT rule.
func (w wantPipeline) hasAutoExtract() bool {
	return slices.ContainsFunc(w.in.Rules, func(r client.ParserPipelineRuleInput) bool {
		_, ok := r.Arguments["autoExtract"]
		return r.Enabled && ok
	})
}

// parked reports whether server pipeline p, configured as w, is disabled while the list changes: it reads a
// tag, or its AUTO_EXTRACT's conditions read a label or a facet (readsEarly), now or after the change. A
// change above it can leave it invalid until the writes finish.
func parked(p client.ParserPipeline, w wantPipeline) bool {
	return readsTags(p.Conditions) || readsTags(w.in.Conditions) ||
		readsEarly(p.Conditions, hasAutoExtract(p)) || readsEarly(w.in.Conditions, w.hasAutoExtract())
}

// # Writes

// sameContent reports whether server pipeline p already holds w's content.
func sameContent(p client.ParserPipeline, w wantPipeline, prior types.Object) bool {
	v, err := pipelineFromAPI(p, prior)
	if err != nil {
		return false
	}
	return pipelineToAPI(v).in.Equal(w.in)
}

// apply makes the server's pipelines want, in order. The API checks every write
// against the live set, so writes go in an order that keeps it valid: create
// (disabled, at the bottom), disable from the bottom up, delete, update, move
// into order, then enable from the top down -- a pipeline that writes a tag is
// enabled before one below it that reads the tag. Creates go first: a new
// pipeline doesn't run until it is enabled, so the API's checks of its content
// come before anything live changes. When the list changes at all, the enabled
// pipelines that are parked (a tag reader, or an AUTO_EXTRACT whose conditions
// read a label or a facet) are disabled first too, since a change above them can
// leave them invalid until the writes finish; they are enabled again with the
// rest.
//
// state is the stored pipelines on an update, and null on create and destroy.
// On an update, a server pipeline outside both the configuration and state that
// this provider can't show (pipelinesValue leaves it out) refuses the apply: the
// plan doesn't show that it would be deleted. Destroy deletes it with the rest.
func (r *LogPipelinesResource) apply(ctx context.Context, want []wantPipeline, priors, state types.List, diags *diag.Diagnostics) {
	have, err := r.client.ListParserPipelines(ctx)
	if err != nil {
		diags.AddError("Failed to read the log pipelines", err.Error())
		return
	}
	wantByName := map[string]int{}
	for i, w := range want {
		wantByName[strings.ToLower(w.in.Name)] = i
	}
	names := map[string]string{}
	for _, p := range have {
		names[p.ID] = p.Name
	}
	// parkedOff are the pipelines step 2 disabled only because they are parked. If a later write fails,
	// they are enabled again, so a failed apply doesn't leave them off.
	parkedOff := map[string]bool{}
	fail := func(what string, err error) {
		diags.AddError("Failed to "+what, pipelineWriteError(err, names, wantByName))
		r.restoreParked(ctx, parkedOff, diags)
	}
	// 0. Plan the writes before making any: every rule has a type (validation skips one unknown at plan
	// time), a kept pipeline must be editable and have only rule types this provider knows, a pipeline
	// the plan can't show isn't deleted, and whether the list changes at all decides which pipelines
	// step 2 disables.
	for _, w := range want {
		for j, rule := range w.in.Rules {
			if rule.Arguments == nil {
				diags.AddError("A rule sets exactly one rule type",
					fmt.Sprintf("Pipeline %q, rules[%d] sets none or several. Set one of: %s.", w.in.Name, j, ruleTypeNames()))
				return
			}
		}
	}
	prior, stored := priorByName(priors), priorByName(state)
	priorOf := func(name string) types.Object {
		if pr, ok := prior[strings.ToLower(name)]; ok {
			return pr
		}
		return types.ObjectNull(pipelineAttrTypes)
	}
	byName := map[string]client.ParserPipeline{}
	update := map[string]bool{}
	var keptOrder []string
	changes := len(have) == 0 && len(want) > 0
	for _, p := range have {
		wi, keep := wantByName[strings.ToLower(p.Name)]
		if !keep {
			if _, inState := stored[strings.ToLower(p.Name)]; !state.IsNull() && !inState {
				if _, err := pipelineFromAPI(p, types.ObjectNull(pipelineAttrTypes)); err != nil {
					diags.AddError("Pipeline missing from the plan", unshownDetail(p, err))
					return
				}
			}
			changes = true
			continue
		}
		if !p.Editable {
			diags.AddError("Pipeline can't be managed by Terraform", notEditableDetail(p.Name))
			return
		}
		var unknown unknownRuleTypeError
		if _, err := pipelineFromAPI(p, types.ObjectNull(pipelineAttrTypes)); errors.As(err, &unknown) {
			diags.AddError("Unknown rule type", unknownRuleTypeDetail(p.Name, unknown.typ))
			return
		}
		byName[strings.ToLower(p.Name)] = p
		keptOrder = append(keptOrder, strings.ToLower(p.Name))
		if !sameContent(p, want[wi], priorOf(p.Name)) {
			update[p.ID], changes = true, true
		}
	}
	// A pipeline holding except that would be saved is refused here too, before any write, for what
	// ModifyPlan judged against stale state (a plan made with -refresh=false, or pipelines changed since):
	// the API would refuse it partway.
	for _, w := range want {
		p, exists := byName[strings.ToLower(w.in.Name)]
		if w.holdsExcept() && (!exists || update[p.ID]) {
			diags.AddError(exceptSummary, exceptDetail(w.in.Name))
			return
		}
	}
	var wantKept []string
	for _, w := range want {
		if _, ok := byName[strings.ToLower(w.in.Name)]; ok {
			wantKept = append(wantKept, strings.ToLower(w.in.Name))
		} else {
			changes = true // a create
		}
	}
	if !slices.Equal(keptOrder, wantKept) {
		changes = true
	}
	// 1. Create, disabled at the bottom.
	ids := make([]string, len(want))
	for i, w := range want {
		if _, exists := byName[strings.ToLower(w.in.Name)]; exists {
			continue
		}
		created, err := r.client.CreateParserPipeline(ctx, w.in)
		if err != nil {
			fail(fmt.Sprintf("create pipeline %q", w.in.Name), err)
			return
		}
		ids[i], names[created.ID] = created.ID, created.Name
	}
	// 2. Disable, bottom up: pipelines to delete or to disable, and, when the list changes, the parked ones.
	for _, p := range slices.Backward(have) {
		wi, keep := wantByName[strings.ToLower(p.Name)]
		park := keep && want[wi].enabled && changes && parked(p, want[wi])
		off := !keep || !want[wi].enabled || park
		if p.Enabled && off {
			v, err := r.client.SetParserPipelineEnabled(ctx, p.ID, false)
			if err != nil {
				fail(fmt.Sprintf("disable pipeline %q", p.Name), err)
				return
			}
			if park {
				parkedOff[p.ID] = true
			}
			// Enabling doesn't version a pipeline today; carry the version it returns anyway.
			p.Version = v
			if q, ok := byName[strings.ToLower(p.Name)]; ok {
				q.Version = v
				byName[strings.ToLower(p.Name)] = q
			}
			for i := range have {
				if have[i].ID == p.ID {
					have[i].Version = v
				}
			}
		}
	}
	// 3. Delete what the configuration no longer has.
	for _, p := range have {
		if _, keep := wantByName[strings.ToLower(p.Name)]; keep {
			continue
		}
		if err := r.client.DeleteParserPipeline(ctx, p.ID, p.Version); err != nil {
			fail(fmt.Sprintf("delete pipeline %q", p.Name), err)
			return
		}
	}
	// 4. Update, in the configured order.
	for i, w := range want {
		p, exists := byName[strings.ToLower(w.in.Name)]
		if !exists {
			continue
		}
		if update[p.ID] {
			if _, err := r.client.UpdateParserPipeline(ctx, p.ID, w.in, p.Version); err != nil {
				fail(fmt.Sprintf("update pipeline %q", p.Name), err)
				return
			}
		}
		ids[i] = p.ID
	}
	// 5. Move into order: each pipeline right after the one above it.
	current, err := r.client.ListParserPipelines(ctx)
	if err != nil {
		fail("read the log pipelines", err)
		return
	}
	for i, id := range ids {
		if i < len(current) && current[i].ID == id {
			continue
		}
		after := ""
		if i > 0 {
			after = ids[i-1]
		}
		if current, err = r.client.MoveParserPipeline(ctx, id, after); err != nil {
			fail(fmt.Sprintf("move pipeline %q", names[id]), err)
			return
		}
	}
	// 6. Enable, top down.
	enabled := map[string]bool{}
	for _, p := range current {
		enabled[p.ID] = p.Enabled
	}
	for i, id := range ids {
		if want[i].enabled && !enabled[id] {
			if _, err := r.client.SetParserPipelineEnabled(ctx, id, true); err != nil {
				fail(fmt.Sprintf("enable pipeline %q", names[id]), err)
				return
			}
		}
	}
}

// restoreParked enables again, from the top down, the parked pipelines a failed apply disabled (ids), and
// names any it can't in an error of their own: logs skip those until an apply succeeds. One may not come back while the live set
// is half written, for one, a tag reader whose writer was already deleted.
func (r *LogPipelinesResource) restoreParked(ctx context.Context, ids map[string]bool, diags *diag.Diagnostics) {
	if len(ids) == 0 {
		return
	}
	var left []string
	current, err := r.client.ListParserPipelines(ctx)
	if err != nil {
		left = append(left, "(the list couldn't be read: "+err.Error()+")")
	}
	for _, p := range current {
		if !ids[p.ID] || p.Enabled {
			continue
		}
		if _, err := r.client.SetParserPipelineEnabled(ctx, p.ID, true); err != nil {
			left = append(left, fmt.Sprintf("%q (%s)", p.Name, err))
		}
	}
	clear(ids)
	if len(left) > 0 {
		diags.AddError("Pipelines left disabled",
			fmt.Sprintf("The apply disabled these pipelines while it changed the list, and failed before enabling them; "+
				"enabling them again failed too, so logs skip them until an apply succeeds, which enables them: %s.",
				strings.Join(left, ", ")))
	}
}

// pipelineWriteError is err's message, naming the pipeline and rule a
// pipeline error is about.
func pipelineWriteError(err error, names map[string]string, wantByName map[string]int) string {
	var ge *client.ConfigGraphQLError
	if !errors.As(err, &ge) {
		return err.Error()
	}
	msg := ge.Message
	if name, ok := names[ge.PipelineID]; ok && ge.PipelineID != "" {
		where := fmt.Sprintf("pipeline %q", name)
		if i, ok := wantByName[strings.ToLower(name)]; ok {
			where = fmt.Sprintf("pipelines[%d] (%q)", i, name)
		}
		if ge.RuleIndex != nil && *ge.RuleIndex >= 0 {
			where += fmt.Sprintf(", rules[%d]", *ge.RuleIndex)
		}
		msg = where + ": " + msg
	}
	if client.IsConfigManagedByTerraform(err) {
		msg += " (the pipelines are locked as Managed by Terraform, but this request didn't carry the provider's " +
			"managed-by header; please report this issue.)"
	}
	return msg
}

func (m *LogPipelinesResourceModel) want() []wantPipeline {
	out := []wantPipeline{}
	for _, e := range m.Pipelines.Elements() {
		out = append(out, pipelineToAPI(tfObject(e)))
	}
	return out
}

// # CRUD

func (r *LogPipelinesResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan LogPipelinesResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	// One resource owns every pipeline: refuse to overwrite pipelines made
	// elsewhere (or another configuration's lock), and point to import.
	if refuseIfLocked(ctx, r.client, client.ManagedTypeLogPipelines, client.LogPipelinesMarkerName, "log pipeline list", logPipelinesID, &resp.Diagnostics) {
		return
	}
	have, err := r.client.ListParserPipelines(ctx)
	if err != nil {
		resp.Diagnostics.AddError("Failed to read the log pipelines", err.Error())
		return
	}
	if len(have) > 0 {
		resp.Diagnostics.AddError("Log pipelines already exist",
			fmt.Sprintf("There are %d log pipeline(s), made outside this Terraform configuration (in the Log Pipelines "+
				"screen, or by another configuration). Creating this resource would replace them. To manage them with "+
				"Terraform, import them and then edit them in the configuration: terraform import <address> %s", len(have), logPipelinesID))
		return
	}
	r.apply(ctx, plan.want(), plan.Pipelines, types.ListNull(pipelineObjType), &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		r.keepPartialCreate(ctx, plan, resp)
		return
	}
	plan.ID = types.StringValue(logPipelinesID)
	plan.Managed = lockAfterCreate(ctx, r.client, client.ManagedTypeLogPipelines, client.LogPipelinesMarkerName, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

// keepPartialCreate saves, after a create that failed partway, the pipelines it
// did write, and locks them: Terraform marks the resource tainted, so the next
// apply deletes them and creates the configuration again, instead of refusing
// to create over pipelines it made itself.
func (r *LogPipelinesResource) keepPartialCreate(ctx context.Context, plan LogPipelinesResourceModel, resp *resource.CreateResponse) {
	have, err := r.client.ListParserPipelines(ctx)
	if err != nil {
		resp.Diagnostics.AddError("Pipelines may have been created",
			fmt.Sprintf("The create failed partway and the pipelines it wrote couldn't be read back (%s), so they "+
				"aren't in state. Once Kloudfuse answers, import them (terraform import <address> %s) or delete them "+
				"in the Log Pipelines screen, then apply again.", err, logPipelinesID))
		return
	}
	if len(have) == 0 {
		return
	}
	var diags diag.Diagnostics
	plan.ID = types.StringValue(logPipelinesID)
	plan.Pipelines = pipelinesValue(have, plan.Pipelines, true, &diags)
	if diags.HasError() {
		resp.Diagnostics.Append(diags...)
		resp.Diagnostics.AddError("Pipelines were created",
			fmt.Sprintf("The create failed partway, and the pipelines it wrote can't be kept in state. Delete them in "+
				"the Log Pipelines screen (or import them: terraform import <address> %s), then apply again.", logPipelinesID))
		return
	}
	plan.Managed = lockAfterCreate(ctx, r.client, client.ManagedTypeLogPipelines, client.LogPipelinesMarkerName, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *LogPipelinesResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state LogPipelinesResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	have, err := r.client.ListParserPipelines(ctx)
	if err != nil {
		resp.Diagnostics.AddError("Failed to read the log pipelines", err.Error())
		return
	}
	state.ID = types.StringValue(logPipelinesID)
	// An import (no pipelines in state yet) must read the whole list; a refresh keeps working past a pipeline it
	// can't show, so plan and destroy still do.
	state.Pipelines = pipelinesValue(have, state.Pipelines, state.Pipelines.IsNull(), &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	state.Managed = readLocked(ctx, r.client, client.ManagedTypeLogPipelines, client.LogPipelinesMarkerName, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *LogPipelinesResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state LogPipelinesResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	stored := state.Pipelines
	if stored.IsNull() {
		stored = types.ListValueMust(pipelineObjType, nil)
	}
	r.apply(ctx, plan.want(), plan.Pipelines, stored, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	plan.ID = types.StringValue(logPipelinesID)
	plan.Managed = lockObject(ctx, r.client, client.ManagedTypeLogPipelines, client.LogPipelinesMarkerName, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

// Delete deletes every pipeline and removes the lock.
func (r *LogPipelinesResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	r.apply(ctx, nil, types.ListNull(pipelineObjType), types.ListNull(pipelineObjType), &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	if err := r.client.DetachManagedObject(ctx, client.ManagedTypeLogPipelines, client.LogPipelinesMarkerName); err != nil {
		resp.Diagnostics.AddWarning("Failed to remove the log pipelines' Managed by Terraform marker",
			fmt.Sprintf("The pipelines were deleted, but their marker in user-mgmt-service wasn't removed, so the Log "+
				"Pipelines screen still can't change pipelines: %s", err))
	}
}

// ImportState takes the singleton's id, "default".
func (r *LogPipelinesResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	if req.ID != logPipelinesID {
		resp.Diagnostics.AddError("Invalid import ID", fmt.Sprintf("Import with the ID %q.", logPipelinesID))
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), logPipelinesID)...)
}
