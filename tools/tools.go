//go:build generate

package tools

import (
	_ "github.com/hashicorp/terraform-plugin-docs/cmd/tfplugindocs"
)

// Format Terraform code used in the documentation.
//go:generate terraform fmt -recursive ../examples/

// Generate documentation into ../docs from the provider schema and ../examples.
//go:generate go run github.com/hashicorp/terraform-plugin-docs/cmd/tfplugindocs generate --provider-dir .. -provider-name kloudfuse
