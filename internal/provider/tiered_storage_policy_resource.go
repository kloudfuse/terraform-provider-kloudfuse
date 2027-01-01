package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64default"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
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

const (
	// tieredStorageDefaultMaxTasks is maxTasks of a stream without a stored
	// tiering (config-mgmt-service migration 027's column default).
	tieredStorageDefaultMaxTasks = 4
	// tieredStorageUpdatedAtKey is the private state key of the stored
	// tiering's updatedAt, sent back as expectedUpdatedAt ("" for a stream
	// without a stored tiering, which sends expectNew instead).
	tieredStorageUpdatedAtKey = "updated_at"
)

// tierResolutionPattern is a rule's resolution: "rollup" or a rollup
// resolution in seconds, as config-mgmt-service takes it.
var tierResolutionPattern = regexp.MustCompile(`^(?:` + client.ObjectStoreResolutionRollup + `|[1-9][0-9]{0,9})$`)

// NewTieredStoragePolicyResource returns the kloudfuse_tiered_storage_policy resource.
func NewTieredStoragePolicyResource() resource.Resource { return &TieredStoragePolicyResource{} }

// TieredStoragePolicyResource manages one stream's Tiered Storage tiering in
// config-mgmt-service (setObjectStoreTiering): when each retention class's
// data, per resolution for metrics rollups, moves from Server disk to the
// object store.
type TieredStoragePolicyResource struct {
	client *client.Client
}

// TieredStoragePolicyResourceModel is the resource's state.
type TieredStoragePolicyResourceModel struct {
	ID       types.String `tfsdk:"id"`
	Stream   types.String `tfsdk:"stream"`
	MaxTasks types.Int64  `tfsdk:"max_tasks"`
	Paused   types.Bool   `tfsdk:"paused"`
	Rules    types.Set    `tfsdk:"rules"`
	Enabled  types.Bool   `tfsdk:"enabled"`
	Managed  types.Bool   `tfsdk:"managed"`
}

// tieredStorageRuleModel is one element of rules.
type tieredStorageRuleModel struct {
	Class            types.String `tfsdk:"class"`
	Resolution       types.String `tfsdk:"resolution"`
	ObjectStoreAfter types.String `tfsdk:"object_store_after"`
}

var tieredStorageRuleType = types.ObjectType{AttrTypes: map[string]attr.Type{
	"class": types.StringType, "resolution": types.StringType, "object_store_after": types.StringType,
}}

// known reports whether every value of the rule is known.
func (r tieredStorageRuleModel) known() bool {
	return !r.Class.IsUnknown() && !r.Resolution.IsUnknown() && !r.ObjectStoreAfter.IsUnknown()
}

// key is the rule's (class, resolution), at most one rule each.
func (r tieredStorageRuleModel) key() [2]string {
	return [2]string{r.Class.ValueString(), r.Resolution.ValueString()}
}

func (r *TieredStoragePolicyResource) Metadata(ctx context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_tiered_storage_policy"
}

func (r *TieredStoragePolicyResource) Schema(ctx context.Context, req resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "A stream's Tiered Storage policy: when each retention class's data moves from Server disk " +
			"to the object store (\"Object store after\"), how many moves run at once, and whether moves are paused. " +
			"This is a stream's card on the Tiered Storage page. Data moves by segment, once the segment is older " +
			"(from ingest time) than its class's rule; a class with no rule, or whose rule is `never`, stays on Server " +
			"disk. Only segments in format v4 (packs) move: older segments stay on Server disk until repacked from the " +
			"Tiered Storage page. Every stream has a policy (no rules until one is saved), so declare one resource per " +
			"stream you manage; changing `stream` replaces it. While Terraform manages a stream's policy it's locked: " +
			"the Tiered Storage page can't change it. Destroying the resource stops managing the policy, removes the " +
			"lock and leaves the policy as it is; nothing moves back. Creating it fails if the stream already has a " +
			"saved policy that differs from the configuration, or if another configuration manages it; import it " +
			"instead. Object store must be on for the stream (`global.<stream>.objectstore.enabled` in the Helm " +
			"chart): on a stream where it's off, only a policy that moves nothing (`paused = true`, or every rule " +
			"`never`) can be saved. Needs a Kloudfuse release that offers this resource at schema version 2.",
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
			"max_tasks": schema.Int64Attribute{
				MarkdownDescription: "How many segment moves and repacks the Pinot controller runs at once in each of " +
					"the stream's tables. At least 1; defaults to 4.",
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
			"rules": schema.SetNestedAttribute{
				MarkdownDescription: "The stream's whole rule set, at most one rule per `class` and `resolution`: a " +
					"saved rule not listed is removed. An empty set moves nothing.",
				Required:      true,
				PlanModifiers: []planmodifier.Set{tieredStorageRulesKeepStoredSpelling{}},
				NestedObject: schema.NestedAttributeObject{Attributes: map[string]schema.Attribute{
					"class": schema.StringAttribute{
						MarkdownDescription: "The retention class: `" + client.ObjectStoreDefaultClass + "` for the stream's " +
							"default class, whose rule segments with no class follow. Until retention classes come from the " +
							"Helm chart, Kloudfuse accepts only `" + client.ObjectStoreDefaultClass + "`.",
						Required:   true,
						Validators: []validator.String{stringvalidator.LengthAtLeast(1)},
					},
					"resolution": schema.StringAttribute{
						MarkdownDescription: "`METRICS` only: `rollup` for every rollup resolution without a rule of its " +
							"own, or a rollup resolution in seconds (`\"1800\"`). Unset: the stream's data. A rollup segment " +
							"follows its class's rule for its resolution, then for `rollup`, then the one with no resolution.",
						Optional: true,
						Validators: []validator.String{stringvalidator.RegexMatches(tierResolutionPattern,
							"must be rollup or a resolution in seconds such as 1800; leave it unset for the stream's data")},
					},
					"object_store_after": schema.StringAttribute{
						MarkdownDescription: "The age, from ingest time, at which the data moves to the object store: a " +
							"period of days, hours, minutes and seconds, each optional, in that order (`30d`, `1d12h`, " +
							"`90m`; `0d` moves a segment as soon as it's committed), or `never` to keep the data on Server " +
							"disk. Periods of the same length are equal (`168h` is `7d`); an age saved on the Tiered " +
							"Storage page in weeks, months or years reads as days (a month is 30 days, a year 365).",
						Required:   true,
						Validators: []validator.String{objectStoreAfterValidator{}},
					},
				}},
			},
			"enabled": schema.BoolAttribute{
				MarkdownDescription: "Whether object store is on for the stream (`global.<stream>.objectstore.enabled` " +
					"in the Helm chart). Read from the install.",
				Computed: true,
			},
		},
	}
}

// rules decodes the model's rules; ok is false while the set or any value
// in it is unknown.
func (m *TieredStoragePolicyResourceModel) rules(ctx context.Context, diags *diag.Diagnostics) (out []tieredStorageRuleModel, ok bool) {
	if m.Rules.IsUnknown() {
		return nil, false
	}
	if m.Rules.IsNull() {
		return nil, true
	}
	diags.Append(m.Rules.ElementsAs(ctx, &out, false)...)
	for _, r := range out {
		if !r.known() {
			return nil, false
		}
	}
	return out, !diags.HasError()
}

func (r *TieredStoragePolicyResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var data TieredStoragePolicyResourceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &data)...)
	if resp.Diagnostics.HasError() || data.Rules.IsUnknown() || data.Rules.IsNull() {
		return
	}
	var rules []tieredStorageRuleModel
	resp.Diagnostics.Append(data.Rules.ElementsAs(ctx, &rules, false)...)
	checkTieringRules(data.Stream, rules, &resp.Diagnostics)
}

// checkTieringRules refuses a resolution on a stream other than METRICS and
// two rules for one (class, resolution). Values still unknown are skipped:
// ValidateConfig calls it with what the configuration knows, and ModifyPlan
// again once the plan knows the stream and every rule (Terraform plans once
// more at apply, with every value known), so a rule that was unknown at
// validate time never reaches setObjectStoreTiering unchecked.
func checkTieringRules(stream types.String, rules []tieredStorageRuleModel, diags *diag.Diagnostics) {
	seen := map[[2]string]bool{}
	for _, rule := range rules {
		if !rule.Resolution.IsNull() && !rule.Resolution.IsUnknown() && !stream.IsUnknown() && !stream.IsNull() &&
			stream.ValueString() != client.ObjectStoreStreamMetrics {
			diags.AddAttributeError(path.Root("rules"), "Only metrics rules take a resolution",
				fmt.Sprintf("The rule for class %q sets resolution %q, but stream %s has no rollups: only METRICS rules "+
					"take a resolution.", rule.Class.ValueString(), rule.Resolution.ValueString(), stream.ValueString()))
		}
		if rule.Class.IsUnknown() || rule.Resolution.IsUnknown() {
			continue
		}
		if seen[rule.key()] {
			diags.AddAttributeError(path.Root("rules"), "Two rules for one class and resolution",
				fmt.Sprintf("Class %q %s has more than one rule; give each class and resolution one rule.",
					rule.Class.ValueString(), describeResolution(rule.Resolution.ValueString())))
		}
		seen[rule.key()] = true
	}
}

// describeResolution names a rule's resolution in a message.
func describeResolution(res string) string {
	if res == "" {
		return "(the stream's data)"
	}
	return fmt.Sprintf("resolution %q", res)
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
// move data on a stream whose object store is off, and warns before data
// moves back to Server disk.
func (r *TieredStoragePolicyResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() {
		return
	}
	requirePlanAvailable(ctx, r.client, "kloudfuse_tiered_storage_policy", req, resp)
	// Nothing to check for a plan that leaves the resource as it is, including
	// one requirePlanAvailable emptied (a re-lock while the type is
	// unavailable): the tiering API may not be there to read.
	if resp.Diagnostics.HasError() || (!req.State.Raw.IsNull() && resp.Plan.Raw.Equal(req.State.Raw)) {
		return
	}
	var plan TieredStoragePolicyResourceModel
	resp.Diagnostics.Append(resp.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() || plan.Stream.IsUnknown() {
		return
	}
	rules, rulesKnown := plan.rules(ctx, &resp.Diagnostics)
	if rulesKnown {
		checkTieringRules(plan.Stream, rules, &resp.Diagnostics)
	}
	if resp.Diagnostics.HasError() {
		return
	}
	live, err := r.client.GetObjectStoreTiering(ctx, plan.Stream.ValueString())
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

	if !rulesKnown || plan.Paused.IsUnknown() || plan.MaxTasks.IsUnknown() {
		return
	}
	in := tieringInput(plan.Stream.ValueString(), plan.MaxTasks.ValueInt64(), plan.Paused.ValueBool(), rules)
	// A plan whose policy is what's stored (only the lock changes, or nothing
	// is saved yet but it matches) changes nothing, and the server accepts it
	// on a stream whose object store is off.
	if sameTiering(live, in) {
		return
	}
	if !live.Enabled && tieringCanMove(in) {
		resp.Diagnostics.AddAttributeError(path.Root("rules"), "Object store is off for this stream",
			fmt.Sprintf("Object store is off for stream %s (global.%s.objectstore.enabled in the Helm chart), so nothing "+
				"would move its data. Turn it on in the chart first, or save a policy that moves nothing: set every "+
				"rule's object_store_after to \"never\", or set paused = true.",
				plan.Stream.ValueString(), client.ObjectStoreStreamKey(plan.Stream.ValueString())))
		return
	}
	// Warned even when the plan pauses the policy: the stored age is gone
	// after this apply, so the plan that unpauses it has nothing to warn about.
	if back := movesBack(live, in); len(back) > 0 {
		when := "are downloaded back"
		if in.Paused {
			when = "are downloaded back once the policy is unpaused (paused = false)"
		}
		resp.Diagnostics.AddAttributeWarning(path.Root("rules"), "Data may move back to Server disk",
			fmt.Sprintf("This plan removes, lengthens or sets to never the rules for %s of stream %s, so its segments in "+
				"the object store that the new rules keep on Server disk %s to the Pinot servers' disks. Check that the "+
				"servers have room for them; the Tiered Storage page shows the disk each server has.",
				strings.Join(back, ", "), plan.Stream.ValueString(), when))
	}
}

// tieringInput is a policy as setObjectStoreTiering's input, without the
// concurrency check. Rules are ordered by class, then resolution, as
// config-mgmt-service returns them.
func tieringInput(stream string, maxTasks int64, paused bool, rules []tieredStorageRuleModel) client.ObjectStoreTieringInput {
	in := client.ObjectStoreTieringInput{Stream: stream, MaxTasks: maxTasks, Paused: paused,
		Rules: make([]client.ObjectStoreTierRule, 0, len(rules))}
	for _, r := range rules {
		rule := client.ObjectStoreTierRule{Class: r.Class.ValueString(), Resolution: r.Resolution.ValueString()}
		if after := r.ObjectStoreAfter.ValueString(); after != tieredStorageNever {
			if age, ok := ageFromPeriod(after); ok {
				rule.ObjectStoreAfter = &age
			}
		}
		in.Rules = append(in.Rules, rule)
	}
	sort.Slice(in.Rules, func(i, j int) bool {
		if in.Rules[i].Class != in.Rules[j].Class {
			return in.Rules[i].Class < in.Rules[j].Class
		}
		return in.Rules[i].Resolution < in.Rules[j].Resolution
	})
	return in
}

// sameAge reports whether two objectStoreAfter ages are the same: both
// never, or the same length.
func sameAge(a, b *client.ObjectStoreAge) bool {
	if a == nil || b == nil {
		return a == b
	}
	la, okA := ageLength(*a)
	lb, okB := ageLength(*b)
	if !okA || !okB {
		return *a == *b
	}
	return la == lb
}

// sameTiering reports whether the stored tiering holds every value of in,
// ages compared by length, as config-mgmt-service compares them.
func sameTiering(t *client.ObjectStoreTiering, in client.ObjectStoreTieringInput) bool {
	if t.Stream != in.Stream || t.MaxTasks != in.MaxTasks || t.Paused != in.Paused || len(t.Rules) != len(in.Rules) {
		return false
	}
	stored := map[[2]string]*client.ObjectStoreAge{}
	for _, r := range t.Rules {
		stored[[2]string{r.Class, r.Resolution}] = r.ObjectStoreAfter
	}
	for _, r := range in.Rules {
		s, ok := stored[[2]string{r.Class, r.Resolution}]
		if !ok || !sameAge(s, r.ObjectStoreAfter) {
			return false
		}
	}
	return true
}

// tieringCanMove reports whether a tiering can start moves: not paused, and
// some rule has an age.
func tieringCanMove(in client.ObjectStoreTieringInput) bool {
	if in.Paused {
		return false
	}
	for _, r := range in.Rules {
		if r.ObjectStoreAfter != nil {
			return true
		}
	}
	return false
}

// movesBack names the stored rules with an age that in removes, sets to
// never or lengthens: their data in the object store may move back. (A
// removed metrics resolution rule falls back to the class's rollup or
// stream rule, which may keep the data where it is: hence "may".)
func movesBack(t *client.ObjectStoreTiering, in client.ObjectStoreTieringInput) []string {
	planned := map[[2]string]*client.ObjectStoreAge{}
	for _, r := range in.Rules {
		planned[[2]string{r.Class, r.Resolution}] = r.ObjectStoreAfter
	}
	var out []string
	for _, r := range t.Rules {
		if r.ObjectStoreAfter == nil {
			continue
		}
		was, okWas := ageLength(*r.ObjectStoreAfter)
		p := planned[[2]string{r.Class, r.Resolution}]
		if p == nil {
			out = append(out, fmt.Sprintf("class %s %s", r.Class, describeResolution(r.Resolution)))
			continue
		}
		if now, ok := ageLength(*p); okWas && ok && now > was {
			out = append(out, fmt.Sprintf("class %s %s", r.Class, describeResolution(r.Resolution)))
		}
	}
	return out
}

// set fills the model from a stored tiering. A rule keeps the spelling of
// object_store_after it has in prior (the plan, or the last state) when the
// stored age is the same length.
func (m *TieredStoragePolicyResourceModel) set(ctx context.Context, t *client.ObjectStoreTiering, prior []tieredStorageRuleModel) diag.Diagnostics {
	m.ID = types.StringValue(t.Stream)
	m.Stream = types.StringValue(t.Stream)
	m.MaxTasks = types.Int64Value(t.MaxTasks)
	m.Paused = types.BoolValue(t.Paused)
	m.Enabled = types.BoolValue(t.Enabled)
	spelled := map[[2]string]string{}
	for _, p := range prior {
		spelled[p.key()] = p.ObjectStoreAfter.ValueString()
	}
	rules := make([]tieredStorageRuleModel, 0, len(t.Rules))
	for _, r := range t.Rules {
		rule := tieredStorageRuleModel{Class: types.StringValue(r.Class), Resolution: types.StringNull(),
			ObjectStoreAfter: types.StringValue(afterFromAge(r.ObjectStoreAfter))}
		if r.Resolution != "" {
			rule.Resolution = types.StringValue(r.Resolution)
		}
		if p, ok := spelled[rule.key()]; ok && sameAfter(p, rule.ObjectStoreAfter.ValueString()) {
			rule.ObjectStoreAfter = types.StringValue(p)
		}
		rules = append(rules, rule)
	}
	var diags diag.Diagnostics
	m.Rules, diags = types.SetValueFrom(ctx, tieredStorageRuleType, rules)
	return diags
}

// tieredStorageRulesKeepStoredSpelling plans a rule's stored spelling of
// object_store_after when the configured one is the same length, so a
// policy imported (or saved on the page) as 7d under a configuration that
// says 168h plans no change.
type tieredStorageRulesKeepStoredSpelling struct{}

func (tieredStorageRulesKeepStoredSpelling) Description(context.Context) string {
	return "Keeps the stored spelling of an object_store_after of the same length."
}

func (m tieredStorageRulesKeepStoredSpelling) MarkdownDescription(ctx context.Context) string {
	return m.Description(ctx)
}

func (tieredStorageRulesKeepStoredSpelling) PlanModifySet(ctx context.Context, req planmodifier.SetRequest, resp *planmodifier.SetResponse) {
	if req.StateValue.IsNull() || req.StateValue.IsUnknown() || req.PlanValue.IsNull() || req.PlanValue.IsUnknown() {
		return
	}
	var plan, state []tieredStorageRuleModel
	resp.Diagnostics.Append(req.PlanValue.ElementsAs(ctx, &plan, false)...)
	resp.Diagnostics.Append(req.StateValue.ElementsAs(ctx, &state, false)...)
	if resp.Diagnostics.HasError() {
		return
	}
	stored := map[[2]string]string{}
	for _, s := range state {
		stored[s.key()] = s.ObjectStoreAfter.ValueString()
	}
	changed := false
	for i, p := range plan {
		if !p.known() {
			return
		}
		s, ok := stored[p.key()]
		if ok && s != p.ObjectStoreAfter.ValueString() && sameAfter(s, p.ObjectStoreAfter.ValueString()) {
			plan[i].ObjectStoreAfter = types.StringValue(s)
			changed = true
		}
	}
	if !changed {
		return
	}
	v, diags := types.SetValueFrom(ctx, tieredStorageRuleType, plan)
	resp.Diagnostics.Append(diags...)
	if !diags.HasError() {
		resp.PlanValue = v
	}
}

// saveUpdatedAt keeps the stored tiering's updatedAt for the next update's
// concurrency check.
func saveUpdatedAt(ctx context.Context, priv privateSetter, t *client.ObjectStoreTiering, diags *diag.Diagnostics) {
	v := ""
	if t.UpdatedAt != nil {
		v = *t.UpdatedAt
	}
	b, _ := json.Marshal(v)
	diags.Append(priv.SetKey(ctx, tieredStorageUpdatedAtKey, b)...)
}

// planInput reads a plan's rules and returns it as setObjectStoreTiering's
// input, with the rules for set's spelling.
func planInput(ctx context.Context, plan *TieredStoragePolicyResourceModel, diags *diag.Diagnostics) (client.ObjectStoreTieringInput, []tieredStorageRuleModel) {
	rules, _ := plan.rules(ctx, diags)
	return tieringInput(plan.Stream.ValueString(), plan.MaxTasks.ValueInt64(), plan.Paused.ValueBool(), rules), rules
}

func (r *TieredStoragePolicyResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan TieredStoragePolicyResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	in, rules := planInput(ctx, &plan, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	stream := plan.Stream.ValueString()
	key := client.ObjectStoreStreamKey(stream)
	if refuseIfLocked(ctx, r.client, client.ManagedTypeObjectStorePolicy, key,
		fmt.Sprintf("Tiered Storage policy of stream %s", stream), stream, &resp.Diagnostics) {
		return
	}
	expectNew := true
	in.ExpectNew = &expectNew
	saved, err := r.client.SetObjectStoreTiering(ctx, in)
	if err != nil && client.IsGraphQLConflict(err) {
		// The stream already has a saved policy: take it over only when it is
		// already what the configuration says (as after a create whose
		// response was lost); otherwise it's someone else's and is imported.
		live, readErr := r.client.GetObjectStoreTiering(ctx, stream)
		if readErr != nil {
			resp.Diagnostics.AddError("Failed to read the Tiered Storage policy", readErr.Error())
			return
		}
		if live == nil || !sameTiering(live, in) {
			resp.Diagnostics.AddError("Stream already has a Tiered Storage policy",
				fmt.Sprintf("Stream %s already has a saved Tiered Storage policy%s that differs from this configuration "+
					"(saved on the Tiered Storage page, by another configuration, or carried over from the stream's "+
					"earlier policy on upgrade). Creating this resource would overwrite it. To manage it with Terraform, "+
					"import it, then change it in the configuration: terraform import <address> %s",
					stream, savedBy(live), stream))
			return
		}
		saved, err = live, nil
	}
	if err != nil {
		resp.Diagnostics.AddError("Failed to save the Tiered Storage policy", tieredStorageWriteError(err))
		return
	}
	resp.Diagnostics.Append(plan.set(ctx, saved, rules)...)
	saveUpdatedAt(ctx, resp.Private, saved, &resp.Diagnostics)
	plan.Managed = lockAfterCreate(ctx, r.client, client.ManagedTypeObjectStorePolicy, key, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

// savedBy is " (saved by X at T)" for a stored tiering, "" otherwise.
func savedBy(t *client.ObjectStoreTiering) string {
	if t == nil || t.UpdatedAt == nil {
		return ""
	}
	by := "someone"
	if t.UpdatedBy != nil && *t.UpdatedBy != "" {
		by = *t.UpdatedBy
	}
	return fmt.Sprintf(" (saved by %s at %s)", by, *t.UpdatedAt)
}

func (r *TieredStoragePolicyResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state TieredStoragePolicyResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	live, err := r.client.GetObjectStoreTiering(ctx, state.Stream.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Failed to read the Tiered Storage policy", err.Error())
		return
	}
	if live == nil {
		resp.State.RemoveResource(ctx)
		return
	}
	prior, _ := state.rules(ctx, &resp.Diagnostics) // none after an import
	resp.Diagnostics.Append(state.set(ctx, live, prior)...)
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
	in, rules := planInput(ctx, &plan, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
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
	saved, err := r.client.SetObjectStoreTiering(ctx, in)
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
	resp.Diagnostics.Append(plan.set(ctx, saved, rules)...)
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
