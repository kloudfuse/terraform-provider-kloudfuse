package provider

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework-validators/setvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/setplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

var (
	_ resource.Resource                = &ServiceAccountResource{}
	_ resource.ResourceWithModifyPlan  = &ServiceAccountResource{}
	_ resource.ResourceWithConfigure   = &ServiceAccountResource{}
	_ resource.ResourceWithImportState = &ServiceAccountResource{}
)

// nameNoSlashTrimmed: no "/" (UMS routes on the decoded path, bugzilla#1855)
// no surrounding whitespace (UMS matches names loosely, bugzilla#1831), and
// not "." or "..", path segments a proxy can normalize away (a token named
// ".." would be deleted with DELETE .../tokens/.., which could resolve to the
// account itself).
var nameNoSlashTrimmed = []validator.String{
	stringvalidator.LengthBetween(1, 190),
	stringvalidator.RegexMatches(regexp.MustCompile(`^[^/]+$`), `must not contain "/"`),
	trimmedName{},
	notDotSegment(),
}

// NewServiceAccountResource returns the kloudfuse_service_account resource.
func NewServiceAccountResource() resource.Resource {
	return &ServiceAccountResource{}
}

// ServiceAccountResource manages a service account.
type ServiceAccountResource struct {
	client *client.Client
}

// ServiceAccountResourceModel is the resource's state.
type ServiceAccountResourceModel struct {
	ID        types.String `tfsdk:"id"`
	Name      types.String `tfsdk:"name"`
	Role      types.String `tfsdk:"role"`
	Disabled  types.Bool   `tfsdk:"disabled"`
	Policies  types.Set    `tfsdk:"policies"`
	Login     types.String `tfsdk:"login"`
	GrafanaID types.Int64  `tfsdk:"grafana_id"`
	Managed   types.Bool   `tfsdk:"managed"`
}

func (r *ServiceAccountResource) Metadata(ctx context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_service_account"
}

func (r *ServiceAccountResource) Schema(ctx context.Context, req resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "A service account: a non-human identity for automation, which authenticates with " +
			"`kloudfuse_service_account_token` tokens. Shown under Service Accounts in the Kloudfuse UI.",
		Attributes: map[string]schema.Attribute{
			"managed": managedAttribute(),
			"id": schema.StringAttribute{
				MarkdownDescription: "Same as `name`.",
				Computed:            true,
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"name": schema.StringAttribute{
				MarkdownDescription: "Unique service account name, without `/` or surrounding whitespace, and not `.` or `..`. Changing it " +
					"**replaces** the account, which also replaces its tokens.",
				Required:      true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
				Validators:    nameNoSlashTrimmed,
			},
			"role": schema.StringAttribute{
				MarkdownDescription: "`Viewer`, `Editor` or `Admin`. Defaults to the install's default service account role. " +
					"Writing through the Kloudfuse API (including with this provider) needs `Admin`.",
				Optional:      true,
				Computed:      true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
				Validators:    []validator.String{stringvalidator.OneOf(client.RoleViewer, client.RoleEditor, client.RoleAdmin)},
			},
			"disabled": schema.BoolAttribute{
				MarkdownDescription: "Disable the account: its tokens stop working until it's enabled again.",
				Optional:            true,
				Computed:            true,
				Default:             booldefault.StaticBool(false),
			},
			"policies": schema.SetAttribute{
				MarkdownDescription: "Names of the policies assigned to the account. When set, Terraform assigns and " +
					"unassigns policies to match (`[]` removes all). When left out, assignments are not managed.",
				ElementType:   types.StringType,
				Optional:      true,
				Computed:      true,
				PlanModifiers: []planmodifier.Set{setplanmodifier.UseStateForUnknown()},
				Validators:    []validator.Set{setvalidator.ValueStringsAre(stringvalidator.LengthAtLeast(1))},
			},
			"login": schema.StringAttribute{
				MarkdownDescription: "Grafana login of the account (`sa-…`).",
				Computed:            true,
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"grafana_id": schema.Int64Attribute{
				MarkdownDescription: "Grafana's numeric id for the account.",
				Computed:            true,
				PlanModifiers:       []planmodifier.Int64{int64planmodifier.UseStateForUnknown()},
			},
		},
	}
}

// ModifyPlan refuses to plan the resource if the install reports it as
// unavailable. Destroy plans are always allowed.
func (r *ServiceAccountResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() {
		return
	}
	requirePlanAvailable(ctx, r.client, "kloudfuse_service_account", req, &resp.Diagnostics)
}

func (r *ServiceAccountResource) Configure(ctx context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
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

func (r *ServiceAccountResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan ServiceAccountResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	name := plan.Name.ValueString()

	// UMS rejects names case-insensitively, so look for any spelling.
	if r.reportExisting(ctx, name, &resp.Diagnostics) {
		return
	}

	_, err := r.client.CreateServiceAccount(ctx, client.ServiceAccountRequest{
		Name: name, Role: plan.Role.ValueString(), IsDisabled: plan.Disabled.ValueBool(),
	})
	if err != nil {
		if isAlreadyExists(err) {
			if !r.reportExisting(ctx, name, &resp.Diagnostics) {
				addAlreadyExists(&resp.Diagnostics, "service account", name)
			}
			return
		}
		resp.Diagnostics.AddError("Failed to create service account", err.Error())
		return
	}

	// Save before anything else can fail, so the account stays tracked.
	partial := plan
	partial.ID = types.StringValue(name)
	partial.Role = stringOrNull(plan.Role)
	partial.Policies = nullIfUnknown(plan.Policies)
	partial.Login = types.StringNull()
	partial.GrafanaID = types.Int64Null()
	partial.Managed = types.BoolValue(false) // not locked yet
	resp.Diagnostics.Append(resp.State.Set(ctx, &partial)...)
	if resp.Diagnostics.HasError() {
		return
	}

	r.applyPolicies(ctx, req.Config.GetAttribute, name, plan.Policies, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	if !r.readInto(ctx, name, &plan, &resp.Diagnostics) {
		resp.Diagnostics.AddError("Service account missing after create", fmt.Sprintf("Created %q but can't find it.", name))
		return
	}
	plan.Managed = lockAfterCreate(ctx, r.client, client.ManagedTypeServiceAccount, name, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *ServiceAccountResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state ServiceAccountResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	name := state.Name.ValueString()
	if name == "" {
		name = state.ID.ValueString()
	}
	if !r.readInto(ctx, name, &state, &resp.Diagnostics) {
		if !resp.Diagnostics.HasError() {
			resp.State.RemoveResource(ctx)
		}
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *ServiceAccountResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state ServiceAccountResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	name := plan.Name.ValueString()
	var cfgRole types.String
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, path.Root("role"), &cfgRole)...)
	if resp.Diagnostics.HasError() {
		return
	}

	if !plan.Role.Equal(state.Role) || !plan.Disabled.Equal(state.Disabled) {
		sa := r.resolve(ctx, name, &resp.Diagnostics)
		if sa == nil {
			if !resp.Diagnostics.HasError() {
				resp.Diagnostics.AddError("Service account not found", fmt.Sprintf("No service account named %q.", name))
			}
			return
		}
		// An unconfigured role is planned from state; send the current one
		// so a change made since (in the UI, say) isn't undone.
		role := plan.Role.ValueString()
		if cfgRole.IsNull() || plan.Role.IsUnknown() || role == "" {
			role = sa.Role
		}
		if _, err := r.client.UpdateServiceAccount(ctx, name, client.ServiceAccountRequest{
			Name: name, Role: role, IsDisabled: plan.Disabled.ValueBool(),
		}); err != nil {
			resp.Diagnostics.AddError("Failed to update service account", err.Error())
			return
		}
	}

	r.applyPolicies(ctx, req.Config.GetAttribute, name, plan.Policies, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	planned := plan
	if !r.readInto(ctx, name, &plan, &resp.Diagnostics) {
		if !resp.Diagnostics.HasError() {
			resp.Diagnostics.AddError("Service account missing after update", fmt.Sprintf("Can't find %q.", name))
		}
		return
	}
	plan.Managed = lockObject(ctx, r.client, client.ManagedTypeServiceAccount, name, &resp.Diagnostics)
	// Unconfigured role and policies were planned from state; keep that, so a
	// change on the server since the plan shows on the next refresh instead
	// of failing the apply as an inconsistent result.
	keepPlannedIfUnconfigured(ctx, req.Config, path.Root("role"), &plan.Role, planned.Role, &resp.Diagnostics)
	keepPlannedIfUnconfigured(ctx, req.Config, path.Root("policies"), &plan.Policies, planned.Policies, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *ServiceAccountResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state ServiceAccountResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	name := state.Name.ValueString()

	sa := r.resolve(ctx, name, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	removeAllPolicyAssignments(ctx, r.client, client.EntityTypeServiceAccount, name, &resp.Diagnostics)
	if resp.Diagnostics.HasError() || sa == nil {
		return // already gone: nothing to delete, and never DELETE by a name that resolves elsewhere
	}
	if err := r.client.DeleteServiceAccount(ctx, name); err != nil && !client.IsNotFound(err) {
		resp.Diagnostics.AddError("Failed to delete service account", err.Error())
	}
}

func (r *ServiceAccountResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	if req.ID == "" || isDotSegment(req.ID) {
		resp.Diagnostics.AddError("Invalid import ID", fmt.Sprintf("Expected a name other than \".\" or \"..\", got %q.", req.ID))
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("name"), req.ID)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), req.ID)...)
}

// reportExisting adds an "already exists" error naming the stored spelling
// if an account matches name ignoring case, and reports whether it did.
func (r *ServiceAccountResource) reportExisting(ctx context.Context, name string, diags *diag.Diagnostics) bool {
	existing, err := r.client.FindServiceAccountFold(ctx, name)
	if err != nil {
		diags.AddError("Failed to check for an existing service account", err.Error())
		return true
	}
	if existing == nil {
		return false
	}
	if existing.Name == name {
		addAlreadyExists(diags, "service account", name)
		return true
	}
	diags.AddAttributeError(path.Root("name"), "Service account already exists",
		fmt.Sprintf("A service account named %q already exists, and names aren't case-sensitive. To manage it, set "+
			"name = %q and import it with: terraform import <address> %q", existing.Name, existing.Name, existing.Name))
	return true
}

// resolve returns the account named exactly name (nil if none), after
// checking UMS's by-name endpoints resolve to it. Adds an error and returns
// nil if they don't.
func (r *ServiceAccountResource) resolve(ctx context.Context, name string, diags *diag.Diagnostics) *client.ServiceAccount {
	sa, err := r.client.FindServiceAccount(ctx, name)
	if err != nil {
		diags.AddError("Failed to look up service account", err.Error())
		return nil
	}
	if sa == nil {
		return nil
	}
	if err := r.client.CheckResolves(ctx, sa); err != nil {
		diags.AddError("Unsafe service account name", err.Error())
		return nil
	}
	return sa
}

// applyPolicies reconciles policy assignments when policies is set in config.
func (r *ServiceAccountResource) applyPolicies(ctx context.Context,
	getConfig func(context.Context, path.Path, interface{}) diag.Diagnostics,
	name string, planned types.Set, diags *diag.Diagnostics) {
	var cfg types.Set
	diags.Append(getConfig(ctx, path.Root("policies"), &cfg)...)
	if diags.HasError() || cfg.IsNull() {
		return
	}
	reconcilePolicyAssignments(ctx, r.client, client.EntityTypeServiceAccount, name, setStrings(ctx, planned, diags), diags)
}

// readInto fills the model from the server. It returns false (without an
// error) if the account doesn't exist. The account is found with the list
// and the policy-mapping endpoints, which match names exactly.
func (r *ServiceAccountResource) readInto(ctx context.Context, name string, m *ServiceAccountResourceModel, diags *diag.Diagnostics) bool {
	sa, err := r.client.FindServiceAccount(ctx, name)
	if err != nil {
		diags.AddError("Failed to read service account", err.Error())
		return false
	}
	if sa == nil {
		return false
	}
	policies, err := r.client.GetEntityPolicyNames(ctx, client.EntityTypeServiceAccount, name)
	if err != nil {
		diags.AddError("Failed to read service account policies", err.Error())
		return false
	}
	m.ID = types.StringValue(sa.Name)
	m.Name = types.StringValue(sa.Name)
	m.Role = types.StringValue(sa.Role)
	m.Disabled = types.BoolValue(sa.IsDisabled)
	m.Login = types.StringValue(r.login(ctx, sa, m, diags))
	m.GrafanaID = types.Int64Value(sa.LocalGrafanaID)
	m.Policies = stringSet(policies, diags)
	m.Managed = readLocked(ctx, r.client, client.ManagedTypeServiceAccount, sa.Name, diags)
	return true
}

// login returns the account's Grafana login. The list endpoint doesn't
// return it (UMS GetServiceAccounts leaves it out), so it comes from the
// by-name GET, used only if it resolves to this account (it matches names
// loosely, bugzilla#1831). The login never changes for an account (a new
// name replaces the account), so a known one is kept without asking again.
func (r *ServiceAccountResource) login(ctx context.Context, sa *client.ServiceAccount, m *ServiceAccountResourceModel, diags *diag.Diagnostics) string {
	if prior := m.Login.ValueString(); prior != "" && m.GrafanaID.ValueInt64() == sa.LocalGrafanaID {
		return prior
	}
	got, err := r.client.GetServiceAccountByName(ctx, sa.Name)
	if err != nil {
		diags.AddWarning("Couldn't read the service account's login",
			fmt.Sprintf("Reading %q by name failed, so login is left empty for now: %s", sa.Name, err))
		return ""
	}
	if got.LocalGrafanaID != sa.LocalGrafanaID {
		return "" // resolves to another account; CheckResolves reports it on writes
	}
	return got.Login
}

func stringOrNull(s types.String) types.String {
	if s.IsUnknown() {
		return types.StringNull()
	}
	return s
}

// isAlreadyExists recognises "name taken" errors that UMS returns as 400 or
// 500 (it passes Grafana's message through) as well as 409.
func isAlreadyExists(err error) bool {
	if client.IsConflict(err) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "already exists") || strings.Contains(msg, "erralreadyexists")
}

func addAlreadyExists(diags *diag.Diagnostics, kind, name string) {
	diags.AddError(fmt.Sprintf("%s already exists", strings.ToUpper(kind[:1])+kind[1:]),
		fmt.Sprintf("A %s named %q already exists. Import it with: terraform import <address> %q", kind, name, name))
}
