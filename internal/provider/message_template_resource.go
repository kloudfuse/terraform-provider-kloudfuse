package provider

import (
	"context"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

var (
	_ resource.Resource                = &MessageTemplateResource{}
	_ resource.ResourceWithConfigure   = &MessageTemplateResource{}
	_ resource.ResourceWithImportState = &MessageTemplateResource{}
	_ resource.ResourceWithModifyPlan  = &MessageTemplateResource{}
)

// NewMessageTemplateResource returns the kloudfuse_message_template resource.
func NewMessageTemplateResource() resource.Resource { return &MessageTemplateResource{} }

// MessageTemplateResource manages a notification template.
type MessageTemplateResource struct {
	client *client.Client
}

// MessageTemplateResourceModel is the resource's state.
type MessageTemplateResourceModel struct {
	ID       types.String `tfsdk:"id"`
	Name     types.String `tfsdk:"name"`
	Template types.String `tfsdk:"template"`
	Managed  types.Bool   `tfsdk:"managed"`
}

func (r *MessageTemplateResource) Metadata(ctx context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_message_template"
}

func (r *MessageTemplateResource) Schema(ctx context.Context, req resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "A notification template (Go templates with `{{ define \"name\" }}` blocks) that " +
			"contact point settings can use, e.g. `{{ template \"name\" . }}`.",
		Attributes: map[string]schema.Attribute{
			"managed": managedAttribute(),
			"id": schema.StringAttribute{
				MarkdownDescription: "Grafana's uid for the template. It can change when the template is renamed.",
				Computed:            true,
			},
			"name": schema.StringAttribute{
				MarkdownDescription: "Template group name, unique. Renaming happens in place.",
				Required:            true,
				Validators:          []validator.String{stringvalidator.LengthAtLeast(1), noSlash(), notDotSegment()},
			},
			"template": schema.StringAttribute{
				MarkdownDescription: "Template content.",
				Required:            true,
				Validators:          []validator.String{stringvalidator.LengthAtLeast(1)},
				PlanModifiers:       []planmodifier.String{trimTrailingNewlineEqual{}},
			},
		},
	}
}

func (r *MessageTemplateResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() {
		return
	}
	requireAvailable(ctx, r.client, "kloudfuse_message_template", kindResource, &resp.Diagnostics)
	// The uid is derived from the name: unknown when the name changes.
	var plan, state MessageTemplateResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if req.State.Raw.IsNull() {
		return
	}
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if plan.Name.Equal(state.Name) {
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("id"), state.ID)...)
	}
}

func (r *MessageTemplateResource) Configure(ctx context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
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

func (r *MessageTemplateResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan MessageTemplateResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	name := plan.Name.ValueString()
	if existing, err := r.client.FindTemplateByTitle(ctx, name); err != nil {
		resp.Diagnostics.AddError("Failed to create message template", err.Error())
		return
	} else if existing != nil {
		resp.Diagnostics.AddAttributeError(path.Root("name"), "Message template already exists",
			fmt.Sprintf("A message template named %q already exists. To manage it with Terraform, import it: "+
				"terraform import <address> %s", name, name))
		return
	}
	tg, err := r.client.CreateTemplate(ctx, name, plan.Template.ValueString())
	if err != nil {
		got, ferr := r.client.FindTemplateByTitle(ctx, name)
		if !ambiguousFailure(err) || ferr != nil || got == nil || got.Spec.Content != plan.Template.ValueString() {
			resp.Diagnostics.AddError("Failed to create message template", err.Error())
			return
		}
		tg = got
	}
	plan.ID = types.StringValue(tg.Metadata.Name)
	plan.Managed = lockAfterCreate(ctx, r.client, client.ManagedTypeMessageTemplate, name, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *MessageTemplateResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state MessageTemplateResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	tg, err := r.find(ctx, state.ID.ValueString(), state.Name.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Failed to read message template", err.Error())
		return
	}
	if tg == nil {
		resp.State.RemoveResource(ctx)
		return
	}
	state.ID = types.StringValue(tg.Metadata.Name)
	state.Name = types.StringValue(tg.Spec.Title)
	if !sameTemplate(state.Template.ValueString(), tg.Spec.Content) {
		state.Template = types.StringValue(tg.Spec.Content)
	}
	state.Managed = readLocked(ctx, r.client, client.ManagedTypeMessageTemplate, tg.Spec.Title, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *MessageTemplateResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state MessageTemplateResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	current, err := r.find(ctx, state.ID.ValueString(), state.Name.ValueString())
	if err != nil || current == nil {
		if err == nil {
			err = fmt.Errorf("template %q no longer exists", state.Name.ValueString())
		}
		resp.Diagnostics.AddError("Failed to update message template", err.Error())
		return
	}
	renaming := plan.Name.ValueString() != current.Spec.Title
	if renaming {
		// Refuse a name another template owns, so a lost response below can
		// only ever be reconciled to this template.
		owner, ferr := r.client.FindTemplateByTitle(ctx, plan.Name.ValueString())
		if ferr != nil {
			resp.Diagnostics.AddError("Failed to update message template", ferr.Error())
			return
		}
		if owner != nil && owner.Metadata.Name != current.Metadata.Name {
			resp.Diagnostics.AddAttributeError(path.Root("name"), "Message template already exists",
				fmt.Sprintf("A message template named %q already exists.", plan.Name.ValueString()))
			return
		}
	}
	tg, err := r.client.UpdateTemplate(ctx, current.Metadata.Name, current.Metadata.ResourceVersion,
		plan.Name.ValueString(), plan.Template.ValueString())
	if err != nil {
		// The response may have been lost after the write (a rename changes
		// the uid). Accept the template under the planned name only if it is
		// this one: the same uid, or, after a rename, the old uid is gone.
		got, ferr := r.client.FindTemplateByTitle(ctx, plan.Name.ValueString())
		ok := client.AmbiguousWrite(err) && ferr == nil && got != nil && sameTemplate(got.Spec.Content, plan.Template.ValueString())
		if ok && got.Metadata.Name != current.Metadata.Name {
			_, gerr := r.client.GetTemplate(ctx, current.Metadata.Name)
			ok = renaming && client.IsNotFound(gerr)
		}
		if !ok {
			resp.Diagnostics.AddError("Failed to update message template", err.Error())
			return
		}
		tg = got
	}
	plan.ID = types.StringValue(tg.Metadata.Name)
	plan.Managed = lockObject(ctx, r.client, client.ManagedTypeMessageTemplate, plan.Name.ValueString(), &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *MessageTemplateResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state MessageTemplateResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	tg, err := r.find(ctx, state.ID.ValueString(), state.Name.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Failed to delete message template", err.Error())
		return
	}
	if tg == nil {
		return
	}
	if err := r.client.DeleteTemplate(ctx, tg.Metadata.Name); err != nil && !client.IsNotFound(err) {
		resp.Diagnostics.AddError("Failed to delete message template", err.Error())
	}
}

// ImportState takes the template's name (its title), which is what users
// see; the uid is looked up on read.
func (r *MessageTemplateResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	if !validNameID(req.ID) {
		resp.Diagnostics.AddError("Invalid import ID", invalidNameIDDetail(req.ID))
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("name"), req.ID)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), "")...)
}

// find looks a template up by uid, falling back to its name (the uid changes
// when the template is renamed outside Terraform, or after an import).
func (r *MessageTemplateResource) find(ctx context.Context, uid, name string) (*client.TemplateGroup, error) {
	if uid != "" {
		tg, err := r.client.GetTemplate(ctx, uid)
		if err == nil {
			return tg, nil
		}
		if !client.IsNotFound(err) {
			return nil, err
		}
	}
	return r.client.FindTemplateByTitle(ctx, name)
}

// sameTemplate ignores trailing newlines, which heredocs add.
func sameTemplate(a, b string) bool { return trimNL(a) == trimNL(b) }

func trimNL(s string) string {
	for len(s) > 0 && (s[len(s)-1] == '\n' || s[len(s)-1] == '\r') {
		s = s[:len(s)-1]
	}
	return s
}

// trimTrailingNewlineEqual keeps the state value when the configured one
// differs only in trailing newlines.
type trimTrailingNewlineEqual struct{}

func (trimTrailingNewlineEqual) Description(context.Context) string {
	return "Ignores trailing newlines."
}

func (m trimTrailingNewlineEqual) MarkdownDescription(ctx context.Context) string {
	return m.Description(ctx)
}

func (trimTrailingNewlineEqual) PlanModifyString(_ context.Context, req planmodifier.StringRequest, resp *planmodifier.StringResponse) {
	if req.StateValue.IsNull() || req.PlanValue.IsUnknown() || req.PlanValue.IsNull() {
		return
	}
	if sameTemplate(req.StateValue.ValueString(), req.PlanValue.ValueString()) {
		resp.PlanValue = req.StateValue
	}
}
