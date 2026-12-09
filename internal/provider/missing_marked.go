package provider

import (
	"context"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/diag"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

// goneFromState decides, for a Read that didn't find its object, whether to
// drop the object from the state. logs-query-service answers "not found"
// also for an object the token can't see (folder RBAC), and its lookup
// table list leaves out tables it failed to read from Pinot. While the
// object's Managed by Terraform marker exists it was most likely not
// deleted (the lock refuses deletes from the UI, and destroying removes the
// marker), so Read fails instead: dropping it would make the next apply try
// to create it again, over the live object. what is "lookup table", etc.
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
			"live object. Try again once that's resolved. If it really was deleted, remove it from the state "+
			"(terraform state rm <address>) and the next apply creates it.", what, name, cause))
	return false
}
