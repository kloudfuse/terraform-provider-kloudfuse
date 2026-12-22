package provider

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework-validators/setvalidator"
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
	_ resource.Resource                   = &PolicyResource{}
	_ resource.ResourceWithModifyPlan     = &PolicyResource{}
	_ resource.ResourceWithConfigure      = &PolicyResource{}
	_ resource.ResourceWithImportState    = &PolicyResource{}
	_ resource.ResourceWithValidateConfig = &PolicyResource{}
)

// NewPolicyResource returns the kloudfuse_policy resource.
func NewPolicyResource() resource.Resource {
	return &PolicyResource{}
}

// PolicyResource manages an RBAC policy.
type PolicyResource struct {
	client *client.Client
}

// PolicyResourceModel is the resource's state.
type PolicyResourceModel struct {
	ID      types.String `tfsdk:"id"`
	Name    types.String `tfsdk:"name"`
	Type    types.String `tfsdk:"type"`
	Streams types.Set    `tfsdk:"streams"`
	Filters types.List   `tfsdk:"filters"`
	Managed types.Bool   `tfsdk:"managed"`
}

// PolicyFilterModel is one data filter.
type PolicyFilterModel struct {
	Key   types.String `tfsdk:"key"`
	Op    types.String `tfsdk:"op"`
	Value types.String `tfsdk:"value"`
}

var policyFilterAttrTypes = map[string]attr.Type{
	"key":   types.StringType,
	"op":    types.StringType,
	"value": types.StringType,
}

var policyFilterOps = []string{"=", "!=", "=~", "!~"}

// streamNameRE limits stream names to literal identifiers. Streams are
// joined into one "=~ a|b" regex, so a name like "logs.*" would otherwise
// match every stream.
var streamNameRE = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

func (r *PolicyResource) Metadata(ctx context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_policy"
}

func (r *PolicyResource) Schema(ctx context.Context, req resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "An RBAC policy: which data streams it covers and, for `custom` policies, " +
			"which label filters restrict the data. Assign policies to teams, users and service accounts.",
		Attributes: map[string]schema.Attribute{
			"managed": managedAttribute(),
			"id": schema.StringAttribute{
				MarkdownDescription: "Same as `name`.",
				Computed:            true,
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"name": schema.StringAttribute{
				MarkdownDescription: "Unique policy name, without `/` or surrounding whitespace, and not `new`, `.` or `..`. Policies can't be renamed: changing it replaces the policy " +
					"and drops its assignments, which Terraform re-adds where they are managed.",
				Required:      true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
				Validators: []validator.String{
					stringvalidator.LengthBetween(1, 255),
					// UMS routes on the decoded path, so a name containing "/"
					// can be created but never read, updated or deleted.
					stringvalidator.RegexMatches(regexp.MustCompile(`^[^/]+$`), `must not contain "/"`),
					// As the Kloudfuse UI's policy form: it trims names, and
					// /admin/policies/new is its create page, so a policy
					// called "new" could never be opened there.
					trimmedName{},
					stringvalidator.NoneOf("new"),
					// Path segments a proxy can normalize away.
					notDotSegment(),
				},
			},
			"type": schema.StringAttribute{
				MarkdownDescription: "`custom` (data limited by `filters`), `all` (all data in `streams`) or " +
					"`none` (no data). Defaults to `custom`.",
				Optional:   true,
				Computed:   true,
				Default:    stringdefault.StaticString(client.PolicyTypeCustom),
				Validators: []validator.String{stringvalidator.OneOf(client.PolicyTypeCustom, client.PolicyTypeAll, client.PolicyTypeNone)},
			},
			"streams": schema.SetAttribute{
				MarkdownDescription: "Data streams the policy applies to, such as `logs`, `metrics`, `apm`, `events`, `rum`. " +
					"Not checked against a fixed list, since installs can have more, but names may only contain " +
					"letters, digits, `_` and `-`.",
				ElementType: types.StringType,
				Required:    true,
				Validators: []validator.Set{
					setvalidator.SizeAtLeast(1),
					setvalidator.ValueStringsAre(
						stringvalidator.RegexMatches(streamNameRE,
							"must contain only letters, digits, \"_\" and \"-\" (streams are matched as a regex "+
								"alternation, so other characters could widen the policy)"),
					),
				},
			},
			"filters": schema.ListNestedAttribute{
				MarkdownDescription: "Label filters, only for `custom` policies. All filters must match.",
				Optional:            true,
				NestedObject: schema.NestedAttributeObject{
					Attributes: map[string]schema.Attribute{
						"key": schema.StringAttribute{
							MarkdownDescription: "Label name.",
							Required:            true,
							Validators: []validator.String{
								stringvalidator.LengthAtLeast(1),
								stringvalidator.NoneOf(client.PolicyStreamKey),
							},
						},
						"op": schema.StringAttribute{
							MarkdownDescription: "`=`, `!=`, `=~` (regex) or `!~`.",
							Required:            true,
							Validators:          []validator.String{stringvalidator.OneOf(policyFilterOps...)},
						},
						"value": schema.StringAttribute{
							MarkdownDescription: "Value or regex.",
							Required:            true,
							Validators:          []validator.String{stringvalidator.LengthAtLeast(1)},
						},
					},
				},
			},
		},
	}
}

func (r *PolicyResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var data PolicyResourceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &data)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if data.Type.IsUnknown() || data.Filters.IsUnknown() {
		return
	}
	typ := client.PolicyTypeCustom
	if !data.Type.IsNull() {
		typ = data.Type.ValueString()
	}
	if typ != client.PolicyTypeCustom && !data.Filters.IsNull() && len(data.Filters.Elements()) > 0 {
		resp.Diagnostics.AddAttributeError(path.Root("filters"), "Filters need a custom policy",
			fmt.Sprintf("Only type = %q policies can have filters; this one is %q.", client.PolicyTypeCustom, typ))
	}
}

// ModifyPlan refuses to plan the resource if the install reports it as
// unavailable. Destroy plans are always allowed.
func (r *PolicyResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() {
		return
	}
	requirePlanAvailable(ctx, r.client, "kloudfuse_policy", req, resp)
}

func (r *PolicyResource) Configure(ctx context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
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

func (r *PolicyResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan PolicyResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}

	p, diags := plan.toAPI(ctx)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	if _, err := r.client.CreatePolicy(ctx, p); err != nil {
		if client.IsConflict(err) {
			resp.Diagnostics.AddError("Policy already exists",
				fmt.Sprintf("A policy named %q already exists. Import it with: terraform import <address> %q", p.Name, p.Name))
			return
		}
		resp.Diagnostics.AddError("Failed to create policy", err.Error())
		return
	}

	// The policy exists now. Save it to state before reading it back, so a
	// failed read leaves it tracked (Terraform marks it tainted and replaces
	// it next time) instead of orphaned and blocking the next create with 409.
	// managed is known false until the lock is set, so the early state has no
	// unknown value left in it.
	plan.ID = types.StringValue(p.Name)
	plan.Managed = types.BoolValue(false)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}

	r.readInto(ctx, p.Name, &plan, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	plan.Managed = lockAfterCreate(ctx, r.client, client.ManagedTypePolicy, p.Name, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *PolicyResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state PolicyResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	name := state.Name.ValueString()
	if name == "" {
		name = state.ID.ValueString()
	}
	p, err := r.client.GetPolicy(ctx, name)
	if err != nil {
		if client.IsNotFound(err) {
			resp.State.RemoveResource(ctx)
			return
		}
		resp.Diagnostics.AddError("Failed to read policy", err.Error())
		return
	}

	resp.Diagnostics.Append(state.fromAPI(p)...)
	state.Managed = readLocked(ctx, r.client, client.ManagedTypePolicy, name, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *PolicyResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan PolicyResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}

	p, diags := plan.toAPI(ctx)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	if _, err := r.client.UpdatePolicy(ctx, p); err != nil {
		resp.Diagnostics.AddError("Failed to update policy", err.Error())
		return
	}

	// Record what was written before reading it back (see Create).
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}

	r.readInto(ctx, p.Name, &plan, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	plan.Managed = lockObject(ctx, r.client, client.ManagedTypePolicy, p.Name, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *PolicyResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state PolicyResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if err := r.client.DeletePolicy(ctx, state.Name.ValueString()); err != nil && !client.IsNotFound(err) {
		resp.Diagnostics.AddError("Failed to delete policy", err.Error())
	}
}

func (r *PolicyResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	if req.ID == "" || isDotSegment(req.ID) {
		resp.Diagnostics.AddError("Invalid import ID", fmt.Sprintf("Expected a name other than \".\" or \"..\", got %q.", req.ID))
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("name"), req.ID)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), req.ID)...)
}

// readInto re-reads the policy after a write so state holds what the server
// stored.
func (r *PolicyResource) readInto(ctx context.Context, name string, m *PolicyResourceModel, diags *diag.Diagnostics) {
	p, err := r.client.GetPolicy(ctx, name)
	if err != nil {
		diags.AddError("Failed to read policy after write", err.Error())
		return
	}
	diags.Append(m.fromAPI(p)...)
}

// toAPI builds the API policy: streams become the kf_stream filter (sorted,
// so the stored value is stable), followed by the data filters in order.
func (m *PolicyResourceModel) toAPI(ctx context.Context) (client.Policy, diag.Diagnostics) {
	var diags diag.Diagnostics

	var streams []string
	diags.Append(m.Streams.ElementsAs(ctx, &streams, false)...)
	sort.Strings(streams)

	filters := []client.PolicyFilter{{
		Key: client.PolicyStreamKey, Op: "=~", Value: strings.Join(streams, "|"),
	}}

	if !m.Filters.IsNull() && !m.Filters.IsUnknown() {
		var fs []PolicyFilterModel
		diags.Append(m.Filters.ElementsAs(ctx, &fs, false)...)
		for _, f := range fs {
			filters = append(filters, client.PolicyFilter{
				Key: f.Key.ValueString(), Op: f.Op.ValueString(), Value: f.Value.ValueString(),
			})
		}
	}

	return client.Policy{
		Name:  m.Name.ValueString(),
		Scope: &client.PolicyScope{Type: m.Type.ValueString(), Filters: filters},
	}, diags
}

// fromAPI copies the server's policy into the model. The kf_stream filter
// becomes streams; every other filter, for custom policies, becomes filters.
// The API can't tell "no filters" from "filters = []", so when there are none
// the model keeps whichever of the two it already held (the config's value
// after a write, the prior state on refresh, null on import).
func (m *PolicyResourceModel) fromAPI(p *client.Policy) diag.Diagnostics {
	var diags diag.Diagnostics
	hadEmptyList := !m.Filters.IsNull() && !m.Filters.IsUnknown()

	m.ID = types.StringValue(p.Name)
	m.Name = types.StringValue(p.Name)

	typ := client.PolicyTypeCustom
	var apiFilters []client.PolicyFilter
	if p.Scope != nil {
		if p.Scope.Type != "" {
			typ = p.Scope.Type
		}
		apiFilters = p.Scope.Filters
	}
	m.Type = types.StringValue(typ)

	// A policy saved elsewhere can name a stream twice, in one kf_stream
	// value or in two kf_stream filters; a set holds it once.
	var streams []attr.Value
	seenStream := map[string]bool{}
	var data []attr.Value
	for _, f := range apiFilters {
		if f.Key == client.PolicyStreamKey {
			if f.Op != "=~" && f.Op != "=" {
				diags.AddWarning("Unusual stream filter",
					fmt.Sprintf("Policy %q selects streams with %q %q. Terraform reads it as a list of streams "+
						"and will write it back with =~ on the next apply.", p.Name, f.Op, f.Value))
			}
			for _, s := range strings.Split(f.Value, "|") {
				if s != "" && !seenStream[s] {
					seenStream[s] = true
					streams = append(streams, types.StringValue(s))
				}
			}
			continue
		}
		if typ != client.PolicyTypeCustom {
			continue
		}
		obj, d := types.ObjectValue(policyFilterAttrTypes, map[string]attr.Value{
			"key":   types.StringValue(f.Key),
			"op":    types.StringValue(f.Op),
			"value": types.StringValue(f.Value),
		})
		diags.Append(d...)
		data = append(data, obj)
	}

	if len(streams) == 0 {
		// user-mgmt-service has refused a policy without a kf_stream filter
		// since July 2025, so this one predates that and can't be written back
		// as it is; streams requires at least one.
		diags.AddError("Policy has no streams",
			fmt.Sprintf("Policy %q selects no data streams (it has no kf_stream filter). Kloudfuse has required "+
				"streams since mid-2025, so the policy predates that, and it can't be updated as it is. Add its "+
				"streams in the Kloudfuse UI, then import it.", p.Name))
	}
	set, d := types.SetValue(types.StringType, streams)
	diags.Append(d...)
	m.Streams = set

	switch {
	case len(data) == 0 && hadEmptyList:
		m.Filters = types.ListValueMust(types.ObjectType{AttrTypes: policyFilterAttrTypes}, []attr.Value{})
	case len(data) == 0:
		m.Filters = types.ListNull(types.ObjectType{AttrTypes: policyFilterAttrTypes})
	default:
		list, d := types.ListValue(types.ObjectType{AttrTypes: policyFilterAttrTypes}, data)
		diags.Append(d...)
		m.Filters = list
	}
	return diags
}
