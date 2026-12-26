package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/boolplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringdefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

var (
	_ resource.Resource                   = &IngestKeyResource{}
	_ resource.ResourceWithConfigure      = &IngestKeyResource{}
	_ resource.ResourceWithImportState    = &IngestKeyResource{}
	_ resource.ResourceWithModifyPlan     = &IngestKeyResource{}
	_ resource.ResourceWithValidateConfig = &IngestKeyResource{}
)

// config-mgmt-service's limits (internal/resolver/validation.go), which
// firebird's auth key form (authKeyValidation.ts) repeats.
const (
	ingestKeyDisplayNameMax = 128
	ingestKeyTokenNameMax   = 64
	ingestKeyLabelsMax      = 64
	ingestKeyLabelValueMax  = 1024
	ingestKeyDefaultToken   = "terraform"
)

var (
	// ingestKeyLabelNameRE is config-mgmt-service's labelNameRegex.
	ingestKeyLabelNameRE = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)
	// ingestKeyIDRE is an auth key id: a UUID (the auth_key_labels id column).
	ingestKeyIDRE = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
)

// NewIngestKeyResource returns the kloudfuse_ingest_key resource.
func NewIngestKeyResource() resource.Resource { return &IngestKeyResource{} }

// IngestKeyResource manages an ingest key (config-mgmt-service's auth key
// label) and the token it's created with.
type IngestKeyResource struct {
	client *client.Client
}

// IngestKeyResourceModel is the resource's state.
type IngestKeyResourceModel struct {
	ID             types.String `tfsdk:"id"`
	DisplayName    types.String `tfsdk:"display_name"`
	Labels         types.Map    `tfsdk:"labels"`
	Enabled        types.Bool   `tfsdk:"enabled"`
	TokenName      types.String `tfsdk:"token_name"`
	TokenExpiresAt types.String `tfsdk:"token_expires_at"`
	Token          types.String `tfsdk:"token"`
	TokenID        types.String `tfsdk:"token_id"`
	Managed        types.Bool   `tfsdk:"managed"`
	OAuthClients   types.Set    `tfsdk:"oauth_clients"`
	CreateToken    types.Bool   `tfsdk:"create_token"`
}

// ingestOAuthClientModel is one of oauth_clients.
type ingestOAuthClientModel struct {
	Issuer   types.String `tfsdk:"issuer"`
	ClientID types.String `tfsdk:"client_id"`
}

var ingestOAuthClientType = types.ObjectType{AttrTypes: map[string]attr.Type{
	"issuer": types.StringType, "client_id": types.StringType,
}}

func (r *IngestKeyResource) Metadata(ctx context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_ingest_key"
}

func (r *IngestKeyResource) Schema(ctx context.Context, req resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "An ingest key (Admin > Ingest Auth/API Keys): a key that authenticates data ingestion, whose " +
			"labels are stamped onto every data point ingested with it. Terraform creates the key with one token and " +
			"keeps the token's secret in state as `token` (sensitive: use an encrypted remote state backend), since " +
			"Kloudfuse keeps only its hash and never returns it. The lock also blocks adding or deleting tokens in the " +
			"UI (an admin can detach the key first), and tokens other than Terraform's aren't modelled. To rotate the " +
			"token, change `token_name` or `token_expires_at`: Terraform adds a new token to the key, then deletes the " +
			"old one, all in the same apply, so the key, its labels and its other tokens stay, and data sent with the old " +
			"token is refused from then on, before senders can have the new one. To rotate without that gap, run two " +
			"keys side by side: add a second `kloudfuse_ingest_key` with the same `labels` and a new `display_name` " +
			"(display names are unique) and apply, so both tokens work; move the senders to the new key's `token`; then " +
			"remove the old key from the configuration and apply. The new key has a new id, so update anything that " +
			"matches the old one (such as a rate-control label rule on `api_key`). Replacing the resource " +
			"(`terraform apply -replace=...`) instead deletes the key with all its tokens, and creates a new key with a " +
			"new id. Keys " +
			"defined in the operator's YAML configuration are read-only and can't be imported.",
		Attributes: map[string]schema.Attribute{
			"managed": managedAttribute(),
			"id": schema.StringAttribute{
				MarkdownDescription: "The key's id (a UUID), and its import ID.",
				Computed:            true,
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"display_name": schema.StringAttribute{
				MarkdownDescription: "Name, unique among ingest keys (ignoring case). Kloudfuse saves it in lowercase, " +
					"so write it in lowercase, without surrounding spaces; at most 128 characters. A name that a key in the " +
					"YAML configuration also has takes precedence over it at ingestion, making the YAML key's labels " +
					"ineffective (the plan warns).",
				Required: true,
			},
			"labels": schema.MapAttribute{
				MarkdownDescription: "Labels stamped onto every data point ingested with the key. Names are letters, digits " +
					"and underscores, not starting with a digit or `__`; at most 64 labels, values at most 1024 characters.",
				Optional:    true,
				ElementType: types.StringType,
			},
			"enabled": schema.BoolAttribute{
				MarkdownDescription: "Whether data may be ingested with the key. `false` refuses every token of the key " +
					"at the ingester. Defaults to `true`. A new key is created enabled and then disabled.",
				Optional: true,
				Computed: true,
				Default:  booldefault.StaticBool(true),
			},
			"token_name": schema.StringAttribute{
				MarkdownDescription: "Name of the token Terraform creates with the key. Defaults to `terraform`. At most 64 " +
					"characters, without surrounding spaces. Changing it rotates the token: a new token is added to the " +
					"key, then the old one is deleted, in the same apply (see the resource description for a rotation without a gap). After an import it's only recorded, since Terraform didn't create " +
					"the key's tokens.",
				Optional: true,
				Computed: true,
				Default:  stringdefault.StaticString(ingestKeyDefaultToken),
			},
			"token_expires_at": schema.StringAttribute{
				MarkdownDescription: "When the token expires (RFC 3339, for example `2027-06-30T00:00:00Z`), in the future " +
					"when the key is created or the token rotated. Unset, the token doesn't expire. Terraform doesn't replace an expired token " +
					"on its own. Changing it rotates the token (a new token is added, then the old one deleted), except " +
					"after an import, when it's only recorded.",
				Optional: true,
			},
			"token": schema.StringAttribute{
				MarkdownDescription: "The token's secret (`kf_` and 64 hex digits), generated by Kloudfuse when the key " +
					"is created or its token rotated. Use it to send data with the key. Null after an import, since Kloudfuse never returns it, " +
					"and cleared if the token is deleted outside Terraform.",
				Computed:      true,
				Sensitive:     true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"token_id": schema.StringAttribute{
				MarkdownDescription: "Id of the token Terraform created with the key. Null after an import.",
				Computed:            true,
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"create_token": schema.BoolAttribute{
				MarkdownDescription: "Whether Terraform creates a token with the key. `false` makes a key that only `oauth_clients` " +
					"can send with; `token` and `token_id` are then null. Unset is `true`. Changing it replaces the key, except " +
					"after an import, when it's only recorded.",
				Optional: true,
				PlanModifiers: []planmodifier.Bool{boolplanmodifier.RequiresReplaceIf(ingestKeyCreateTokenReplaces,
					"Changing whether the key has a Terraform-created token replaces it.",
					"Changing whether the key has a Terraform-created token replaces it.")},
			},
			"oauth_clients": schema.SetNestedAttribute{
				MarkdownDescription: "OAuth clients (such as Okta applications) whose data, sent to `/ingester/oauth2`, gets the " +
					"key's labels and rate limits. A client can be on one key only. To move one to another key, remove it, " +
					"apply, then add it there. Every client of the key is managed: one that isn't listed is removed. " +
					"Never put the client's secret here. Needs a Kloudfuse release with OAuth clients on ingest keys.",
				Optional: true,
				NestedObject: schema.NestedAttributeObject{Attributes: map[string]schema.Attribute{
					"issuer": schema.StringAttribute{
						MarkdownDescription: "The login system's issuer URL, exactly as in its tokens' `iss` claim (a trailing slash matters).",
						Required:            true,
					},
					"client_id": schema.StringAttribute{
						MarkdownDescription: "The client ID the login system gave the application.",
						Required:            true,
					},
				}},
			},
		},
	}
}

// ingestKeyCreateTokenReplaces: a key made with a token can't become one made
// without it, or back. After an import neither is known, so nothing is replaced.
func ingestKeyCreateTokenReplaces(ctx context.Context, req planmodifier.BoolRequest, resp *boolplanmodifier.RequiresReplaceIfFuncResponse) {
	if req.PlanValue.IsUnknown() {
		return
	}
	var tokenID types.String
	resp.Diagnostics.Append(req.State.GetAttribute(ctx, path.Root("token_id"), &tokenID)...)
	noTokenBefore := !req.StateValue.IsNull() && !req.StateValue.ValueBool()
	noTokenNow := !req.PlanValue.IsNull() && !req.PlanValue.ValueBool()
	resp.RequiresReplace = noTokenBefore != noTokenNow && (noTokenBefore || !tokenID.IsNull())
}

// ingestKeyCreatesToken reports whether Terraform creates the key with a token.
func ingestKeyCreatesToken(m *IngestKeyResourceModel) bool {
	return m.CreateToken.IsNull() || m.CreateToken.ValueBool()
}

// ingestKeyRotating reports whether plan rotates the token Terraform
// created: its name or expiry changes. After an import (or once that token
// is gone) there's none to rotate, and the change is only recorded.
func ingestKeyRotating(state *IngestKeyResourceModel, plan *IngestKeyResourceModel) bool {
	return state != nil && ingestKnown(state.TokenID) && state.TokenID.ValueString() != "" &&
		(!state.TokenExpiresAt.Equal(plan.TokenExpiresAt) || !state.TokenName.Equal(plan.TokenName))
}

// privateKeyStaleTokens holds the ids of tokens a rotation replaced but
// couldn't delete: the next apply deletes them.
const privateKeyStaleTokens = "stale_tokens"

func getStaleTokens(ctx context.Context, get func(context.Context, string) ([]byte, diag.Diagnostics)) []string {
	raw, d := get(ctx, privateKeyStaleTokens)
	if d.HasError() || len(raw) == 0 {
		return nil
	}
	var ids []string
	if err := json.Unmarshal(raw, &ids); err != nil {
		return nil
	}
	return ids
}

func (r *IngestKeyResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var m IngestKeyResourceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &m)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if ingestKnown(m.DisplayName) {
		v := m.DisplayName.ValueString()
		norm := strings.ToLower(strings.TrimSpace(v))
		switch {
		case norm == "":
			resp.Diagnostics.AddAttributeError(path.Root("display_name"), "Missing display_name", "An ingest key needs a display name.")
		case len(norm) > ingestKeyDisplayNameMax:
			resp.Diagnostics.AddAttributeError(path.Root("display_name"), "display_name too long",
				fmt.Sprintf("At most %d characters (bytes), got %d.", ingestKeyDisplayNameMax, len(norm)))
		case ingestHasControl(norm):
			resp.Diagnostics.AddAttributeError(path.Root("display_name"), "Invalid display_name", "Control characters aren't allowed.")
		case norm != v:
			resp.Diagnostics.AddAttributeError(path.Root("display_name"), "display_name isn't lowercase",
				fmt.Sprintf("Kloudfuse saves display names in lowercase, without surrounding spaces, so %q would be saved as %q "+
					"and show as a change on every plan. Write %q.", v, norm, norm))
		}
	}
	if ingestKnown(m.TokenName) {
		v := m.TokenName.ValueString()
		switch {
		case strings.TrimSpace(v) == "":
			resp.Diagnostics.AddAttributeError(path.Root("token_name"), "Missing token_name", "The token needs a name.")
		case strings.TrimSpace(v) != v:
			resp.Diagnostics.AddAttributeError(path.Root("token_name"), "Invalid token_name",
				"Kloudfuse trims token names: remove the surrounding spaces.")
		case len(v) > ingestKeyTokenNameMax:
			resp.Diagnostics.AddAttributeError(path.Root("token_name"), "token_name too long",
				fmt.Sprintf("At most %d characters (bytes), got %d.", ingestKeyTokenNameMax, len(v)))
		case ingestHasControl(v):
			resp.Diagnostics.AddAttributeError(path.Root("token_name"), "Invalid token_name", "Control characters aren't allowed.")
		}
	}
	if ingestKnown(m.TokenExpiresAt) {
		if _, err := time.Parse(time.RFC3339, m.TokenExpiresAt.ValueString()); err != nil {
			resp.Diagnostics.AddAttributeError(path.Root("token_expires_at"), "Invalid token_expires_at",
				fmt.Sprintf("%q isn't an RFC 3339 time, such as 2027-06-30T00:00:00Z.", m.TokenExpiresAt.ValueString()))
		}
	}
	if !m.CreateToken.IsUnknown() && !ingestKeyCreatesToken(&m) && !m.OAuthClients.IsUnknown() && len(m.OAuthClients.Elements()) == 0 {
		resp.Diagnostics.AddAttributeError(path.Root("create_token"), "The key has no way to send data",
			"With create_token = false the key needs at least one of oauth_clients.")
	}
	if !m.OAuthClients.IsNull() && !m.OAuthClients.IsUnknown() {
		var clients []ingestOAuthClientModel
		resp.Diagnostics.Append(m.OAuthClients.ElementsAs(ctx, &clients, false)...)
		for _, c := range clients {
			if ingestKnown(c.Issuer) {
				v := c.Issuer.ValueString()
				if u, err := url.Parse(v); err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || strings.TrimSpace(v) != v {
					resp.Diagnostics.AddAttributeError(path.Root("oauth_clients"), "Invalid issuer",
						fmt.Sprintf("%q isn't an http(s) URL. Use the issuer exactly as in the tokens' iss claim.", v))
				}
			}
			if ingestKnown(c.ClientID) {
				v := c.ClientID.ValueString()
				if v == "" || strings.TrimSpace(v) != v || ingestHasControl(v) {
					resp.Diagnostics.AddAttributeError(path.Root("oauth_clients"), "Invalid client_id",
						fmt.Sprintf("%q: a client ID isn't empty and has no surrounding spaces or control characters.", v))
				}
			}
		}
	}
	if !m.Labels.IsNull() && !m.Labels.IsUnknown() {
		if n := len(m.Labels.Elements()); n > ingestKeyLabelsMax {
			resp.Diagnostics.AddAttributeError(path.Root("labels"), "Too many labels",
				fmt.Sprintf("At most %d labels, got %d.", ingestKeyLabelsMax, n))
		}
		for k, v := range m.Labels.Elements() {
			p := path.Root("labels").AtMapKey(k)
			switch {
			case !ingestKeyLabelNameRE.MatchString(k):
				resp.Diagnostics.AddAttributeError(p, "Invalid label name",
					fmt.Sprintf("%q: label names are letters, digits and underscores, not starting with a digit.", k))
			case strings.HasPrefix(k, "__"):
				resp.Diagnostics.AddAttributeError(p, "Reserved label name", fmt.Sprintf("%q: names starting with __ are reserved.", k))
			}
			if s, ok := v.(types.String); ok && ingestKnown(s) && len(s.ValueString()) > ingestKeyLabelValueMax {
				resp.Diagnostics.AddAttributeError(p, "Label value too long",
					fmt.Sprintf("At most %d characters (bytes), got %d.", ingestKeyLabelValueMax, len(s.ValueString())))
			}
		}
	}
}

func ingestKnown(v types.String) bool { return !v.IsNull() && !v.IsUnknown() }

func ingestHasControl(s string) bool {
	for _, r := range s {
		if unicode.IsControl(r) {
			return true
		}
	}
	return false
}

func (r *IngestKeyResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() {
		return
	}
	requirePlanAvailable(ctx, r.client, "kloudfuse_ingest_key", req, resp)
	if resp.Diagnostics.HasError() {
		return
	}
	var plan IngestKeyResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	var state *IngestKeyResourceModel
	if !req.State.Raw.IsNull() {
		state = &IngestKeyResourceModel{}
		resp.Diagnostics.Append(req.State.Get(ctx, state)...)
	}
	// A token is sent on create and on rotation: check its expiry at plan.
	// (An imported key, without a Terraform-created token, isn't rotated, so
	// its token arguments aren't sent.)
	rotating := ingestKeyRotating(state, &plan)
	if ingestKeyCreatesToken(&plan) && (state == nil || rotating) && ingestKnown(plan.TokenExpiresAt) {
		if t, err := time.Parse(time.RFC3339, plan.TokenExpiresAt.ValueString()); err == nil && !t.After(time.Now()) {
			resp.Diagnostics.AddAttributeError(path.Root("token_expires_at"), "token_expires_at is in the past",
				fmt.Sprintf("Kloudfuse refuses a token that has already expired (%s). Set a time in the future, or leave it unset.",
					plan.TokenExpiresAt.ValueString()))
		}
	}
	if rotating {
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("token"), types.StringUnknown())...)
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("token_id"), types.StringUnknown())...)
	} else if state != nil {
		if stale := getStaleTokens(ctx, req.Private.GetKey); len(stale) > 0 {
			// An update, to delete them.
			resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("token_id"), types.StringUnknown())...)
			resp.Diagnostics.AddWarning("Previous ingest key tokens still to be deleted",
				fmt.Sprintf("A token rotation couldn't delete the key's previous token (%s), so it still works. This apply deletes it.",
					strings.Join(stale, ", ")))
		}
	}
	// A forced replacement (terraform apply -replace) leaves the token
	// arguments as they are, so the plan can't tell it from any other: warn
	// whenever the Terraform-created token has expired, before anyone runs it.
	if ingestKeyCreatesToken(&plan) && state != nil && !rotating && !state.TokenID.IsNull() && ingestKnown(plan.TokenExpiresAt) {
		if t, err := time.Parse(time.RFC3339, plan.TokenExpiresAt.ValueString()); err == nil && !t.After(time.Now()) {
			resp.Diagnostics.AddAttributeWarning(path.Root("token_expires_at"), "The ingest key's token has expired",
				fmt.Sprintf("token_expires_at (%s) has passed. Replacing the key (terraform apply -replace) would destroy it and then "+
					"fail to create a token that has already expired. Set a future token_expires_at instead: that rotates the key's "+
					"token in place.", plan.TokenExpiresAt.ValueString()))
		}
	}
	if r.client != nil && ingestKnown(plan.DisplayName) && (state == nil || !state.DisplayName.Equal(plan.DisplayName)) {
		r.warnShadowsYAML(ctx, plan.DisplayName.ValueString(), &resp.Diagnostics)
	}
}

// warnShadowsYAML warns, as the UI does, when a YAML-configured key has the
// same display name: the user key takes precedence at ingestion.
func (r *IngestKeyResource) warnShadowsYAML(ctx context.Context, name string, diags *diag.Diagnostics) {
	names, err := r.client.ListYAMLIngestKeyNames(ctx)
	if err != nil {
		return // only a warning: the write reports real problems
	}
	for _, n := range names {
		if strings.EqualFold(strings.TrimSpace(n), strings.TrimSpace(name)) {
			diags.AddAttributeWarning(path.Root("display_name"), "An ingest key in the YAML configuration has this name",
				fmt.Sprintf("The YAML-configured ingest key %q has the same display name. This key takes precedence at ingestion "+
					"while it's enabled, and the YAML key's labels stop being applied.", n))
			return
		}
	}
}

func (r *IngestKeyResource) Configure(ctx context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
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

// ingestKeyLabels is the labels map as config-mgmt-service's entry list,
// sorted by name.
func ingestKeyLabels(ctx context.Context, m types.Map) []client.IngestKeyLabel {
	out := []client.IngestKeyLabel{}
	for k, v := range stringMap(ctx, m) {
		out = append(out, client.IngestKeyLabel{Name: k, Value: v})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// applyIngestKey copies a read key into m. An empty label list keeps m's form
// (null or empty).
func applyIngestKey(m *IngestKeyResourceModel, k *client.IngestKey) {
	m.ID = types.StringValue(k.ID)
	m.DisplayName = types.StringValue(k.DisplayName)
	m.Enabled = types.BoolValue(k.Enabled)
	labels := make(map[string]any, len(k.Labels))
	for _, l := range k.Labels {
		labels[l.Name] = l.Value
	}
	m.Labels = stringMapValue(m.Labels, labels, "")
}

// applyIngestKeyClients copies a read key's OAuth clients into m. No clients
// keeps m's form (null or empty).
func applyIngestKeyClients(ctx context.Context, m *IngestKeyResourceModel, k *client.IngestKey, diags *diag.Diagnostics) {
	if len(k.OAuthClients) == 0 {
		if m.OAuthClients.IsNull() || m.OAuthClients.IsUnknown() || len(m.OAuthClients.Elements()) > 0 {
			m.OAuthClients = types.SetNull(ingestOAuthClientType)
		}
		return
	}
	clients := make([]ingestOAuthClientModel, len(k.OAuthClients))
	for i, c := range k.OAuthClients {
		clients[i] = ingestOAuthClientModel{Issuer: types.StringValue(c.Issuer), ClientID: types.StringValue(c.ClientID)}
	}
	set, d := types.SetValueFrom(ctx, ingestOAuthClientType, clients)
	diags.Append(d...)
	m.OAuthClients = set
}

// ingestKeyClients is m's OAuth clients as the API takes them.
func ingestKeyClients(ctx context.Context, m *IngestKeyResourceModel, diags *diag.Diagnostics) []client.IngestKeyOAuthClient {
	if m.OAuthClients.IsNull() || m.OAuthClients.IsUnknown() {
		return nil
	}
	var clients []ingestOAuthClientModel
	diags.Append(m.OAuthClients.ElementsAs(ctx, &clients, false)...)
	out := make([]client.IngestKeyOAuthClient, len(clients))
	for i, c := range clients {
		out[i] = client.IngestKeyOAuthClient{Issuer: c.Issuer.ValueString(), ClientID: c.ClientID.ValueString()}
	}
	return out
}

// syncClients makes the key's OAuth clients plan's. On a failure it puts the
// clients the key really has (or state's, if they can't be read) in plan, for
// state, so the next plan shows the rest.
func (r *IngestKeyResource) syncClients(ctx context.Context, id string, state, plan *IngestKeyResourceModel, diags *diag.Diagnostics) {
	want := ingestKeyClients(ctx, plan, diags)
	k, err := r.client.GetIngestKey(ctx, id)
	if err == nil && k == nil {
		err = fmt.Errorf("ingest key %s no longer exists", id)
	}
	if err != nil {
		diags.AddError("Failed to read the ingest key's OAuth clients", err.Error())
		plan.OAuthClients = state.OAuthClients
		return
	}
	same := func(a client.IngestKeyOAuthClient) func(client.IngestKeyOAuthClient) bool {
		return func(b client.IngestKeyOAuthClient) bool { return a.Issuer == b.Issuer && a.ClientID == b.ClientID }
	}
	failed := false
	addFailed := false
	// Add before removing: senders being switched to a new client are never refused.
	for _, c := range want {
		if !slices.ContainsFunc(k.OAuthClients, same(c)) {
			if err := r.client.AddIngestKeyOAuthClient(ctx, id, c); err != nil {
				failed, addFailed = true, true
				diags.AddError("Failed to add an OAuth client to the ingest key", fmt.Sprintf("Client %q of %s: %s", c.ClientID, c.Issuer, err))
			}
		}
	}
	// If one couldn't be added, remove none: the key may be left with no way to
	// send data. The next apply does the rest.
	for _, c := range k.OAuthClients {
		if addFailed {
			break
		}
		if !slices.ContainsFunc(want, same(c)) {
			if err := r.client.DeleteIngestKeyOAuthClient(ctx, id, c.ID); err != nil {
				failed = true
				diags.AddError("Failed to remove an OAuth client from the ingest key", fmt.Sprintf("Client %q of %s can still send data: %s", c.ClientID, c.Issuer, err))
			}
		}
	}
	if failed {
		plan.OAuthClients = state.OAuthClients
		if k, err := r.client.GetIngestKey(ctx, id); err == nil && k != nil {
			applyIngestKeyClients(ctx, plan, k, diags)
		}
	}
}

func (r *IngestKeyResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan IngestKeyResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	in := client.CreateIngestKeyInput{
		DisplayName:  plan.DisplayName.ValueString(),
		Labels:       ingestKeyLabels(ctx, plan.Labels),
		OAuthClients: ingestKeyClients(ctx, &plan, &resp.Diagnostics),
	}
	plan.Token, plan.TokenID = types.StringNull(), types.StringNull()
	if ingestKeyCreatesToken(&plan) {
		secret, err := r.client.GenerateIngestKeyToken(ctx)
		if err != nil {
			resp.Diagnostics.AddError("Failed to generate the ingest key's token", err.Error())
			return
		}
		in.TokenName, in.Token = plan.TokenName.ValueString(), secret
		if ingestKnown(plan.TokenExpiresAt) {
			v := plan.TokenExpiresAt.ValueString()
			in.ExpiresAt = &v
		}
		plan.Token = types.StringValue(secret)
	}
	if resp.Diagnostics.HasError() {
		return
	}
	k, err := r.client.CreateIngestKey(ctx, in)
	if err != nil {
		resp.Diagnostics.AddError("Failed to create ingest key", err.Error())
		return
	}
	wantEnabled := plan.Enabled.ValueBool()

	// The secret can't be read back: save it before anything else can fail.
	for _, t := range k.Tokens {
		if in.Token != "" && t.Name == in.TokenName {
			plan.TokenID = types.StringValue(t.ID)
		}
	}
	plan.Managed = types.BoolValue(false)
	applyIngestKey(&plan, k)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}

	// createAuthKeyLabel always makes an enabled key.
	if !wantEnabled {
		k, err = r.client.UpdateIngestKey(ctx, k.ID, client.UpdateIngestKeyInput{
			DisplayName: k.DisplayName, Labels: in.Labels, Enabled: false,
		})
		if err == nil && k == nil {
			err = fmt.Errorf("ingest key %s was deleted", plan.ID.ValueString())
		}
		if err != nil {
			resp.Diagnostics.AddError("Failed to disable the new ingest key",
				fmt.Sprintf("Ingest key %s was created enabled, but couldn't be disabled, so data can be ingested with its "+
					"token: %s", plan.ID.ValueString(), err))
			return
		}
		applyIngestKey(&plan, k)
	}
	plan.Managed = lockAfterCreate(ctx, r.client, client.ManagedTypeIngestKey, plan.ID.ValueString(), &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *IngestKeyResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state IngestKeyResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	id := state.ID.ValueString()
	k, err := r.client.GetIngestKey(ctx, id)
	if err != nil {
		resp.Diagnostics.AddError("Failed to read ingest key", err.Error())
		return
	}
	if k == nil || k.ID == "" {
		resp.State.RemoveResource(ctx)
		return
	}
	if k.Source == client.IngestKeySourceYAML {
		resp.Diagnostics.AddError("Ingest key is defined in YAML", yamlIngestKeyDetail(k.ID, k.DisplayName))
		return
	}
	applyIngestKey(&state, k)
	applyIngestKeyClients(ctx, &state, k, &resp.Diagnostics)
	// The token Terraform created is gone (deleted in the UI after a detach):
	// its secret no longer works.
	if ingestKnown(state.TokenID) {
		found := false
		for _, t := range k.Tokens {
			found = found || t.ID == state.TokenID.ValueString()
		}
		if !found {
			resp.Diagnostics.AddWarning("Ingest key token deleted outside Terraform",
				fmt.Sprintf("Token %q of ingest key %q was deleted outside Terraform, so the token in state no longer works and "+
					"has been cleared. To get a new token from Terraform, replace the key: terraform apply -replace=<address>",
					state.TokenName.ValueString(), k.DisplayName))
			state.Token = types.StringNull()
			state.TokenID = types.StringNull()
		}
	}
	state.Managed = readLocked(ctx, r.client, client.ManagedTypeIngestKey, k.ID, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func yamlIngestKeyDetail(id, name string) string {
	return fmt.Sprintf("Ingest key %q (%s) is defined in the operator's YAML configuration, which makes it read-only: "+
		"Terraform can't manage it. Change it in the YAML configuration instead. To manage a key with Terraform, create a "+
		"new kloudfuse_ingest_key (a key with the same display name takes precedence over the YAML one).", name, id)
}

func (r *IngestKeyResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state IngestKeyResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	id := state.ID.ValueString()
	// Never the token: updateAuthKeyLabel has none. Token changes rotate the
	// token below, or (after an import) are only recorded.
	k, err := r.client.UpdateIngestKey(ctx, id, client.UpdateIngestKeyInput{
		DisplayName: plan.DisplayName.ValueString(),
		Labels:      ingestKeyLabels(ctx, plan.Labels),
		Enabled:     plan.Enabled.ValueBool(),
	})
	if err == nil && k == nil {
		err = fmt.Errorf("ingest key %s no longer exists; it was deleted outside Terraform", id)
	}
	if err != nil {
		resp.Diagnostics.AddError("Failed to update ingest key", err.Error())
		return
	}
	applyIngestKey(&plan, k)
	plan.Token, plan.TokenID = state.Token, state.TokenID
	if !plan.OAuthClients.Equal(state.OAuthClients) {
		r.syncClients(ctx, id, &state, &plan, &resp.Diagnostics)
	}
	stale := getStaleTokens(ctx, req.Private.GetKey)
	if ingestKeyRotating(&state, &plan) {
		// Add the new token, then delete the old one: the key never lacks a
		// working token, and keeps its id, labels and other tokens.
		var ok bool
		if stale, ok = r.rotateToken(ctx, id, &state, &plan, stale, resp); !ok {
			return
		}
	}
	var left []string
	for _, tokenID := range stale {
		if err := r.client.DeleteIngestKeyToken(ctx, id, tokenID); err != nil {
			left = append(left, tokenID)
			resp.Diagnostics.AddError("Failed to delete the ingest key's previous token",
				fmt.Sprintf("Ingest key %s has its new token (in state), but its previous token %s couldn't be deleted, so data "+
					"sent with it is still accepted. The next apply deletes it. Error: %s", id, tokenID, err))
		}
	}
	var raw []byte
	if len(left) > 0 {
		raw, _ = json.Marshal(left)
	}
	resp.Diagnostics.Append(resp.Private.SetKey(ctx, privateKeyStaleTokens, raw)...)
	plan.Managed = lockObject(ctx, r.client, client.ManagedTypeIngestKey, id, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

// rotateToken adds plan's token to the key and saves its secret in state at
// once, then returns stale with the old token's id added, for deletion. On
// failure the key keeps the old token, saved with the old token arguments so
// the next plan retries, and ok is false.
func (r *IngestKeyResource) rotateToken(ctx context.Context, id string, state, plan *IngestKeyResourceModel, stale []string, resp *resource.UpdateResponse) (_ []string, ok bool) {
	keepOld := func(summary string, err error) {
		resp.Diagnostics.AddError(summary, fmt.Sprintf("Ingest key %s keeps its current token, which still works: %s", id, err))
		plan.TokenName, plan.TokenExpiresAt = state.TokenName, state.TokenExpiresAt
		plan.Managed = lockObject(ctx, r.client, client.ManagedTypeIngestKey, id, &resp.Diagnostics)
		resp.Diagnostics.Append(resp.State.Set(ctx, plan)...)
	}
	secret, err := r.client.GenerateIngestKeyToken(ctx)
	if err != nil {
		keepOld("Failed to generate the ingest key's new token", err)
		return stale, false
	}
	var expires *string
	if ingestKnown(plan.TokenExpiresAt) {
		v := plan.TokenExpiresAt.ValueString()
		expires = &v
	}
	t, err := r.client.AddIngestKeyToken(ctx, id, plan.TokenName.ValueString(), secret, expires)
	if err != nil {
		keepOld("Failed to add the ingest key's new token", err)
		return stale, false
	}
	// The secret can't be read back: save it before anything else can fail.
	plan.Token, plan.TokenID = types.StringValue(secret), types.StringValue(t.ID)
	resp.Diagnostics.Append(resp.State.Set(ctx, plan)...)
	if old := state.TokenID.ValueString(); !slices.Contains(stale, old) {
		stale = append(stale, old)
	}
	return stale, true
}

func (r *IngestKeyResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state IngestKeyResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	id := state.ID.ValueString()
	if err := r.client.DeleteIngestKey(ctx, id); err != nil {
		resp.Diagnostics.AddError("Failed to delete ingest key", err.Error())
		return
	}
	if err := r.client.DetachManagedObject(ctx, client.ManagedTypeIngestKey, id); err != nil {
		resp.Diagnostics.AddWarning("Failed to remove the ingest key's Managed by Terraform marker",
			fmt.Sprintf("Ingest key %s was deleted, but its marker in user-mgmt-service wasn't removed: %s", id, err))
	}
}

// ImportState takes the key's id. The token's secret can't be read back, so
// token and token_id stay null.
func (r *IngestKeyResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	if strings.HasPrefix(req.ID, client.IngestKeyYAMLIDPrefix) {
		resp.Diagnostics.AddError("Ingest key is defined in YAML", yamlIngestKeyDetail(req.ID, strings.TrimPrefix(req.ID, client.IngestKeyYAMLIDPrefix)))
		return
	}
	if !ingestKeyIDRE.MatchString(req.ID) {
		resp.Diagnostics.AddError("Invalid import ID", fmt.Sprintf("Expected an ingest key id (a UUID), got %q.", req.ID))
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), req.ID)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("token"), types.StringNull())...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("token_id"), types.StringNull())...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("labels"), types.MapNull(types.StringType))...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("oauth_clients"), types.SetNull(ingestOAuthClientType))...)
}
