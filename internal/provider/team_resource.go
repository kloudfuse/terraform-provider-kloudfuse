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
					// UMS trims names, so " ops" would be stored as "ops" (permanent
					// drift) and "   " rejected only at apply.
					stringvalidator.RegexMatches(regexp.MustCompile(`^\S(.*\S)?$`),
						"must not start or end with whitespace"),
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
				Validators: []validator.Set{
					setvalidator.ValueStringsAre(stringvalidator.LengthAtLeast(3)),
					uniqueFoldValidator{},
				},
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

	// Record the current identity as we go, so a failure at any point leaves
	// state naming the team as it now exists on the server.
	checkpoint := func(name string) bool {
		partial := state
		partial.ID, partial.Name = types.StringValue(name), types.StringValue(name)
		if name == newName {
			partial.Email = plan.Email
		}
		resp.Diagnostics.Append(resp.State.Set(ctx, &partial)...)
		return !resp.Diagnostics.HasError()
	}

	switch {
	case oldName != newName:
		if !r.rename(ctx, oldName, newName, plan.Email.ValueString(), checkpoint, &resp.Diagnostics) {
			return
		}
	case !plan.Email.Equal(state.Email):
		if _, err := r.client.UpdateTeam(ctx, oldName, client.TeamRequest{Name: oldName, Email: plan.Email.ValueString()}); err != nil {
			resp.Diagnostics.AddError("Failed to update team", err.Error())
			return
		}
		if !checkpoint(newName) {
			return
		}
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

// rename renames a team, keeping its policy assignments. UMS renames the
// Grafana team but leaves policy mappings under the old name, which would
// silently strip the team's access, so:
//
//  1. assign the team's policies to the new name first (UMS doesn't check
//     the entity exists, and assigning is idempotent), so the renamed team
//     never runs without its access;
//  2. rename;
//  3. checkpoint the new name in state;
//  4. remove the old-name mappings.
//
// If the rename's outcome is unclear (for example the response was lost and
// the client's retry hit the already-renamed team with a 404), both names
// are checked to find out whether it happened.
func (r *TeamResource) rename(ctx context.Context, oldName, newName, email string, checkpoint func(string) bool, diags *diag.Diagnostics) bool {
	policies, err := r.client.GetEntityPolicyNames(ctx, client.EntityTypeTeam, oldName)
	if err != nil {
		diags.AddError("Failed to read team policies before rename", err.Error())
		return false
	}
	// Only assignments we add get undone if the rename doesn't happen.
	existing, err := r.client.GetEntityPolicyNames(ctx, client.EntityTypeTeam, newName)
	if err != nil {
		diags.AddError("Failed to read policies under the new team name", err.Error())
		return false
	}
	added, _ := diffExact(policies, existing)
	undo := func() {
		for _, p := range added {
			_ = r.client.UnassignPolicy(ctx, p, client.EntityTypeTeam, newName) // best effort
		}
	}
	for _, p := range added {
		if err := r.client.AssignPolicy(ctx, p, client.EntityTypeTeam, newName); err != nil {
			undo()
			diags.AddError("Failed to assign policy to the new team name",
				fmt.Sprintf("Before renaming %q to %q, assigning policy %q to the new name failed: %s. The team was not renamed.", oldName, newName, p, err))
			return false
		}
	}

	if _, err := r.client.UpdateTeam(ctx, oldName, client.TeamRequest{Name: newName, Email: email}); err != nil {
		if !r.renamed(ctx, oldName, newName) {
			undo()
			diags.AddError("Failed to rename team", err.Error())
			return false
		}
	}
	if !checkpoint(newName) {
		return false
	}

	for _, p := range policies {
		if err := r.client.UnassignPolicy(ctx, p, client.EntityTypeTeam, oldName); err != nil && !client.IsNotFound(err) {
			diags.AddError("Failed to remove policy assignment from the old team name",
				fmt.Sprintf("Team renamed to %q and has its policies, but removing policy %q from the old name %q failed: %s. "+
					"Remove that leftover assignment by hand.", newName, p, oldName, err))
			return false
		}
	}
	return true
}

// renamed reports whether a rename from oldName to newName took effect: the
// new name exists and the old one is gone.
func (r *TeamResource) renamed(ctx context.Context, oldName, newName string) bool {
	if _, err := r.client.GetTeam(ctx, newName); err != nil {
		return false
	}
	_, err := r.client.GetTeam(ctx, oldName)
	return client.IsNotFound(err)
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

// uniqueFoldValidator rejects set elements that differ only in case. Emails
// compare case-insensitively, so "a@x.com" and "A@x.com" are one member and a
// set holding both could never match what the server returns.
type uniqueFoldValidator struct{}

func (uniqueFoldValidator) Description(context.Context) string {
	return "values must be unique, ignoring case"
}
func (v uniqueFoldValidator) MarkdownDescription(ctx context.Context) string {
	return v.Description(ctx)
}
func (uniqueFoldValidator) ValidateSet(ctx context.Context, req validator.SetRequest, resp *validator.SetResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	seen := map[string]string{}
	for _, e := range req.ConfigValue.Elements() {
		s, ok := e.(types.String)
		if !ok || s.IsNull() || s.IsUnknown() {
			continue
		}
		k := strings.ToLower(s.ValueString())
		if first, dup := seen[k]; dup {
			resp.Diagnostics.AddAttributeError(req.Path, "Duplicate member",
				fmt.Sprintf("%q and %q are the same email (emails are not case-sensitive). List it once.", first, s.ValueString()))
			return
		}
		seen[k] = s.ValueString()
	}
}
