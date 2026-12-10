package provider

import (
	"context"
	"fmt"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
)

// trimmedName refuses a name with leading or trailing whitespace, Unicode
// included (a non-breaking space, for example): the Kloudfuse UI trims names
// and user-mgmt-service matches them trimmed, so such a name would drift or
// clash with the trimmed one. A regexp can't do this: Go's \s is ASCII-only.
type trimmedName struct{}

func (trimmedName) Description(context.Context) string {
	return "must not start or end with whitespace"
}

func (v trimmedName) MarkdownDescription(ctx context.Context) string { return v.Description(ctx) }

func (v trimmedName) ValidateString(ctx context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	if s := req.ConfigValue.ValueString(); s != strings.TrimSpace(s) {
		resp.Diagnostics.AddAttributeError(req.Path, "Invalid "+req.Path.String(),
			fmt.Sprintf("%q %s.", s, v.Description(ctx)))
	}
}
