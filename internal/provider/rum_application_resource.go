package provider

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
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
	_ resource.Resource                = &RumApplicationResource{}
	_ resource.ResourceWithConfigure   = &RumApplicationResource{}
	_ resource.ResourceWithImportState = &RumApplicationResource{}
	_ resource.ResourceWithModifyPlan  = &RumApplicationResource{}
)

// rumApplicationTypes are the types RUM > Applications offers.
var rumApplicationTypes = []string{"web", "flutter", "ios", "android", "react-native"}

// uuidRE matches a UUID, the form of the application ids rum-query-service
// generates.
var uuidRE = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// rumApplicationNameRE matches a name rum-query-service accepts: not blank,
// no ":" (custom facets are keyed "<application>:<path>").
var rumApplicationNameRE = regexp.MustCompile(`^[^:]*[^:\s][^:]*$`)

// NewRumApplicationResource returns the kloudfuse_rum_application resource.
func NewRumApplicationResource() resource.Resource { return &RumApplicationResource{} }

// RumApplicationResource manages a RUM application in rum-query-service.
type RumApplicationResource struct {
	client *client.Client
}

// RumApplicationResourceModel is the resource's state.
type RumApplicationResourceModel struct {
	ID              types.String `tfsdk:"id"`
	Name            types.String `tfsdk:"name"`
	Type            types.String `tfsdk:"type"`
	CollectClientIP types.Bool   `tfsdk:"collect_client_ip"`
	ClientToken     types.String `tfsdk:"client_token"`
	Managed         types.Bool   `tfsdk:"managed"`
}

func (r *RumApplicationResource) Metadata(ctx context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_rum_application"
}

func (r *RumApplicationResource) Schema(ctx context.Context, req resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "A RUM application, as RUM > Applications creates it: what the RUM SDKs report as, " +
			"with the `id` and `client_token` they are configured with. Only `collect_client_ip` can change in " +
			"place; a new `name` or `type` replaces the application, which gives it a new id and client token, " +
			"so every SDK using it must be reconfigured.\n\n" +
			"Destroying an application deletes only its configuration (its id, client token and settings): the RUM " +
			"events already ingested for it, and its custom facets, stay. A replacement or an accidental destroy " +
			"can't bring the id and client token back, so consider `lifecycle { prevent_destroy = true }` on an " +
			"application that SDKs are deployed with.\n\n" +
			"Creating an application whose name is taken fails: import it instead, by id or by name. Needs the " +
			"RUM stream.",
		Attributes: map[string]schema.Attribute{
			"managed": managedAttribute(),
			"id": schema.StringAttribute{
				MarkdownDescription: "The application id (a UUID Kloudfuse generates): the SDKs' `applicationId`, " +
					"and the import ID.",
				Computed:      true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"name": schema.StringAttribute{
				MarkdownDescription: "Name of the application, unique among RUM applications; the SDKs report it as " +
					"the service. Must not be blank, contain `:`, or be `*` (which names the global custom facets). " +
					"Changing it replaces the application.",
				Required: true,
				Validators: []validator.String{
					stringvalidator.RegexMatches(rumApplicationNameRE, `must not be blank or contain ":"`),
					stringvalidator.NoneOf(client.RumGlobalApplication),
				},
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"type": schema.StringAttribute{
				MarkdownDescription: "The platform. RUM > Applications offers `" + strings.Join(rumApplicationTypes, "`, `") +
					"`; Kloudfuse accepts any value, so an application created with another type (by an older release) " +
					"can still be imported. Changing it replaces the application.",
				Required:      true,
				Validators:    []validator.String{stringvalidator.LengthAtLeast(1)},
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"collect_client_ip": schema.BoolAttribute{
				MarkdownDescription: "Whether Kloudfuse keeps the client IP address of the events it receives. " +
					"Defaults to `true`, as in the UI.",
				Optional: true,
				Computed: true,
				Default:  booldefault.StaticBool(true),
			},
			"client_token": schema.StringAttribute{
				MarkdownDescription: "The client token the SDKs send (`pub...`). It is public, embedded in the " +
					"application's pages, so it isn't marked sensitive.",
				Computed:      true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
		},
	}
}

func (r *RumApplicationResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() {
		return
	}
	requireAvailable(ctx, r.client, "kloudfuse_rum_application", kindResource, &resp.Diagnostics)
}

func (r *RumApplicationResource) Configure(ctx context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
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

// rumWriteError is a rum-query-service write's error detail. The lock's
// refusal can only reach the provider if something on the way drops its
// managed-by header.
func rumWriteError(err error) string {
	if client.IsConfigManagedByTerraform(err) {
		return err.Error() + "\n\nThe object is locked as Managed by Terraform, and the request reached " +
			"rum-query-service without the provider's X-Kloudfuse-Managed-By header. Check that no proxy between " +
			"Terraform and Kloudfuse strips it."
	}
	return err.Error()
}

func (m *RumApplicationResourceModel) apply(a *client.RumApplication) {
	m.ID = types.StringValue(a.ID)
	m.Name = types.StringValue(a.Name)
	m.Type = types.StringValue(a.Type)
	m.CollectClientIP = types.BoolValue(a.CollectClientIP)
	m.ClientToken = types.StringValue(a.ClientToken)
}

// rumApplicationsNamed returns the applications with the name.
func rumApplicationsNamed(apps []client.RumApplication, name string) []client.RumApplication {
	var out []client.RumApplication
	for _, a := range apps {
		if a.Name == name {
			out = append(out, a)
		}
	}
	return out
}

func rumApplicationIDs(apps []client.RumApplication) string {
	ids := make([]string, len(apps))
	for i, a := range apps {
		ids[i] = a.ID
	}
	return strings.Join(ids, ", ")
}

func (r *RumApplicationResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan RumApplicationResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	name := plan.Name.ValueString()
	// Releases before the name conflict check add a second application
	// with the name.
	apps, err := r.client.ListRumApplications(ctx)
	if err != nil {
		resp.Diagnostics.AddError("Failed to create RUM application", err.Error())
		return
	}
	if same := rumApplicationsNamed(apps, name); len(same) > 0 {
		resp.Diagnostics.AddError("RUM application already exists",
			fmt.Sprintf("A RUM application named %q already exists (id %s). Import it instead: terraform import <address> '%s'.",
				name, rumApplicationIDs(same), same[0].ID))
		return
	}
	app, err := r.client.AddRumApplication(ctx, name, plan.Type.ValueString(), plan.CollectClientIP.ValueBool())
	if err != nil {
		if client.IsGraphQLConflict(err) {
			resp.Diagnostics.AddError("RUM application already exists",
				fmt.Sprintf("%s. Import it instead: terraform import <address> '%s'.", err, name))
			return
		}
		resp.Diagnostics.AddError("Failed to create RUM application", rumWriteError(err))
		return
	}
	plan.apply(app)
	plan.Managed = lockAfterCreate(ctx, r.client, client.ManagedTypeRumApplication, app.ID, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *RumApplicationResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state RumApplicationResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	app, err := r.client.GetRumApplication(ctx, state.ID.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Failed to read RUM application", err.Error())
		return
	}
	if app == nil {
		resp.State.RemoveResource(ctx)
		return
	}
	state.apply(app)
	state.Managed = readLocked(ctx, r.client, client.ManagedTypeRumApplication, app.ID, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *RumApplicationResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state RumApplicationResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	id := state.ID.ValueString()
	plan.ID, plan.ClientToken = state.ID, state.ClientToken
	if want := plan.CollectClientIP.ValueBool(); want != state.CollectClientIP.ValueBool() {
		app, err := r.client.UpdateRumApplication(ctx, id, want)
		if err != nil {
			if client.IsGraphQLNotFound(err) {
				resp.Diagnostics.AddError("RUM application not found",
					fmt.Sprintf("RUM application %s was deleted outside Terraform. The next plan recreates it.", id))
				return
			}
			resp.Diagnostics.AddError("Failed to update RUM application", rumWriteError(err))
			return
		}
		plan.apply(app)
	}
	plan.Managed = lockObject(ctx, r.client, client.ManagedTypeRumApplication, id, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *RumApplicationResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state RumApplicationResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	id := state.ID.ValueString()
	if err := r.client.DeleteRumApplication(ctx, id); err != nil {
		resp.Diagnostics.AddError("Failed to delete RUM application", rumWriteError(err))
		return
	}
	if err := r.client.DetachManagedObject(ctx, client.ManagedTypeRumApplication, id); err != nil {
		resp.Diagnostics.AddWarning("Failed to remove the RUM application's Managed by Terraform marker",
			fmt.Sprintf("RUM application %s was deleted, but its marker in user-mgmt-service wasn't removed: %s", id, err))
	}
}

// ImportState takes the application id, or its name. The applications are
// listed once: an exact id match wins (any name, even a UUID-shaped one, is
// valid, so an id-looking import ID may still be a name), then an exact name
// match.
func (r *RumApplicationResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	id := req.ID
	if strings.TrimSpace(id) == "" {
		resp.Diagnostics.AddError("Invalid import ID", "Expected a RUM application's id or name, got \"\".")
		return
	}
	if r.client == nil {
		resp.Diagnostics.AddError("Provider not configured", "Importing a RUM application needs the provider configured.")
		return
	}
	apps, err := r.client.ListRumApplications(ctx)
	if err != nil {
		resp.Diagnostics.AddError("Failed to list RUM applications", err.Error())
		return
	}
	for _, a := range apps {
		if a.ID == id {
			resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), id)...)
			return
		}
	}
	same := rumApplicationsNamed(apps, id)
	switch len(same) {
	case 0:
		resp.Diagnostics.AddError("RUM application not found",
			fmt.Sprintf("No RUM application has the id or name %q.", id))
		return
	case 1:
		id = same[0].ID
	default:
		resp.Diagnostics.AddError("RUM application name is ambiguous",
			fmt.Sprintf("%d RUM applications are named %q (ids %s): import one by its id.", len(same), id, rumApplicationIDs(same)))
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), id)...)
}
