package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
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
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

var (
	_ resource.Resource                   = &RetentionPolicyResource{}
	_ resource.ResourceWithConfigure      = &RetentionPolicyResource{}
	_ resource.ResourceWithImportState    = &RetentionPolicyResource{}
	_ resource.ResourceWithModifyPlan     = &RetentionPolicyResource{}
	_ resource.ResourceWithValidateConfig = &RetentionPolicyResource{}
)

// retentionUpdatedAtKey is the private state key of the stored rows'
// updatedAt ("class/resolution" -> updatedAt), each sent back as the row's
// expectedUpdatedAt.
const retentionUpdatedAtKey = "updated_at"

// NewRetentionPolicyResource returns the kloudfuse_retention_policy resource.
func NewRetentionPolicyResource() resource.Resource { return &RetentionPolicyResource{} }

// RetentionPolicyResource manages the retention values of one stream's
// retention classes, per resolution for metrics rollups, in
// config-mgmt-service (setRetentionPolicies).
type RetentionPolicyResource struct {
	client *client.Client
}

// RetentionPolicyResourceModel is the resource's state.
type RetentionPolicyResourceModel struct {
	ID      types.String `tfsdk:"id"`
	Stream  types.String `tfsdk:"stream"`
	Rules   types.Set    `tfsdk:"rules"`
	Confirm types.Bool   `tfsdk:"confirm"`
	Managed types.Bool   `tfsdk:"managed"`
}

// retentionRuleModel is one element of rules.
type retentionRuleModel struct {
	Class      types.String `tfsdk:"class"`
	Resolution types.String `tfsdk:"resolution"`
	Value      types.Int64  `tfsdk:"value"`
	Unit       types.String `tfsdk:"unit"`
}

var retentionRuleType = types.ObjectType{AttrTypes: map[string]attr.Type{
	"class": types.StringType, "resolution": types.StringType, "value": types.Int64Type, "unit": types.StringType,
}}

func (r retentionRuleModel) known() bool {
	return !r.Class.IsUnknown() && !r.Resolution.IsUnknown() && !r.Value.IsUnknown() && !r.Unit.IsUnknown()
}

// key is the rule's (class, resolution), at most one rule each.
func (r retentionRuleModel) key() [2]string {
	return [2]string{r.Class.ValueString(), r.Resolution.ValueString()}
}

// describeRetentionRow names a row in a message: class, and resolution when set.
func describeRetentionRow(class, resolution string) string {
	return fmt.Sprintf("class %s %s", class, describeResolution(resolution))
}

// retentionRowKey is a stored row's key, as retentionRuleModel.key.
func retentionRowKey(p client.RetentionPolicy) [2]string { return [2]string{p.Class, p.Resolution} }

func (r *RetentionPolicyResource) Metadata(ctx context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_retention_policy"
}

func (r *RetentionPolicyResource) Schema(ctx context.Context, req resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "A stream's retention: how long each retention class's data, per rollup resolution for " +
			"`METRICS`, is kept before the Pinot controller deletes it. The classes come from the Helm chart's " +
			"`global.retentionPolicy`: this resource sets their values, and can't add or remove a class. Declare one " +
			"resource per stream you manage; changing `stream` replaces it. It manages the classes listed in `rules`; " +
			"the stream's other classes keep their values. While Terraform manages a stream's retention it's locked: " +
			"the Retention page can't change any of the stream's classes. Destroying the resource, or removing a rule " +
			"from `rules`, stops managing the values and leaves them as they are (Kloudfuse has no way to put a " +
			"class back to the chart's value); destroying also removes the lock.\n\n" +
			"Pinot's deletion guards apply a retention below the retention floor (1 day by default), or one that " +
			"would delete a large part of a table in one run, only once it's confirmed, as the Retention page asks " +
			"after its delete preview. An apply that needs a confirmation fails and says why; set `confirm = true` " +
			"to save the change confirmed.",
		Attributes: map[string]schema.Attribute{
			"managed": managedAttribute(),
			"id": schema.StringAttribute{
				MarkdownDescription: "The stream, and the import ID.",
				Computed:            true,
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"stream": schema.StringAttribute{
				MarkdownDescription: "The stream: `LOGS`, `LOGS_VIEWS`, `METRICS`, `TRACES`, `EVENTS`, `RUM`, `AGENT` (agent spans) " +
					"or `AGENT_EVALUATIONS` (agent evaluations). Changing it replaces the resource.",
				Required:      true,
				Validators:    []validator.String{stringvalidator.OneOf(client.ObjectStoreStreams...)},
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"rules": schema.SetNestedAttribute{
				MarkdownDescription: "The retention of the classes this resource manages, at most one rule per `class` and " +
					"`resolution`. Each names a class (and resolution) the chart defines and that isn't retired. A class " +
					"not listed keeps its value; removing a rule leaves its value as it is.",
				Required: true,
				NestedObject: schema.NestedAttributeObject{Attributes: map[string]schema.Attribute{
					"class": schema.StringAttribute{
						MarkdownDescription: "The retention class: `" + client.ObjectStoreDefaultClass + "` for the stream's " +
							"default class, which segments with no class follow, or a class name from the chart's " +
							"`global.retentionPolicy`.",
						Required:   true,
						Validators: []validator.String{stringvalidator.LengthAtLeast(1)},
					},
					"resolution": schema.StringAttribute{
						MarkdownDescription: "`METRICS` only: `rollup` for every rollup resolution without a rule of its " +
							"own, or a rollup resolution in seconds (`\"1800\"`), as the chart defines them. Unset: the " +
							"stream's data.",
						Optional: true,
						Validators: []validator.String{stringvalidator.RegexMatches(tierResolutionPattern,
							"must be rollup or a resolution in seconds such as 1800; leave it unset for the stream's data")},
					},
					"value": schema.Int64Attribute{
						MarkdownDescription: "How many `unit`s the data is kept, from ingest time. At least 1.",
						Required:            true,
						Validators:          []validator.Int64{int64validator.Between(1, math.MaxInt32)},
					},
					"unit": schema.StringAttribute{
						MarkdownDescription: "`SECONDS`, `MINUTES`, `HOURS`, `DAYS`, `WEEKS`, `MONTHS` or `YEARS` " +
							"(a week is 7 days, a month 30, a year 365). `7 DAYS` and `1 WEEKS` are different values: " +
							"changing one to the other is a change. The retention must be longer than the class's " +
							"`object_store_after` in `kloudfuse_tiered_storage_policy`.",
						Required:   true,
						Validators: []validator.String{stringvalidator.OneOf(client.RetentionUnits...)},
					},
				}},
			},
			"confirm": schema.BoolAttribute{
				MarkdownDescription: "Saves this apply's changes as confirmed, as the Retention page's confirmation after " +
					"its delete preview does: Pinot then applies a retention below the retention floor, or one that " +
					"deletes a large part of a table. Set it only after the apply without it failed asking for a " +
					"confirmation (the error shows what the change would delete), and set it back to `false` once " +
					"applied, so a later change is checked again. It changes nothing on its own. Defaults to `false`.",
				Optional: true,
				Computed: true,
				Default:  booldefault.StaticBool(false),
			},
		},
	}
}

// rules decodes the model's rules; ok is false while the set or any value in
// it is unknown.
func (m *RetentionPolicyResourceModel) rules(ctx context.Context, diags *diag.Diagnostics) (out []retentionRuleModel, ok bool) {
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

func (r *RetentionPolicyResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var data RetentionPolicyResourceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &data)...)
	if resp.Diagnostics.HasError() || data.Rules.IsUnknown() || data.Rules.IsNull() {
		return
	}
	var rules []retentionRuleModel
	resp.Diagnostics.Append(data.Rules.ElementsAs(ctx, &rules, false)...)
	checkRetentionRules(data.Stream, rules, &resp.Diagnostics)
}

// checkRetentionRules refuses a resolution on a stream other than METRICS and
// two rules for one (class, resolution), skipping values still unknown, as
// checkTieringRules does: ModifyPlan checks again once they're known.
func checkRetentionRules(stream types.String, rules []retentionRuleModel, diags *diag.Diagnostics) {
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

func (r *RetentionPolicyResource) Configure(ctx context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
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

// ModifyPlan checks each rule against the stream's stored rows: a class (or
// resolution) the chart doesn't define, or a retired one, can't be set. A
// create warns which values it changes, and confirm warns what it confirms.
func (r *RetentionPolicyResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() {
		return
	}
	requirePlanAvailable(ctx, r.client, "kloudfuse_retention_policy", req, resp)
	if resp.Diagnostics.HasError() || (!req.State.Raw.IsNull() && resp.Plan.Raw.Equal(req.State.Raw)) {
		return
	}
	var plan RetentionPolicyResourceModel
	resp.Diagnostics.Append(resp.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() || plan.Stream.IsUnknown() {
		return
	}
	rules, rulesKnown := plan.rules(ctx, &resp.Diagnostics)
	if rulesKnown {
		checkRetentionRules(plan.Stream, rules, &resp.Diagnostics)
	}
	if resp.Diagnostics.HasError() || !rulesKnown {
		return
	}
	stream := plan.Stream.ValueString()
	live, err := r.client.GetRetentionPolicies(ctx, stream)
	if err != nil {
		resp.Diagnostics.AddError("Failed to read the retention policies", err.Error())
		return
	}
	rows := map[[2]string]client.RetentionPolicy{}
	for _, p := range live {
		rows[retentionRowKey(p)] = p
	}
	var changes, retiredKept []string
	for _, rule := range rules {
		row, ok := rows[rule.key()]
		if !ok {
			resp.Diagnostics.AddAttributeError(path.Root("rules"), "Unknown retention class",
				fmt.Sprintf("Stream %s has no retention %s. The classes come from the Helm chart's "+
					"global.retentionPolicy, and this resource only sets their values. The stream's classes: %s.",
					stream, describeRetentionRow(rule.Class.ValueString(), rule.Resolution.ValueString()), editableRows(live)))
			continue
		}
		if row.Value == rule.Value.ValueInt64() && row.Unit == rule.Unit.ValueString() {
			if row.Retired {
				retiredKept = append(retiredKept, describeRetentionRow(row.Class, row.Resolution))
			}
			continue
		}
		if row.Retired {
			resp.Diagnostics.AddAttributeError(path.Root("rules"), "Retired retention class",
				fmt.Sprintf("Stream %s's retention %s is retired: the Helm chart no longer defines it, so it can't be "+
					"changed (Pinot still applies %d %s to the segments stamped with it). Remove its rule.",
					stream, describeRetentionRow(row.Class, row.Resolution), row.Value, row.Unit))
			continue
		}
		changes = append(changes, fmt.Sprintf("%s: %d %s -> %d %s", describeRetentionRow(row.Class, row.Resolution),
			row.Value, row.Unit, rule.Value.ValueInt64(), rule.Unit.ValueString()))
	}
	if resp.Diagnostics.HasError() {
		return
	}
	if len(retiredKept) > 0 {
		resp.Diagnostics.AddAttributeWarning(path.Root("rules"), "Retired retention class",
			fmt.Sprintf("Stream %s's retention %s is retired: the Helm chart no longer defines it, and it can't be "+
				"changed. Remove its rule from the configuration.", stream, strings.Join(retiredKept, ", ")))
	}
	if len(changes) == 0 {
		return
	}
	if req.State.Raw.IsNull() {
		resp.Diagnostics.AddAttributeWarning(path.Root("rules"), "Creating this resource changes retention",
			fmt.Sprintf("Stream %s's stored retention differs from the configuration, so this apply changes it: %s. "+
				"A shorter retention deletes the older data for good.", stream, strings.Join(changes, "; ")))
	}
	if plan.Confirm.ValueBool() {
		resp.Diagnostics.AddAttributeWarning(path.Root("confirm"), "Retention changes saved as confirmed",
			fmt.Sprintf("confirm = true saves stream %s's changes (%s) as confirmed: Pinot applies them even below the "+
				"retention floor or when they delete a large part of a table. Set confirm back to false after this "+
				"apply.", stream, strings.Join(changes, "; ")))
	}
}

// editableRows lists a stream's rows that can be set, for a message.
func editableRows(live []client.RetentionPolicy) string {
	var out []string
	for _, p := range live {
		if !p.Retired {
			out = append(out, describeRetentionRow(p.Class, p.Resolution))
		}
	}
	if len(out) == 0 {
		return "none (config-mgmt-service hasn't loaded the chart's classes)"
	}
	return strings.Join(out, ", ")
}

// set fills the model from the stream's stored rows: the rules keep the rows
// prior names (the plan, or the last state), each with its stored value; a
// row no longer stored is dropped. prior nil (after an import) takes every
// row that isn't retired.
func (m *RetentionPolicyResourceModel) set(ctx context.Context, stream string, live []client.RetentionPolicy, prior []retentionRuleModel, imported bool) diag.Diagnostics {
	m.ID = types.StringValue(stream)
	m.Stream = types.StringValue(stream)
	if m.Confirm.IsNull() || m.Confirm.IsUnknown() {
		m.Confirm = types.BoolValue(false)
	}
	wanted := map[[2]string]bool{}
	for _, p := range prior {
		wanted[p.key()] = true
	}
	rules := make([]retentionRuleModel, 0, len(live))
	for _, p := range live {
		if imported && p.Retired || !imported && !wanted[retentionRowKey(p)] {
			continue
		}
		rule := retentionRuleModel{Class: types.StringValue(p.Class), Resolution: types.StringNull(),
			Value: types.Int64Value(p.Value), Unit: types.StringValue(p.Unit)}
		if p.Resolution != "" {
			rule.Resolution = types.StringValue(p.Resolution)
		}
		rules = append(rules, rule)
	}
	var diags diag.Diagnostics
	m.Rules, diags = types.SetValueFrom(ctx, retentionRuleType, rules)
	return diags
}

// retentionUpdatedAts is the private state's rows' updatedAt.
type retentionUpdatedAts map[string]string

func retentionPrivateKey(class, resolution string) string { return class + "/" + resolution }

func loadRetentionUpdatedAts(ctx context.Context, priv privateGetter, diags *diag.Diagnostics) retentionUpdatedAts {
	out := retentionUpdatedAts{}
	raw, d := priv.GetKey(ctx, retentionUpdatedAtKey)
	diags.Append(d...)
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &out)
	}
	return out
}

func (u retentionUpdatedAts) save(ctx context.Context, priv privateSetter, diags *diag.Diagnostics) {
	b, _ := json.Marshal(u)
	diags.Append(priv.SetKey(ctx, retentionUpdatedAtKey, b)...)
}

// retentionChanges are the plan's rules whose value differs from base's (the
// stored rows, or the last state), as setRetentionPolicies' input, each with
// the updatedAt last read, when there is one; ordered by class, then
// resolution. A rule base doesn't hold is sent: config-mgmt-service writes
// nothing for a value it already has.
func retentionChanges(stream string, plan []retentionRuleModel, base map[[2]string][2]string, updatedAt retentionUpdatedAts) []client.RetentionPolicyUpdate {
	var out []client.RetentionPolicyUpdate
	for _, r := range plan {
		value, unit := fmt.Sprint(r.Value.ValueInt64()), r.Unit.ValueString()
		if b, ok := base[r.key()]; ok && b == [2]string{value, unit} {
			continue
		}
		u := client.RetentionPolicyUpdate{Stream: stream, Class: r.Class.ValueString(), Resolution: r.Resolution.ValueString(),
			Value: r.Value.ValueInt64(), Unit: unit}
		if at, ok := updatedAt[retentionPrivateKey(u.Class, u.Resolution)]; ok && at != "" {
			u.ExpectedUpdatedAt = &at
		}
		out = append(out, u)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Class != out[j].Class {
			return out[i].Class < out[j].Class
		}
		return out[i].Resolution < out[j].Resolution
	})
	return out
}

// storedValues indexes rows' values by key.
func storedValues(live []client.RetentionPolicy) map[[2]string][2]string {
	out := map[[2]string][2]string{}
	for _, p := range live {
		out[retentionRowKey(p)] = [2]string{fmt.Sprint(p.Value), p.Unit}
	}
	return out
}

// ruleValues indexes rules' values by key.
func ruleValues(rules []retentionRuleModel) map[[2]string][2]string {
	out := map[[2]string][2]string{}
	for _, r := range rules {
		out[r.key()] = [2]string{fmt.Sprint(r.Value.ValueInt64()), r.Unit.ValueString()}
	}
	return out
}

// write saves the changes (none: nothing is sent) and records the saved
// rows' updatedAt. It reports false after adding the error.
func (r *RetentionPolicyResource) write(ctx context.Context, stream string, changes []client.RetentionPolicyUpdate, confirm bool,
	updatedAt retentionUpdatedAts, diags *diag.Diagnostics) bool {
	if len(changes) == 0 {
		return true
	}
	saved, err := r.client.SetRetentionPolicies(ctx, changes, confirm)
	if err != nil {
		r.writeError(ctx, stream, changes, err, diags)
		return false
	}
	for _, p := range saved {
		updatedAt[retentionPrivateKey(p.Class, p.Resolution)] = p.UpdatedAt
	}
	return true
}

// writeError explains a failed setRetentionPolicies.
func (r *RetentionPolicyResource) writeError(ctx context.Context, stream string, changes []client.RetentionPolicyUpdate, err error, diags *diag.Diagnostics) {
	var gerr *client.ConfigGraphQLError
	code := ""
	if errors.As(err, &gerr) {
		code = gerr.Code
	}
	switch {
	case code == client.RetentionCodeConfirmationNeeded:
		diags.AddAttributeError(path.Root("confirm"), "Retention change needs a confirmation",
			fmt.Sprintf("Kloudfuse didn't save stream %s's retention: %s.%s\n\nPinot applies a retention below the "+
				"retention floor, or one that deletes a large part of a table in one run, only once it's confirmed. If "+
				"the change is what you want, set confirm = true and apply again, then set it back to false.",
				stream, strings.TrimSuffix(err.Error(), "."), r.previewSummary(ctx, changes)))
	case code == client.RetentionCodePreviewUnavailable:
		diags.AddError("Couldn't check whether the retention change needs a confirmation",
			fmt.Sprintf("Kloudfuse didn't save stream %s's retention, because the Pinot controller couldn't say what "+
				"it would delete: %s. Apply again later; or, after checking the delete preview on the Retention page, "+
				"set confirm = true to save it confirmed without the check.", stream, err))
	case client.IsGraphQLConflict(err):
		diags.AddError("Retention policy changed since the plan",
			fmt.Sprintf("Stream %s's retention was saved by someone else after Terraform last read it, so this apply "+
				"didn't overwrite it. Run terraform plan to see the change, then apply again: %s", stream, err))
	default:
		diags.AddError("Failed to save the retention policy", tieredStorageWriteError(err))
	}
}

// previewSummary is the delete preview of the changes, in a sentence, or ""
// when it can't be read (the error already says what needs confirming).
func (r *RetentionPolicyResource) previewSummary(ctx context.Context, changes []client.RetentionPolicyUpdate) string {
	rules := make([]client.RetentionRule, len(changes))
	for i, c := range changes {
		rules[i] = client.RetentionRule{Stream: c.Stream, Class: c.Class, Resolution: c.Resolution, Value: c.Value, Unit: c.Unit}
	}
	p, err := r.client.RetentionPreview(ctx, rules)
	if err != nil {
		return ""
	}
	s := fmt.Sprintf("\n\nThe delete preview: the change deletes %d segments (%s) the current retention keeps",
		p.Added.Segments, formatBytes(p.Added.Bytes))
	if p.Spared.Segments > 0 {
		s += fmt.Sprintf(", and keeps %d (%s) it deletes", p.Spared.Segments, formatBytes(p.Spared.Bytes))
	}
	if p.Runs > 1 {
		s += fmt.Sprintf("; Pinot deletes them over %d runs (%d segments after the first)", p.Runs, p.DeferredSegments)
	}
	return s + "."
}

// formatBytes is n bytes in binary units, e.g. 1.5 GiB.
func formatBytes(n float64) string {
	units := []string{"B", "KiB", "MiB", "GiB", "TiB", "PiB"}
	i := 0
	for n >= 1024 && i < len(units)-1 {
		n /= 1024
		i++
	}
	if i == 0 {
		return fmt.Sprintf("%.0f B", n)
	}
	return fmt.Sprintf("%.1f %s", n, units[i])
}

func (r *RetentionPolicyResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan RetentionPolicyResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	rules, _ := plan.rules(ctx, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	stream := plan.Stream.ValueString()
	key := client.ObjectStoreStreamKey(stream)
	if refuseIfLocked(ctx, r.client, client.ManagedTypeRetentionPolicy, key,
		fmt.Sprintf("retention of stream %s", stream), stream, &resp.Diagnostics) {
		return
	}
	// The classes exist already, with the chart's values or ones saved on the
	// Retention page: the create sets the ones that differ, each bound to the
	// version read here.
	live, err := r.client.GetRetentionPolicies(ctx, stream)
	if err != nil {
		resp.Diagnostics.AddError("Failed to read the retention policies", err.Error())
		return
	}
	updatedAt := retentionUpdatedAts{}
	for _, p := range live {
		updatedAt[retentionPrivateKey(p.Class, p.Resolution)] = p.UpdatedAt
	}
	changes := retentionChanges(stream, rules, storedValues(live), updatedAt)
	if !r.write(ctx, stream, changes, plan.Confirm.ValueBool(), updatedAt, &resp.Diagnostics) {
		return
	}
	updatedAt.save(ctx, resp.Private, &resp.Diagnostics)
	plan.ID = types.StringValue(stream)
	plan.Managed = lockAfterCreate(ctx, r.client, client.ManagedTypeRetentionPolicy, key, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *RetentionPolicyResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state RetentionPolicyResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	stream := state.Stream.ValueString()
	live, err := r.client.GetRetentionPolicies(ctx, stream)
	if err != nil {
		resp.Diagnostics.AddError("Failed to read the retention policies", err.Error())
		return
	}
	imported := state.Rules.IsNull()
	prior, _ := state.rules(ctx, &resp.Diagnostics)
	resp.Diagnostics.Append(state.set(ctx, stream, live, prior, imported)...)
	updatedAt := retentionUpdatedAts{}
	for _, p := range live {
		updatedAt[retentionPrivateKey(p.Class, p.Resolution)] = p.UpdatedAt
	}
	updatedAt.save(ctx, resp.Private, &resp.Diagnostics)
	state.Managed = readLocked(ctx, r.client, client.ManagedTypeRetentionPolicy, client.ObjectStoreStreamKey(stream), &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *RetentionPolicyResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state RetentionPolicyResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	rules, _ := plan.rules(ctx, &resp.Diagnostics)
	prior, _ := state.rules(ctx, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	stream := plan.Stream.ValueString()
	// Only what changed since the last read, each bound to the version read
	// then: a save by someone else in between (the page, while the lock was
	// detached) fails with CONFLICT instead of being overwritten unseen.
	updatedAt := loadRetentionUpdatedAts(ctx, req.Private, &resp.Diagnostics)
	changes := retentionChanges(stream, rules, ruleValues(prior), updatedAt)
	if !r.write(ctx, stream, changes, plan.Confirm.ValueBool(), updatedAt, &resp.Diagnostics) {
		return
	}
	updatedAt.save(ctx, resp.Private, &resp.Diagnostics)
	plan.Managed = lockObject(ctx, r.client, client.ManagedTypeRetentionPolicy, client.ObjectStoreStreamKey(stream), &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

// Delete stops managing the stream's retention: it removes the lock and
// leaves every value as it is. config-mgmt-service can't put a class back to
// the chart's value (the chart's values are only loaded for a class it
// doesn't have yet), and a reset would delete data.
func (r *RetentionPolicyResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state RetentionPolicyResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	key := client.ObjectStoreStreamKey(state.Stream.ValueString())
	if err := r.client.DetachManagedObject(ctx, client.ManagedTypeRetentionPolicy, key); err != nil {
		resp.Diagnostics.AddError("Failed to remove the retention policy's Managed by Terraform marker",
			fmt.Sprintf("Stream %s's marker in user-mgmt-service couldn't be removed, so the Retention page still "+
				"can't change its retention. Run destroy again to retry: %s", state.Stream.ValueString(),
				markerErrorDetail(client.ManagedTypeRetentionPolicy, err)))
	}
}

// ImportState takes the stream, in any case. The import reads every class of
// the stream that isn't retired.
func (r *RetentionPolicyResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	stream := strings.ToUpper(strings.TrimSpace(req.ID))
	valid := false
	for _, s := range client.ObjectStoreStreams {
		valid = valid || s == stream
	}
	if !valid {
		resp.Diagnostics.AddError("Invalid import ID",
			fmt.Sprintf("Import a stream's retention by the stream, one of %s; got %q.", strings.Join(client.ObjectStoreStreams, ", "), req.ID))
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), stream)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("stream"), stream)...)
}
