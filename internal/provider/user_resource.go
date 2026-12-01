package provider

import (
	"context"
	"fmt"
	"regexp"

	"github.com/hashicorp/terraform-plugin-framework-validators/setvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/setplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

var (
	_ resource.Resource                = &UserResource{}
	_ resource.ResourceWithConfigure   = &UserResource{}
	_ resource.ResourceWithImportState = &UserResource{}
)

// userEmailRE: a lowercase email with exactly one "@", something on both
// sides and no whitespace. The domain needn't contain a dot: Grafana's
// built-in admin is admin@localhost, and internal domains can be bare.
// UMS stores user emails lowercased and trimmed, so anything else would show
// as permanent drift; and since policies can be assigned before the user
// exists, a malformed address would otherwise fail silently.
var userEmailRE = regexp.MustCompile(`^[^\sA-Z@]+@[^\sA-Z@]+$`)

// NewUserResource returns the kloudfuse_user resource.
func NewUserResource() resource.Resource {
	return &UserResource{}
}

// UserResource manages a Kloudfuse user's name, role and policies.
type UserResource struct {
	client *client.Client
}

// UserResourceModel is the resource's state.
type UserResourceModel struct {
	ID              types.String `tfsdk:"id"`
	Email           types.String `tfsdk:"email"`
	Name            types.String `tfsdk:"name"`
	Role            types.String `tfsdk:"role"`
	Policies        types.Set    `tfsdk:"policies"`
	DeleteOnDestroy types.Bool   `tfsdk:"delete_on_destroy"`
	Exists          types.Bool   `tfsdk:"exists"`
	Login           types.String `tfsdk:"login"`
	AuthType        types.String `tfsdk:"auth_type"`
}

func (r *UserResource) Metadata(ctx context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_user"
}

func (r *UserResource) Schema(ctx context.Context, req resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "A Kloudfuse user's name, role and policies.\n\n" +
			"Kloudfuse users are created when they first sign in (through SSO or the login page); this resource " +
			"doesn't create them. It can still be declared **before** the user's first sign-in:\n\n" +
			"* `policies` are assigned right away and take effect at the user's first sign-in, since access is " +
			"looked up by email.\n" +
			"* `name` and `role` live on the user itself, so they are applied once the user exists: the first " +
			"apply after their first sign-in sets them. Until then `exists` is `false` and each apply warns that " +
			"the user hasn't signed in yet.\n\n" +
			"`name`, `role` and `policies` are each managed only when set. Leave `role` unset for users whose " +
			"role comes from your identity provider: Kloudfuse resets it from the identity provider at every " +
			"sign-in, and Terraform would keep changing it back.\n\n" +
			"Destroying the resource removes the policies it assigned and leaves the user in place (an SSO user " +
			"would be recreated at their next sign-in anyway). Set `delete_on_destroy` to remove the user from " +
			"the organization as well.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				MarkdownDescription: "Same as `email`.",
				Computed:            true,
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"email": schema.StringAttribute{
				MarkdownDescription: "The user's email, in lowercase (Kloudfuse stores emails lowercased).",
				Required:            true,
				PlanModifiers:       []planmodifier.String{stringplanmodifier.RequiresReplace()},
				Validators: []validator.String{
					stringvalidator.LengthBetween(3, 254),
					stringvalidator.RegexMatches(userEmailRE, "must be a valid, lowercase email address"),
				},
			},
			"name": schema.StringAttribute{
				MarkdownDescription: "Display name. Applied once the user exists. Left out: not managed.",
				Optional:            true,
				Computed:            true,
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
				Validators:          []validator.String{stringvalidator.LengthAtLeast(1)},
			},
			"role": schema.StringAttribute{
				MarkdownDescription: "`Viewer`, `Editor` or `Admin`. Applied once the user exists. Left out: not managed " +
					"(use this when your identity provider assigns roles).",
				Optional:      true,
				Computed:      true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
				Validators:    []validator.String{stringvalidator.OneOf(client.RoleViewer, client.RoleEditor, client.RoleAdmin)},
			},
			"policies": schema.SetAttribute{
				MarkdownDescription: "Names of the policies assigned directly to the user (team policies apply on top). " +
					"Assigned even before the user's first sign-in. When set, Terraform assigns and unassigns to " +
					"match (`[]` removes all); left out, not managed.",
				ElementType:   types.StringType,
				Optional:      true,
				Computed:      true,
				PlanModifiers: []planmodifier.Set{setplanmodifier.UseStateForUnknown()},
				Validators:    []validator.Set{setvalidator.ValueStringsAre(stringvalidator.LengthAtLeast(1))},
			},
			"delete_on_destroy": schema.BoolAttribute{
				MarkdownDescription: "Remove the user from the organization when the resource is destroyed. " +
					"Defaults to `false`. The built-in admin user can't be removed.",
				Optional: true,
				Computed: true,
				Default:  booldefault.StaticBool(false),
			},
			"exists": schema.BoolAttribute{
				MarkdownDescription: "Whether the user exists, that is, has signed in at least once.",
				Computed:            true,
			},
			"login": schema.StringAttribute{
				MarkdownDescription: "The user's login, once they exist.",
				Computed:            true,
			},
			"auth_type": schema.StringAttribute{
				MarkdownDescription: "`sso` or `basic`, once the user exists.",
				Computed:            true,
			},
		},
	}
}

func (r *UserResource) Configure(ctx context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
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

func (r *UserResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan UserResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	plan.ID = plan.Email

	// Track the resource before writing anything, so a failure part-way
	// leaves it in state (tainted) instead of orphaning assignments.
	partial := plan
	partial.Name, partial.Role = stringOrNull(plan.Name), stringOrNull(plan.Role)
	partial.Policies = nullIfUnknown(plan.Policies)
	partial.Exists = types.BoolValue(false)
	partial.Login, partial.AuthType = types.StringNull(), types.StringNull()
	resp.Diagnostics.Append(resp.State.Set(ctx, &partial)...)
	if resp.Diagnostics.HasError() {
		return
	}

	r.apply(ctx, req.Config, &plan, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *UserResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state UserResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	r.readInto(ctx, &state, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *UserResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan UserResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	r.apply(ctx, req.Config, &plan, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *UserResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state UserResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	email := state.Email.ValueString()

	// Remove the policies this resource assigned. They're stored by email
	// and UMS doesn't remove them when a user is deleted, so leaving them
	// would re-grant access at the next sign-in.
	removeAllPolicyAssignments(ctx, r.client, client.EntityTypeUser, email, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}

	if !state.DeleteOnDestroy.ValueBool() {
		return
	}
	if err := r.client.DeleteUser(ctx, email); err != nil && !client.IsNotFound(err) {
		resp.Diagnostics.AddError("Failed to remove user", err.Error())
	}
}

func (r *UserResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	if !userEmailRE.MatchString(req.ID) {
		resp.Diagnostics.AddError("Invalid import ID", fmt.Sprintf("Expected a lowercase email address, got %q.", req.ID))
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), req.ID)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("email"), req.ID)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("delete_on_destroy"), false)...)
}

// apply assigns policies (always possible) and, if the user exists, sets
// name and role; then reads everything back. Only attributes set in config
// are managed.
func (r *UserResource) apply(ctx context.Context, config tfsdk.Config, plan *UserResourceModel, diags *diag.Diagnostics) {
	email := plan.Email.ValueString()

	var cfgPolicies types.Set
	var cfgName, cfgRole types.String
	diags.Append(config.GetAttribute(ctx, path.Root("policies"), &cfgPolicies)...)
	diags.Append(config.GetAttribute(ctx, path.Root("name"), &cfgName)...)
	diags.Append(config.GetAttribute(ctx, path.Root("role"), &cfgRole)...)
	if diags.HasError() {
		return
	}

	if !cfgPolicies.IsNull() {
		reconcilePolicyAssignments(ctx, r.client, client.EntityTypeUser, email, setStrings(ctx, plan.Policies, diags), diags)
		if diags.HasError() {
			return
		}
	}

	u, err := r.client.GetUser(ctx, email)
	switch {
	case client.IsNotFound(err):
		if !cfgName.IsNull() || !cfgRole.IsNull() {
			diags.AddWarning("User hasn't signed in yet",
				fmt.Sprintf("%s hasn't signed in to Kloudfuse yet. Policies are assigned and take effect at their first "+
					"sign-in; name and role will be applied by the first apply after that.", email))
		}
	case err != nil:
		diags.AddError("Failed to read user", err.Error())
		return
	default:
		update := client.UserUpdate{}
		if !cfgName.IsNull() && cfgName.ValueString() != u.Name {
			update.Name = cfgName.ValueString()
		}
		if !cfgRole.IsNull() && cfgRole.ValueString() != u.Role {
			update.Role = cfgRole.ValueString()
		}
		if update != (client.UserUpdate{}) {
			if err := r.client.UpdateUser(ctx, email, update); err != nil {
				diags.AddError("Failed to update user", err.Error())
				return
			}
		}
	}

	r.readInto(ctx, plan, diags)
}

// readInto refreshes the model. Policies are always read (they exist by
// email). If the user exists, name, role and the computed fields come from
// the server; if not, name and role keep their configured (pending) values,
// so the plan only shows a change once there is something to apply.
func (r *UserResource) readInto(ctx context.Context, m *UserResourceModel, diags *diag.Diagnostics) {
	email := m.Email.ValueString()
	if email == "" {
		email = m.ID.ValueString()
	}

	policies, err := r.client.GetEntityPolicyNames(ctx, client.EntityTypeUser, email)
	if err != nil {
		diags.AddError("Failed to read user policies", err.Error())
		return
	}
	m.ID, m.Email = types.StringValue(email), types.StringValue(email)
	m.Policies = stringSet(policies, diags)

	u, err := r.client.GetUser(ctx, email)
	switch {
	case client.IsNotFound(err):
		m.Exists = types.BoolValue(false)
		m.Name, m.Role = stringOrNull(m.Name), stringOrNull(m.Role)
		m.Login, m.AuthType = types.StringNull(), types.StringNull()
	case err != nil:
		diags.AddError("Failed to read user", err.Error())
	default:
		m.Exists = types.BoolValue(true)
		m.Name, m.Role = types.StringValue(u.Name), types.StringValue(u.Role)
		m.Login, m.AuthType = types.StringValue(u.Login), types.StringValue(u.AuthType)
	}
	if m.DeleteOnDestroy.IsNull() || m.DeleteOnDestroy.IsUnknown() {
		m.DeleteOnDestroy = types.BoolValue(false)
	}
}
