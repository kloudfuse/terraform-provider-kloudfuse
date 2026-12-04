package provider

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/boolplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64default"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

var (
	_ resource.Resource                = &LlmModelPriceResource{}
	_ resource.ResourceWithConfigure   = &LlmModelPriceResource{}
	_ resource.ResourceWithImportState = &LlmModelPriceResource{}
	_ resource.ResourceWithModifyPlan  = &LlmModelPriceResource{}
)

// llmMaxRatePerToken is agent-query-service's cap on a rate, in micro-cents
// per token ($10 per token).
const llmMaxRatePerToken = 1_000_000_000

// llmModelNameRE matches a model name as stored: not blank, no surrounding
// whitespace (agent-query-service trims it), and no "/" (the name keys the
// lock's marker, whose path user-mgmt-service routes on decoded).
var llmModelNameRE = regexp.MustCompile(`^[^/\s](?:[^/]*[^/\s])?$`)

// llmMatchPatternRE matches a pattern as stored: not blank, no surrounding
// whitespace (agent-query-service trims it).
var llmMatchPatternRE = regexp.MustCompile(`^\S(?:.*\S)?$`)

// NewLlmModelPriceResource returns the kloudfuse_llm_model_price resource.
func NewLlmModelPriceResource() resource.Resource { return &LlmModelPriceResource{} }

// LlmModelPriceResource manages a user price in agent-query-service's LLM
// model price table.
type LlmModelPriceResource struct {
	client *client.Client
}

// LlmModelPriceResourceModel is the resource's state.
type LlmModelPriceResourceModel struct {
	ModelName          types.String `tfsdk:"model_name"`
	MatchPattern       types.String `tfsdk:"match_pattern"`
	InputPerToken      types.Int64  `tfsdk:"input_per_token"`
	OutputPerToken     types.Int64  `tfsdk:"output_per_token"`
	CacheReadPerToken  types.Int64  `tfsdk:"cache_read_per_token"`
	CacheWritePerToken types.Int64  `tfsdk:"cache_write_per_token"`
	OverridesBuiltin   types.Bool   `tfsdk:"overrides_builtin"`
	Managed            types.Bool   `tfsdk:"managed"`
}

func (r *LlmModelPriceResource) Metadata(ctx context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_llm_model_price"
}

func llmRateAttribute(what string, required bool) schema.Int64Attribute {
	a := schema.Int64Attribute{
		MarkdownDescription: "Price of a " + what + ", in whole micro-cents per token (1 cent = 1,000,000 " +
			"micro-cents; $3 per million tokens is `300`). 0 to 1,000,000,000.",
		Validators: []validator.Int64{int64validator.Between(0, llmMaxRatePerToken)},
	}
	if required {
		a.Required = true
	} else {
		a.MarkdownDescription += " Defaults to `0`."
		a.Optional, a.Computed, a.Default = true, true, int64default.StaticInt64(0)
	}
	return a
}

func (r *LlmModelPriceResource) Schema(ctx context.Context, req resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "A price in the LLM model price table that LLM Observability costs spans with (the " +
			"model prices an admin edits in the UI). Kloudfuse ships built-in prices for common models; a price set here " +
			"adds a model, or replaces the built-in price of one with the same name.\n\n" +
			"Destroying the resource removes the price. For a model with a built-in price, the built-in price " +
			"applies again; otherwise the model has no price, and its spans no cost. Creating a price for a model " +
			"that already has one set (in the UI, or by another configuration) fails: import it instead. Needs " +
			"LLM Observability (agentic) enabled.",
		Attributes: map[string]schema.Attribute{
			"managed": managedAttribute(),
			"model_name": schema.StringAttribute{
				MarkdownDescription: "Name of the model, the price's key and the import ID. Use a built-in model's " +
					"name to replace its price. Must not be blank, start or end with whitespace, or contain `/`. " +
					"Changing it replaces the price.",
				Required:      true,
				Validators:    []validator.String{stringvalidator.RegexMatches(llmModelNameRE, "must not be blank, start or end with whitespace, or contain \"/\"")},
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"match_pattern": schema.StringAttribute{
				MarkdownDescription: "Regular expression (RE2 syntax) matched against the start of a span's model " +
					"name; it must match up to the end of the name or to one of `-`, `@`, `:`, `/`, `.` and `_`, so " +
					"`gpt-4o` matches `gpt-4o-2024-08-06` but not `gpt-4o1`. Defaults to the model name, with regular " +
					"expression syntax escaped.",
				Optional: true,
				Computed: true,
				Validators: []validator.String{
					stringvalidator.RegexMatches(llmMatchPatternRE, "must not be blank or start or end with whitespace"),
					llmMatchPatternValidator{},
				},
				PlanModifiers: []planmodifier.String{llmDefaultMatchPattern{}},
			},
			"input_per_token":       llmRateAttribute("prompt (input) token", true),
			"output_per_token":      llmRateAttribute("completion (output) token", true),
			"cache_read_per_token":  llmRateAttribute("prompt token read from the cache", false),
			"cache_write_per_token": llmRateAttribute("prompt token written to the cache", false),
			"overrides_builtin": schema.BoolAttribute{
				MarkdownDescription: "Whether this price replaces a built-in one.",
				Computed:            true,
				PlanModifiers:       []planmodifier.Bool{boolplanmodifier.UseStateForUnknown()},
			},
		},
	}
}

// llmMatchPatternValidator requires a pattern agent-query-service compiles,
// alone and anchored as it uses it.
type llmMatchPatternValidator struct{}

func (llmMatchPatternValidator) Description(context.Context) string {
	return "must be a valid regular expression"
}

func (v llmMatchPatternValidator) MarkdownDescription(ctx context.Context) string {
	return v.Description(ctx)
}

func (llmMatchPatternValidator) ValidateString(_ context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	p := req.ConfigValue.ValueString()
	_, err := regexp.Compile(p)
	if err == nil {
		_, err = regexp.Compile(`^(?:` + p + `)(?:[-@:/._]|$)`)
	}
	if err != nil {
		resp.Diagnostics.AddAttributeError(req.Path, "Invalid match pattern", fmt.Sprintf("%q doesn't compile: %s.", p, err))
	}
}

// llmDefaultMatchPattern plans an unset match_pattern as the default
// agent-query-service gives it, the quoted model name.
type llmDefaultMatchPattern struct{}

func (llmDefaultMatchPattern) Description(context.Context) string {
	return "Defaults to the model name, quoted."
}

func (m llmDefaultMatchPattern) MarkdownDescription(ctx context.Context) string {
	return m.Description(ctx)
}

func (llmDefaultMatchPattern) PlanModifyString(ctx context.Context, req planmodifier.StringRequest, resp *planmodifier.StringResponse) {
	if req.Plan.Raw.IsNull() || !req.ConfigValue.IsNull() {
		return
	}
	var name types.String
	resp.Diagnostics.Append(req.Plan.GetAttribute(ctx, path.Root("model_name"), &name)...)
	if name.IsUnknown() || name.IsNull() {
		return
	}
	resp.PlanValue = types.StringValue(regexp.QuoteMeta(name.ValueString()))
}

func (r *LlmModelPriceResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() {
		return
	}
	requireAvailable(ctx, r.client, "kloudfuse_llm_model_price", kindResource, &resp.Diagnostics)
}

func (r *LlmModelPriceResource) Configure(ctx context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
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

// llmWriteError is an agent-query-service write's error detail.
func llmWriteError(err error) string {
	if client.IsConfigManagedByTerraform(err) {
		return err.Error() + "\n\nThe price is locked as Managed by Terraform, and the request reached " +
			"agent-query-service without the provider's X-Kloudfuse-Managed-By header. Check that no proxy between " +
			"Terraform and Kloudfuse strips it."
	}
	return err.Error()
}

func (m *LlmModelPriceResourceModel) input() client.LlmModelPriceInput {
	in := client.LlmModelPriceInput{
		ModelName:          m.ModelName.ValueString(),
		InputPerToken:      strconv.FormatInt(m.InputPerToken.ValueInt64(), 10),
		OutputPerToken:     strconv.FormatInt(m.OutputPerToken.ValueInt64(), 10),
		CacheReadPerToken:  strconv.FormatInt(m.CacheReadPerToken.ValueInt64(), 10),
		CacheWritePerToken: strconv.FormatInt(m.CacheWritePerToken.ValueInt64(), 10),
	}
	if !m.MatchPattern.IsNull() && !m.MatchPattern.IsUnknown() {
		p := m.MatchPattern.ValueString()
		in.MatchPattern = &p
	}
	return in
}

// apply copies a user price into the model.
func (m *LlmModelPriceResourceModel) apply(p *client.LlmModelPrice) error {
	rates := []struct {
		field string
		in    string
		out   *types.Int64
	}{
		{"inputPerToken", p.InputPerToken, &m.InputPerToken},
		{"outputPerToken", p.OutputPerToken, &m.OutputPerToken},
		{"cacheReadPerToken", p.CacheReadPerToken, &m.CacheReadPerToken},
		{"cacheWritePerToken", p.CacheWritePerToken, &m.CacheWritePerToken},
	}
	for _, rate := range rates {
		v, err := strconv.ParseInt(strings.TrimSpace(rate.in), 10, 64)
		if err != nil {
			return fmt.Errorf("model %q: %s %q isn't a whole number", p.ModelName, rate.field, rate.in)
		}
		*rate.out = types.Int64Value(v)
	}
	m.ModelName = types.StringValue(p.ModelName)
	m.MatchPattern = types.StringValue(p.MatchPattern)
	m.OverridesBuiltin = types.BoolValue(p.OverridesBuiltin)
	return nil
}

func (r *LlmModelPriceResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan LlmModelPriceResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	name := plan.ModelName.ValueString()
	have, err := r.client.GetLlmModelPrice(ctx, name)
	if err != nil {
		resp.Diagnostics.AddError("Failed to read the LLM model price", err.Error())
		return
	}
	if have != nil && have.Source == client.LlmPriceSourceUser {
		resp.Diagnostics.AddError("LLM model price already set",
			fmt.Sprintf("Model %q already has a price set outside this configuration. Import it instead: "+
				"terraform import <address> '%s'.", name, name))
		return
	}
	p, err := r.client.UpsertLlmModelPrice(ctx, plan.input())
	if err != nil {
		resp.Diagnostics.AddError("Failed to set the LLM model price", llmWriteError(err))
		return
	}
	if p == nil {
		resp.Diagnostics.AddError("Failed to set the LLM model price",
			fmt.Sprintf("The price table agent-query-service returned has no row for %q. Please report this issue.", name))
		return
	}
	if err := plan.apply(p); err != nil {
		resp.Diagnostics.AddError("Unexpected LLM model price", err.Error())
		return
	}
	plan.Managed = lockAfterCreate(ctx, r.client, client.ManagedTypeLlmModelPrice, name, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *LlmModelPriceResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state LlmModelPriceResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	name := state.ModelName.ValueString()
	p, err := r.client.GetLlmModelPrice(ctx, name)
	if err != nil {
		resp.Diagnostics.AddError("Failed to read the LLM model price", err.Error())
		return
	}
	// No user price (removed outside Terraform; a built-in one may show
	// through): gone, so the next plan sets it again.
	if p == nil || p.Source != client.LlmPriceSourceUser {
		resp.State.RemoveResource(ctx)
		return
	}
	if err := state.apply(p); err != nil {
		resp.Diagnostics.AddError("Unexpected LLM model price", err.Error())
		return
	}
	state.Managed = readLocked(ctx, r.client, client.ManagedTypeLlmModelPrice, name, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *LlmModelPriceResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan LlmModelPriceResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	name := plan.ModelName.ValueString()
	p, err := r.client.UpsertLlmModelPrice(ctx, plan.input())
	if err != nil {
		resp.Diagnostics.AddError("Failed to update the LLM model price", llmWriteError(err))
		return
	}
	if p == nil {
		resp.Diagnostics.AddError("Failed to update the LLM model price",
			fmt.Sprintf("The price table agent-query-service returned has no row for %q. Please report this issue.", name))
		return
	}
	if err := plan.apply(p); err != nil {
		resp.Diagnostics.AddError("Unexpected LLM model price", err.Error())
		return
	}
	plan.Managed = lockObject(ctx, r.client, client.ManagedTypeLlmModelPrice, name, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *LlmModelPriceResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state LlmModelPriceResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	name := state.ModelName.ValueString()
	if err := r.client.DeleteLlmModelPrice(ctx, name); err != nil {
		resp.Diagnostics.AddError("Failed to remove the LLM model price", llmWriteError(err))
		return
	}
	if err := r.client.DetachManagedObject(ctx, client.ManagedTypeLlmModelPrice, name); err != nil {
		resp.Diagnostics.AddWarning("Failed to remove the LLM model price's Managed by Terraform marker",
			fmt.Sprintf("The price of %q was removed, but its marker in user-mgmt-service wasn't, so the UI can't "+
				"set a price for the model until an admin detaches it: %s", name, err))
	}
}

// ImportState takes the model name.
func (r *LlmModelPriceResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	if !llmModelNameRE.MatchString(req.ID) {
		resp.Diagnostics.AddError("Invalid import ID",
			fmt.Sprintf("Expected a model name (not blank, no surrounding whitespace, no \"/\"), got %q.", req.ID))
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("model_name"), req.ID)...)
}
