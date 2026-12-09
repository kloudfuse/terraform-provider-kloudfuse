package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"reflect"
	"regexp"
	"sort"
	"strings"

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
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

var (
	_ resource.Resource                   = &RemapConfigResource{}
	_ resource.ResourceWithConfigure      = &RemapConfigResource{}
	_ resource.ResourceWithImportState    = &RemapConfigResource{}
	_ resource.ResourceWithModifyPlan     = &RemapConfigResource{}
	_ resource.ResourceWithValidateConfig = &RemapConfigResource{}
)

// remapConfigID is the singleton's id and import ID, the name of its marker.
const remapConfigID = client.RemapConfigMarkerName

// remapMaxConditionFieldLen is config-mgmt-service's bound on a condition's
// matcher and value (maxConditionFieldLen).
const remapMaxConditionFieldLen = 1024

// remapNonBlankRE matches a string that isn't empty or only whitespace.
var remapNonBlankRE = regexp.MustCompile(`\S`)

// remapTagsMatcher is the matcher whose ops are set operations.
const remapTagsMatcher = "__kf_tags"

// remapConditionOps are the condition ops as config-mgmt-service stores them
// (the parser engine's spellings).
var remapConditionOps = []string{"==", "!=", "=~", "!~", "contains", "!contains", "startsWith", "!startsWith",
	"endsWith", "!endsWith", "in", "!in"}

// remapOpAliases are the other spellings config-mgmt-service accepts and
// rewrites (conditionOpAliases, tagConditionOpAliases), keyed lowercased
// with single spaces. The provider refuses them, naming the stored spelling:
// written as an alias, every plan would show the rewrite as a change.
var (
	remapOpAliases = map[string]string{
		"not contains": "!contains", "startswith": "startsWith", "!startswith": "!startsWith",
		"not startswith": "!startsWith", "endswith": "endsWith", "!endswith": "!endsWith",
		"not endswith": "!endsWith", "not in": "!in",
	}
	remapTagOpAliases = map[string]string{"contains": "in", "not in": "!in", "not contains": "!in", "!contains": "!in"}
)

// NewRemapConfigResource returns the kloudfuse_remap_config resource.
func NewRemapConfigResource() resource.Resource { return &RemapConfigResource{} }

// RemapConfigResource manages the remap config, config-mgmt-service's
// single global list of rules the ingester normalizes agent payloads with.
type RemapConfigResource struct {
	client *client.Client
}

// RemapConfigResourceModel is the resource's state.
type RemapConfigResourceModel struct {
	ID      types.String `tfsdk:"id"`
	Rules   types.List   `tfsdk:"rules"`
	Managed types.Bool   `tfsdk:"managed"`
}

type remapRuleModel struct {
	Enabled    types.Bool     `tfsdk:"enabled"`
	Args       RemapArgsValue `tfsdk:"args"`
	Conditions types.List     `tfsdk:"conditions"`
}

type remapConditionModel struct {
	Matcher types.String `tfsdk:"matcher"`
	Op      types.String `tfsdk:"op"`
	Value   types.String `tfsdk:"value"`
}

var (
	remapConditionAttrTypes = map[string]attr.Type{"matcher": types.StringType, "op": types.StringType, "value": types.StringType}
	remapConditionType      = types.ObjectType{AttrTypes: remapConditionAttrTypes}
	remapRuleAttrTypes      = map[string]attr.Type{
		"enabled":    types.BoolType,
		"args":       RemapArgsType{},
		"conditions": types.ListType{ElemType: remapConditionType},
	}
	remapRuleType = types.ObjectType{AttrTypes: remapRuleAttrTypes}
)

func (r *RemapConfigResource) Metadata(ctx context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_remap_config"
}

func (r *RemapConfigResource) Schema(ctx context.Context, req resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "The remap config: the install's single, ordered list of rules the ingester uses to " +
			"normalize raw agent payloads, as the Remap screen edits it. A rule says, for the agents its conditions " +
			"select, which payload paths become the log message, source, timestamp and labels. There is one per " +
			"install, so declare this resource once. It owns every rule: creating it is refused while the remap config " +
			"has rules, or while another configuration holds its lock (import it instead), and destroying it clears the " +
			"remap config, so the ingester falls back to its built-in defaults. Needs the logs stream.\n\n" +
			"Also needs the remap config database: the Helm value `global.logs.remap.configDb.enabled` set to " +
			"`true`. Without it the ingester uses the remap rules in the chart's values, rules stored here would " +
			"have no effect, and Kloudfuse reports this resource as unavailable.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				MarkdownDescription: "Always `" + remapConfigID + "`, and the import ID.",
				Computed:            true,
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"managed": managedAttribute(),
			"rules": schema.ListNestedAttribute{
				MarkdownDescription: "The rules, in order; order matters. Matching isn't first-match: every enabled " +
					"rule whose conditions select an agent applies to that agent's logs, and their args are merged in " +
					"order. The path lists are combined, a later rule's paths tried before an earlier one's, except " +
					"`kf_msg` (the first rule's paths first) and `kf_additional_tags` (accumulated in order). An empty list " +
					"leaves the remap config without rules. Two enabled rules can't have the same set of conditions " +
					"(Kloudfuse refuses it). Kloudfuse gives each rule an id, which isn't kept in state: it changes on every apply.",
				Required: true,
				NestedObject: schema.NestedAttributeObject{
					Attributes: map[string]schema.Attribute{
						"enabled": schema.BoolAttribute{
							MarkdownDescription: "Whether the rule applies. Defaults to `true`.",
							Optional:            true,
							Computed:            true,
							Default:             booldefault.StaticBool(true),
						},
						"args": schema.StringAttribute{
							MarkdownDescription: "The rule's args, as a JSON object; use `jsonencode`. How Kloudfuse " +
								"formats and orders the JSON it returns never shows as drift; reformatting args in your own " +
								"configuration shows an in-place update (\"whitespace changes\") that rewrites the same rules. The ingester reads lists of payload paths (JSONPath, for example " +
								"`$.log`), tried in order: `kf_msg`, `kf_source` and `kf_timestamp` for the message, " +
								"source and timestamp, `kf_additional_tags` for extra labels, `agentTsFormats` for " +
								"timestamp layouts, and `kf_cloud_*` / `kf_k8s_*` for cloud and Kubernetes metadata " +
								"(for example `kf_k8s_namespace`). Other keys are stored but ignored by the ingester; " +
								"the Remap screen keeps its own state in `kf_ui_*` keys.",
							Required:   true,
							CustomType: RemapArgsType{},
							Validators: []validator.String{remapArgsValidator{}},
						},
						"conditions": schema.ListNestedAttribute{
							MarkdownDescription: "Conditions, ANDed, that select what the rule applies to; an empty list " +
								"matches every agent. The Remap screen writes one per rule: `__kf_agent` `==` the agent " +
								"(`datadog`, `filebeat`, `fluent-bit`, `fluentd`, `gcp`, `kinesis`, `otlp`). The ingester evaluates only " +
								"`__kf_agent` conditions, and skips a rule that has conditions but none on `__kf_agent`. A rule's " +
								"other conditions are stored but not evaluated: such a rule applies to every log of its agent if its " +
								"one `__kf_agent` condition is an `==`, and is skipped otherwise.",
							Required: true,
							NestedObject: schema.NestedAttributeObject{
								Attributes: map[string]schema.Attribute{
									"matcher": schema.StringAttribute{
										MarkdownDescription: "What is compared, for example `__kf_agent`. At most 1024 characters.",
										Required:            true,
										Validators: []validator.String{
											stringvalidator.LengthAtMost(remapMaxConditionFieldLen),
											stringvalidator.RegexMatches(remapNonBlankRE, "must not be blank"),
										},
									},
									"op": schema.StringAttribute{
										MarkdownDescription: "The operator: `==`, `!=`, `=~`, `!~`, `contains`, `!contains`, " +
											"`startsWith`, `!startsWith`, `endsWith`, `!endsWith`, `in` or `!in`. On " +
											"`__kf_tags`, only `in` and `!in`.",
										Required: true,
									},
									"value": schema.StringAttribute{
										MarkdownDescription: "The value compared with; may be empty. For `in` and `!in`, a " +
											"comma-separated list. At most 1024 characters.",
										Required:   true,
										Validators: []validator.String{stringvalidator.LengthAtMost(remapMaxConditionFieldLen)},
									},
								},
							},
						},
					},
				},
			},
		},
	}
}

// ValidateConfig mirrors config-mgmt-service's checks: known ops, and no two
// enabled rules with the same set of conditions.
func (r *RemapConfigResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var data RemapConfigResourceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &data)...)
	if resp.Diagnostics.HasError() || data.Rules.IsNull() || data.Rules.IsUnknown() {
		return
	}
	var rules []remapRuleModel
	resp.Diagnostics.Append(data.Rules.ElementsAs(ctx, &rules, false)...)
	if resp.Diagnostics.HasError() {
		return
	}
	seen := map[string]int{}
	for i, rule := range rules {
		if rule.Conditions.IsUnknown() || rule.Conditions.IsNull() {
			continue
		}
		var conds []remapConditionModel
		resp.Diagnostics.Append(rule.Conditions.ElementsAs(ctx, &conds, false)...)
		known := true
		for j, c := range conds {
			if c.Matcher.IsUnknown() || c.Op.IsUnknown() || c.Value.IsUnknown() {
				known = false
				continue
			}
			p := path.Root("rules").AtListIndex(i).AtName("conditions").AtListIndex(j).AtName("op")
			if msg := remapOpProblem(c.Matcher.ValueString(), c.Op.ValueString()); msg != "" {
				resp.Diagnostics.AddAttributeError(p, "Invalid condition op", msg)
			}
		}
		// Disabled rules never run, so they neither shadow nor are shadowed.
		if !known || rule.Enabled.IsUnknown() || (!rule.Enabled.IsNull() && !rule.Enabled.ValueBool()) {
			continue
		}
		key := remapConditionSetKey(conds)
		if first, dup := seen[key]; dup {
			resp.Diagnostics.AddAttributeError(path.Root("rules").AtListIndex(i), "Duplicate rule conditions",
				fmt.Sprintf("Rule %d has the same conditions as rule %d. Kloudfuse refuses two enabled remap rules with "+
					"the same conditions: merge their args into one rule, change its conditions, or disable one of them.", i, first))
			continue
		}
		seen[key] = i
	}
}

// remapOpProblem explains why op isn't stored as written, or returns "".
func remapOpProblem(matcher, op string) string {
	tags := strings.TrimSpace(matcher) == remapTagsMatcher
	if tags {
		if op == "in" || op == "!in" {
			return ""
		}
	} else {
		for _, o := range remapConditionOps {
			if o == op {
				return ""
			}
		}
	}
	key := strings.Join(strings.Fields(strings.ToLower(op)), " ")
	aliases := remapOpAliases
	if tags {
		aliases = remapTagOpAliases
	}
	canon, ok := aliases[key]
	if !ok {
		// Spelled differently (case, spaces) from a stored op.
		for _, o := range remapConditionOps {
			if strings.ToLower(o) == key && (!tags || o == "in" || o == "!in") {
				canon, ok = o, true
			}
		}
	}
	switch {
	case ok:
		return fmt.Sprintf("Write %q as %q, the spelling Kloudfuse stores it in.", op, canon)
	case tags:
		return fmt.Sprintf("%q isn't an operator on %s, which compares sets: use in or !in.", op, remapTagsMatcher)
	default:
		return fmt.Sprintf("%q isn't a supported operator: use one of %s.", op, strings.Join(remapConditionOps, ", "))
	}
}

// remapConditionSetKey identifies a set of conditions, regardless of order.
func remapConditionSetKey(conds []remapConditionModel) string {
	tuples := make([][3]string, 0, len(conds))
	for _, c := range conds {
		tuples = append(tuples, [3]string{c.Matcher.ValueString(), c.Op.ValueString(), c.Value.ValueString()})
	}
	sort.Slice(tuples, func(i, j int) bool {
		for k := range 3 {
			if tuples[i][k] != tuples[j][k] {
				return tuples[i][k] < tuples[j][k]
			}
		}
		return false
	})
	b, _ := json.Marshal(tuples)
	return string(b)
}

// ModifyPlan refuses to plan the resource if the install reports it as
// unavailable (the logs stream is off). Destroy plans are always allowed.
func (r *RemapConfigResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() {
		return
	}
	requirePlanAvailable(ctx, r.client, "kloudfuse_remap_config", req, &resp.Diagnostics)
}

func (r *RemapConfigResource) Configure(ctx context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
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

// input is the rules to write.
func (m *RemapConfigResourceModel) input(ctx context.Context, diags *diag.Diagnostics) []client.RemapRuleInput {
	var rules []remapRuleModel
	diags.Append(m.Rules.ElementsAs(ctx, &rules, false)...)
	out := make([]client.RemapRuleInput, 0, len(rules))
	for _, rule := range rules {
		var conds []remapConditionModel
		diags.Append(rule.Conditions.ElementsAs(ctx, &conds, false)...)
		// Normalized, so every spelling the validator accepts as no args
		// ("", "null", whitespace) is sent as {}.
		args, err := normalizeRemapArgs(rule.Args.ValueString())
		if err != nil {
			diags.AddError("Invalid remap args", err.Error())
			return nil
		}
		in := client.RemapRuleInput{
			Enabled:    rule.Enabled.IsNull() || rule.Enabled.ValueBool(),
			Args:       json.RawMessage(args),
			Conditions: make([]client.RemapCondition, 0, len(conds)),
		}
		for _, c := range conds {
			in.Conditions = append(in.Conditions, client.RemapCondition{
				Matcher: c.Matcher.ValueString(), Op: c.Op.ValueString(), Value: c.Value.ValueString(),
			})
		}
		out = append(out, in)
	}
	return out
}

// remapRulesValue is the server's rules as the rules attribute. Ids are
// dropped; args are normalized JSON.
func remapRulesValue(rules []client.RemapRule, diags *diag.Diagnostics) types.List {
	elems := make([]attr.Value, 0, len(rules))
	for _, rule := range rules {
		conds := make([]attr.Value, 0, len(rule.Conditions))
		for _, c := range rule.Conditions {
			conds = append(conds, types.ObjectValueMust(remapConditionAttrTypes, map[string]attr.Value{
				"matcher": types.StringValue(c.Matcher), "op": types.StringValue(c.Op), "value": types.StringValue(c.Value),
			}))
		}
		args, err := normalizeRemapArgs(string(rule.Args))
		if err != nil {
			// Kept as returned: the plan shows the difference.
			args = string(rule.Args)
		}
		elems = append(elems, types.ObjectValueMust(remapRuleAttrTypes, map[string]attr.Value{
			"enabled":    types.BoolValue(rule.Enabled),
			"args":       NewRemapArgsValue(args),
			"conditions": types.ListValueMust(remapConditionType, conds),
		}))
	}
	v, d := types.ListValue(remapRuleType, elems)
	diags.Append(d...)
	return v
}

func (r *RemapConfigResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan RemapConfigResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	in := plan.input(ctx, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	// The rules decide how every agent payload is parsed, and there is one
	// remap config per install: refuse to overwrite rules (or another
	// configuration's lock) and point to import, as rate control does.
	locked, err := r.client.IsManagedObject(ctx, client.ManagedTypeRemapConfig, client.RemapConfigMarkerName)
	if err != nil {
		resp.Diagnostics.AddError("Failed to read the Managed by Terraform lock", err.Error())
		return
	}
	if locked {
		resp.Diagnostics.AddError("Remap config is already managed by Terraform",
			fmt.Sprintf("The remap config carries the Managed by Terraform lock, so another Terraform configuration (or "+
				"workspace) manages it; creating it here would overwrite that configuration's rules. Declare "+
				"kloudfuse_remap_config once per install. To move it to this configuration, remove it from the other "+
				"one's state (terraform state rm), then import it here: terraform import <address> %s", remapConfigID))
		return
	}
	have, err := r.client.GetRemapConfig(ctx)
	if err != nil {
		resp.Diagnostics.AddError("Failed to read the remap config", err.Error())
		return
	}
	if n := len(have.Rules()); n > 0 {
		resp.Diagnostics.AddError("Remap config already has rules",
			fmt.Sprintf("The remap config has %d rule(s), written outside this Terraform configuration (in the Remap "+
				"screen, or by another configuration). Creating this resource would replace them. To manage them with "+
				"Terraform, import them and then edit them in the configuration: terraform import <address> %s", n, remapConfigID))
		return
	}
	if _, err := r.client.UpdateRemapConfig(ctx, in); err != nil {
		resp.Diagnostics.AddError("Failed to write the remap config", remapWriteError(err))
		return
	}
	plan.ID = types.StringValue(remapConfigID)
	plan.Managed = lockAfterCreate(ctx, r.client, client.ManagedTypeRemapConfig, client.RemapConfigMarkerName, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *RemapConfigResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state RemapConfigResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	have, err := r.client.GetRemapConfig(ctx)
	if err != nil {
		resp.Diagnostics.AddError("Failed to read the remap config", err.Error())
		return
	}
	state.ID = types.StringValue(remapConfigID)
	state.Rules = remapRulesValue(have.Rules(), &resp.Diagnostics)
	state.Managed = readLocked(ctx, r.client, client.ManagedTypeRemapConfig, client.RemapConfigMarkerName, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *RemapConfigResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan RemapConfigResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	in := plan.input(ctx, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	if _, err := r.client.UpdateRemapConfig(ctx, in); err != nil {
		resp.Diagnostics.AddError("Failed to write the remap config", remapWriteError(err))
		return
	}
	plan.ID = types.StringValue(remapConfigID)
	plan.Managed = lockObject(ctx, r.client, client.ManagedTypeRemapConfig, client.RemapConfigMarkerName, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

// Delete clears the remap config's rules and removes the lock.
func (r *RemapConfigResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	if _, err := r.client.UpdateRemapConfig(ctx, nil); err != nil {
		resp.Diagnostics.AddError("Failed to clear the remap config", remapWriteError(err))
		return
	}
	if err := r.client.DetachManagedObject(ctx, client.ManagedTypeRemapConfig, client.RemapConfigMarkerName); err != nil {
		resp.Diagnostics.AddWarning("Failed to remove the remap config's Managed by Terraform marker",
			fmt.Sprintf("The remap config was cleared, but its marker in user-mgmt-service wasn't removed, so the Remap "+
				"screen still can't change it: %s", err))
	}
}

// ImportState takes the singleton's id, "default".
func (r *RemapConfigResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	if req.ID != remapConfigID {
		resp.Diagnostics.AddError("Invalid import ID", fmt.Sprintf("Import with the ID %q.", remapConfigID))
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), remapConfigID)...)
}

// remapWriteError is err's message; the lock refusal says what to do.
func remapWriteError(err error) string {
	if client.IsConfigManagedByTerraform(err) {
		return err.Error() + " (the remap config is locked as Managed by Terraform, but this request didn't carry " +
			"the provider's managed-by header; please report this issue.)"
	}
	return err.Error()
}

// remapArgsValidator requires a JSON object.
type remapArgsValidator struct{}

func (remapArgsValidator) Description(context.Context) string { return "must be a JSON object" }

func (v remapArgsValidator) MarkdownDescription(ctx context.Context) string {
	return v.Description(ctx)
}

func (remapArgsValidator) ValidateString(_ context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	if _, err := normalizeRemapArgs(req.ConfigValue.ValueString()); err != nil {
		resp.Diagnostics.AddAttributeError(req.Path, "Invalid args", err.Error()+". Write args with jsonencode({ ... }).")
	}
}

// normalizeRemapArgs is s, a JSON object, compact with sorted keys (as
// jsonencode writes it).
func normalizeRemapArgs(s string) (string, error) {
	v, err := decodeRemapArgs(s)
	if err != nil {
		return "", err
	}
	b, err := json.Marshal(v)
	return string(b), err
}

// decodeRemapArgs decodes s, which must be one JSON object. An empty
// string or null is the empty object (what the server stores for no args).
func decodeRemapArgs(s string) (map[string]any, error) {
	if t := strings.TrimSpace(s); t == "" || t == "null" {
		return map[string]any{}, nil
	}
	dec := json.NewDecoder(bytes.NewReader([]byte(s)))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, fmt.Errorf("args isn't valid JSON: %w", err)
	}
	if dec.More() {
		return nil, errors.New("args has more than one JSON value")
	}
	m, ok := v.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("args must be a JSON object, not %s", jsonKind(v))
	}
	return m, nil
}

func jsonKind(v any) string {
	switch v.(type) {
	case []any:
		return "an array"
	case string:
		return "a string"
	case json.Number:
		return "a number"
	case bool:
		return "a boolean"
	default:
		return "null"
	}
}

// remapArgsEquivalent reports whether a and b are the same JSON object:
// formatting, key order and number spelling (1 and 1.0) don't matter.
func remapArgsEquivalent(a, b string) bool {
	va, errA := decodeRemapArgs(a)
	vb, errB := decodeRemapArgs(b)
	if errA != nil || errB != nil {
		return a == b
	}
	return reflect.DeepEqual(remapNumbersExact(va), remapNumbersExact(vb))
}

// remapExactNumber is a JSON number in canonical exact form; its own type, so
// it never equals the string with the same text.
type remapExactNumber string

func remapNumbersExact(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, e := range t {
			out[k] = remapNumbersExact(e)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, e := range t {
			out[i] = remapNumbersExact(e)
		}
		return out
	case json.Number:
		// Exact, not float64: 9007199254740992 and 9007199254740993 differ,
		// while 1 and 1.0 (or 1e0) are the same number. Canonical digits and
		// exponent, never expanded: 1e1000000 stays short.
		return remapExactNumber(canonicalJSONNumber(t.String()))
	default:
		return v
	}
}

// RemapArgsType is a string type for a remap rule's args JSON whose values
// are equal when they are the same JSON object, so reformatting or reordering
// keys plans no change.
type RemapArgsType struct {
	basetypes.StringType
}

var (
	_ basetypes.StringTypable                    = RemapArgsType{}
	_ basetypes.StringValuableWithSemanticEquals = RemapArgsValue{}
)

func (t RemapArgsType) Equal(o attr.Type) bool {
	_, ok := o.(RemapArgsType)
	return ok
}

func (t RemapArgsType) String() string { return "RemapArgsType" }

func (t RemapArgsType) ValueFromString(_ context.Context, in basetypes.StringValue) (basetypes.StringValuable, diag.Diagnostics) {
	return RemapArgsValue{StringValue: in}, nil
}

func (t RemapArgsType) ValueFromTerraform(ctx context.Context, in tftypes.Value) (attr.Value, error) {
	v, err := t.StringType.ValueFromTerraform(ctx, in)
	if err != nil {
		return nil, err
	}
	sv, ok := v.(basetypes.StringValue)
	if !ok {
		return nil, fmt.Errorf("unexpected value type %T", v)
	}
	return RemapArgsValue{StringValue: sv}, nil
}

func (t RemapArgsType) ValueType(context.Context) attr.Value { return RemapArgsValue{} }

// RemapArgsValue is a value of RemapArgsType.
type RemapArgsValue struct {
	basetypes.StringValue
}

func (v RemapArgsValue) Type(context.Context) attr.Type { return RemapArgsType{} }

func (v RemapArgsValue) Equal(o attr.Value) bool {
	other, ok := o.(RemapArgsValue)
	return ok && v.StringValue.Equal(other.StringValue)
}

// StringSemanticEquals reports whether the two values are the same JSON object.
func (v RemapArgsValue) StringSemanticEquals(_ context.Context, newValuable basetypes.StringValuable) (bool, diag.Diagnostics) {
	newValue, ok := newValuable.(RemapArgsValue)
	if !ok {
		return false, nil
	}
	return remapArgsEquivalent(v.ValueString(), newValue.ValueString()), nil
}

// NewRemapArgsValue wraps a string.
func NewRemapArgsValue(s string) RemapArgsValue {
	return RemapArgsValue{StringValue: basetypes.NewStringValue(s)}
}

// canonicalJSONNumber writes a JSON number as sign, significant digits and
// exponent ("-123e-2" for -1.230), so equal numbers have equal forms without
// expanding the exponent. Text that isn't a JSON number is returned as is.
func canonicalJSONNumber(s string) string {
	m := jsonNumberRE.FindStringSubmatch(s)
	if m == nil {
		return s
	}
	sign, intPart, frac, expText := m[1], m[2], m[3], m[4]
	exp := new(big.Int)
	if expText != "" {
		if _, ok := exp.SetString(expText, 10); !ok {
			return s
		}
	}
	digits := intPart + frac
	exp.Sub(exp, big.NewInt(int64(len(frac))))
	digits = strings.TrimLeft(digits, "0")
	if digits == "" {
		return "0"
	}
	trimmed := strings.TrimRight(digits, "0")
	exp.Add(exp, big.NewInt(int64(len(digits)-len(trimmed))))
	return sign + trimmed + "e" + exp.String()
}

var jsonNumberRE = regexp.MustCompile(`^(-?)(\d+)(?:\.(\d+))?(?:[eE]([+-]?\d+))?$`)
