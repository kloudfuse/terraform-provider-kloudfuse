package provider

import (
	"context"
	"fmt"
	"net/url"

	"github.com/hashicorp/terraform-plugin-framework/diag"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

// goneFromState decides, for a Read that didn't find its object, whether to
// drop the object from the state. logs-query-service answers "not found"
// also for an object the token can't see (folder RBAC). While the object's
// Managed by Terraform marker exists it was most likely not deleted (the
// lock refuses deletes from the UI, and destroying removes the marker), so
// Read fails instead: dropping it would make the next apply try to create
// it again, over the live object. An unmarked object (imported and not yet
// applied, or detached) can't be told apart from a deleted one and is
// dropped. what is "lookup table", etc.
func goneFromState(ctx context.Context, c *client.Client, entityType, name, what, cause string, diags *diag.Diagnostics) bool {
	marked, err := c.IsManagedObject(ctx, entityType, name)
	if err != nil {
		diags.AddError(fmt.Sprintf("Failed to read %s", what),
			fmt.Sprintf("Kloudfuse didn't return %s %q, and its Managed by Terraform marker couldn't be read to "+
				"tell whether it was deleted: %s", what, name, err))
		return false
	}
	if !marked {
		return true
	}
	diags.AddError(fmt.Sprintf("Kloudfuse didn't return %s %q", what, name),
		fmt.Sprintf("Kloudfuse answered as if %s %q didn't exist, but its Managed by Terraform marker is still "+
			"set, so it most likely wasn't deleted: %s It's kept in the state rather than recreated over the "+
			"live object, and every refresh fails until this is resolved. If it really was deleted, either "+
			"remove it from the state (terraform state rm <address>) so the next apply creates it again, or "+
			"remove its marker (DELETE /rbac/managed-objects/%s/%s against the provider's URL, with its "+
			"token) so the next refresh drops it.",
			what, name, cause, url.PathEscape(entityType), url.PathEscape(name)))
	return false
}
