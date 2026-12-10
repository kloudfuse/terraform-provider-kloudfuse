package provider

import (
	"context"
	"encoding/json"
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

// privateKeyPendingRename records a rename whose outcome couldn't be
// confirmed: Read finds the team under either name, and the next apply
// removes the policy assignments left on the name that lost.
const privateKeyPendingRename = "pending_rename"

type pendingRename struct {
	From string `json:"from"`
	To   string `json:"to"`
	// UIDs (contact points only) are the contact point's integrations when
	// the rename was left unfinished: only these are adopted from From.
	UIDs []string `json:"uids,omitempty"`
}

func getPendingRename(ctx context.Context, get func(context.Context, string) ([]byte, diag.Diagnostics)) *pendingRename {
	raw, d := get(ctx, privateKeyPendingRename)
	if d.HasError() || len(raw) == 0 {
		return nil
	}
	var p pendingRename
	if err := json.Unmarshal(raw, &p); err != nil || p.From == "" || p.To == "" {
		return nil
	}
	return &p
}

// teamNameRE is the team name rule the Kloudfuse UI enforces (firebird
// validateTeamName): user-mgmt-service's validGroupNameRegex without "/" and
// "\". UMS routes on the decoded path, so a name containing "/" can be created
// but never read, updated or deleted (bugzilla#1855), and the classic UI can't
// open a team whose name has either (kloudfuse/ui#6501).
var teamNameRE = regexp.MustCompile(`^[a-zA-Z0-9 _\-().:@&#,]+$`)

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
	Managed  types.Bool   `tfsdk:"managed"`
}

func (r *TeamResource) Metadata(ctx context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_team"
}

func (r *TeamResource) Schema(ctx context.Context, req resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "A team: a named set of users with policies assigned to it. Shown under Teams in the Kloudfuse UI.\n\n" +
			"`members` and `policies` are each managed only when set. Leave one out and Terraform reads it but never " +
			"changes it, which suits teams whose members come from SSO group sync. On Kloudfuse versions that lock " +
			"Terraform-managed objects against UI edits, the lock covers the whole team: once it's in place, the UI " +
			"can't change the team's members, policy assignments or query priority either, even when Terraform doesn't " +
			"manage them.",
		Attributes: map[string]schema.Attribute{
			"managed": managedAttribute(),
			"id": schema.StringAttribute{
				MarkdownDescription: "Same as `name`.",
				Computed:            true,
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"name": schema.StringAttribute{
				MarkdownDescription: "Unique team name: letters, digits, spaces and `_ - ( ) . : @ & # ,`, at most 128 characters, and not `.` or `..`. " +
					"Renaming updates the team in place and moves its policy assignments to the new name. It fails while the team " +
					"has query priority rows, except those of a `kloudfuse_query_priority` whose `entity_name` already references " +
					"this attribute: Terraform destroys it (removing the rows) before the rename and creates it again after. That " +
					"ordering doesn't hold if the `kloudfuse_query_priority` has `create_before_destroy` or a literal `entity_name`; " +
					"then destroy it (or point `entity_name` at this attribute and drop `create_before_destroy`) in one apply and " +
					"rename in the next. Rows not managed by Terraform may not be removable in the UI, since the team's lock covers " +
					"its query priority: import them with " +
					"`terraform import kloudfuse_query_priority.<name> team/<current team name>`, then destroy that resource or " +
					"point its `entity_name` at this attribute, apply, and rename.",
				Required: true,
				Validators: []validator.String{
					stringvalidator.LengthBetween(1, 128),
					stringvalidator.RegexMatches(teamNameRE,
						`may contain only letters, digits, spaces and _ - ( ) . : @ & # , (not "/" or "\")`),
					// UMS trims names, so " ops" would be stored as "ops" (permanent
					// drift) and "   " rejected only at apply.
					trimmedName{},
					// "." and ".." pass the character rule but are path
					// segments a proxy can normalize away.
					notDotSegment(),
				},
			},
			"email": schema.StringAttribute{
				MarkdownDescription: "Team email address.",
				Optional:            true,
				Computed:            true,
				Default:             stringdefault.StaticString(""),
			},
			"members": schema.SetAttribute{
				MarkdownDescription: "Emails of the team's members (a local user's username, for users without an email). When set, Terraform adds and removes members to match " +
					"(`[]` removes everyone). When left out, members are not managed. Users must already exist in Kloudfuse. " +
					"Members are added with the Member role; members someone made team Admin keep that role.",
				ElementType:   types.StringType,
				Optional:      true,
				Computed:      true,
				PlanModifiers: []planmodifier.Set{setplanmodifier.UseStateForUnknown()},
				Validators: []validator.Set{
					setvalidator.ValueStringsAre(stringvalidator.LengthAtLeast(1), notDotSegment()),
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
				Validators:    []validator.Set{policyNamesValidator()},
			},
		},
	}
}

// ModifyPlan refuses to plan the team if the install reports teams as
// unavailable, and marks id unknown when the team is renamed (id is the name, and
// UseStateForUnknown would otherwise plan the old one), and when an
// unconfirmed rename left assignments to clean up, so Update runs.
func (r *TeamResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() {
		return // destroy: always allowed
	}
	requirePlanAvailable(ctx, r.client, "kloudfuse_team", req, resp)
	if resp.Diagnostics.HasError() || req.State.Raw.IsNull() {
		return
	}
	var planName, stateName types.String
	resp.Diagnostics.Append(req.Plan.GetAttribute(ctx, path.Root("name"), &planName)...)
	resp.Diagnostics.Append(req.State.GetAttribute(ctx, path.Root("name"), &stateName)...)
	if resp.Diagnostics.HasError() {
		return
	}
	// A rename (or a pending one awaiting cleanup) needs Update to run.
	if !planName.Equal(stateName) || getPendingRename(ctx, req.Private.GetKey) != nil {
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
	partial.Managed = types.BoolValue(false) // not locked yet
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
	plan.Managed = lockAfterCreate(ctx, r.client, client.ManagedTypeGroup, name, &resp.Diagnostics)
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
		if !client.IsNotFound(err) {
			resp.Diagnostics.AddError("Failed to read team", err.Error())
			return
		}
		// After an unconfirmed rename the team may be under the other name.
		// The marker stays until the next apply has cleaned up (see Update).
		p := getPendingRename(ctx, req.Private.GetKey)
		other := ""
		switch {
		case p != nil && name == p.From:
			other = p.To
		case p != nil && name == p.To:
			other = p.From
		}
		if other == "" {
			resp.State.RemoveResource(ctx)
			return
		}
		if _, err := r.client.GetTeam(ctx, other); err != nil {
			if client.IsNotFound(err) {
				resp.State.RemoveResource(ctx)
				return
			}
			resp.Diagnostics.AddError("Failed to read team", err.Error())
			return
		}
		name = other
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

	if p := getPendingRename(ctx, req.Private.GetKey); p != nil {
		if !r.cleanUpPendingRename(ctx, oldName, p, &resp.Diagnostics) {
			return // marker kept: the next apply retries
		}
		resp.Diagnostics.Append(resp.Private.SetKey(ctx, privateKeyPendingRename, nil)...)
	}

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
		setPending := func(name string) {
			raw, _ := json.Marshal(pendingRename{From: oldName, To: name})
			resp.Diagnostics.Append(resp.Private.SetKey(ctx, privateKeyPendingRename, raw)...)
		}
		if !r.rename(ctx, oldName, newName, plan.Email.ValueString(), checkpoint, setPending, &resp.Diagnostics) {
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
	planned := plan
	r.readInto(ctx, newName, &plan, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	plan.Managed = lockObject(ctx, r.client, client.ManagedTypeGroup, newName, &resp.Diagnostics)
	keepPlannedIfUnconfigured(ctx, req.Config, path.Root("members"), &plan.Members, planned.Members, &resp.Diagnostics)
	keepPlannedIfUnconfigured(ctx, req.Config, path.Root("policies"), &plan.Policies, planned.Policies, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

// keepPlannedIfUnconfigured puts the planned value back into an attribute
// left out of config. Such attributes are planned from state
// (UseStateForUnknown), so if the server changed them between plan and apply
// (SSO sync adding a member, say), returning the fresh read would fail the
// apply with "inconsistent result after apply". Terraform doesn't manage
// them, so the next refresh shows the change instead.
func keepPlannedIfUnconfigured[T attr.Value](ctx context.Context, config tfsdk.Config, p path.Path, got *T, planned T, diags *diag.Diagnostics) {
	var cfg T
	diags.Append(config.GetAttribute(ctx, p, &cfg)...)
	if cfg.IsNull() && !planned.IsUnknown() {
		*got = planned
	}
}

// rename renames a team, keeping exactly its policy assignments. UMS renames
// the Grafana team but leaves policy mappings under the old name (and lets
// mappings exist for names no team has), so:
//
//  1. refuse if a team already uses the new name, before touching anything;
//  2. make the mappings stored under the new name exactly the team's current
//     set: remove leftovers from a deleted team of that name, add the rest
//     (UMS doesn't check the entity exists, so this works before the rename),
//     so the renamed team never runs without its access or with extra access;
//  3. rename;
//  4. checkpoint the new name in state;
//  5. remove the old-name mappings.
//
// An unclear rename result (for example a lost response whose retried PUT
// hits the already-renamed team with 404) is classified by looking at both
// names. Assignments are undone only when the rename provably didn't happen;
// if it can't be told, the pending name is kept in private state so the next
// refresh can find the team under either name.
func (r *TeamResource) rename(ctx context.Context, oldName, newName, email string, checkpoint func(string) bool,
	setPending func(string), diags *diag.Diagnostics) bool {
	if _, err := r.client.GetTeam(ctx, newName); err == nil {
		diags.AddAttributeError(path.Root("name"), "Team name already in use",
			fmt.Sprintf("Can't rename %q to %q: a team named %q already exists. Choose another name, or import that team.", oldName, newName, newName))
		return false
	} else if !client.IsNotFound(err) {
		diags.AddError("Failed to check the new team name", err.Error())
		return false
	}

	// UMS keys query-priority rows by team name and doesn't move them on
	// rename. Unlike policy mappings they can't be moved safely: writing
	// rows needs the team to exist under that name, so they could only be
	// copied after the rename and the old-name rows would then be
	// undeletable (the PUT to a name no team has is a 404), left for a later
	// team of that name to inherit; deleting them first instead would run
	// the team without them (unblocking a blocked row) until the copy. So
	// refuse. A kloudfuse_query_priority that references this team's name is
	// replaced in the same apply, and Terraform destroys it (removing its
	// rows) before renaming the team, so this only stops rows set elsewhere.
	if rows, err := r.client.GetQueryPriority(ctx, client.EntityTypeTeam, oldName); err != nil {
		diags.AddError("Failed to read team query priority before rename", err.Error())
		return false
	} else if n := countSlots(rows); n > 0 {
		diags.AddAttributeError(path.Root("name"), "Team has query priority rows",
			fmt.Sprintf("Can't rename %q to %q: the team has %d query priority row(s), which Kloudfuse would leave under "+
				"the old name, where they can no longer be removed and a later team named %q would inherit them. Remove "+
				"them in one apply and rename in the next. If no kloudfuse_query_priority manages them, import them with "+
				"`terraform import kloudfuse_query_priority.<name> team/%s` (where Kloudfuse locks Terraform-managed teams, "+
				"the UI can't edit them), then destroy that resource or set its entity_name to "+
				"kloudfuse_team.<name>.name without create_before_destroy: Terraform then removes the rows before "+
				"renaming and sets them again after.", oldName, newName, n, oldName, oldName))
		return false
	}

	policies, err := r.client.GetEntityPolicyNames(ctx, client.EntityTypeTeam, oldName)
	if err != nil {
		diags.AddError("Failed to read team policies before rename", err.Error())
		return false
	}
	stale, err := r.client.GetEntityPolicyNames(ctx, client.EntityTypeTeam, newName)
	if err != nil {
		diags.AddError("Failed to read policies stored under the new team name", err.Error())
		return false
	}
	added, leftover := diffExact(policies, stale)
	// Leftovers belong to no team (a deleted team of that name); removing them
	// is cleanup and isn't undone.
	for _, p := range leftover {
		if err := r.client.UnassignPolicy(ctx, p, client.EntityTypeTeam, newName); err != nil && !client.IsNotFound(err) {
			diags.AddError("Failed to clear leftover policy under the new team name",
				fmt.Sprintf("Policy %q is still assigned to the unused name %q from an earlier team, and removing it failed: %s. "+
					"The team was not renamed.", p, newName, err))
			return false
		}
	}
	undo := func() {
		var failed []string
		for _, p := range added {
			if err := r.client.UnassignPolicy(ctx, p, client.EntityTypeTeam, newName); err != nil && !client.IsNotFound(err) {
				failed = append(failed, p)
			}
		}
		if len(failed) > 0 {
			diags.AddError("Failed to undo policy assignments",
				fmt.Sprintf("The rename didn't happen, and policies %s are still assigned to the unused name %q. Remove them by hand.",
					strings.Join(failed, ", "), newName))
		}
	}
	for _, p := range added {
		if err := r.client.AssignPolicy(ctx, p, client.EntityTypeTeam, newName); err != nil {
			diags.AddError("Failed to assign policy to the new team name",
				fmt.Sprintf("Before renaming %q to %q, assigning policy %q to the new name failed: %s. The team was not renamed.", oldName, newName, p, err))
			undo()
			return false
		}
	}

	// Re-check right before renaming, to narrow the window in which another
	// apply could claim the name. Closing it fully needs an atomic rename in
	// UMS (bugzilla#1854).
	if _, err := r.client.GetTeam(ctx, newName); err == nil {
		undo()
		diags.AddAttributeError(path.Root("name"), "Team name taken during rename",
			fmt.Sprintf("A team named %q was created while %q was being renamed. Nothing was renamed.", newName, oldName))
		return false
	}

	if _, err := r.client.UpdateTeam(ctx, oldName, client.TeamRequest{Name: newName, Email: email}); err != nil {
		switch r.renameOutcome(ctx, oldName, newName) {
		case renameDone:
			// The rename took effect; only its response was lost.
		case renameNotDone:
			diags.AddError("Failed to rename team", err.Error())
			undo()
			return false
		default:
			setPending(newName)
			diags.AddError("Couldn't confirm the team rename",
				fmt.Sprintf("Renaming %q to %q returned %s, and checking both names didn't settle whether it happened. "+
					"The team has its policies under both names. Run apply again: the next refresh finds the team under "+
					"whichever name it has.", oldName, newName, err))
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

// cleanUpPendingRename removes the policy assignments an unconfirmed rename
// left on the name that lost (the one, of p.From and p.To, that isn't
// current). Assignments on a name some other team now uses are left alone.
func (r *TeamResource) cleanUpPendingRename(ctx context.Context, current string, p *pendingRename, diags *diag.Diagnostics) bool {
	losing := p.To
	if current == p.To {
		losing = p.From
	}
	if _, err := r.client.GetTeam(ctx, losing); err == nil {
		diags.AddWarning("Left policy assignments in place",
			fmt.Sprintf("An earlier rename between %q and %q couldn't be confirmed. Another team now uses %q, so its policy "+
				"assignments were left as they are. Check that team's policies.", p.From, p.To, losing))
		return true
	} else if !client.IsNotFound(err) {
		diags.AddError("Failed to check the unused team name", err.Error())
		return false
	}
	before := len(*diags)
	removeAllPolicyAssignments(ctx, r.client, client.EntityTypeTeam, losing, diags)
	if diags.HasError() && len(*diags) > before {
		diags.AddError("Couldn't finish cleaning up an earlier rename",
			fmt.Sprintf("Policy assignments are still stored under the unused name %q. The next apply retries.", losing))
		return false
	}
	return true
}

type renameResult int

const (
	renameUnknown renameResult = iota
	renameDone
	renameNotDone
)

// renameOutcome looks at both names after an unclear rename. Only a clean
// "new exists, old gone" or "old exists, new gone" decides it; any error or
// other combination is unknown.
func (r *TeamResource) renameOutcome(ctx context.Context, oldName, newName string) renameResult {
	exists := func(name string) (bool, bool) { // (exists, known)
		_, err := r.client.GetTeam(ctx, name)
		switch {
		case err == nil:
			return true, true
		case client.IsNotFound(err):
			return false, true
		default:
			return false, false
		}
	}
	newExists, newKnown := exists(newName)
	oldExists, oldKnown := exists(oldName)
	switch {
	case !newKnown || !oldKnown:
		return renameUnknown
	case newExists && !oldExists:
		return renameDone
	case oldExists && !newExists:
		return renameNotDone
	default:
		return renameUnknown
	}
}

func (r *TeamResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state TeamResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	name := state.Name.ValueString()

	// An unconfirmed rename may have left the team's policies on the other
	// name too; clean that up first, or a later team with that name would
	// inherit them. If it fails, keep the team so the next attempt retries.
	if p := getPendingRename(ctx, req.Private.GetKey); p != nil {
		if !r.cleanUpPendingRename(ctx, name, p, &resp.Diagnostics) {
			return
		}
	}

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
	if req.ID == "" || isDotSegment(req.ID) {
		resp.Diagnostics.AddError("Invalid import ID", fmt.Sprintf("Expected a name other than \".\" or \"..\", got %q.", req.ID))
		return
	}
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
		reconcilePolicyAssignments(ctx, r.client, client.EntityTypeTeam, name, setStrings(ctx, plan.Policies, diags), diags)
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
	m.Managed = readLocked(ctx, r.client, client.ManagedTypeGroup, name, diags)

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

// countSlots counts the rows in a query-priority response (UMS lists every
// class, empty or not).
func countSlots(s client.QuerySlots) int {
	n := 0
	for _, streams := range s {
		n += len(streams)
	}
	return n
}

func nullIfUnknown(s types.Set) types.Set {
	if s.IsUnknown() {
		return types.SetNull(types.StringType)
	}
	return s
}

// setStrings returns a set's known string elements; unknown elements (not
// yet known at validation or plan time) are left out.
func setStrings(_ context.Context, s types.Set, _ *diag.Diagnostics) []string {
	if s.IsNull() || s.IsUnknown() {
		return nil
	}
	var out []string
	for _, e := range s.Elements() {
		if v, ok := e.(types.String); ok && !v.IsNull() && !v.IsUnknown() {
			out = append(out, v.ValueString())
		}
	}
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
