package provider

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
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
	_ resource.Resource                   = &RumCustomFacetResource{}
	_ resource.ResourceWithConfigure      = &RumCustomFacetResource{}
	_ resource.ResourceWithImportState    = &RumCustomFacetResource{}
	_ resource.ResourceWithModifyPlan     = &RumCustomFacetResource{}
	_ resource.ResourceWithValidateConfig = &RumCustomFacetResource{}
)

// rumCustomFacetPathRE is rum-query-service's rule for a custom facet's
// path: dot-separated segments of two or more letters, digits and _, each
// starting with a letter or _.
var rumCustomFacetPathRE = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]+(\.[a-zA-Z_][a-zA-Z0-9_]+)*$`)

// rumCustomFacetPrefixRE requires the usr. or context. prefix.
var rumCustomFacetPrefixRE = regexp.MustCompile(`^(usr|context)\.`)

// rumReservedFacetPaths are the paths rum-query-service refuses (its
// reservedUsrPaths): attributes Kloudfuse already shows or uses itself.
var rumReservedFacetPaths = []string{
	"usr.id", "usr.name", "usr.email",
	"context.kf_session_start_ms", "context.kf_view_start_ms", "context.rrweb_has_replay", "context.rrweb_tab_id",
}

// rumCustomFacetMaxLen is the longest json path and friendly name
// rum-query-service accepts.
const rumCustomFacetMaxLen = 255

// rumApplicationRefRE matches an application name a custom facet can be
// keyed by: not blank, no ":" (the json path splits at the first one), and
// no "/" (the json path is the marker key, a path segment that UMS routes
// after decoding).
var rumApplicationRefRE = regexp.MustCompile(`^[^:/]*[^:/\s][^:/]*$`)

// NewRumCustomFacetResource returns the kloudfuse_rum_custom_facet resource.
func NewRumCustomFacetResource() resource.Resource { return &RumCustomFacetResource{} }

// RumCustomFacetResource manages a RUM custom facet in rum-query-service.
type RumCustomFacetResource struct {
	client *client.Client
}

// RumCustomFacetResourceModel is the resource's state.
type RumCustomFacetResourceModel struct {
	ID           types.String `tfsdk:"id"`
	Application  types.String `tfsdk:"application"`
	Path         types.String `tfsdk:"path"`
	FriendlyName types.String `tfsdk:"friendly_name"`
	Managed      types.Bool   `tfsdk:"managed"`
}

func (r *RumCustomFacetResource) Metadata(ctx context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_rum_custom_facet"
}

func (r *RumCustomFacetResource) Schema(ctx context.Context, req resource.SchemaRequest, resp *resource.SchemaResponse) {
	reserved := append([]string(nil), rumReservedFacetPaths...)
	sort.Strings(reserved)
	resp.Schema = schema.Schema{
		MarkdownDescription: "A RUM custom facet: an attribute the RUM SDKs send in the events' `usr` or `context` " +
			"object, made a facet of the RUM explorer under a friendly name, for one application or for all of them. " +
			"The application and the path identify it (its json path `<application>:<path>`); changing either " +
			"replaces it, and the friendly name changes in place.\n\n" +
			"Creating a custom facet whose json path exists fails: import it instead, with the ID " +
			"`<application>:<path>`. Needs the RUM stream.",
		Attributes: map[string]schema.Attribute{
			"managed": managedAttribute(),
			"id": schema.StringAttribute{
				MarkdownDescription: "The json path, `<application>:<path>`, and the import ID.",
				Computed:            true,
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"application": schema.StringAttribute{
				MarkdownDescription: "Name of the RUM application the facet is for, for example " +
					"`kloudfuse_rum_application.web.name`, or `*` for a facet of every application. Kloudfuse doesn't " +
					"check the application exists. Must not be blank or contain `:` or `/`. Changing it replaces the facet.",
				Required:      true,
				Validators:    []validator.String{stringvalidator.RegexMatches(rumApplicationRefRE, `must not be blank or contain ":" or "/"`)},
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"path": schema.StringAttribute{
				MarkdownDescription: "The attribute's path in the event, starting with `usr.` or `context.`, for " +
					"example `context.work.city`: dot-separated segments of at least two letters, digits or `_`, " +
					"not starting with a digit. These are reserved: `" + strings.Join(reserved, "`, `") + "`. " +
					"Changing it replaces the facet.",
				Required: true,
				Validators: []validator.String{
					stringvalidator.RegexMatches(rumCustomFacetPrefixRE, "must start with usr. or context."),
					stringvalidator.RegexMatches(rumCustomFacetPathRE, "must be dot-separated segments of at least two "+
						"letters, digits or _, each starting with a letter or _"),
					stringvalidator.NoneOf(rumReservedFacetPaths...),
				},
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"friendly_name": schema.StringAttribute{
				MarkdownDescription: "The name the facet is shown under, at most 255 bytes.",
				Required:            true,
				Validators:          []validator.String{stringvalidator.LengthAtLeast(1), maxBytes(rumCustomFacetMaxLen)},
			},
		},
	}
}

// ValidateConfig checks the json path's length (the application and the
// path together).
func (r *RumCustomFacetResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var app, p types.String
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, path.Root("application"), &app)...)
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, path.Root("path"), &p)...)
	if resp.Diagnostics.HasError() || app.IsNull() || app.IsUnknown() || p.IsNull() || p.IsUnknown() {
		return
	}
	if key := client.RumCustomFacetKey(app.ValueString(), p.ValueString()); len(key) > rumCustomFacetMaxLen {
		resp.Diagnostics.AddAttributeError(path.Root("path"), "Custom facet json path too long",
			fmt.Sprintf("The json path %q is %d bytes; Kloudfuse accepts at most %d.", key, len(key), rumCustomFacetMaxLen))
	}
}

func (r *RumCustomFacetResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() {
		return
	}
	requireAvailable(ctx, r.client, "kloudfuse_rum_custom_facet", kindResource, &resp.Diagnostics)
}

func (r *RumCustomFacetResource) Configure(ctx context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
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

// key is the facet's json path.
func (m *RumCustomFacetResourceModel) key() string {
	return client.RumCustomFacetKey(m.Application.ValueString(), m.Path.ValueString())
}

func (r *RumCustomFacetResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan RumCustomFacetResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	key := plan.key()
	existing, err := r.client.GetRumCustomFacet(ctx, key)
	if err != nil {
		resp.Diagnostics.AddError("Failed to create RUM custom facet", err.Error())
		return
	}
	if existing != nil {
		resp.Diagnostics.AddError("RUM custom facet already exists",
			fmt.Sprintf("The custom facet %q already exists (friendly name %q). Import it instead: terraform import <address> '%s'.",
				key, existing.FriendlyName, key))
		return
	}
	cf, err := r.client.AddRumCustomFacet(ctx, key, plan.FriendlyName.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Failed to create RUM custom facet", rumWriteError(err))
		return
	}
	plan.ID = types.StringValue(key)
	plan.FriendlyName = types.StringValue(cf.FriendlyName)
	plan.Managed = lockAfterCreate(ctx, r.client, client.ManagedTypeRumCustomFacet, key, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *RumCustomFacetResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state RumCustomFacetResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	cf, err := r.client.GetRumCustomFacet(ctx, state.ID.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Failed to read RUM custom facet", err.Error())
		return
	}
	if cf == nil {
		resp.State.RemoveResource(ctx)
		return
	}
	app, p, ok := strings.Cut(cf.JSONPath, ":")
	if !ok {
		resp.Diagnostics.AddError("Unexpected RUM custom facet", fmt.Sprintf("rum-query-service answered json path %q, with no \":\".", cf.JSONPath))
		return
	}
	state.ID = types.StringValue(cf.JSONPath)
	state.Application = types.StringValue(app)
	state.Path = types.StringValue(p)
	state.FriendlyName = types.StringValue(cf.FriendlyName)
	state.Managed = readLocked(ctx, r.client, client.ManagedTypeRumCustomFacet, cf.JSONPath, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *RumCustomFacetResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state RumCustomFacetResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	key := state.ID.ValueString()
	plan.ID = state.ID
	if fn := plan.FriendlyName.ValueString(); fn != state.FriendlyName.ValueString() {
		if _, err := r.client.UpdateRumCustomFacet(ctx, key, fn); err != nil {
			if client.IsGraphQLNotFound(err) {
				resp.Diagnostics.AddError("RUM custom facet not found",
					fmt.Sprintf("RUM custom facet %s was deleted outside Terraform. The next plan recreates it.", key))
				return
			}
			resp.Diagnostics.AddError("Failed to update RUM custom facet", rumWriteError(err))
			return
		}
	}
	plan.Managed = lockObject(ctx, r.client, client.ManagedTypeRumCustomFacet, key, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *RumCustomFacetResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state RumCustomFacetResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	key := state.ID.ValueString()
	if err := r.client.DeleteRumCustomFacet(ctx, key); err != nil {
		resp.Diagnostics.AddError("Failed to delete RUM custom facet", rumWriteError(err))
		return
	}
	if err := r.client.DetachManagedObject(ctx, client.ManagedTypeRumCustomFacet, key); err != nil {
		resp.Diagnostics.AddWarning("Failed to remove the RUM custom facet's Managed by Terraform marker",
			fmt.Sprintf("RUM custom facet %s was deleted, but its marker in user-mgmt-service wasn't removed: %s", key, err))
	}
}

// ImportState takes the json path "<application>:<path>", split at the
// first ":": application names can't contain one.
func (r *RumCustomFacetResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	app, p, ok := strings.Cut(req.ID, ":")
	if !ok || !rumApplicationRefRE.MatchString(app) || p == "" || strings.Contains(p, "/") {
		resp.Diagnostics.AddError("Invalid import ID",
			fmt.Sprintf("Expected a custom facet's json path \"<application>:<path>\" (\"*\" as the application for a "+
				"global facet), with no \"/\", got %q.", req.ID))
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), req.ID)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("application"), app)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("path"), p)...)
}

// maxBytes caps a string's UTF-8 length in bytes: rum-query-service checks
// len(), not characters (stringvalidator.LengthAtMost counts characters).
type maxBytes int

func (m maxBytes) Description(context.Context) string {
	return fmt.Sprintf("at most %d bytes (UTF-8)", int(m))
}

func (m maxBytes) MarkdownDescription(ctx context.Context) string { return m.Description(ctx) }

func (m maxBytes) ValidateString(_ context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	if n := len(req.ConfigValue.ValueString()); n > int(m) {
		resp.Diagnostics.AddAttributeError(req.Path, "Value too long",
			fmt.Sprintf("Must be at most %d bytes (UTF-8); this is %d bytes.", int(m), n))
	}
}
