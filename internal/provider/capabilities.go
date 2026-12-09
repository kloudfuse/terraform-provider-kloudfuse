package provider

import (
	"context"
	"errors"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

// The provider requires an install that reports its capabilities and
// enforces the edit lock: both ship in the same Kloudfuse release as
// Terraform support, so anything older is refused with a clear message
// rather than half-working.

const (
	kindResource   = "resource"
	kindDataSource = "data_source"
)

// checkInstall verifies, once per run, that the install supports the
// provider. Called from the provider's Configure.
func checkInstall(ctx context.Context, c *client.Client, diags *diag.Diagnostics) {
	caps, err := c.GetCapabilities(ctx)
	if err != nil {
		var unsupported *client.ErrCapabilitiesUnsupported
		if errors.As(err, &unsupported) {
			diags.AddError("Kloudfuse release doesn't support Terraform",
				fmt.Sprintf("%s. Upgrade Kloudfuse to a release with Terraform provider support.", err))
			return
		}
		diags.AddError("Failed to read Kloudfuse capabilities", err.Error())
		return
	}
	if caps.APIVersion > client.SupportedCapabilitiesAPIVersion {
		diags.AddError("Provider too old for this Kloudfuse release",
			fmt.Sprintf("Kloudfuse %s reports capabilities API version %d; this provider understands up to %d. "+
				"Upgrade the Kloudfuse provider.", caps.KfuseVersion, caps.APIVersion, client.SupportedCapabilitiesAPIVersion))
		return
	}

	lock, err := c.HasManagedObjectsLock(ctx)
	if err != nil {
		diags.AddError("Failed to check the Terraform edit lock", err.Error())
		return
	}
	if !lock {
		diags.AddError("Kloudfuse release doesn't support Terraform",
			"user-mgmt-service has no managed-objects endpoint, so objects managed by Terraform wouldn't be protected "+
				"from edits in the UI. Upgrade Kloudfuse to a release with Terraform provider support.")
	}
}

// requirePlanAvailable is requireAvailable for a resource's ModifyPlan
// (callers return early on destroy plans, which are always allowed). When
// the plan is a no-op for a resource already in state, an unavailable type
// is reported as a warning instead: nothing would be sent to the install, and
// failing would block every plan in the workspace. Creating or changing the
// resource still fails.
func requirePlanAvailable(ctx context.Context, c *client.Client, typ string, req resource.ModifyPlanRequest, diags *diag.Diagnostics) {
	if req.State.Raw.IsNull() || !req.Plan.Raw.Equal(req.State.Raw) {
		requireAvailable(ctx, c, typ, kindResource, diags)
		return
	}
	var local diag.Diagnostics
	requireAvailable(ctx, c, typ, kindResource, &local)
	for _, d := range local {
		if d.Severity() == diag.SeverityError {
			diags.AddWarning(d.Summary(), d.Detail()+
				" The plan doesn't change this resource, so it isn't refused; creating or changing it will be.")
			continue
		}
		diags.Append(d)
	}
}

// requireAvailable adds an error if the install reports typ (of the given
// kind) as unavailable or doesn't list it at all.
func requireAvailable(ctx context.Context, c *client.Client, typ, kind string, diags *diag.Diagnostics) {
	if c == nil {
		return // provider not configured yet (e.g. unknown values at plan time)
	}
	caps, err := c.GetCapabilities(ctx)
	if err != nil {
		diags.AddError("Failed to read Kloudfuse capabilities", err.Error())
		return
	}
	rc := caps.Lookup(typ, kind)
	switch {
	case rc == nil:
		diags.AddError(fmt.Sprintf("%s isn't supported by this Kloudfuse release", typ),
			fmt.Sprintf("Kloudfuse %s doesn't list %s (%s). Upgrade Kloudfuse, or remove it from the configuration.",
				caps.KfuseVersion, typ, kind))
	case !rc.Available:
		reason := "no reason given"
		if rc.Reason != nil && *rc.Reason != "" {
			reason = *rc.Reason
		}
		diags.AddError(fmt.Sprintf("%s isn't available on this install", typ),
			fmt.Sprintf("Kloudfuse reports %s as unavailable: %s.", typ, reason))
	}
}
