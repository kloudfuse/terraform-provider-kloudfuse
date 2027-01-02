package provider

import (
	"context"
	"errors"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"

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

// schemaVersions are the server-side contract versions (capabilities'
// schemaVersion) this provider implements, for the types not at 1. The
// install bumps a type's version on an incompatible change, so any other
// version is refused: an older one means the install predates what the
// provider sends, a newer one that the provider predates the install.
var schemaVersions = map[string]int{
	// Version 2: tiering per retention class on segment format v4
	// (setObjectStoreTiering). Version 1 (target mode and age window,
	// setObjectStorePolicy) was never listed by any install.
	"kloudfuse_tiered_storage_policy/" + kindResource: 2,
}

// schemaVersion is the contract version this provider implements for typ.
func schemaVersion(typ, kind string) int {
	if v, ok := schemaVersions[typ+"/"+kind]; ok {
		return v
	}
	return 1
}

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
// failing would block every plan in the workspace. A plan whose only change
// is re-setting the "Managed by Terraform" lock (managed = false -> true,
// after an import or a detach in the UI) counts as a no-op too: the lock is
// left as it is, so the plan is empty, and the next plan once the type is
// available again sets it. Creating or changing the resource still fails.
func requirePlanAvailable(ctx context.Context, c *client.Client, typ string, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.State.Raw.IsNull() {
		requireAvailable(ctx, c, typ, kindResource, &resp.Diagnostics)
		return
	}
	relockOnly := false
	if !req.Plan.Raw.Equal(req.State.Raw) {
		relockOnly = onlyRelocks(ctx, req)
		if !relockOnly {
			requireAvailable(ctx, c, typ, kindResource, &resp.Diagnostics)
			return
		}
	}
	var local diag.Diagnostics
	requireAvailable(ctx, c, typ, kindResource, &local)
	if local.HasError() && relockOnly {
		var managed types.Bool
		resp.Diagnostics.Append(req.State.GetAttribute(ctx, path.Root("managed"), &managed)...)
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("managed"), managed)...)
	}
	for _, d := range local {
		if d.Severity() == diag.SeverityError {
			resp.Diagnostics.AddWarning(d.Summary(), d.Detail()+
				" The plan doesn't change this resource, so it isn't refused; creating or changing it will be.")
			continue
		}
		resp.Diagnostics.Append(d)
	}
}

// onlyRelocks reports whether the plan differs from the state only in the
// "managed" attribute (false or null in state, true in the plan).
func onlyRelocks(ctx context.Context, req resource.ModifyPlanRequest) bool {
	var stateManaged types.Bool
	if d := req.State.GetAttribute(ctx, path.Root("managed"), &stateManaged); d.HasError() {
		return false // the resource has no "managed" attribute
	}
	plan := req.Plan
	if d := plan.SetAttribute(ctx, path.Root("managed"), stateManaged); d.HasError() {
		return false
	}
	return plan.Raw.Equal(req.State.Raw)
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
	case rc.SchemaVersion < schemaVersion(typ, kind):
		diags.AddError(fmt.Sprintf("%s isn't supported by this Kloudfuse release", typ),
			fmt.Sprintf("Kloudfuse %s offers %s (%s) at schema version %d; this provider needs version %d. Upgrade "+
				"Kloudfuse to a release that offers it, or remove it from the configuration.",
				caps.KfuseVersion, typ, kind, rc.SchemaVersion, schemaVersion(typ, kind)))
	case rc.SchemaVersion > schemaVersion(typ, kind):
		diags.AddError(fmt.Sprintf("Provider too old for %s on this Kloudfuse release", typ),
			fmt.Sprintf("Kloudfuse %s offers %s (%s) at schema version %d; this provider implements version %d. "+
				"Upgrade the Kloudfuse provider.", caps.KfuseVersion, typ, kind, rc.SchemaVersion, schemaVersion(typ, kind)))
	}
}
