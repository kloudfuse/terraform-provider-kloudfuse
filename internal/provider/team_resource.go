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
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/setplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringdefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

var (
	_ resource.Resource                = &TeamResource{}
	_ resource.ResourceWithConfigure   = &TeamResource{}
	_ resource.ResourceWithImportState = &TeamResource{}
	_ resource.ResourceWithModifyPlan  = &TeamResource{}
)

// teamNameRE is user-mgmt-service's group name rule (validGroupNameRegex)
// without "/": UMS routes on the decoded path, so a name containing "/" can
// be created but never read, updated or deleted.
var teamNameRE = regexp.MustCompile(`^[a-zA-Z0-9 _\-().\\:@&#,]+$`)

// NewTeamResource returns the kloudfuse_team resource.
func NewTeamResource() resource.Resource {
	return &TeamResource{}
}

// TeamResource manages a team (a user-mgmt-service group).
type TeamResource struct {
	client *client.Client
}

// TeamResourceModel is the resource's state.
type TeamResourceModel struct {
	ID       types.String `tfsdk:"id"`
	Name     types.String `tfsdk:"name"`
	Email    types.String `tfsdk:"email"`
	Members  types.Set    `tfsdk:"members"`
	Policies types.Set    `tfsdk:"policies"`
}

func (r *TeamResource) Metadata(ctx context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_team"
}

func (r *TeamResource) Schema(ctx context.Context, req resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "A team: a named set of users with policies assigned to it. Shown under Teams in the Kloudfuse UI.\n\n" +
			"`members` and `policies` are each managed only when set. Leave one out and Terraform reads it but never " +
			"changes it, which suits teams whose members come from SSO group sync.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				MarkdownDescription: "Same as `name`.",
				Computed:            true,
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"name": schema.StringAttribute{
				MarkdownDescription: "Unique team name: letters, digits, spaces and `_ - ( ) . \\ : @ & # ,`, at most 128 characters. " +
					"Renaming updates the team in place and moves its policy assignments to the new name.",
				Required: true,
				Validators: []validator.String{
					stringvalidator.LengthBetween(1, 128),
					stringvalidator.RegexMatches(teamNameRE,
						`may contain only letters, digits, spaces and _ - ( ) . \ : @ & # , (not "/")`),
				},
			},
			"email": schema.StringAttribute{
				MarkdownDescription: "Team email address.",
				Optional:            true,
				Computed:            true,
				Default:             stringdefault.StaticString(""),
			},
			"members": schema.SetAttribute{
				MarkdownDescription: "Emails of the team's members. When set, Terraform adds and removes members to match " +
					"(`[]` removes everyone). When left out, members are not managed. Users must already exist in Kloudfuse. " +
					"Members are added with the Member role; members someone made team Admin keep that role.",
				ElementType:   types.StringType,
				Optional:      true,
				Computed:      true,
				PlanModifiers: []planmodifier.Set{setplanmodifier.UseStateForUnknown()},
				Validators:    []validator.Set{setvalidator.ValueStringsAre(stringvalidator.LengthAtLeast(3))},
			},
			"policies": schema.SetAttribute{
				MarkdownDescription: "Names of the policies assigned to the team. When set, Terraform assigns and unassigns " +
					"policies to match (`[]` removes all). When left out, assignments are not managed.",
				ElementType:   types.StringType,
				Optional:      true,
				Computed:      true,
				PlanModifiers: []planmodifier.Set{setplanmodifier.UseStateForUnknown()},
				Validators:    []validator.Set{setvalidator.ValueStringsAre(stringvalidator.LengthAtLeast(1))},
			},
		},
	}
}

// ModifyPlan marks id unknown when the team is renamed: id is the name, and
// UseStateForUnknown would otherwise plan the old one.
func (r *TeamResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.State.Raw.IsNull() || req.Plan.Raw.IsNull() {
		return
	}
	var planName, stateName types.String
	resp.Diagnostics.Append(req.Plan.GetAttribute(ctx, path.Root("name"), &planName)...)
	resp.Diagnostics.Append(req.State.GetAttribute(ctx, path.Root("name"), &stateName)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if !planName.Equal(stateName) {
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("id"), types.StringUnknown())...)
	}
}

func (r *TeamResource) Configure(ctx context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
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

func (r *TeamResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan TeamResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	name := plan.Name.ValueString()

	if _, err := r.client.CreateTeam(ctx, client.TeamRequest{Name: name, Email: plan.Email.ValueString()}); err != nil {
		if client.IsConflict(err) {
			resp.Diagnostics.AddError("Team already exists",
				fmt.Sprintf("A team named %q already exists. Import it with: terraform import <address> %q", name, name))
			return
		}
		resp.Diagnostics.AddError("Failed to create team", err.Error())
		return
	}

	// The team exists now: save it before anything else can fail, so it stays
	// tracked (tainted) instead of orphaned behind a 409 on the next apply.
	partial := plan
	partial.ID = types.StringValue(name)
	partial.Members = nullIfUnknown(plan.Members)
	partial.Policies = nullIfUnknown(plan.Policies)
	resp.Diagnostics.Append(resp.State.Set(ctx, &partial)...)
	if resp.Diagnostics.HasError() {
		return
	}

	r.reconcile(ctx, name, req.Config, &plan, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	r.readInto(ctx, name, &plan, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *TeamResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state TeamResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	name := state.Name.ValueString()
	if name == "" {
		name = state.ID.ValueString()
	}

	if _, err := r.client.GetTeam(ctx, name); err != nil {
		if client.IsNotFound(err) {
			resp.State.RemoveResource(ctx)
			return
		}
		resp.Diagnostics.AddError("Failed to read team", err.Error())
		return
	}

	r.readInto(ctx, name, &state, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *TeamResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state TeamResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	oldName, newName := state.Name.ValueString(), plan.Name.ValueString()

	if oldName != newName || !plan.Email.Equal(state.Email) {
		// UMS renames the Grafana team but leaves policy mappings under the old
		// name, which would silently strip the team's access. Read them first
		// and move them after the rename.
		var moved []string
		if oldName != newName {
			var err error
			if moved, err = r.client.GetEntityPolicyNames(ctx, client.EntityTypeTeam, oldName); err != nil {
				resp.Diagnostics.AddError("Failed to read team policies before rename", err.Error())
				return
			}
		}
		if _, err := r.client.UpdateTeam(ctx, oldName, client.TeamRequest{Name: newName, Email: plan.Email.ValueString()}); err != nil {
			resp.Diagnostics.AddError("Failed to update team", err.Error())
			return
		}
		for _, p := range moved {
			if err := r.client.AssignPolicy(ctx, p, client.EntityTypeTeam, newName); err != nil {
				resp.Diagnostics.AddError("Failed to move policy to renamed team",
					fmt.Sprintf("Team renamed from %q to %q, but assigning policy %q failed: %s", oldName, newName, p, err))
				return
			}
			if err := r.client.UnassignPolicy(ctx, p, client.EntityTypeTeam, oldName); err != nil && !client.IsNotFound(err) {
				resp.Diagnostics.AddError("Failed to remove old policy assignment",
					fmt.Sprintf("Team renamed to %q; removing policy %q from old name %q failed: %s", newName, p, oldName, err))
				return
			}
		}
	}

	// Record the rename before reconciling, so a later failure leaves state
	// pointing at the team's current name.
	partial := state
	partial.ID, partial.Name, partial.Email = types.StringValue(newName), plan.Name, plan.Email
	resp.Diagnostics.Append(resp.State.Set(ctx, &partial)...)
	if resp.Diagnostics.HasError() {
		return
	}

	r.reconcile(ctx, newName, req.Config, &plan, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	r.readInto(ctx, newName, &plan, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *TeamResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state TeamResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	name := state.Name.ValueString()

	// UMS deletes the team but not its policy mappings, so a team created
	// later with the same name would inherit them. Remove them first.
	policies, err := r.client.GetEntityPolicyNames(ctx, client.EntityTypeTeam, name)
	if err != nil && !client.IsNotFound(err) {
		resp.Diagnostics.AddError("Failed to read team policies before delete", err.Error())
		return
	}
	for _, p := range policies {
		if err := r.client.UnassignPolicy(ctx, p, client.EntityTypeTeam, name); err != nil && !client.IsNotFound(err) {
			resp.Diagnostics.AddError("Failed to remove policy from team before delete", err.Error())
			return
		}
	}

	if err := r.client.DeleteTeam(ctx, name); err != nil && !client.IsNotFound(err) {
		resp.Diagnostics.AddError("Failed to delete team", err.Error())
	}
}

func (r *TeamResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("name"), req.ID)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), req.ID)...)
}

// reconcile brings members and policies in line with the configuration, for
// whichever of the two is set in config (null in config means unmanaged).
func (r *TeamResource) reconcile(ctx context.Context, name string, config tfsdk.Config, plan *TeamResourceModel, diags *diag.Diagnostics) {
	var cfgMembers, cfgPolicies types.Set
	diags.Append(config.GetAttribute(ctx, path.Root("members"), &cfgMembers)...)
	diags.Append(config.GetAttribute(ctx, path.Root("policies"), &cfgPolicies)...)
	if diags.HasError() {
		return
	}

	if !cfgMembers.IsNull() {
		want := setStrings(ctx, plan.Members, diags)
		current, err := r.client.GetTeamMembers(ctx, name)
		if err != nil {
			diags.AddError("Failed to read team members", err.Error())
			return
		}
		have := make([]string, 0, len(current))
		for _, m := range current {
			have = append(have, m.Email)
		}
		add, remove := diffFold(want, have)
		for _, email := range add {
			if err := r.client.SetTeamMember(ctx, name, email, client.TeamRoleMember); err != nil {
				if client.IsNotFound(err) {
					diags.AddAttributeError(path.Root("members"), "Unknown user",
						fmt.Sprintf("No Kloudfuse user with email %q. Users appear after their first sign-in, or create them first.", email))
					return
				}
				diags.AddError("Failed to add team member", fmt.Sprintf("%s: %s", email, err))
				return
			}
		}
		for _, email := range remove {
			if err := r.client.RemoveTeamMember(ctx, name, email); err != nil && !client.IsNotFound(err) {
				diags.AddError("Failed to remove team member", fmt.Sprintf("%s: %s", email, err))
				return
			}
		}
	}

	if !cfgPolicies.IsNull() {
		want := setStrings(ctx, plan.Policies, diags)
		have, err := r.client.GetEntityPolicyNames(ctx, client.EntityTypeTeam, name)
		if err != nil {
			diags.AddError("Failed to read team policies", err.Error())
			return
		}
		add, remove := diffExact(want, have)
		for _, p := range add {
			if err := r.client.AssignPolicy(ctx, p, client.EntityTypeTeam, name); err != nil {
				if client.IsNotFound(err) {
					diags.AddAttributeError(path.Root("policies"), "Unknown policy",
						fmt.Sprintf("No policy named %q.", p))
					return
				}
				diags.AddError("Failed to assign policy", fmt.Sprintf("%s: %s", p, err))
				return
			}
		}
		for _, p := range remove {
			if err := r.client.UnassignPolicy(ctx, p, client.EntityTypeTeam, name); err != nil && !client.IsNotFound(err) {
				diags.AddError("Failed to unassign policy", fmt.Sprintf("%s: %s", p, err))
				return
			}
		}
	}
}

// readInto fills the model from the server. Member emails keep the casing
// already in the model when they match case-insensitively, so a user stored
// as Alice@x.com doesn't show a diff against alice@x.com in config.
func (r *TeamResource) readInto(ctx context.Context, name string, m *TeamResourceModel, diags *diag.Diagnostics) {
	t, err := r.client.GetTeam(ctx, name)
	if err != nil {
		diags.AddError("Failed to read team", err.Error())
		return
	}
	members, err := r.client.GetTeamMembers(ctx, name)
	if err != nil {
		diags.AddError("Failed to read team members", err.Error())
		return
	}
	policies, err := r.client.GetEntityPolicyNames(ctx, client.EntityTypeTeam, name)
	if err != nil {
		diags.AddError("Failed to read team policies", err.Error())
		return
	}

	known := map[string]string{}
	if !m.Members.IsNull() && !m.Members.IsUnknown() {
		for _, e := range setStrings(ctx, m.Members, diags) {
			known[strings.ToLower(e)] = e
		}
	}
	emails := make([]string, 0, len(members))
	for _, mem := range members {
		e := mem.Email
		if prior, ok := known[strings.ToLower(e)]; ok {
			e = prior
		}
		emails = append(emails, e)
	}

	m.ID = types.StringValue(t.Name)
	m.Name = types.StringValue(t.Name)
	m.Email = types.StringValue(t.Email)
	m.Members = stringSet(emails, diags)
	m.Policies = stringSet(policies, diags)
}

func nullIfUnknown(s types.Set) types.Set {
	if s.IsUnknown() {
		return types.SetNull(types.StringType)
	}
	return s
}

func setStrings(ctx context.Context, s types.Set, diags *diag.Diagnostics) []string {
	if s.IsNull() || s.IsUnknown() {
		return nil
	}
	var out []string
	diags.Append(s.ElementsAs(ctx, &out, false)...)
	return out
}

func stringSet(values []string, diags *diag.Diagnostics) types.Set {
	elems := make([]attr.Value, 0, len(values))
	for _, v := range values {
		elems = append(elems, types.StringValue(v))
	}
	set, d := types.SetValue(types.StringType, elems)
	diags.Append(d...)
	return set
}

// diffFold returns which of want are missing from have and which of have are
// not wanted, comparing case-insensitively (emails).
func diffFold(want, have []string) (add, remove []string) {
	return diffBy(want, have, strings.ToLower)
}

// diffExact is diffFold with exact comparison (policy names).
func diffExact(want, have []string) (add, remove []string) {
	return diffBy(want, have, func(s string) string { return s })
}

func diffBy(want, have []string, key func(string) string) (add, remove []string) {
	w, h := map[string]bool{}, map[string]bool{}
	for _, s := range want {
		w[key(s)] = true
	}
	for _, s := range have {
		h[key(s)] = true
	}
	for _, s := range want {
		if !h[key(s)] {
			add = append(add, s)
		}
	}
	for _, s := range have {
		if !w[key(s)] {
			remove = append(remove, s)
		}
	}
	sort.Strings(add)
	sort.Strings(remove)
	return add, remove
}
