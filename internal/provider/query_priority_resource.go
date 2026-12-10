package provider

import (
	"context"
	"fmt"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/setvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

var (
	_ resource.Resource                   = &QueryPriorityResource{}
	_ resource.ResourceWithModifyPlan     = &QueryPriorityResource{}
	_ resource.ResourceWithConfigure      = &QueryPriorityResource{}
	_ resource.ResourceWithImportState    = &QueryPriorityResource{}
	_ resource.ResourceWithValidateConfig = &QueryPriorityResource{}
)

// entityTypes maps the provider's entity_type names to UMS's.
var entityTypes = map[string]string{
	"user":            client.EntityTypeUser,
	"team":            client.EntityTypeTeam,
	"service_account": client.EntityTypeServiceAccount,
}

// NewQueryPriorityResource returns the kloudfuse_query_priority resource.
func NewQueryPriorityResource() resource.Resource {
	return &QueryPriorityResource{}
}

// QueryPriorityResource manages the query priority and timeout rows set
// directly on one user, team or service account.
type QueryPriorityResource struct {
	client *client.Client
}

// QueryPriorityResourceModel is the resource's state.
type QueryPriorityResourceModel struct {
	ID         types.String `tfsdk:"id"`
	EntityType types.String `tfsdk:"entity_type"`
	EntityName types.String `tfsdk:"entity_name"`
	Slots      types.Set    `tfsdk:"slots"`
}

func (r *QueryPriorityResource) Metadata(ctx context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_query_priority"
}

func querySlotsAttribute(description string, classes []string, requireBoth bool) schema.SetNestedAttribute {
	prio := schema.StringAttribute{
		MarkdownDescription: "`blocked` (reject the query), `high`, `medium` or `low`.",
		Optional:            !requireBoth,
		Required:            requireBoth,
		Validators:          []validator.String{stringvalidator.OneOf(client.QueryPriorities...)},
	}
	timeout := schema.Int64Attribute{
		MarkdownDescription: "Timeout for each query call, in milliseconds.",
		Optional:            !requireBoth,
		Required:            requireBoth,
		Validators:          []validator.Int64{int64validator.AtLeast(1)},
	}
	return schema.SetNestedAttribute{
		MarkdownDescription: description,
		Required:            true,
		NestedObject: schema.NestedAttributeObject{
			Attributes: map[string]schema.Attribute{
				"class": schema.StringAttribute{
					MarkdownDescription: "Request class: " + strings.Join(classes, ", ") + ".",
					Required:            true,
					Validators:          []validator.String{stringvalidator.OneOf(classes...)},
				},
				"stream": schema.StringAttribute{
					MarkdownDescription: "Data stream: `logs`, `metrics`, `apm`, `events`, `rum` or `agent`, " +
						"or `*` for every stream without its own row.",
					Required:   true,
					Validators: []validator.String{stringvalidator.OneOf(client.QueryStreams...)},
				},
				"priority":   prio,
				"timeout_ms": timeout,
			},
		},
	}
}

func (r *QueryPriorityResource) Schema(ctx context.Context, req resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Query priority and timeout set directly on a user, team or service account. The resource " +
			"owns all of the entity's rows: rows not listed are removed. Values not set here are inherited (a user's " +
			"own rows, then their teams, then the cluster's `kloudfuse_query_class_defaults`).\n\n" +
			"Creating the resource fails if the entity already has rows (set in the UI, say); import them instead. " +
			"A user's rows can only be set once the user has signed in at least once: until then Kloudfuse rejects " +
			"them as an unknown user (unlike `kloudfuse_user` policies, which can be assigned in advance).\n\n" +
			"Kloudfuse's update can set a row's fields but not clear one, so a change that drops a field from an " +
			"existing row (for example `blocked` with `timeout_ms = 1000` to `blocked` alone) deletes the row and then " +
			"writes it again. The second write is retried, but if it still fails the row stays missing, and its values " +
			"inherited, until the next apply.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				MarkdownDescription: "`<entity_type>/<entity_name>`.",
				Computed:            true,
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"entity_type": schema.StringAttribute{
				MarkdownDescription: "`user`, `team` or `service_account`.",
				Required:            true,
				PlanModifiers:       []planmodifier.String{stringplanmodifier.RequiresReplace()},
				Validators:          []validator.String{stringvalidator.OneOf("user", "team", "service_account")},
			},
			"entity_name": schema.StringAttribute{
				MarkdownDescription: "User email (in lowercase, as Kloudfuse stores it), team name or service account name.",
				Required:            true,
				PlanModifiers:       []planmodifier.String{stringplanmodifier.RequiresReplace()},
				Validators:          nameNoSlashTrimmed,
			},
			"slots": func() schema.SetNestedAttribute {
				a := querySlotsAttribute("Rows by class and stream. Set `priority`, `timeout_ms` or both on each.",
					[]string{client.QueryClassInteractive, client.QueryClassMachine}, false)
				a.Validators = []validator.Set{setvalidator.SizeAtLeast(1)}
				return a
			}(),
		},
	}
}

func (r *QueryPriorityResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var data QueryPriorityResourceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &data)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if k, dup := duplicateSlot(ctx, data.Slots, &resp.Diagnostics); dup {
		resp.Diagnostics.AddAttributeError(path.Root("slots"), "Duplicate slot",
			fmt.Sprintf("Class and stream %s are listed more than once.", k))
	}
	// UMS keys user rows by the email exactly as given, while it stores
	// and shows user emails lowercased (user_service.go), so a mixed-case
	// email would apply cleanly and never match the user.
	if data.EntityType.ValueString() == "user" && !data.EntityName.IsUnknown() {
		if e := data.EntityName.ValueString(); e != strings.ToLower(e) {
			resp.Diagnostics.AddAttributeError(path.Root("entity_name"), "Invalid entity_name",
				fmt.Sprintf("A user's email must be lowercase, as Kloudfuse stores it: use %q.", strings.ToLower(e)))
		}
	}
	if data.Slots.IsNull() || data.Slots.IsUnknown() {
		return
	}
	var models []QuerySlotModel
	resp.Diagnostics.Append(data.Slots.ElementsAs(ctx, &models, false)...)
	for _, m := range models {
		if m.Priority.IsNull() && m.TimeoutMs.IsNull() {
			resp.Diagnostics.AddAttributeError(path.Root("slots"), "Empty slot",
				fmt.Sprintf("Slot (%s, %s) sets neither priority nor timeout_ms.", m.Class.ValueString(), m.Stream.ValueString()))
		}
		if data.EntityType.ValueString() == "service_account" && m.Class.ValueString() == client.QueryClassInteractive {
			resp.Diagnostics.AddAttributeError(path.Root("slots"), "Interactive class on a service account",
				"Service accounts only make machine queries: use class = \"machine\".")
		}
	}
}

// ModifyPlan refuses to plan the resource if the install reports it as
// unavailable. Destroy plans are always allowed.
func (r *QueryPriorityResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() {
		return
	}
	requirePlanAvailable(ctx, r.client, "kloudfuse_query_priority", req, resp)
}

func (r *QueryPriorityResource) Configure(ctx context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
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

func (r *QueryPriorityResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan QueryPriorityResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	plan.ID = types.StringValue(plan.EntityType.ValueString() + "/" + plan.EntityName.ValueString())
	// Once rows are written, save the planned state before reading back, so
	// a failed read-back leaves them tracked (tainted) instead of orphaned.
	saved := func() bool {
		resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
		return !resp.Diagnostics.HasError()
	}
	r.apply(ctx, &plan, true, saved, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *QueryPriorityResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state QueryPriorityResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	have, err := r.client.GetQueryPriority(ctx, entityTypes[state.EntityType.ValueString()], state.EntityName.ValueString())
	if err != nil {
		if client.IsNotFound(err) {
			resp.State.RemoveResource(ctx)
			return
		}
		resp.Diagnostics.AddError("Failed to read query priority", err.Error())
		return
	}
	slots := slotsFromAPI(have)
	if len(slots) == 0 {
		// No rows left (removed outside Terraform, or the entity was deleted,
		// which deletes its rows): recreate on the next apply.
		resp.State.RemoveResource(ctx)
		return
	}
	state.Slots = slotsToSet(slots, &resp.Diagnostics)
	state.ID = types.StringValue(state.EntityType.ValueString() + "/" + state.EntityName.ValueString())
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *QueryPriorityResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan QueryPriorityResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	saved := func() bool {
		resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
		return !resp.Diagnostics.HasError()
	}
	r.apply(ctx, &plan, false, saved, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *QueryPriorityResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state QueryPriorityResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	entityType, name := entityTypes[state.EntityType.ValueString()], state.EntityName.ValueString()
	have, err := r.client.GetQueryPriority(ctx, entityType, name)
	if err != nil {
		if !client.IsNotFound(err) {
			resp.Diagnostics.AddError("Failed to read query priority", err.Error())
		}
		return
	}
	deletes, _ := slotUpdates(nil, slotsFromAPI(have), nil)
	if len(deletes) == 0 {
		return
	}
	if err := r.client.UpdateQueryPriority(ctx, entityType, name, deletes); err != nil && !client.IsNotFound(err) {
		resp.Diagnostics.AddError("Failed to remove query priority", err.Error())
	}
}

func (r *QueryPriorityResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	typ, name, _ := strings.Cut(req.ID, "/")
	if _, ok := entityTypes[typ]; !ok || strings.Count(req.ID, "/") != 1 || !validImportName(name) ||
		(typ == "user" && name != strings.ToLower(name)) {
		resp.Diagnostics.AddError("Invalid import ID",
			fmt.Sprintf("Expected <entity_type>/<entity_name> with entity_type user, team or service_account "+
				"(a user by lowercase email), got %q.", req.ID))
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), req.ID)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("entity_type"), typ)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("entity_name"), name)...)
}

// apply makes the entity's rows exactly the planned slots, then reads them
// back into the model. On create it refuses an entity that already has rows
// (set in the UI, or by another configuration) rather than overwriting
// them, since the plan only showed additions.
func (r *QueryPriorityResource) apply(ctx context.Context, plan *QueryPriorityResourceModel, create bool, saved func() bool, diags *diag.Diagnostics) {
	entityType, name := entityTypes[plan.EntityType.ValueString()], plan.EntityName.ValueString()

	// UMS checks service accounts exist with a substring search
	// (bugzilla#1831), so confirm the exact account here.
	if entityType == client.EntityTypeServiceAccount {
		sa, err := r.client.FindServiceAccount(ctx, name)
		if err != nil {
			diags.AddError("Failed to look up service account", err.Error())
			return
		}
		if sa == nil {
			diags.AddAttributeError(path.Root("entity_name"), "Unknown service account",
				fmt.Sprintf("No service account named %q.", name))
			return
		}
	}

	have, err := r.client.GetQueryPriority(ctx, entityType, name)
	if err != nil {
		diags.AddError("Failed to read query priority", err.Error())
		return
	}
	if create && len(slotsFromAPI(have)) > 0 {
		id := plan.EntityType.ValueString() + "/" + name
		diags.AddError("Query priority already exists",
			fmt.Sprintf("The %s %q already has query priority rows. To manage them, import them with: "+
				"terraform import <address> %q", plan.EntityType.ValueString(), name, id))
		return
	}
	want := slotsFromSet(ctx, plan.Slots, diags)
	if diags.HasError() {
		return
	}
	deletes, writes := slotUpdates(want, slotsFromAPI(have), nil)
	// Save the planned state before the first write: a PUT can take effect
	// and still return an error (lost response), or the delete PUT can
	// succeed and the write PUT fail. Either way the resource is then tracked
	// (tainted) and the next apply reconciles, instead of orphaning rows.
	if (len(deletes) > 0 || len(writes) > 0) && !saved() {
		return
	}
	for i, u := range []client.QuerySlotsUpdate{deletes, writes} {
		if len(u) == 0 {
			continue
		}
		update := r.client.UpdateQueryPriority
		if i == 1 && len(deletes) > 0 {
			// Rows that lose a field were just deleted (a merge PUT can't
			// clear one) and stay missing until this lands: retry it.
			update = r.client.RewriteQueryPriority
		}
		if err := update(ctx, entityType, name, u); err != nil {
			if client.IsNotFound(err) {
				diags.AddAttributeError(path.Root("entity_name"), "Unknown entity",
					fmt.Sprintf("No %s named %q.", plan.EntityType.ValueString(), name))
				return
			}
			diags.AddError("Failed to update query priority", err.Error())
			return
		}
	}

	got, err := r.client.GetQueryPriority(ctx, entityType, name)
	if err != nil {
		diags.AddError("Failed to read query priority after update", err.Error())
		return
	}
	plan.Slots = slotsToSet(slotsFromAPI(got), diags)
}
