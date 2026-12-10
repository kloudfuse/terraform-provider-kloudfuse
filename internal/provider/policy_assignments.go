package provider

import (
	"context"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework-validators/setvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

// policyNamesValidator checks the elements of a team's, service account's or
// user's policies set. Policy names go into the mapping request path, so "."
// and ".." are refused: a proxy or router can normalize them away and send
// the request to another route.
func policyNamesValidator() validator.Set {
	return setvalidator.ValueStringsAre(stringvalidator.LengthAtLeast(1), stringvalidator.NoneOf(".", ".."))
}

// reconcilePolicyAssignments makes the policies directly assigned to an
// entity exactly want.
func reconcilePolicyAssignments(ctx context.Context, c *client.Client, entityType, entityName string, want []string, diags *diag.Diagnostics) {
	have, err := c.GetEntityPolicyNames(ctx, entityType, entityName)
	if err != nil {
		diags.AddError("Failed to read assigned policies", err.Error())
		return
	}
	add, remove := diffExact(want, have)
	for _, p := range add {
		if err := c.AssignPolicy(ctx, p, entityType, entityName); err != nil {
			if client.IsNotFound(err) {
				diags.AddAttributeError(path.Root("policies"), "Unknown policy", fmt.Sprintf("No policy named %q.", p))
				return
			}
			diags.AddError("Failed to assign policy", fmt.Sprintf("%s: %s", p, err))
			return
		}
	}
	for _, p := range remove {
		if err := c.UnassignPolicy(ctx, p, entityType, entityName); err != nil && !client.IsNotFound(err) {
			diags.AddError("Failed to unassign policy", fmt.Sprintf("%s: %s", p, err))
			return
		}
	}
}

// removeAllPolicyAssignments removes every policy mapping for an entity.
// UMS deletes teams and service accounts without removing their mappings, so
// a later entity with the same name would inherit them (bugzilla#1854).
func removeAllPolicyAssignments(ctx context.Context, c *client.Client, entityType, entityName string, diags *diag.Diagnostics) {
	policies, err := c.GetEntityPolicyNames(ctx, entityType, entityName)
	if err != nil && !client.IsNotFound(err) {
		diags.AddError("Failed to read assigned policies before delete", err.Error())
		return
	}
	for _, p := range policies {
		if err := c.UnassignPolicy(ctx, p, entityType, entityName); err != nil && !client.IsNotFound(err) {
			diags.AddError("Failed to remove policy assignment before delete", fmt.Sprintf("%s: %s", p, err))
			return
		}
	}
}
