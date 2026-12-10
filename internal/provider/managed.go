package provider

import (
	"context"
	"fmt"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

// managedAttribute is the computed "managed" attribute of every resource
// whose object can carry the "Managed by Terraform" lock. Read reports
// whether the object is locked; the plan always wants true. So an object
// that isn't locked (just imported, or detached by an admin in the UI) shows
// as "managed = false -> true", and the apply locks it.
func managedAttribute() schema.BoolAttribute {
	return schema.BoolAttribute{
		MarkdownDescription: "Whether the object carries the \"Managed by Terraform\" lock, which blocks changes " +
			"from the UI and other API clients. Terraform sets it on every create and update. It reads `false` " +
			"after an import, or after an admin detaches the object in the UI; the next apply locks it again.",
		Computed:      true,
		PlanModifiers: []planmodifier.Bool{planManagedTrue{}},
	}
}

type planManagedTrue struct{}

func (planManagedTrue) Description(context.Context) string {
	return "Plans the lock as set."
}

func (m planManagedTrue) MarkdownDescription(ctx context.Context) string { return m.Description(ctx) }

func (planManagedTrue) PlanModifyBool(_ context.Context, req planmodifier.BoolRequest, resp *planmodifier.BoolResponse) {
	// Destroy; or create, where it stays unknown: a create whose lock fails
	// saves false without an error (see lockAfterCreate).
	if req.Plan.Raw.IsNull() || req.State.Raw.IsNull() {
		return
	}
	resp.PlanValue = types.BoolValue(true)
}

// lockObject sets the lock after a successful update and returns the value
// for "managed". If it fails, the update itself stands: "managed" is saved
// as false, so the next plan retries the lock.
func lockObject(ctx context.Context, c *client.Client, entityType, name string, diags *diag.Diagnostics) types.Bool {
	if err := c.MarkManagedObject(ctx, entityType, name); err != nil {
		diags.AddError("Failed to lock the object as Managed by Terraform", lockFailureDetail(entityType, name, err))
		return types.BoolValue(false)
	}
	return types.BoolValue(true)
}

// lockAfterCreate is lockObject for Create. A failure is only a warning:
// an error from Create would taint the new object, and the next apply would
// replace it (a new service account loses its tokens) instead of retrying
// the lock with an in-place update.
func lockAfterCreate(ctx context.Context, c *client.Client, entityType, name string, diags *diag.Diagnostics) types.Bool {
	if err := c.MarkManagedObject(ctx, entityType, name); err != nil {
		diags.AddWarning("Failed to lock the object as Managed by Terraform", lockFailureDetail(entityType, name, err))
		return types.BoolValue(false)
	}
	return types.BoolValue(true)
}

func lockFailureDetail(entityType, name string, err error) string {
	return fmt.Sprintf("The %s %q was saved, but the \"Managed by Terraform\" lock couldn't be set, so it can "+
		"still be changed in the UI. The next apply retries. Error: %s", entityType, name, markerErrorDetail(entityType, err))
}

// markerErrorDetail describes a managed-objects error. user-mgmt-service
// answers 400 "invalid entity_type, must be one of: ..." for a marker type it
// doesn't know (managed_object_handler.go managedObjectVars), which means the
// install predates locking that kind of object. Other 400s (a missing
// header, an empty name) keep their own message.
func markerErrorDetail(entityType string, err error) string {
	if client.IsBadRequest(err) && strings.Contains(err.Error(), "invalid entity_type") {
		return fmt.Sprintf("%s (this Kloudfuse release can't lock %s objects; upgrade Kloudfuse to use this resource)", err, entityType)
	}
	return err.Error()
}

// readLocked reads whether the object carries the lock.
func readLocked(ctx context.Context, c *client.Client, entityType, name string, diags *diag.Diagnostics) types.Bool {
	locked, err := c.IsManagedObject(ctx, entityType, name)
	if err != nil {
		diags.AddError("Failed to read the Managed by Terraform lock", markerErrorDetail(entityType, err))
		return types.BoolNull()
	}
	return types.BoolValue(locked)
}

// refuseIfLocked adds an error and returns true if the object already
// carries the lock, for Create of objects that exist independently of the
// resource (rows keyed by an owner, singletons): a marker there means
// another configuration, workspace or provider alias already manages it.
func refuseIfLocked(ctx context.Context, c *client.Client, entityType, name, what, importID string, diags *diag.Diagnostics) bool {
	locked, err := c.IsManagedObject(ctx, entityType, name)
	if err != nil {
		diags.AddError("Failed to read the Managed by Terraform lock", markerErrorDetail(entityType, err))
		return true
	}
	if locked {
		diags.AddError("Already managed by Terraform",
			fmt.Sprintf("The %s is already locked as managed by Terraform, so another configuration, workspace or "+
				"provider alias manages it. Manage it there, or remove it from there and import it here with: "+
				"terraform import <address> %q. A replacement with create_before_destroy (including -replace) also "+
				"lands here, because the new instance would take over what the old one still holds and destroying the "+
				"old one would then remove it; drop create_before_destroy from this resource.", what, importID))
		return true
	}
	return false
}
