package provider

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringdefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

var (
	_ resource.Resource                = &DashboardResource{}
	_ resource.ResourceWithConfigure   = &DashboardResource{}
	_ resource.ResourceWithImportState = &DashboardResource{}
	_ resource.ResourceWithModifyPlan  = &DashboardResource{}
)

// NewDashboardResource returns the kloudfuse_dashboard resource.
func NewDashboardResource() resource.Resource {
	return &DashboardResource{}
}

// DashboardResource manages a dashboard from its Grafana JSON model.
type DashboardResource struct {
	client *client.Client
}

// DashboardResourceModel is the resource's state.
type DashboardResourceModel struct {
	ID         types.String       `tfsdk:"id"`
	UID        types.String       `tfsdk:"uid"`
	ConfigJSON DashboardJSONValue `tfsdk:"config_json"`
	Folder     types.String       `tfsdk:"folder"`
	Overwrite  types.Bool         `tfsdk:"overwrite"`
	Message    types.String       `tfsdk:"message"`
	URL        types.String       `tfsdk:"url"`
	Version    types.Int64        `tfsdk:"version"`
	Managed    types.Bool         `tfsdk:"managed"`
}

func (r *DashboardResource) Metadata(ctx context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_dashboard"
}

func (r *DashboardResource) Schema(ctx context.Context, req resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "A dashboard, from its Grafana JSON model: the same JSON `grafana_dashboard` takes, and " +
			"what the Kloudfuse UI exports. Any JSON is accepted as is, including Kloudfuse panels (FuseQL, events, " +
			"RUM) that only the Kloudfuse UI renders. Changes Grafana makes on save (`id`, `version`, key order, " +
			"formatting, number spelling such as `10.0` for `10`, or any other rewrite such as a `schemaVersion` " +
			"migration) never show as drift; only edits made after the save, in the UI or elsewhere, do. Reformatting `config_json` " +
			"in your own configuration shows an in-place update (\"whitespace changes\") that re-saves the same " +
			"content. Set `uid` inside the JSON to keep a stable uid (and links); changing it creates a new dashboard.",
		Attributes: map[string]schema.Attribute{
			"managed": managedAttribute(),
			"id": schema.StringAttribute{
				MarkdownDescription: "Same as `uid`.",
				Computed:            true,
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"uid": schema.StringAttribute{
				MarkdownDescription: "The dashboard's uid: the one in `config_json`, or one the provider generates.",
				Computed:            true,
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"config_json": schema.StringAttribute{
				MarkdownDescription: "The dashboard JSON model, e.g. `file(\"dashboard.json\")` or `jsonencode({...})`.",
				Required:            true,
				CustomType:          DashboardJSONType{},
				Validators:          []validator.String{dashboardJSONValidator{}},
				PlanModifiers:       []planmodifier.String{dashboardUIDChangeReplaces{}},
			},
			"folder": schema.StringAttribute{
				MarkdownDescription: "uid of the folder to put the dashboard in; empty for the top level. Changing it moves " +
					"the dashboard.",
				Optional: true,
				Computed: true,
				Default:  stringdefault.StaticString(""),
			},
			"overwrite": schema.BoolAttribute{
				MarkdownDescription: "On create, replace an existing dashboard with the same uid or title in the folder " +
					"instead of failing. Updates always overwrite: Terraform's JSON is the source of truth.",
				Optional: true,
				Computed: true,
				Default:  booldefault.StaticBool(false),
			},
			"message": schema.StringAttribute{
				MarkdownDescription: "Version-history message recorded with each save.",
				Optional:            true,
				Validators:          []validator.String{stringvalidator.LengthAtLeast(1)},
			},
			"url": schema.StringAttribute{
				MarkdownDescription: "Path of the dashboard page.",
				Computed:            true,
			},
			"version": schema.Int64Attribute{
				MarkdownDescription: "Grafana's version number, incremented on each save.",
				Computed:            true,
			},
		},
	}
}

func (r *DashboardResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() {
		return
	}
	requirePlanAvailable(ctx, r.client, "kloudfuse_dashboard", req, resp)
}

func (r *DashboardResource) Configure(ctx context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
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

func (r *DashboardResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan DashboardResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	model, err := parseDashboard(plan.ConfigJSON.ValueString())
	if err != nil {
		resp.Diagnostics.AddAttributeError(path.Root("config_json"), "Invalid dashboard JSON", err.Error())
		return
	}
	delete(model, "id")
	delete(model, "version")
	// Pick the uid here when none is configured, so a create whose response
	// is lost can still be found (and adopted) by uid instead of leaving an
	// untracked dashboard behind.
	uid, configured := configuredUID(model)
	if !configured {
		uid = newFolderUID()
		model["uid"] = uid
	}

	res, err := r.client.SaveDashboard(ctx, model, plan.Folder.ValueString(), plan.Message.ValueString(), plan.Overwrite.ValueBool())
	if err != nil {
		// Adopt only when the response may have been lost (transport error
		// or 5xx) and the stored dashboard is the one just sent.
		res = r.adoptLostCreate(ctx, err, uid, !configured, plan)
		if res == nil {
			resp.Diagnostics.AddError("Failed to create dashboard", dashboardSaveError(err))
			if !configured && ambiguousFailure(err) {
				// The dashboard may exist under the generated uid, which
				// nothing else knows. Keep the uid in state so it stays
				// tracked: the error taints the resource, and the next apply
				// refreshes it (dropping it if it doesn't exist) and replaces
				// it rather than creating a second, untracked copy.
				plan.ID, plan.UID = types.StringValue(uid), types.StringValue(uid)
				plan.URL, plan.Version = types.StringNull(), types.Int64Null()
				plan.Managed = types.BoolValue(false)
				resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
			}
			return
		}
	}
	// Saved: record it before reading back.
	plan.ID, plan.UID = types.StringValue(res.UID), types.StringValue(res.UID)
	plan.URL, plan.Version = types.StringValue(res.URL), types.Int64Value(res.Version)
	// Known, not unknown: if the read-back fails, this state is what Terraform keeps.
	plan.Managed = types.BoolValue(false)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	found, digest := r.readInto(ctx, &plan, true, "", &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	if !found {
		resp.Diagnostics.AddError("Failed to read dashboard", fmt.Sprintf("Dashboard %q was saved but can't be read back.", res.UID))
		return
	}
	resp.Diagnostics.Append(setServerDigest(ctx, resp.Private, digest)...)
	plan.Managed = lockAfterCreate(ctx, r.client, client.ManagedTypeDashboard, plan.UID.ValueString(), &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

// adoptLostCreate returns the saved dashboard when a create failed in a way
// that may hide a success, and a dashboard is stored under uid in the planned
// folder. A generated uid is random and known only to this create, so any
// dashboard under it is the one sent, even if Grafana rewrote it on save. A
// configured uid may belong to an existing dashboard, so that one must match
// what was sent. Otherwise nil.
func (r *DashboardResource) adoptLostCreate(ctx context.Context, err error, uid string, generated bool, plan DashboardResourceModel) *client.DashboardSaveResult {
	if !ambiguousFailure(err) {
		return nil
	}
	d, gerr := r.client.GetDashboard(ctx, uid)
	if gerr != nil || d.Meta.FolderUID != plan.Folder.ValueString() {
		return nil
	}
	if generated {
		return &client.DashboardSaveResult{UID: uid, URL: d.Meta.URL, Version: dashboardVersion(d.Dashboard)}
	}
	mine, perr := parseDashboard(plan.ConfigJSON.ValueString())
	if perr != nil {
		return nil
	}
	_, keepUID := configuredUID(mine)
	a, err1 := client.NormalizeDashboardJSON(mine, keepUID)
	b, err2 := client.NormalizeDashboardJSON(d.Dashboard, keepUID)
	if err1 != nil || err2 != nil || a != b {
		return nil
	}
	return &client.DashboardSaveResult{UID: uid, URL: d.Meta.URL, Version: dashboardVersion(d.Dashboard)}
}

func (r *DashboardResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state DashboardResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if found, _ := r.readInto(ctx, &state, false, serverDigest(ctx, req.Private), &resp.Diagnostics); !found {
		if !resp.Diagnostics.HasError() {
			resp.State.RemoveResource(ctx)
		}
		return
	}
	state.Managed = readLocked(ctx, r.client, client.ManagedTypeDashboard, state.UID.ValueString(), &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *DashboardResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state DashboardResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	// Only the lock is missing (imported, or detached in the UI): lock it
	// without saving, which would add a dashboard version.
	if plan.ConfigJSON.Equal(state.ConfigJSON) && plan.Folder.Equal(state.Folder) && plan.Message.Equal(state.Message) {
		state.Overwrite = plan.Overwrite
		state.Managed = lockObject(ctx, r.client, client.ManagedTypeDashboard, state.UID.ValueString(), &resp.Diagnostics)
		resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
		return
	}
	model, err := parseDashboard(plan.ConfigJSON.ValueString())
	if err != nil {
		resp.Diagnostics.AddAttributeError(path.Root("config_json"), "Invalid dashboard JSON", err.Error())
		return
	}
	delete(model, "id")
	delete(model, "version")
	model["uid"] = state.UID.ValueString() // update this dashboard, even if the JSON has no uid

	res, err := r.client.SaveDashboard(ctx, model, plan.Folder.ValueString(), plan.Message.ValueString(), true)
	if err != nil {
		resp.Diagnostics.AddError("Failed to update dashboard", dashboardSaveError(err))
		return
	}
	plan.ID, plan.UID = types.StringValue(res.UID), types.StringValue(res.UID)
	plan.URL, plan.Version = types.StringValue(res.URL), types.Int64Value(res.Version)
	found, digest := r.readInto(ctx, &plan, true, "", &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	if !found {
		resp.Diagnostics.AddError("Failed to read dashboard", fmt.Sprintf("Dashboard %q was saved but can't be read back.", res.UID))
		return
	}
	resp.Diagnostics.Append(setServerDigest(ctx, resp.Private, digest)...)
	plan.Managed = lockObject(ctx, r.client, client.ManagedTypeDashboard, plan.UID.ValueString(), &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *DashboardResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state DashboardResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if err := r.client.DeleteDashboard(ctx, state.UID.ValueString()); err != nil && !client.IsNotFound(err) {
		resp.Diagnostics.AddError("Failed to delete dashboard", err.Error())
	}
}

func (r *DashboardResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("uid"), req.ID)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), req.ID)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("overwrite"), false)...)
}

// readInto refreshes the model from the server and returns whether the
// dashboard exists (false without an error if not) and a digest of the
// server's copy.
//
// config_json keeps the model's own text when:
//   - the server's dashboard is the same by value (formatting, key order,
//     number spelling, id, version), or
//   - afterWrite: the model is the plan just saved. Whatever Grafana changed
//     on save is its own rewrite, not a change to report.
//   - the server's copy is unchanged since the last save (its digest equals
//     baseline, recorded in private state): again Grafana's own rewrite.
//
// Otherwise the server's copy replaces it, so real edits show as drift.
func (r *DashboardResource) readInto(ctx context.Context, m *DashboardResourceModel, afterWrite bool, baseline string, diags *diag.Diagnostics) (bool, string) {
	uid := m.UID.ValueString()
	if uid == "" {
		uid = m.ID.ValueString()
	}
	d, err := r.client.GetDashboard(ctx, uid)
	if err != nil {
		if client.IsNotFound(err) {
			return false, ""
		}
		diags.AddError("Failed to read dashboard", err.Error())
		return false, ""
	}

	// Compare with uid only if the configuration sets one; otherwise the
	// server's uid (generated) isn't a difference.
	keepUID := true
	var current map[string]any
	if !m.ConfigJSON.IsNull() && !m.ConfigJSON.IsUnknown() && m.ConfigJSON.ValueString() != "" {
		if parsed, err := parseDashboard(m.ConfigJSON.ValueString()); err == nil {
			current = parsed
			_, keepUID = configuredUID(parsed)
		}
	}
	server, err := client.NormalizeDashboardJSON(d.Dashboard, keepUID)
	if err != nil {
		diags.AddError("Failed to read dashboard", err.Error())
		return false, ""
	}
	full, err := client.NormalizeDashboardJSON(d.Dashboard, true)
	if err != nil {
		diags.AddError("Failed to read dashboard", err.Error())
		return false, ""
	}
	digest := digestJSON(full)
	keep := false
	if current != nil {
		if afterWrite || (baseline != "" && baseline == digest) {
			keep = true
		} else if mine, err := client.NormalizeDashboardJSON(current, keepUID); err == nil && mine == server {
			keep = true
		}
	}
	if !keep {
		m.ConfigJSON = NewDashboardJSONValue(server)
	}

	m.ID, m.UID = types.StringValue(uid), types.StringValue(uid)
	m.Folder = types.StringValue(d.Meta.FolderUID)
	m.URL = types.StringValue(d.Meta.URL)
	if _, ok := d.Dashboard["version"]; ok {
		m.Version = types.Int64Value(dashboardVersion(d.Dashboard))
	} else if m.Version.IsUnknown() || m.Version.IsNull() {
		m.Version = types.Int64Value(0)
	}
	if m.Overwrite.IsNull() || m.Overwrite.IsUnknown() {
		m.Overwrite = types.BoolValue(false)
	}
	return true, digest
}

// dashboardVersion returns the model's version number, 0 if absent.
func dashboardVersion(model map[string]any) int64 {
	switch v := model["version"].(type) {
	case json.Number:
		if n, err := v.Int64(); err == nil {
			return n
		}
		if f, err := v.Float64(); err == nil {
			return int64(f)
		}
	case float64:
		return int64(v)
	}
	return 0
}

// privateKeyServerDigest holds the digest of the server's dashboard as it
// was right after the provider's last save.
const privateKeyServerDigest = "server_digest"

func digestJSON(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

type privateGetter interface {
	GetKey(context.Context, string) ([]byte, diag.Diagnostics)
}

func serverDigest(ctx context.Context, p privateGetter) string {
	raw, d := p.GetKey(ctx, privateKeyServerDigest)
	if d.HasError() || len(raw) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) != nil {
		return ""
	}
	return s
}

func setServerDigest(ctx context.Context, p privateSetter, digest string) diag.Diagnostics {
	raw, _ := json.Marshal(digest)
	return p.SetKey(ctx, privateKeyServerDigest, raw)
}

// parseDashboard decodes a dashboard model, keeping numbers exact
// (json.Number) so large integers aren't rounded through float64.
func parseDashboard(s string) (map[string]any, error) {
	var m map[string]any
	dec := json.NewDecoder(strings.NewReader(s))
	dec.UseNumber()
	if err := dec.Decode(&m); err != nil {
		return nil, fmt.Errorf("config_json must be a JSON object: %w", err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, fmt.Errorf("config_json must be a JSON object, with nothing after it")
	}
	if m == nil {
		return nil, fmt.Errorf("config_json must be a JSON object, not null")
	}
	return m, nil
}

func dashboardSaveError(err error) string {
	if client.IsConflict(err) || isPreconditionFailed(err) {
		return err.Error() + ". A dashboard with the same uid or title already exists in that folder: set overwrite = " +
			"true to replace it, or import it with: terraform import <address> <uid>"
	}
	return err.Error()
}

func isPreconditionFailed(err error) bool {
	var apiErr *client.APIError
	return errorsAs(err, &apiErr) && apiErr.StatusCode == 412
}

// dashboardJSONValidator checks config_json parses as a JSON object.
type dashboardJSONValidator struct{}

func (dashboardJSONValidator) Description(context.Context) string { return "must be a JSON object" }
func (v dashboardJSONValidator) MarkdownDescription(ctx context.Context) string {
	return v.Description(ctx)
}
func (dashboardJSONValidator) ValidateString(ctx context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	if _, err := parseDashboard(req.ConfigValue.ValueString()); err != nil {
		resp.Diagnostics.AddAttributeError(req.Path, "Invalid dashboard JSON", err.Error())
	}
}

// dashboardUIDChangeReplaces makes a change to the uid inside config_json
// create a new dashboard: the uid is the dashboard's identity.
type dashboardUIDChangeReplaces struct{}

func (dashboardUIDChangeReplaces) Description(context.Context) string {
	return "changing the uid in config_json creates a new dashboard"
}
func (p dashboardUIDChangeReplaces) MarkdownDescription(ctx context.Context) string {
	return p.Description(ctx)
}
func (dashboardUIDChangeReplaces) PlanModifyString(ctx context.Context, req planmodifier.StringRequest, resp *planmodifier.StringResponse) {
	if req.StateValue.IsNull() || req.PlanValue.IsUnknown() || req.PlanValue.IsNull() {
		return
	}
	planned, err1 := parseDashboard(req.PlanValue.ValueString())
	prior, err2 := parseDashboard(req.StateValue.ValueString())
	if err1 != nil || err2 != nil {
		return
	}
	newUID, hasNew := configuredUID(planned)
	if !hasNew {
		return
	}
	oldUID, hasOld := configuredUID(prior)
	if !hasOld {
		// The dashboard was created without a uid (Grafana generated one):
		// a newly configured uid must match it, or it's a new dashboard.
		var stateUID types.String
		if d := req.State.GetAttribute(ctx, path.Root("uid"), &stateUID); d.HasError() || stateUID.IsNull() || stateUID.IsUnknown() {
			return
		}
		oldUID = stateUID.ValueString()
	}
	if newUID != oldUID {
		resp.RequiresReplace = true
	}
}

func errorsAs(err error, target any) bool { return errors.As(err, target) }

// configuredUID returns the dashboard's uid when the model sets one: a
// non-empty string. "" and null mean "let Grafana generate it".
func configuredUID(model map[string]any) (string, bool) {
	uid, ok := model["uid"].(string)
	return uid, ok && uid != ""
}
