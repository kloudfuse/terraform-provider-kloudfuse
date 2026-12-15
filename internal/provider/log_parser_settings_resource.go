package provider

import (
	"context"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringdefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

var (
	_ resource.Resource                   = &LogParserSettingsResource{}
	_ resource.ResourceWithConfigure      = &LogParserSettingsResource{}
	_ resource.ResourceWithImportState    = &LogParserSettingsResource{}
	_ resource.ResourceWithModifyPlan     = &LogParserSettingsResource{}
	_ resource.ResourceWithValidateConfig = &LogParserSettingsResource{}
)

// logParserSettingsID is the singleton's id and import ID, the name of its marker.
const logParserSettingsID = client.LogParserSettingsMarkerName

func NewLogParserSettingsResource() resource.Resource { return &LogParserSettingsResource{} }

// LogParserSettingsResource manages the admin parser settings: TRUNCATE and
// LIMIT_FACETS, each with its own conditions, outside the pipeline list.
type LogParserSettingsResource struct {
	client *client.Client
}

// LogParserSettingsResourceModel is the resource's state.
type LogParserSettingsResourceModel struct {
	ID       types.String `tfsdk:"id"`
	Settings types.List   `tfsdk:"settings"`
	Managed  types.Bool   `tfsdk:"managed"`
}

var (
	truncateAttrTypes    = map[string]attr.Type{"max_bytes": types.Int64Type}
	limitFacetsAttrTypes = map[string]attr.Type{"max": types.Int64Type, "scope": types.StringType}
	settingAttrTypes     = map[string]attr.Type{
		"conditions":   types.ListType{ElemType: conditionType},
		"truncate":     types.ObjectType{AttrTypes: truncateAttrTypes},
		"limit_facets": types.ObjectType{AttrTypes: limitFacetsAttrTypes},
	}
	settingObjType = types.ObjectType{AttrTypes: settingAttrTypes}
)

func (r *LogParserSettingsResource) Metadata(ctx context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_log_parser_settings"
}

func (r *LogParserSettingsResource) Schema(ctx context.Context, req resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "The admin log parser settings: one per install. TRUNCATE applies before every log pipeline, " +
			"LIMIT_FACETS after them; of the settings of a kind that match a log, the last one wins, and they win over a " +
			"pipeline's. A TRUNCATE's conditions read the log as it arrived (its labels and the agent's facets); a " +
			"LIMIT_FACETS's read it after every pipeline.\n\nCreating it is refused while settings already exist (import " +
			"them: `terraform import kloudfuse_log_parser_settings.this default`), and destroying it removes every setting.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{Computed: true, MarkdownDescription: "Always `" + logParserSettingsID + "`, and the import ID.",
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()}},
			"managed": managedAttribute(),
			"settings": schema.ListNestedAttribute{
				Required:            true,
				MarkdownDescription: "The settings, in priority order: the last matching one of each kind wins. Each sets exactly one of `truncate` and `limit_facets`.",
				NestedObject: schema.NestedAttributeObject{Attributes: map[string]schema.Attribute{
					"conditions": conditionsSchema("The conditions, ANDed, that select the logs the setting applies to. `[]` (the default) matches every log."),
					"truncate": schema.SingleNestedAttribute{Optional: true, MarkdownDescription: "Cut the log line, before every pipeline.",
						Attributes: map[string]schema.Attribute{
							"max_bytes": schema.Int64Attribute{Optional: true, MarkdownDescription: "The most bytes a line keeps; 0 disables truncation.",
								Validators: []validator.Int64{int64validator.AtLeast(0)}},
						}},
					"limit_facets": schema.SingleNestedAttribute{Optional: true, MarkdownDescription: "Keep at most `max` facets, after every pipeline.",
						Attributes: map[string]schema.Attribute{
							"max": schema.Int64Attribute{Required: true, MarkdownDescription: "The most facets.",
								Validators: []validator.Int64{int64validator.AtLeast(0)}},
							"scope": schema.StringAttribute{Optional: true, Computed: true, Default: stringdefault.StaticString("EXTRACTION"),
								MarkdownDescription: "`EXTRACTION` (the default) caps the facets a log keeps; `FINGERPRINT` caps those in its fingerprint.",
								Validators:          []validator.String{stringvalidator.OneOf("EXTRACTION", "FINGERPRINT")}},
						}},
				}},
			},
		},
	}
}

// ValidateConfig requires exactly one kind per setting.
func (r *LogParserSettingsResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var m LogParserSettingsResourceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &m)...)
	if resp.Diagnostics.HasError() || m.Settings.IsUnknown() || m.Settings.IsNull() {
		return
	}
	for i, e := range m.Settings.Elements() {
		o, ok := e.(types.Object)
		if !ok || o.IsUnknown() {
			continue
		}
		t, l := o.Attributes()["truncate"], o.Attributes()["limit_facets"]
		if t.IsUnknown() || l.IsUnknown() {
			continue
		}
		if t.IsNull() == l.IsNull() {
			resp.Diagnostics.AddAttributeError(path.Root("settings").AtListIndex(i), "Set truncate or limit_facets",
				"Each setting sets exactly one of truncate and limit_facets.")
		}
	}
}

func (r *LogParserSettingsResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() {
		return
	}
	requirePlanAvailable(ctx, r.client, "kloudfuse_log_parser_settings", req, resp)
}

func (r *LogParserSettingsResource) Configure(ctx context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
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

func (m *LogParserSettingsResourceModel) input() []client.ParserSettingInput {
	out := []client.ParserSettingInput{}
	for _, e := range m.Settings.Elements() {
		a := e.(types.Object).Attributes()
		in := client.ParserSettingInput{Conditions: conditionsToAPI(a["conditions"].(types.List))}
		if t := a["truncate"].(types.Object); !t.IsNull() {
			args := map[string]any{}
			if v := t.Attributes()["max_bytes"].(types.Int64); !v.IsNull() {
				args["maxBytes"] = v.ValueInt64()
			}
			in.Arguments = map[string]any{"truncate": args}
		} else if l := a["limit_facets"].(types.Object); !l.IsNull() {
			la := l.Attributes()
			in.Arguments = map[string]any{"limitFacets": map[string]any{
				"max": la["max"].(types.Int64).ValueInt64(), "scope": la["scope"].(types.String).ValueString()}}
		}
		// Nil when neither kind is set (validation skips one unknown at plan time): writeSettings refuses it.
		out = append(out, in)
	}
	return out
}

func settingsValue(have []client.ParserSetting) types.List {
	elems := make([]attr.Value, 0, len(have))
	for _, s := range have {
		vals := map[string]attr.Value{
			"conditions":   conditionsFromAPI(s.Conditions),
			"truncate":     types.ObjectNull(truncateAttrTypes),
			"limit_facets": types.ObjectNull(limitFacetsAttrTypes),
		}
		num := func(k string) attr.Value {
			if n, ok := s.Arguments[k].(float64); ok {
				return types.Int64Value(int64(n))
			}
			return types.Int64Null()
		}
		switch s.Arguments["__typename"] {
		case "TruncateArguments":
			vals["truncate"] = types.ObjectValueMust(truncateAttrTypes, map[string]attr.Value{"max_bytes": num("maxBytes")})
		case "LimitFacetsArguments":
			scope, _ := s.Arguments["scope"].(string)
			vals["limit_facets"] = types.ObjectValueMust(limitFacetsAttrTypes, map[string]attr.Value{"max": num("max"), "scope": types.StringValue(scope)})
		}
		elems = append(elems, types.ObjectValueMust(settingAttrTypes, vals))
	}
	return types.ListValueMust(settingObjType, elems)
}

func (r *LogParserSettingsResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan LogParserSettingsResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if refuseIfLocked(ctx, r.client, client.ManagedTypeLogParserSettings, client.LogParserSettingsMarkerName, "list of log parser settings", logParserSettingsID, &resp.Diagnostics) {
		return
	}
	have, err := r.client.GetParserSettings(ctx)
	if err != nil {
		resp.Diagnostics.AddError("Failed to read the log parser settings", err.Error())
		return
	}
	if len(have) > 0 {
		resp.Diagnostics.AddError("Log parser settings already exist",
			fmt.Sprintf("There are %d log parser setting(s), made outside this Terraform configuration. Creating this "+
				"resource would replace them. Import them instead: terraform import <address> %s", len(have), logParserSettingsID))
		return
	}
	if !r.writeSettings(ctx, plan.input(), &resp.Diagnostics) {
		return
	}
	plan.ID = types.StringValue(logParserSettingsID)
	plan.Managed = lockAfterCreate(ctx, r.client, client.ManagedTypeLogParserSettings, client.LogParserSettingsMarkerName, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *LogParserSettingsResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state LogParserSettingsResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	have, err := r.client.GetParserSettings(ctx)
	if err != nil {
		resp.Diagnostics.AddError("Failed to read the log parser settings", err.Error())
		return
	}
	state.ID = types.StringValue(logParserSettingsID)
	state.Settings = settingsValue(have)
	state.Managed = readLocked(ctx, r.client, client.ManagedTypeLogParserSettings, client.LogParserSettingsMarkerName, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *LogParserSettingsResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan LogParserSettingsResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if !r.writeSettings(ctx, plan.input(), &resp.Diagnostics) {
		return
	}
	plan.ID = types.StringValue(logParserSettingsID)
	plan.Managed = lockObject(ctx, r.client, client.ManagedTypeLogParserSettings, client.LogParserSettingsMarkerName, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

// writeSettings writes the settings, refusing one that sets no kind.
func (r *LogParserSettingsResource) writeSettings(ctx context.Context, in []client.ParserSettingInput, diags *diag.Diagnostics) bool {
	for i, s := range in {
		if s.Arguments == nil {
			diags.AddAttributeError(path.Root("settings").AtListIndex(i), "Set truncate or limit_facets",
				"Each setting sets exactly one of truncate and limit_facets.")
			return false
		}
	}
	if _, err := r.client.SetParserSettings(ctx, in); err != nil {
		diags.AddError("Failed to write the log parser settings", err.Error())
		return false
	}
	return true
}

// Delete removes every setting and the lock.
func (r *LogParserSettingsResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	if _, err := r.client.SetParserSettings(ctx, nil); err != nil {
		resp.Diagnostics.AddError("Failed to remove the log parser settings", err.Error())
		return
	}
	if err := r.client.DetachManagedObject(ctx, client.ManagedTypeLogParserSettings, client.LogParserSettingsMarkerName); err != nil {
		resp.Diagnostics.AddWarning("Failed to remove the log parser settings' Managed by Terraform marker",
			fmt.Sprintf("The settings were removed, but their marker in user-mgmt-service wasn't, so they still can't "+
				"be changed outside Terraform: %s", err))
	}
}

// ImportState takes the singleton's id, "default".
func (r *LogParserSettingsResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	if req.ID != logParserSettingsID {
		resp.Diagnostics.AddError("Invalid import ID", fmt.Sprintf("Import with the ID %q.", logParserSettingsID))
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), logParserSettingsID)...)
}
