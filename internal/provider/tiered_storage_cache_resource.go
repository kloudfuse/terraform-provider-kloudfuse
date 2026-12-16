package provider

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

var (
	_ resource.Resource                = &TieredStorageCacheResource{}
	_ resource.ResourceWithConfigure   = &TieredStorageCacheResource{}
	_ resource.ResourceWithImportState = &TieredStorageCacheResource{}
	_ resource.ResourceWithModifyPlan  = &TieredStorageCacheResource{}
)

const tieredStorageCacheID = client.ObjectStoreCacheMarkerName

// tieredStorageCacheUnlockTimeout bounds the cleanup of a create that didn't
// go through.
const tieredStorageCacheUnlockTimeout = 30 * time.Second

// NewTieredStorageCacheResource returns the kloudfuse_tiered_storage_cache resource.
func NewTieredStorageCacheResource() resource.Resource { return &TieredStorageCacheResource{} }

// TieredStorageCacheResource manages the size of the Pinot servers'
// object-store read cache, set on the Pinot controller through
// config-mgmt-service. There is one per install.
type TieredStorageCacheResource struct {
	client *client.Client
}

// TieredStorageCacheResourceModel is the resource's state.
type TieredStorageCacheResourceModel struct {
	ID      types.String  `tfsdk:"id"`
	Percent types.Float64 `tfsdk:"percent"`
	Managed types.Bool    `tfsdk:"managed"`
}

func (r *TieredStorageCacheResource) Metadata(ctx context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_tiered_storage_cache"
}

func (r *TieredStorageCacheResource) Schema(ctx context.Context, req resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "The size of the Pinot servers' object-store read cache, as a percentage of each server's " +
			"data volume: the Server cache card on the Tiered Storage page. Servers keep the object store segments " +
			"they read in this cache. There is one per install, so declare this resource once. While Terraform " +
			"manages it, the cache size is locked: the Tiered Storage page can't change it. Destroying the resource " +
			"stops managing it, removes the lock and leaves the size as it is. Creating it fails if the size was " +
			"already set (unless it matches the configuration), or if another configuration manages it; import it " +
			"instead. Lowering the size makes each server evict down to the new limit, and queries that read the " +
			"object store are slower until the cache refills.",
		Attributes: map[string]schema.Attribute{
			"managed": managedAttribute(),
			"id": schema.StringAttribute{
				MarkdownDescription: "Always `" + tieredStorageCacheID + "`, and the import ID.",
				Computed:            true,
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"percent": schema.Float64Attribute{
				MarkdownDescription: "The cache size, a percentage of each server's data volume. The Pinot controller " +
					"sets the bounds (1 to 50 by default), checked at plan time. Unset: the servers use the default " +
					"(10 by default). A server whose volume is nearly full uses less.",
				Optional: true,
			},
		},
	}
}

func (r *TieredStorageCacheResource) Configure(ctx context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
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

// ModifyPlan checks percent against the controller's bounds and warns before
// a smaller cache.
func (r *TieredStorageCacheResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() {
		return
	}
	requirePlanAvailable(ctx, r.client, "kloudfuse_tiered_storage_cache", req, resp)
	if resp.Diagnostics.HasError() {
		return
	}
	// requirePlanAvailable may have emptied the plan (a re-lock while the type
	// is unavailable): compare its result, not the request.
	if !req.State.Raw.IsNull() && resp.Plan.Raw.Equal(req.State.Raw) {
		return
	}
	var plan TieredStorageCacheResourceModel
	resp.Diagnostics.Append(resp.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() || plan.Percent.IsUnknown() {
		return
	}
	live, err := r.client.GetObjectStoreCache(ctx)
	if err != nil {
		resp.Diagnostics.AddError("Failed to read the Tiered Storage cache size", err.Error())
		return
	}
	want := live.DefaultPercent
	if !plan.Percent.IsNull() {
		want = plan.Percent.ValueFloat64()
		if want < live.MinPercent || want > live.MaxPercent {
			resp.Diagnostics.AddAttributeError(path.Root("percent"), "Cache size out of range",
				fmt.Sprintf("percent must be between %g and %g (the Pinot controller's bounds); got %g.",
					live.MinPercent, live.MaxPercent, want))
			return
		}
	}
	if have := live.Effective(); want < have {
		resp.Diagnostics.AddAttributeWarning(path.Root("percent"), "The cache gets smaller",
			fmt.Sprintf("The cache size goes from %g%% to %g%% of each server's data volume. Pinot applies the new limit "+
				"at once: each server evicts cached segments in the background, and queries that read the object store "+
				"are slower until the cache refills.%s", have, want, cacheServerNote(live)))
	}
}

// cacheServerNote names the servers holding more than a lower limit would
// keep, when the cache reports them.
func cacheServerNote(c *client.ObjectStoreCache) string {
	var on []string
	for _, s := range c.Servers {
		if s.Enabled {
			on = append(on, s.InstanceID)
		}
	}
	if len(on) == 0 {
		return ""
	}
	return fmt.Sprintf(" Servers with the cache on: %s.", strings.Join(on, ", "))
}

func percentPointer(v types.Float64) *float64 {
	if v.IsNull() || v.IsUnknown() {
		return nil
	}
	f := v.ValueFloat64()
	return &f
}

func (r *TieredStorageCacheResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan TieredStorageCacheResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if refuseIfLocked(ctx, r.client, client.ManagedTypeObjectStoreCache, client.ObjectStoreCacheMarkerName,
		"Tiered Storage cache size", tieredStorageCacheID, &resp.Diagnostics) {
		return
	}
	// The controller has no conditional write, so lock first: from then on
	// the page can't set the size between the read below and the write.
	if err := r.client.MarkManagedObject(ctx, client.ManagedTypeObjectStoreCache, client.ObjectStoreCacheMarkerName); err != nil {
		resp.Diagnostics.AddError("Failed to lock the Tiered Storage cache size",
			fmt.Sprintf("Creating the resource locks the cache size before reading it, so that the Tiered Storage page "+
				"can't change it in between. The lock couldn't be set, and nothing was changed: %s",
				markerErrorDetail(client.ManagedTypeObjectStoreCache, err)))
		return
	}
	// unlock removes the lock again when the create doesn't go through. It
	// runs on a context of its own: a cancelled apply (Ctrl-C) fails the read
	// or write with the apply's context, and the cleanup must still be sent.
	unlock := func() {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), tieredStorageCacheUnlockTimeout)
		defer cancel()
		if err := r.client.DetachManagedObject(cleanupCtx, client.ManagedTypeObjectStoreCache, client.ObjectStoreCacheMarkerName); err != nil {
			resp.Diagnostics.AddWarning("Failed to remove the Tiered Storage cache size's Managed by Terraform marker",
				fmt.Sprintf("The create didn't go through, but the lock it set couldn't be removed, so the Tiered Storage "+
					"page can't change the cache size; an admin can detach it there: %s", err))
		}
	}
	live, err := r.client.GetObjectStoreCache(ctx)
	if err != nil {
		resp.Diagnostics.AddError("Failed to read the Tiered Storage cache size", err.Error())
		unlock()
		return
	}
	want := percentPointer(plan.Percent)
	if !samePercent(live.Percent, want) {
		if live.Percent != nil {
			resp.Diagnostics.AddError("Cache size already set",
				fmt.Sprintf("The cache size is already set to %g%% (on the Tiered Storage page, or by another "+
					"configuration), which differs from this configuration. Creating this resource would overwrite it. "+
					"To manage it with Terraform, import it, then change it in the configuration: "+
					"terraform import <address> %s", *live.Percent, tieredStorageCacheID))
			unlock()
			return
		}
		if _, err := r.client.SetObjectStoreCachePercent(ctx, want); err != nil {
			resp.Diagnostics.AddError("Failed to set the Tiered Storage cache size", tieredStorageWriteError(err))
			unlock()
			return
		}
	}
	plan.ID = types.StringValue(tieredStorageCacheID)
	plan.Managed = types.BoolValue(true)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func samePercent(a, b *float64) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func (r *TieredStorageCacheResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state TieredStorageCacheResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	live, err := r.client.GetObjectStoreCache(ctx)
	if err != nil {
		resp.Diagnostics.AddError("Failed to read the Tiered Storage cache size", err.Error())
		return
	}
	state.ID = types.StringValue(tieredStorageCacheID)
	state.Percent = types.Float64PointerValue(live.Percent)
	state.Managed = readLocked(ctx, r.client, client.ManagedTypeObjectStoreCache, client.ObjectStoreCacheMarkerName, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *TieredStorageCacheResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state TieredStorageCacheResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	// A plan that only re-locks (managed false -> true) sends nothing to the
	// controller: every write fans out to the Pinot servers.
	if !plan.Percent.Equal(state.Percent) {
		if _, err := r.client.SetObjectStoreCachePercent(ctx, percentPointer(plan.Percent)); err != nil {
			resp.Diagnostics.AddError("Failed to set the Tiered Storage cache size", tieredStorageWriteError(err))
			return
		}
	}
	plan.ID = types.StringValue(tieredStorageCacheID)
	plan.Managed = lockObject(ctx, r.client, client.ManagedTypeObjectStoreCache, client.ObjectStoreCacheMarkerName, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

// Delete stops managing the cache size: it removes the lock and leaves the
// size as it is.
func (r *TieredStorageCacheResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	if err := r.client.DetachManagedObject(ctx, client.ManagedTypeObjectStoreCache, client.ObjectStoreCacheMarkerName); err != nil {
		// An error keeps the resource in state so the next destroy retries.
		resp.Diagnostics.AddError("Failed to remove the Tiered Storage cache size's Managed by Terraform marker",
			fmt.Sprintf("The cache size's marker in user-mgmt-service couldn't be removed, so the Tiered Storage page "+
				"still can't change it. Run destroy again to retry: %s",
				markerErrorDetail(client.ManagedTypeObjectStoreCache, err)))
	}
}

// ImportState takes the singleton's id, "default".
func (r *TieredStorageCacheResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	if req.ID != tieredStorageCacheID {
		resp.Diagnostics.AddError("Invalid import ID", fmt.Sprintf("Import with the ID %q.", tieredStorageCacheID))
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), tieredStorageCacheID)...)
}
