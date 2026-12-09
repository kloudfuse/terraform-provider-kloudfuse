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
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringdefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
	prommodel "github.com/prometheus/common/model"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

var (
	_ resource.Resource                = &DerivedMetricResource{}
	_ resource.ResourceWithConfigure   = &DerivedMetricResource{}
	_ resource.ResourceWithImportState = &DerivedMetricResource{}
	_ resource.ResourceWithModifyPlan  = &DerivedMetricResource{}
)

// derivedMetricNameRE is a Prometheus metric name (the legacy scheme
// config-mgmt-service validates outputMetricName with).
var derivedMetricNameRE = regexp.MustCompile(`^[a-zA-Z_:][a-zA-Z0-9_:]*$`)

// Interval bounds config-mgmt-service enforces (validateDerivedMetricInterval).
const (
	derivedMetricMinInterval = prommodel.Duration(60 * 1e9)
	derivedMetricMaxInterval = prommodel.Duration(3600 * 1e9)
)

// NewDerivedMetricResource returns the kloudfuse_derived_metric resource.
func NewDerivedMetricResource() resource.Resource { return &DerivedMetricResource{} }

// DerivedMetricResource manages a derived metric in config-mgmt-service.
type DerivedMetricResource struct {
	client *client.Client
}

// DerivedMetricResourceModel is the resource's state.
type DerivedMetricResourceModel struct {
	ID               types.String `tfsdk:"id"`
	OutputMetricName types.String `tfsdk:"output_metric_name"`
	Expression       types.String `tfsdk:"expression"`
	Interval         types.String `tfsdk:"interval"`
	Folder           types.String `tfsdk:"folder"`
	Enabled          types.Bool   `tfsdk:"enabled"`
	Managed          types.Bool   `tfsdk:"managed"`
}

func (r *DerivedMetricResource) Metadata(ctx context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_derived_metric"
}

func (r *DerivedMetricResource) Schema(ctx context.Context, req resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "A derived metric (a recording rule): Kloudfuse evaluates a PromQL expression on an " +
			"interval and stores the result as a new metric, `output_metric_name`, which can be queried like any " +
			"other. `output_metric_name` can't be changed in place; changing it replaces the derived metric.",
		Attributes: map[string]schema.Attribute{
			"managed": managedAttribute(),
			"id": schema.StringAttribute{
				MarkdownDescription: "The output metric name, and the import ID.",
				Computed:            true,
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"output_metric_name": schema.StringAttribute{
				MarkdownDescription: "Name of the metric the expression's result is stored as: a Prometheus metric name " +
					"(letters, digits, `_` and `:`, not starting with a digit), unique among derived metrics. Changing " +
					"it replaces the derived metric.",
				Required: true,
				Validators: []validator.String{stringvalidator.RegexMatches(derivedMetricNameRE,
					"must be a Prometheus metric name: letters, digits, _ and :, not starting with a digit")},
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"expression": schema.StringAttribute{
				MarkdownDescription: "The PromQL expression to evaluate, for example " +
					"`sum by (service) (rate(http_requests_total[5m]))`. Nothing fills template variables in it " +
					"(`$__rate_interval` and the like), so write ranges out.",
				Required:   true,
				Validators: []validator.String{derivedMetricExpressionNotBlank{}},
			},
			"interval": schema.StringAttribute{
				MarkdownDescription: "How often the expression is evaluated, as a Prometheus duration from `1m` to `1h`, " +
					"for example `5m`. Defaults to `1m`.",
				Optional:   true,
				Computed:   true,
				Default:    stringdefault.StaticString("1m"),
				Validators: []validator.String{derivedMetricInterval{}},
			},
			"folder": schema.StringAttribute{
				MarkdownDescription: "Uid of the folder the derived metric is filed in, for example " +
					"`kloudfuse_folder.metrics.uid`. `\"\"` is the root (General) folder, as in the UI.",
				Required: true,
			},
			"enabled": schema.BoolAttribute{
				MarkdownDescription: "Whether the expression is evaluated. `false` pauses the derived metric, as " +
					"Pause in the UI does: it keeps its definition but stops producing samples. Defaults to `true`.",
				Optional: true,
				Computed: true,
				Default:  booldefault.StaticBool(true),
			},
		},
	}
}

// derivedMetricExpressionNotBlank refuses an expression that is empty or only whitespace.
type derivedMetricExpressionNotBlank struct{}

func (derivedMetricExpressionNotBlank) Description(context.Context) string {
	return "must not be blank"
}

func (v derivedMetricExpressionNotBlank) MarkdownDescription(ctx context.Context) string {
	return v.Description(ctx)
}

func (derivedMetricExpressionNotBlank) ValidateString(_ context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	if strings.TrimSpace(req.ConfigValue.ValueString()) == "" {
		resp.Diagnostics.AddAttributeError(req.Path, "Missing "+req.Path.String(), "A derived metric needs a PromQL expression.")
	}
}

// derivedMetricInterval checks an interval as config-mgmt-service does: a
// Prometheus duration from 1m to 1h.
type derivedMetricInterval struct{}

func (derivedMetricInterval) Description(context.Context) string {
	return "must be a Prometheus duration from 1m to 1h"
}

func (v derivedMetricInterval) MarkdownDescription(ctx context.Context) string {
	return v.Description(ctx)
}

func (derivedMetricInterval) ValidateString(_ context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	s := req.ConfigValue.ValueString()
	d, err := prommodel.ParseDuration(s)
	switch {
	case err != nil:
		resp.Diagnostics.AddAttributeError(req.Path, "Invalid interval",
			fmt.Sprintf("%q isn't a Prometheus duration (such as 1m, 5m or 1h30m): %s", s, err))
	case d < derivedMetricMinInterval || d > derivedMetricMaxInterval:
		resp.Diagnostics.AddAttributeError(req.Path, "Invalid interval",
			fmt.Sprintf("%q: the interval must be from 1m to 1h.", s))
	}
}

func (r *DerivedMetricResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() {
		return
	}
	requireAvailable(ctx, r.client, "kloudfuse_derived_metric", kindResource, &resp.Diagnostics)
}

func (r *DerivedMetricResource) Configure(ctx context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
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

func (r *DerivedMetricResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan DerivedMetricResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	name := plan.OutputMetricName.ValueString()
	dm, err := r.client.CreateDerivedMetric(ctx, client.DerivedMetricInput{
		OutputMetricName: name,
		Expression:       plan.Expression.ValueString(),
		Interval:         plan.Interval.ValueString(),
		FolderID:         plan.Folder.ValueString(),
	})
	if err != nil {
		resp.Diagnostics.AddError("Failed to create derived metric", err.Error())
		return
	}
	plan.ID = types.StringValue(name)
	if want := plan.Enabled.ValueBool(); dm.Enabled != want {
		// The server creates metrics enabled. A failed pause is an error, and
		// the metric, evaluated against a plan that paused it, is deleted
		// again; only if that fails too is it saved as it is (tainted), for
		// the next apply to replace.
		if _, err := r.client.SetDerivedMetricEnabled(ctx, name, want); err != nil {
			detail := fmt.Sprintf("Derived metric %q was created (the server creates metrics enabled), but couldn't be paused: %s.", name, err)
			delErr := r.client.DeleteDerivedMetric(ctx, name)
			if delErr == nil {
				resp.Diagnostics.AddError("Failed to pause the new derived metric", detail+" The metric was deleted again; the next apply creates it.")
				return
			}
			resp.Diagnostics.AddError("Failed to pause the new derived metric", fmt.Sprintf("%s It couldn't be deleted again either "+
				"(%s), so it's saved in state as it is, and the next apply replaces it.", detail, delErr))
			plan.Enabled = types.BoolValue(dm.Enabled)
			plan.Managed = types.BoolValue(false)
			resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
			return
		}
	}
	plan.Managed = lockAfterCreate(ctx, r.client, client.ManagedTypeDerivedMetric, name, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *DerivedMetricResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state DerivedMetricResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	dm, err := r.client.GetDerivedMetric(ctx, state.ID.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Failed to read derived metric", err.Error())
		return
	}
	if dm == nil || dm.OutputMetricName == "" {
		resp.State.RemoveResource(ctx)
		return
	}
	state.applyDerivedMetric(dm)
	state.Managed = readLocked(ctx, r.client, client.ManagedTypeDerivedMetric, dm.OutputMetricName, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

// applyDerivedMetric copies a read derived metric into m, keeping m's
// interval when the server's is the same duration written differently.
func (m *DerivedMetricResourceModel) applyDerivedMetric(dm *client.DerivedMetric) {
	m.ID = types.StringValue(dm.OutputMetricName)
	m.OutputMetricName = types.StringValue(dm.OutputMetricName)
	m.Expression = types.StringValue(dm.Expression)
	if !derivedMetricSameInterval(m.Interval, dm.Interval) {
		m.Interval = types.StringValue(dm.Interval)
	}
	m.Folder = types.StringValue(dm.FolderID)
	m.Enabled = types.BoolValue(dm.Enabled)
}

// derivedMetricSameInterval reports whether current is a known duration equal to server.
func derivedMetricSameInterval(current types.String, server string) bool {
	if current.IsNull() || current.IsUnknown() {
		return false
	}
	a, errA := prommodel.ParseDuration(current.ValueString())
	b, errB := prommodel.ParseDuration(server)
	return errA == nil && errB == nil && a == b
}

func (r *DerivedMetricResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state DerivedMetricResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	name := state.ID.ValueString()
	dm, err := r.client.UpdateDerivedMetric(ctx, name, client.UpdateDerivedMetricInput{
		Expression: plan.Expression.ValueString(),
		Interval:   plan.Interval.ValueString(),
		FolderID:   plan.Folder.ValueString(),
	})
	if err != nil {
		resp.Diagnostics.AddError("Failed to update derived metric", err.Error())
		return
	}
	if want := plan.Enabled.ValueBool(); dm.Enabled != want {
		if _, err := r.client.SetDerivedMetricEnabled(ctx, name, want); err != nil {
			action := "resume"
			if !want {
				action = "pause"
			}
			resp.Diagnostics.AddError("Failed to "+action+" derived metric", err.Error())
			// The update stands; save the metric as it is.
			plan.Enabled = types.BoolValue(dm.Enabled)
		}
	}
	plan.ID = state.ID
	plan.Managed = lockObject(ctx, r.client, client.ManagedTypeDerivedMetric, name, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *DerivedMetricResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state DerivedMetricResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	name := state.ID.ValueString()
	if err := r.client.DeleteDerivedMetric(ctx, name); err != nil {
		resp.Diagnostics.AddError("Failed to delete derived metric", err.Error())
		return
	}
	if err := r.client.DetachManagedObject(ctx, client.ManagedTypeDerivedMetric, name); err != nil {
		resp.Diagnostics.AddWarning("Failed to remove the derived metric's Managed by Terraform marker",
			fmt.Sprintf("Derived metric %s was deleted, but its marker in user-mgmt-service wasn't removed: %s", name, err))
	}
}

// ImportState takes the output metric name.
func (r *DerivedMetricResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	if !derivedMetricNameRE.MatchString(req.ID) {
		resp.Diagnostics.AddError("Invalid import ID",
			fmt.Sprintf("Expected a derived metric's output metric name (a Prometheus metric name), got %q.", req.ID))
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), req.ID)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("output_metric_name"), req.ID)...)
}
