package provider

import (
	"context"
	"fmt"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/mapvalidator"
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
	"github.com/hashicorp/terraform-plugin-framework/types/basetypes"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

var (
	_ resource.Resource                   = &RateControlPolicyResource{}
	_ resource.ResourceWithConfigure      = &RateControlPolicyResource{}
	_ resource.ResourceWithImportState    = &RateControlPolicyResource{}
	_ resource.ResourceWithModifyPlan     = &RateControlPolicyResource{}
	_ resource.ResourceWithValidateConfig = &RateControlPolicyResource{}
)

// rcMaxInt is the largest rate GraphQL's Int (32-bit) carries, and the
// rate-control editor's bound.
const rcMaxInt = math.MaxInt32

var (
	rcRuleAttrTypes    = map[string]attr.Type{"labels": types.MapType{ElemType: types.StringType}}
	rcRuleType         = types.ObjectType{AttrTypes: rcRuleAttrTypes}
	rcDefaultAttrTypes = map[string]attr.Type{"rate": types.Int64Type, "action": types.StringType}
	rcClassAttrTypes   = map[string]attr.Type{
		"name":       types.StringType,
		"rate":       types.Int64Type,
		"action":     types.StringType,
		"label_rule": types.ListType{ElemType: rcRuleType},
	}
	rcClassType = types.ObjectType{AttrTypes: rcClassAttrTypes}
)

// NewRateControlPolicyResource returns the kloudfuse_rate_control_policy resource.
func NewRateControlPolicyResource() resource.Resource { return &RateControlPolicyResource{} }

// RateControlPolicyResource manages one stream's rate-control policy and
// its class label rules in config-mgmt-service, as firebird's rate-control
// editor saves them: together.
type RateControlPolicyResource struct {
	client *client.Client
}

// RateControlPolicyResourceModel is the resource's state.
type RateControlPolicyResourceModel struct {
	ID              types.String `tfsdk:"id"`
	StreamType      types.String `tfsdk:"stream_type"`
	IngestionRate   types.Int64  `tfsdk:"ingestion_rate"`
	Burst           types.Int64  `tfsdk:"burst"`
	DefaultClass    types.Object `tfsdk:"default_class"`
	CustomClass     types.List   `tfsdk:"custom_class"`
	EvaluationOrder types.List   `tfsdk:"evaluation_order"`
	Managed         types.Bool   `tfsdk:"managed"`
}

type rcDefaultModel struct {
	Rate   types.Int64  `tfsdk:"rate"`
	Action types.String `tfsdk:"action"`
}

type rcClassModel struct {
	Name      types.String `tfsdk:"name"`
	Rate      types.Int64  `tfsdk:"rate"`
	Action    types.String `tfsdk:"action"`
	LabelRule types.List   `tfsdk:"label_rule"`
}

type rcRuleModel struct {
	Labels types.Map `tfsdk:"labels"`
}

func (r *RateControlPolicyResource) Metadata(ctx context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_rate_control_policy"
}

func rcActionAttribute() schema.StringAttribute {
	return schema.StringAttribute{
		MarkdownDescription: "What happens to traffic over the rate: `DROP` (the default, and the only action).",
		Optional:            true,
		Computed:            true,
		Default:             stringdefault.StaticString(client.RateControlActionDrop),
		Validators:          []validator.String{stringvalidator.OneOf(client.RateControlActionDrop)},
	}
}

func rcRateValidators() []validator.Int64 {
	return []validator.Int64{int64validator.Between(0, rcMaxInt)}
}

func (r *RateControlPolicyResource) Schema(ctx context.Context, req resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "A stream's rate-control policy and its class label rules, saved together as the rate-control " +
			"editor saves them. The stream's ingestion is capped at `ingestion_rate` (with `burst` on top); the cap is split " +
			"between the default class and the custom classes, and traffic matching a custom class's label rules is held to " +
			"that class's rate. Traffic over a rate is dropped. Rates are per second, in the stream's unit: samples (`METRICS`), " +
			"lines (`LOGS`), spans (`TRACES`, `AGENT`) or events (`EVENTS`, `RUM`). One policy per stream; changing " +
			"`stream_type` replaces it. While Terraform manages a stream's policy, its label rules belong in this " +
			"configuration too: a class the ingest-key screen adds (a rule on the `api_key` label) is refused by the lock, " +
			"and one added before shows as drift that the next apply removes.",
		Attributes: map[string]schema.Attribute{
			"managed": managedAttribute(),
			"id": schema.StringAttribute{
				MarkdownDescription: "The stream type, and the import ID.",
				Computed:            true,
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"stream_type": schema.StringAttribute{
				MarkdownDescription: "The stream: `METRICS`, `EVENTS`, `LOGS`, `TRACES`, `RUM` or `AGENT`. Changing it replaces the policy.",
				Required:            true,
				Validators:          []validator.String{stringvalidator.OneOf(client.RateControlStreamTypes...)},
				PlanModifiers:       []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"ingestion_rate": schema.Int64Attribute{
				MarkdownDescription: "The stream's ingestion cap, per second, in the stream's unit (for example samples per " +
					"second for `METRICS`). At least 1, and at least the sum of the class rates.",
				Required:   true,
				Validators: []validator.Int64{int64validator.Between(1, rcMaxInt)},
			},
			"burst": schema.Int64Attribute{
				MarkdownDescription: "How far a spike may exceed the cap: a bucket capacity in the stream's unit (samples, " +
					"lines, spans or events, not per second). The ingester divides it evenly between its replicas, then " +
					"gives each class a share in proportion to the class's rate (in whole percent of `ingestion_rate`), and " +
					"never less than 1. Traffic is charged to the bucket per series (the samples it carries) or per event, and " +
					"per batch for Kinesis and Heroku logs, so a charge larger than a class's bucket is always dropped. `0` " +
					"doesn't turn bursting off: every bucket is then 1, which drops every such charge. The plan warns about `0`, " +
					"and about any class whose share is 1 even on a single ingester (a class under 1% of `ingestion_rate` " +
					"always is).",
				Required:   true,
				Validators: rcRateValidators(),
			},
			"default_class": schema.SingleNestedAttribute{
				MarkdownDescription: "The class of traffic no label rule routes elsewhere. Kloudfuse names it `default`.",
				Required:            true,
				Attributes: map[string]schema.Attribute{
					"rate": schema.Int64Attribute{
						MarkdownDescription: "The class's rate, per second, in the stream's unit. `0` drops all of the " +
							"class's traffic: here, everything no label rule routes elsewhere (the plan warns).",
						Required:   true,
						Validators: rcRateValidators(),
					},
					"action": rcActionAttribute(),
				},
			},
			"custom_class": schema.ListNestedAttribute{
				MarkdownDescription: "Custom classes, in order. Their label rules are evaluated class by class, in this " +
					"order, then each class's rules in their order; the first match decides the class. The default " +
					"rate plus the custom rates can't exceed `ingestion_rate`.",
				Optional: true,
				NestedObject: schema.NestedAttributeObject{
					Attributes: map[string]schema.Attribute{
						"name": schema.StringAttribute{
							MarkdownDescription: "The class's name, unique in the policy. `default` is reserved.",
							Required:            true,
						},
						"rate": schema.Int64Attribute{
							MarkdownDescription: "The class's rate, per second, in the stream's unit. `0` drops all traffic " +
								"the class's label rules match (the plan warns when it has any).",
							Required:   true,
							Validators: rcRateValidators(),
						},
						"action": rcActionAttribute(),
						"label_rule": schema.ListNestedAttribute{
							MarkdownDescription: "Rules routing traffic into the class, in order; traffic matching any one " +
								"of them is in the class. A class without rules matches nothing.",
							Optional: true,
							NestedObject: schema.NestedAttributeObject{
								Attributes: map[string]schema.Attribute{
									"labels": schema.MapAttribute{
										MarkdownDescription: "Label key to value regex, for example `{ namespace = \"batch-.*\" }`. " +
											"Traffic matches when every label matches.",
										Required:    true,
										ElementType: types.StringType,
										Validators:  []validator.Map{mapvalidator.SizeAtLeast(1)},
									},
								},
							},
						},
					},
				},
			},
			"evaluation_order": schema.ListAttribute{
				MarkdownDescription: "The class each of the stream's label rules routes to, in the order Kloudfuse evaluates " +
					"them (one entry per rule). Terraform writes the rules class by class, so this follows `custom_class`. " +
					"Rules reordered outside Terraform (the server allows one class's rules to be split around another's), " +
					"or rules for a class the policy lacks, show as a change here; the apply rewrites them in configuration order.",
				Computed:    true,
				ElementType: types.StringType,
			},
		},
	}
}

func (r *RateControlPolicyResource) Configure(ctx context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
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

// rcClasses decodes the custom classes; nil when the list is null or unknown.
func rcClasses(ctx context.Context, l types.List, diags *diag.Diagnostics) []rcClassModel {
	if l.IsNull() || l.IsUnknown() {
		return nil
	}
	var out []rcClassModel
	diags.Append(l.ElementsAs(ctx, &out, false)...)
	return out
}

func rcRules(ctx context.Context, l types.List, diags *diag.Diagnostics) []rcRuleModel {
	if l.IsNull() || l.IsUnknown() {
		return nil
	}
	var out []rcRuleModel
	diags.Append(l.ElementsAs(ctx, &out, false)...)
	return out
}

func (r *RateControlPolicyResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var m RateControlPolicyResourceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &m)...)
	if resp.Diagnostics.HasError() {
		return
	}
	classes := rcClasses(ctx, m.CustomClass, &resp.Diagnostics)
	sumKnown := !m.IngestionRate.IsUnknown() && !m.IngestionRate.IsNull() && !m.CustomClass.IsUnknown()
	var sum int64
	var def rcDefaultModel
	if m.DefaultClass.IsNull() || m.DefaultClass.IsUnknown() {
		sumKnown = false
	} else {
		resp.Diagnostics.Append(m.DefaultClass.As(ctx, &def, basetypes.ObjectAsOptions{})...)
		if def.Rate.IsUnknown() || def.Rate.IsNull() {
			sumKnown = false
		}
		sum += def.Rate.ValueInt64()
	}
	seen := map[string]int{}
	for i, c := range classes {
		p := path.Root("custom_class").AtListIndex(i)
		if c.Rate.IsUnknown() || c.Rate.IsNull() {
			sumKnown = false
		}
		sum += c.Rate.ValueInt64()
		if !c.Name.IsUnknown() && !c.Name.IsNull() {
			name := c.Name.ValueString()
			switch {
			case strings.TrimSpace(name) == "":
				resp.Diagnostics.AddAttributeError(p.AtName("name"), "Missing class name", "Each custom class needs a name.")
			case name == client.RateControlDefaultClass:
				resp.Diagnostics.AddAttributeError(p.AtName("name"), "Reserved class name",
					`"default" is the default class's name; give the custom class another.`)
			default:
				if j, dup := seen[name]; dup {
					resp.Diagnostics.AddAttributeError(p.AtName("name"), "Duplicate class name",
						fmt.Sprintf("custom_class[%d] is also named %q. Class names must be unique: label rules route to a class by name.", j, name))
				} else {
					seen[name] = i
				}
			}
		}
		for k, rule := range rcRules(ctx, c.LabelRule, &resp.Diagnostics) {
			if rule.Labels.IsNull() || rule.Labels.IsUnknown() {
				continue
			}
			lp := p.AtName("label_rule").AtListIndex(k).AtName("labels")
			for key, v := range rule.Labels.Elements() {
				if strings.TrimSpace(key) == "" {
					resp.Diagnostics.AddAttributeError(lp, "Missing label key", "Each label matcher needs a key.")
				}
				if s, ok := v.(types.String); ok && !s.IsUnknown() && strings.TrimSpace(s.ValueString()) == "" {
					resp.Diagnostics.AddAttributeError(lp.AtMapKey(key), "Missing label value",
						fmt.Sprintf("The matcher on %q needs a value (a regex).", key))
				}
			}
		}
	}
	rcWarnZeroRates(&m, def, classes, &resp.Diagnostics)
	if sumKnown && sum > m.IngestionRate.ValueInt64() {
		resp.Diagnostics.AddAttributeError(path.Root("ingestion_rate"), "Class rates exceed the ingestion rate",
			fmt.Sprintf("The default rate plus the custom class rates is %d, more than ingestion_rate (%d). Kloudfuse refuses a policy whose classes are given more than the cap.",
				sum, m.IngestionRate.ValueInt64()))
	}
}

// rcBurstCharge is what a bucket of 1 means for traffic, for the warnings.
const rcBurstCharge = "Traffic is charged per series (all the samples a series carries in one request) or per event, and " +
	"per batch for Kinesis and Heroku logs: a series with more than one sample, or a batch of more than one line, is " +
	"always dropped. Set burst so that each class's share (burst / ingester replicas x the class's whole percent of " +
	"ingestion_rate) covers the largest batch you expect."

// rcClassBucket is the largest bucket the ingester gives a class of rate
// out of burst: its share on a single ingester (UpdatePolicy: the class's
// whole percent of ingestionRate, times burst / replicas, at least 1). More
// replicas only make it smaller.
func rcClassBucket(burst, ingestionRate, rate int64) int64 {
	pct := rate * 100 / ingestionRate
	if b := int64(float64(burst) * float64(pct) / 100); b > 1 {
		return b
	}
	return 1
}

// rcWarnZeroRates warns about the values the ingester doesn't read as "no
// limit": a class whose bucket works out to 1 (burst 0, or a share of
// burst below 2: UpdatePolicy raises a 0 bucket to 1), and rate 0, a class
// whose traffic is all dropped (Limit 0).
func rcWarnZeroRates(m *RateControlPolicyResourceModel, def rcDefaultModel, classes []rcClassModel, diags *diag.Diagnostics) {
	burstKnown := !m.Burst.IsUnknown() && !m.Burst.IsNull()
	if burstKnown && m.Burst.ValueInt64() == 0 {
		diags.AddAttributeWarning(path.Root("burst"), "burst = 0 is a bucket of 1, not unlimited",
			"The ingester gives every class a bucket of at least 1, so with burst = 0 each class's bucket is 1. "+rcBurstCharge)
	} else if burstKnown && !m.IngestionRate.IsUnknown() && !m.IngestionRate.IsNull() && m.IngestionRate.ValueInt64() > 0 {
		burst, ingest := m.Burst.ValueInt64(), m.IngestionRate.ValueInt64()
		var ones []string
		if !def.Rate.IsUnknown() && !def.Rate.IsNull() && def.Rate.ValueInt64() > 0 && rcClassBucket(burst, ingest, def.Rate.ValueInt64()) == 1 {
			ones = append(ones, strconv.Quote(client.RateControlDefaultClass))
		}
		for _, c := range classes {
			if c.Name.IsUnknown() || c.Rate.IsUnknown() || c.Rate.IsNull() || c.Rate.ValueInt64() <= 0 || !rcHasRules(c) {
				continue
			}
			if rcClassBucket(burst, ingest, c.Rate.ValueInt64()) == 1 {
				ones = append(ones, strconv.Quote(c.Name.ValueString()))
			}
		}
		if len(ones) > 0 {
			which := "bucket of class " + ones[0] + " is"
			if len(ones) > 1 {
				which = "buckets of classes " + strings.Join(ones, ", ") + " are"
			}
			diags.AddAttributeWarning(path.Root("burst"), "A class's burst bucket is 1",
				fmt.Sprintf("The ingester gives each class a bucket of burst / ingester replicas x the class's whole percent of "+
					"ingestion_rate, and at least 1. With burst = %d, the %s 1 even on a single ingester. %s",
					burst, which, rcBurstCharge))
		}
	}
	if !def.Rate.IsUnknown() && !def.Rate.IsNull() && def.Rate.ValueInt64() == 0 {
		diags.AddAttributeWarning(path.Root("default_class").AtName("rate"), "The default class's rate is 0",
			"Rate 0 drops all of a class's traffic, so all traffic that no custom class's label rules route elsewhere is dropped.")
	}
	for i, c := range classes {
		if c.Rate.IsUnknown() || c.Rate.IsNull() || c.Rate.ValueInt64() != 0 || !rcHasRules(c) {
			continue
		}
		diags.AddAttributeWarning(path.Root("custom_class").AtListIndex(i).AtName("rate"), "A custom class's rate is 0",
			fmt.Sprintf("Rate 0 drops all of a class's traffic, so all traffic the label rules of class %q match is dropped. "+
				"To stop routing traffic to the class, remove its label rules instead.", c.Name.ValueString()))
	}
}

// rcHasRules reports whether c may have label rules (unknown counts).
func rcHasRules(c rcClassModel) bool {
	return !c.LabelRule.IsNull() && (c.LabelRule.IsUnknown() || len(c.LabelRule.Elements()) > 0)
}

// rcEvaluationOrder is the class of each label rule the provider writes for
// classes: class by class, rules in order; unknown while it isn't known.
func rcEvaluationOrder(ctx context.Context, l types.List, diags *diag.Diagnostics) types.List {
	if l.IsUnknown() {
		return types.ListUnknown(types.StringType)
	}
	order := []attr.Value{}
	for _, c := range rcClasses(ctx, l, diags) {
		if c.Name.IsUnknown() || c.LabelRule.IsUnknown() {
			return types.ListUnknown(types.StringType)
		}
		for range c.LabelRule.Elements() {
			order = append(order, types.StringValue(c.Name.ValueString()))
		}
	}
	return types.ListValueMust(types.StringType, order)
}

func (r *RateControlPolicyResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() {
		return
	}
	requirePlanAvailable(ctx, r.client, "kloudfuse_rate_control_policy", req, &resp.Diagnostics)
	var plan RateControlPolicyResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	order := rcEvaluationOrder(ctx, plan.CustomClass, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("evaluation_order"), order)...)
}

// policy is the policy and the label rules m writes, as the rate-control
// editor builds them: rules class by class, in class order (= evaluation
// order), each rule's matchers sorted by key.
func (m *RateControlPolicyResourceModel) policy(ctx context.Context, diags *diag.Diagnostics) (client.RateControlPolicy, []client.RateControlLabelRule) {
	var def rcDefaultModel
	diags.Append(m.DefaultClass.As(ctx, &def, basetypes.ObjectAsOptions{})...)
	p := client.RateControlPolicy{
		StreamType:    m.StreamType.ValueString(),
		IngestionRate: m.IngestionRate.ValueInt64(),
		Burst:         m.Burst.ValueInt64(),
		DefaultClass:  &client.RateControlClass{Name: client.RateControlDefaultClass, Rate: def.Rate.ValueInt64(), Action: rcAction(def.Action)},
		CustomClasses: []*client.RateControlClass{},
	}
	rules := []client.RateControlLabelRule{}
	for _, c := range rcClasses(ctx, m.CustomClass, diags) {
		name := c.Name.ValueString()
		p.CustomClasses = append(p.CustomClasses, &client.RateControlClass{Name: name, Rate: c.Rate.ValueInt64(), Action: rcAction(c.Action)})
		for _, rule := range rcRules(ctx, c.LabelRule, diags) {
			labels := stringMap(ctx, rule.Labels)
			keys := make([]string, 0, len(labels))
			for k := range labels {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			sels := make([]client.RateControlLabelSel, 0, len(keys))
			for _, k := range keys {
				sels = append(sels, client.RateControlLabelSel{Key: k, Value: labels[k]})
			}
			rules = append(rules, client.RateControlLabelRule{ClassName: name, Labels: sels})
		}
	}
	return p, rules
}

func rcAction(a types.String) string {
	if a.IsNull() || a.IsUnknown() || a.ValueString() == "" {
		return client.RateControlActionDrop
	}
	return a.ValueString()
}

// write saves the policy, then its label rules (an empty list when there
// are none), in the rate-control editor's order. policyWritten reports
// whether the policy write went through.
//
// The ingester drops all traffic routed to a class its policy lacks
// (RequestRateLimitStrategy.Action answers Drop, and Limit and Burst 0), so
// no step may leave a label rule pointing at a missing class. Adding classes
// is safe policy first; removing or renaming one isn't, as the stream's
// current rules still route to it. So when the stream has rules for classes
// the new policy lacks, those rules are removed first (their traffic falls
// through to the next rule, or to the default class), then the policy is
// saved, then the new rules: every state in between routes only to classes
// the policy has.
func (r *RateControlPolicyResource) write(ctx context.Context, m *RateControlPolicyResourceModel, diags *diag.Diagnostics) (policyWritten bool) {
	p, rules := m.policy(ctx, diags)
	if diags.HasError() {
		return false
	}
	current, err := r.client.GetRateControlLabelRules(ctx, p.StreamType)
	if err != nil {
		diags.AddError("Failed to read the rate control class label rules", err.Error())
		return false
	}
	kept, removed := rcPruneRules(current, p)
	if len(removed) > 0 {
		if err := r.client.PutRateControlLabelRules(ctx, p.StreamType, kept); err != nil {
			diags.AddError("Failed to save the rate control class label rules",
				fmt.Sprintf("Before saving the %s policy, Terraform removes the label rules for %s, which the policy no longer "+
					"has (the ingester drops traffic routed to a missing class), but that failed, so nothing was changed: %s",
					p.StreamType, strings.Join(rcQuoteAll(removed), ", "), err))
			return false
		}
	}
	// pruned says what the prune step already changed, for the errors of
	// the steps after it.
	pruned := ""
	if len(removed) > 0 {
		pruned = fmt.Sprintf(" The label rules for %s had already been removed, so until an apply succeeds the traffic they "+
			"matched goes to the next matching rule or to the default class, and is held to that class's rate (dropped "+
			"if the rate is 0).", strings.Join(rcQuoteAll(removed), ", "))
	}
	if err := r.client.PutRateControlPolicy(ctx, p); err != nil {
		if pruned == "" {
			diags.AddError("Failed to save the rate control policy",
				fmt.Sprintf("The %s policy and its class label rules weren't changed: %s", p.StreamType, err))
		} else {
			diags.AddError("Failed to save the rate control policy",
				fmt.Sprintf("The %s policy wasn't saved: %s.%s The policy and the other rules weren't changed; the next apply "+
					"saves them.", p.StreamType, err, pruned))
		}
		return false
	}
	if err := r.client.PutRateControlLabelRules(ctx, p.StreamType, rules); err != nil {
		diags.AddError("Failed to save the rate control class label rules",
			fmt.Sprintf("The %s policy was saved, but its class label rules weren't: %s. Until an apply saves them, the "+
				"stream keeps its previous rules (less any for classes the new policy doesn't have), so the planned rules "+
				"don't route any traffic yet.%s The next apply saves the rules.", p.StreamType, err, pruned))
		return true
	}
	return true
}

// rcPruneRules splits current into the rules routing to a class p has (or
// to the default class) and the names of the classes p lacks that the rest
// route to.
func rcPruneRules(current []client.RateControlLabelRule, p client.RateControlPolicy) (kept []client.RateControlLabelRule, removed []string) {
	has := map[string]bool{client.RateControlDefaultClass: true}
	for _, c := range p.CustomClasses {
		has[c.Name] = true
	}
	kept = []client.RateControlLabelRule{}
	for _, rule := range current {
		if has[rule.ClassName] {
			kept = append(kept, rule)
		} else if !slices.Contains(removed, rule.ClassName) {
			removed = append(removed, rule.ClassName)
		}
	}
	return kept, removed
}

func (r *RateControlPolicyResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan RateControlPolicyResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	stream := plan.StreamType.ValueString()
	existing, err := r.client.GetRateControlPolicy(ctx, stream)
	if err != nil {
		resp.Diagnostics.AddError("Failed to read the rate control policy", err.Error())
		return
	}
	if existing != nil {
		resp.Diagnostics.AddAttributeError(path.Root("stream_type"), "Rate control policy already exists",
			fmt.Sprintf("The %s stream already has a rate control policy. Writing this one would overwrite it. To manage it "+
				"with Terraform, import it: terraform import <address> %s", stream, stream))
		return
	}
	plan.ID = types.StringValue(stream)
	order := rcEvaluationOrder(ctx, plan.CustomClass, &resp.Diagnostics)
	plan.EvaluationOrder = order
	if !r.write(ctx, &plan, &resp.Diagnostics) {
		return
	}
	if resp.Diagnostics.HasError() {
		// The policy is saved but its rules aren't: keep it in state, tainted,
		// so it isn't orphaned.
		plan.Managed = types.BoolValue(false)
		resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
		return
	}
	plan.Managed = lockAfterCreate(ctx, r.client, client.ManagedTypeRateControlPolicy, stream, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *RateControlPolicyResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state RateControlPolicyResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	stream := state.ID.ValueString()
	if stream == "" {
		stream = state.StreamType.ValueString()
	}
	p, err := r.client.GetRateControlPolicy(ctx, stream)
	if err != nil {
		resp.Diagnostics.AddError("Failed to read the rate control policy", err.Error())
		return
	}
	if p == nil {
		resp.State.RemoveResource(ctx)
		return
	}
	rules, err := r.client.GetRateControlLabelRules(ctx, stream)
	if err != nil {
		resp.Diagnostics.AddError("Failed to read the rate control class label rules", err.Error())
		return
	}
	applyRateControl(ctx, &state, p, rules, &resp.Diagnostics)
	state.Managed = readLocked(ctx, r.client, client.ManagedTypeRateControlPolicy, stream, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

// applyRateControl copies a read policy and its label rules into m: custom
// classes in the policy's order, each with its rules in server order, and
// evaluation_order as the server has it. Empty lists keep m's form (null or
// empty). Rules the class-by-class model can't hold (interleaved across
// classes, for a missing class, or with a key twice) get a warning; the
// first two also differ from the plan's evaluation_order.
func applyRateControl(ctx context.Context, m *RateControlPolicyResourceModel, p *client.RateControlPolicy, rules []client.RateControlLabelRule, diags *diag.Diagnostics) {
	m.ID = types.StringValue(p.StreamType)
	m.StreamType = types.StringValue(p.StreamType)
	m.IngestionRate = types.Int64Value(p.IngestionRate)
	m.Burst = types.Int64Value(p.Burst)
	def := client.RateControlClass{Name: client.RateControlDefaultClass, Action: client.RateControlActionDrop}
	if p.DefaultClass != nil {
		def = *p.DefaultClass
	}
	m.DefaultClass = types.ObjectValueMust(rcDefaultAttrTypes, map[string]attr.Value{
		"rate":   types.Int64Value(def.Rate),
		"action": types.StringValue(rcActionString(def.Action)),
	})

	// The prior form of each class's rules, by name.
	priorRules := map[string]types.List{}
	for _, c := range rcClasses(ctx, m.CustomClass, diags) {
		if !c.Name.IsUnknown() {
			priorRules[c.Name.ValueString()] = c.LabelRule
		}
	}
	byClass := map[string][]attr.Value{}
	order := make([]attr.Value, 0, len(rules))
	for _, rule := range rules {
		entry := rule.ClassName
		labels := map[string]attr.Value{}
		for _, l := range rule.Labels {
			if _, dup := labels[l.Key]; dup {
				diags.AddWarning("Rate control label rule matches a label twice",
					fmt.Sprintf("A %s label rule for class %q has two matchers on %q; Terraform keeps the last (%q). The plan shows a change to evaluation_order, and the apply writes the rule with that one only.",
						p.StreamType, rule.ClassName, l.Key, l.Value))
				// labels can't hold both matchers, so the entry carries the
				// difference: it never equals the plan's, and the apply
				// rewrites the rule.
				entry = fmt.Sprintf("%s (matches %s twice)", rule.ClassName, l.Key)
			}
			labels[l.Key] = types.StringValue(l.Value)
		}
		order = append(order, types.StringValue(entry))
		byClass[rule.ClassName] = append(byClass[rule.ClassName], types.ObjectValueMust(rcRuleAttrTypes, map[string]attr.Value{
			"labels": types.MapValueMust(types.StringType, labels),
		}))
	}
	m.EvaluationOrder = types.ListValueMust(types.StringType, order)

	classes := make([]attr.Value, 0, len(p.CustomClasses))
	known := map[string]bool{}
	for _, c := range p.CustomClasses {
		if c == nil {
			continue
		}
		known[c.Name] = true
		var lr types.List
		if rs := byClass[c.Name]; len(rs) > 0 {
			lr = types.ListValueMust(rcRuleType, rs)
		} else if prior, ok := priorRules[c.Name]; ok && !prior.IsNull() && !prior.IsUnknown() {
			lr = types.ListValueMust(rcRuleType, []attr.Value{})
		} else {
			lr = types.ListNull(rcRuleType)
		}
		classes = append(classes, types.ObjectValueMust(rcClassAttrTypes, map[string]attr.Value{
			"name":       types.StringValue(c.Name),
			"rate":       types.Int64Value(c.Rate),
			"action":     types.StringValue(rcActionString(c.Action)),
			"label_rule": lr,
		}))
	}
	if len(classes) == 0 && (m.CustomClass.IsNull() || m.CustomClass.IsUnknown()) {
		m.CustomClass = types.ListNull(rcClassType)
	} else {
		m.CustomClass = types.ListValueMust(rcClassType, classes)
	}

	var orphans []string
	for _, rule := range rules {
		if !known[rule.ClassName] && !slices.Contains(orphans, rule.ClassName) {
			orphans = append(orphans, rule.ClassName)
		}
	}
	if len(orphans) > 0 {
		diags.AddWarning("Rate control label rules for missing classes",
			fmt.Sprintf("The %s stream has label rules for %s, which its policy has no class for. The ingester drops all "+
				"traffic these rules match (a class missing from the policy has no rate). They show in evaluation_order; the next "+
				"apply removes them.", p.StreamType, strings.Join(rcQuoteAll(orphans), ", ")))
	}
	if rcInterleaved(rules) {
		diags.AddWarning("Rate control label rules are interleaved across classes",
			fmt.Sprintf("The %s stream's label rules split one class's rules around another's (evaluation order %s). "+
				"Terraform, like the rate-control editor, keeps each class's rules together, so the next apply changes the "+
				"evaluation order to follow custom_class. Where one series matches rules of two classes, that can move it "+
				"to the other class: order custom_class (and each class's label_rule) as the traffic should be matched.",
				p.StreamType, rcOrderString(rules)))
	}
}

func rcActionString(a string) string {
	if a == "" {
		return client.RateControlActionDrop
	}
	return a
}

// rcInterleaved reports whether a class's rules are split by another
// class's, as firebird's detectInterleaved does.
func rcInterleaved(rules []client.RateControlLabelRule) bool {
	closed := map[string]bool{}
	last := ""
	for _, r := range rules {
		if r.ClassName != last {
			if closed[r.ClassName] {
				return true
			}
			if last != "" {
				closed[last] = true
			}
			last = r.ClassName
		}
	}
	return false
}

func rcOrderString(rules []client.RateControlLabelRule) string {
	names := make([]string, 0, len(rules))
	for _, r := range rules {
		names = append(names, r.ClassName)
	}
	return "[" + strings.Join(rcQuoteAll(names), ", ") + "]"
}

func rcQuoteAll(ss []string) []string {
	out := make([]string, len(ss))
	for i, s := range ss {
		out[i] = fmt.Sprintf("%q", s)
	}
	return out
}

func (r *RateControlPolicyResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state RateControlPolicyResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	stream := state.ID.ValueString()
	plan.ID = state.ID
	order := rcEvaluationOrder(ctx, plan.CustomClass, &resp.Diagnostics)
	plan.EvaluationOrder = order
	if !r.write(ctx, &plan, &resp.Diagnostics) || resp.Diagnostics.HasError() {
		return
	}
	plan.Managed = lockObject(ctx, r.client, client.ManagedTypeRateControlPolicy, stream, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

// Delete deletes the label rules, then the policy (both idempotent), then
// the lock marker. Rules first, unlike the rate-control editor: if a step
// fails the policy is still there, so the resource stays in state and the
// next destroy retries everything, instead of Read dropping it with its
// rules and marker left behind.
func (r *RateControlPolicyResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state RateControlPolicyResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	stream := state.ID.ValueString()
	if err := r.client.DeleteRateControlLabelRules(ctx, stream); err != nil {
		resp.Diagnostics.AddError("Failed to delete the rate control class label rules", err.Error())
		return
	}
	if err := r.client.DeleteRateControlPolicy(ctx, stream); err != nil {
		resp.Diagnostics.AddError("Failed to delete the rate control policy",
			fmt.Sprintf("The %s class label rules were deleted, but the policy wasn't: %s. The next destroy retries.", stream, err))
		return
	}
	if err := r.client.DetachManagedObject(ctx, client.ManagedTypeRateControlPolicy, stream); err != nil {
		resp.Diagnostics.AddWarning("Failed to remove the rate control policy's Managed by Terraform marker",
			fmt.Sprintf("The %s policy was deleted, but its marker in user-mgmt-service wasn't removed: %s", stream, err))
	}
}

// ImportState takes the stream type (case-insensitive).
func (r *RateControlPolicyResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	stream := strings.ToUpper(req.ID)
	if !slices.Contains(client.RateControlStreamTypes, stream) {
		resp.Diagnostics.AddError("Invalid import ID",
			fmt.Sprintf("Expected a stream type (%s), got %q.", strings.Join(client.RateControlStreamTypes, ", "), req.ID))
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), stream)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("stream_type"), stream)...)
}
