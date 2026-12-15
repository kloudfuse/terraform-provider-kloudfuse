package provider

import (
	"context"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/path"
	fwresource "github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// folderURLUnlessRenamed keeps the prior url only when the title is known and
// unchanged; the url ends in a slug of the title.
func TestFolderURLUnlessRenamed(t *testing.T) {
	ctx := context.Background()
	var sr fwresource.SchemaResponse
	(&FolderResource{}).Schema(ctx, fwresource.SchemaRequest{}, &sr)
	typ, _ := sr.Schema.Type().TerraformType(ctx).(tftypes.Object)
	const oldURL = "/grafana/dashboards/f/sre/sre"
	unknown := tftypes.NewValue(tftypes.String, tftypes.UnknownValue)
	obj := func(title, url tftypes.Value) tftypes.Value {
		return objValue(typ, map[string]tftypes.Value{"title": title, "url": url})
	}
	str := func(s string) tftypes.Value { return tftypes.NewValue(tftypes.String, s) }

	for _, tc := range []struct {
		name      string
		state     tftypes.Value // nil: create
		planTitle tftypes.Value
		want      types.String
	}{
		{"title unchanged keeps the url", obj(str("SRE"), str(oldURL)), str("SRE"), types.StringValue(oldURL)},
		{"rename leaves it unknown", obj(str("SRE"), str(oldURL)), str("Site Reliability"), types.StringUnknown()},
		{"title unknown at plan time leaves it unknown", obj(str("SRE"), str(oldURL)), unknown, types.StringUnknown()},
		{"create leaves it unknown", tftypes.NewValue(typ, nil), str("SRE"), types.StringUnknown()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			planRaw := obj(tc.planTitle, unknown)
			stateURL := types.StringNull()
			if !tc.state.IsNull() {
				stateURL = types.StringValue(oldURL)
			}
			req := planmodifier.StringRequest{
				Path:        path.Root("url"),
				Plan:        tfsdk.Plan{Schema: sr.Schema, Raw: planRaw},
				State:       tfsdk.State{Schema: sr.Schema, Raw: tc.state},
				Config:      tfsdk.Config{Schema: sr.Schema, Raw: planRaw},
				PlanValue:   types.StringUnknown(),
				StateValue:  stateURL,
				ConfigValue: types.StringNull(),
			}
			resp := planmodifier.StringResponse{PlanValue: req.PlanValue}
			folderURLUnlessRenamed{}.PlanModifyString(ctx, req, &resp)
			if resp.Diagnostics.HasError() {
				t.Fatalf("diagnostics: %v", resp.Diagnostics)
			}
			if !resp.PlanValue.Equal(tc.want) {
				t.Errorf("url = %s, want %s", resp.PlanValue, tc.want)
			}
		})
	}
}
