package provider

import (
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

func integrationOrder(ms []IntegrationModel) []string {
	var out []string
	for _, m := range ms {
		out = append(out, m.Type.ValueString()+"/"+m.UID.ValueString())
	}
	return out
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// Grafana returns a receiver's integrations in its own order. An import (no
// state) lists them by type, then uid, whatever that order is.
func TestMergeIntegrations_ImportOrder(t *testing.T) {
	server := []client.ContactPointIntegration{
		{UID: "6wdr", Type: "webhook", Settings: map[string]any{}},
		{UID: "mjxa", Type: "email", Settings: map[string]any{}},
		{UID: "a111", Type: "webhook", Settings: map[string]any{}},
	}
	var diags diag.Diagnostics
	got := integrationOrder(mergeIntegrations(nil, server, &diags))
	want := []string{"email/mjxa", "webhook/6wdr", "webhook/a111"}
	if diags.HasError() || !equalStrings(got, want) {
		t.Fatalf("import order = %v, want %v (diags %v)", got, want, diags)
	}
}

// With state, the state's order wins, and integrations added outside
// Terraform follow it, sorted.
func TestMergeIntegrations_StateOrderThenSorted(t *testing.T) {
	prior := []IntegrationModel{
		{UID: types.StringValue("w1"), Type: types.StringValue("webhook"), Settings: types.StringValue("{}"), SecureSettings: types.MapNull(types.StringType)},
		{UID: types.StringValue("e1"), Type: types.StringValue("email"), Settings: types.StringValue("{}"), SecureSettings: types.MapNull(types.StringType)},
	}
	server := []client.ContactPointIntegration{
		{UID: "z9", Type: "slack", Settings: map[string]any{}},
		{UID: "e1", Type: "email", Settings: map[string]any{}},
		{UID: "b2", Type: "email", Settings: map[string]any{}},
		{UID: "w1", Type: "webhook", Settings: map[string]any{}},
	}
	var diags diag.Diagnostics
	got := integrationOrder(mergeIntegrations(prior, server, &diags))
	want := []string{"webhook/w1", "email/e1", "email/b2", "slack/z9"}
	if diags.HasError() || !equalStrings(got, want) {
		t.Fatalf("order = %v, want %v (diags %v)", got, want, diags)
	}
}
