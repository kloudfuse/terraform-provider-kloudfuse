package provider

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

var (
	_ resource.Resource                = &ServiceAccountTokenResource{}
	_ resource.ResourceWithModifyPlan  = &ServiceAccountTokenResource{}
	_ resource.ResourceWithConfigure   = &ServiceAccountTokenResource{}
	_ resource.ResourceWithImportState = &ServiceAccountTokenResource{}
)

// NewServiceAccountTokenResource returns the kloudfuse_service_account_token
// resource.
func NewServiceAccountTokenResource() resource.Resource {
	return &ServiceAccountTokenResource{}
}

// ServiceAccountTokenResource manages a service account token.
type ServiceAccountTokenResource struct {
	client *client.Client
}

// ServiceAccountTokenResourceModel is the resource's state.
type ServiceAccountTokenResourceModel struct {
	ID             types.String `tfsdk:"id"`
	ServiceAccount types.String `tfsdk:"service_account"`
	Name           types.String `tfsdk:"name"`
	SecondsToLive  types.Int64  `tfsdk:"seconds_to_live"`
	Key            types.String `tfsdk:"key"`
	Expiration     types.String `tfsdk:"expiration"`
	HasExpired     types.Bool   `tfsdk:"has_expired"`
	TokenID        types.Int64  `tfsdk:"token_id"`
	AccountID      types.Int64  `tfsdk:"service_account_id"`
}

func (r *ServiceAccountTokenResource) Metadata(ctx context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_service_account_token"
}

func (r *ServiceAccountTokenResource) Schema(ctx context.Context, req resource.SchemaRequest, resp *resource.SchemaResponse) {
	replace := []planmodifier.String{stringplanmodifier.RequiresReplace()}
	resp.Schema = schema.Schema{
		MarkdownDescription: "An API token for a service account. The secret `key` is only returned when the token " +
			"is created, so it is kept in Terraform state: use an encrypted remote state backend. Changing any " +
			"argument creates a new token (and a new key).",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				MarkdownDescription: "`<service_account>/<name>`.",
				Computed:            true,
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"service_account": schema.StringAttribute{
				MarkdownDescription: "Name of the service account the token belongs to.",
				Required:            true,
				PlanModifiers:       replace,
				Validators:          nameNoSlashTrimmed,
			},
			"name": schema.StringAttribute{
				MarkdownDescription: "Token name, unique within the service account.",
				Required:            true,
				PlanModifiers:       replace,
				Validators:          nameNoSlashTrimmed,
			},
			"seconds_to_live": schema.Int64Attribute{
				MarkdownDescription: "Lifetime in seconds. Leave unset for a token that doesn't expire. The API doesn't " +
					"return it, so after an import the token is kept only if its actual lifetime (from its creation and " +
					"expiry times) matches; otherwise it is replaced.",
				Optional: true,
				PlanModifiers: []planmodifier.Int64{int64planmodifier.RequiresReplaceIf(
					ttlRequiresReplace,
					"Changing it creates a new token, except right after import.",
					"Changing it creates a new token, except right after import.",
				)},
				Validators: []validator.Int64{int64validator.AtLeast(1)},
			},
			"key": schema.StringAttribute{
				MarkdownDescription: "The token secret (`glsa_…`), used as `Authorization: Bearer <key>` and as the " +
					"provider's `token`. Empty for imported tokens, since the key can't be read back.",
				Computed:      true,
				Sensitive:     true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"expiration": schema.StringAttribute{
				MarkdownDescription: "When the token expires (RFC 3339), or empty if it doesn't.",
				Computed:            true,
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"token_id": schema.Int64Attribute{
				MarkdownDescription: "Grafana's id for the token. If the token is replaced outside Terraform, the id " +
					"changes and `key` is cleared, since the new token's key can't be read.",
				Computed:      true,
				PlanModifiers: []planmodifier.Int64{int64planmodifier.UseStateForUnknown()},
			},
			"service_account_id": schema.Int64Attribute{
				MarkdownDescription: "Grafana's id for the service account the token belongs to.",
				Computed:            true,
				PlanModifiers:       []planmodifier.Int64{int64planmodifier.UseStateForUnknown()},
			},
			"has_expired": schema.BoolAttribute{
				MarkdownDescription: "Whether the token has expired. Terraform doesn't replace expired tokens on its own; " +
					"taint the resource or change `name` to rotate.",
				Computed: true,
			},
		},
	}
}

// ModifyPlan refuses to plan the resource if the install reports it as
// unavailable. Destroy plans are always allowed.
func (r *ServiceAccountTokenResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() {
		return
	}
	requireAvailable(ctx, r.client, "kloudfuse_service_account_token", kindResource, &resp.Diagnostics)
}

func (r *ServiceAccountTokenResource) Configure(ctx context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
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

func (r *ServiceAccountTokenResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan ServiceAccountTokenResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	saName, tokenName := plan.ServiceAccount.ValueString(), plan.Name.ValueString()

	sa := r.checkAccount(ctx, saName, &resp.Diagnostics)
	if sa == nil {
		return
	}
	tokens, err := r.client.ListServiceAccountTokens(ctx, saName)
	if err != nil {
		resp.Diagnostics.AddError("Failed to list tokens", err.Error())
		return
	}
	for _, t := range tokens {
		if t.Name == tokenName {
			resp.Diagnostics.AddError("Token already exists",
				fmt.Sprintf("Service account %q already has a token named %q. Its key can't be read back, so pick another "+
					"name, or delete that token first.", saName, tokenName))
			return
		}
	}

	created, err := r.client.CreateServiceAccountToken(ctx, saName, tokenName, plan.SecondsToLive.ValueInt64())
	if err != nil {
		resp.Diagnostics.AddError("Failed to create token", err.Error())
		return
	}

	// The key is only returned now: save it before anything else can fail.
	plan.ID = types.StringValue(saName + "/" + tokenName)
	plan.Key = types.StringValue(created.Key)
	plan.Expiration = types.StringValue("")
	plan.HasExpired = types.BoolValue(false)
	plan.TokenID = types.Int64Value(created.ID)
	plan.AccountID = types.Int64Value(sa.LocalGrafanaID)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}

	if found, ok, _ := r.readInto(ctx, &plan, &resp.Diagnostics); ok && found {
		resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
	}
}

func (r *ServiceAccountTokenResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state ServiceAccountTokenResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	found, ok, observedTTL := r.readInto(ctx, &state, &resp.Diagnostics)
	if !ok {
		return
	}
	if !found {
		resp.State.RemoveResource(ctx)
		return
	}
	// Right after import, remember the token's actual lifetime so the plan can
	// tell whether the configured seconds_to_live matches it.
	if raw, d := req.Private.GetKey(ctx, privateKeyImported); !d.HasError() && string(raw) == "true" {
		resp.Diagnostics.Append(resp.Private.SetKey(ctx, privateKeyObservedTTL,
			[]byte(strconv.FormatInt(observedTTL, 10)))...)
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

// Update has nothing to change on the server: every argument forces a new
// token, except recording seconds_to_live right after an import.
func (r *ServiceAccountTokenResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state ServiceAccountTokenResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	// Server-side values stay as last read; only the recorded TTL changes
	// (the one in-place update: after import, see ttlRequiresReplace).
	state.SecondsToLive = plan.SecondsToLive
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
	resp.Diagnostics.Append(resp.Private.SetKey(ctx, privateKeyImported, nil)...)
	resp.Diagnostics.Append(resp.Private.SetKey(ctx, privateKeyObservedTTL, nil)...)
}

func (r *ServiceAccountTokenResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state ServiceAccountTokenResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	saName := state.ServiceAccount.ValueString()

	sa, err := r.client.FindServiceAccount(ctx, saName)
	if err != nil {
		resp.Diagnostics.AddError("Failed to look up service account", err.Error())
		return
	}
	if sa == nil {
		return // the account (and with it the token) is gone
	}
	if err := r.client.CheckResolves(ctx, sa); err != nil {
		resp.Diagnostics.AddError("Unsafe service account name", err.Error())
		return
	}
	if err := r.client.DeleteServiceAccountToken(ctx, saName, state.Name.ValueString()); err != nil && !client.IsNotFound(err) {
		resp.Diagnostics.AddError("Failed to delete token", err.Error())
	}
}

func (r *ServiceAccountTokenResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	sa, token, _ := strings.Cut(req.ID, "/")
	if strings.Count(req.ID, "/") != 1 || !validImportName(sa) || !validImportName(token) {
		resp.Diagnostics.AddError("Invalid import ID",
			fmt.Sprintf("Expected <service_account>/<token_name>, each non-empty, without \"/\" or surrounding "+
				"whitespace, and not \".\" or \"..\", got %q.", req.ID))
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), req.ID)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("service_account"), sa)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("name"), token)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("key"), "")...)
	resp.Diagnostics.Append(resp.Private.SetKey(ctx, privateKeyImported, []byte(`true`))...)
}

// checkAccount returns the account if it exists and UMS resolves its name to
// it; otherwise it adds an error and returns nil.
func (r *ServiceAccountTokenResource) checkAccount(ctx context.Context, saName string, diags *diag.Diagnostics) *client.ServiceAccount {
	sa, err := r.client.FindServiceAccount(ctx, saName)
	if err != nil {
		diags.AddError("Failed to look up service account", err.Error())
		return nil
	}
	if sa == nil {
		diags.AddAttributeError(path.Root("service_account"), "Unknown service account",
			fmt.Sprintf("No service account named %q.", saName))
		return nil
	}
	if err := r.client.CheckResolves(ctx, sa); err != nil {
		diags.AddError("Unsafe service account name", err.Error())
		return nil
	}
	return sa
}

// readInto refreshes expiration fields. found is false if the account or
// token no longer exists; ok is false on error. observedTTL is the token's
// actual lifetime in seconds (0 = never expires).
func (r *ServiceAccountTokenResource) readInto(ctx context.Context, m *ServiceAccountTokenResourceModel, diags *diag.Diagnostics) (found, ok bool, observedTTL int64) {
	saName, tokenName := m.ServiceAccount.ValueString(), m.Name.ValueString()

	sa, err := r.client.FindServiceAccount(ctx, saName)
	if err != nil {
		diags.AddError("Failed to look up service account", err.Error())
		return false, false, 0
	}
	if sa == nil {
		return false, true, 0
	}
	if err := r.client.CheckResolves(ctx, sa); err != nil {
		diags.AddError("Unsafe service account name", err.Error())
		return false, false, 0
	}
	tokens, err := r.client.ListServiceAccountTokens(ctx, saName)
	if err != nil {
		diags.AddError("Failed to list tokens", err.Error())
		return false, false, 0
	}
	for _, t := range tokens {
		if t.Name != tokenName {
			continue
		}
		m.ID = types.StringValue(saName + "/" + tokenName)
		m.Expiration = types.StringValue("")
		if t.Expiration != nil {
			m.Expiration = types.StringValue(t.Expiration.UTC().Format(time.RFC3339))
		}
		m.HasExpired = types.BoolValue(t.HasExpired)
		if t.Expiration != nil && !t.Created.IsZero() {
			observedTTL = int64(t.Expiration.Sub(t.Created).Round(time.Second) / time.Second)
		}
		if m.Key.IsNull() || m.Key.IsUnknown() {
			m.Key = types.StringValue("")
		}
		// A different token or account under the same names means it was
		// replaced outside Terraform: the key in state no longer works.
		replaced := (knownInt(m.TokenID) && m.TokenID.ValueInt64() != t.ID) ||
			(knownInt(m.AccountID) && m.AccountID.ValueInt64() != sa.LocalGrafanaID)
		if replaced && m.Key.ValueString() != "" {
			m.Key = types.StringValue("")
			diags.AddWarning("Token replaced outside Terraform",
				fmt.Sprintf("Token %q of service account %q was recreated outside Terraform, so the key in state no longer "+
					"works and has been cleared. To get a usable key from Terraform, replace it: "+
					"terraform apply -replace=<address>", tokenName, saName))
		}
		m.TokenID = types.Int64Value(t.ID)
		m.AccountID = types.Int64Value(sa.LocalGrafanaID)
		return true, true, observedTTL
	}
	return false, true, 0
}

func knownInt(v types.Int64) bool { return !v.IsNull() && !v.IsUnknown() }

// validImportName applies the schema's name rules to an import ID part.
func validImportName(s string) bool {
	return s != "" && len(s) <= 190 && strings.TrimSpace(s) == s && !isDotSegment(s)
}

// privateKeyImported marks a token imported since its last apply: the API
// doesn't return seconds_to_live, so its first configured value is recorded
// in place rather than forcing a new token.
const privateKeyImported = "imported"

// privateKeyObservedTTL holds an imported token's actual lifetime in seconds
// (0 = never expires), derived from its created and expiration times.
const privateKeyObservedTTL = "observed_ttl"

// ttlTolerance absorbs rounding between a token's created and expiration
// timestamps.
const ttlTolerance = 5

func ttlRequiresReplace(ctx context.Context, req planmodifier.Int64Request, resp *int64planmodifier.RequiresReplaceIfFuncResponse) {
	resp.RequiresReplace = true
	if !req.StateValue.IsNull() || req.PlanValue.IsNull() || req.PlanValue.IsUnknown() {
		return
	}
	if raw, d := req.Private.GetKey(ctx, privateKeyImported); d.HasError() || string(raw) != "true" {
		return
	}
	// Just imported: keep the token only if it really has the configured
	// lifetime; otherwise replace it so state doesn't claim a lifetime the
	// credential lacks.
	raw, d := req.Private.GetKey(ctx, privateKeyObservedTTL)
	if d.HasError() || len(raw) == 0 {
		return
	}
	observed, err := strconv.ParseInt(string(raw), 10, 64)
	if err != nil || observed == 0 {
		return
	}
	diff := req.PlanValue.ValueInt64() - observed
	if diff >= -ttlTolerance && diff <= ttlTolerance {
		resp.RequiresReplace = false
	}
}
