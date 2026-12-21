package export

import (
	"bytes"
	"fmt"
	"os"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclwrite"
	"github.com/zclconf/go-cty/cty"
)

const (
	providerFile  = "provider.tf"
	importsFile   = "imports.tf"
	resourcesFile = "resources.tf"
	reportFile    = "REPORT.md"
)

// writeProviderFile writes the required_providers block, pinned to version
// unless it's a development build, and an empty provider block: the provider
// reads the install from KLOUDFUSE_URL and KLOUDFUSE_TOKEN.
func writeProviderFile(fpath, version string) error {
	f := hclwrite.NewEmptyFile()
	tf := f.Body().AppendNewBlock("terraform", nil)
	rp := tf.Body().AppendNewBlock("required_providers", nil)
	attrs := map[string]cty.Value{"source": cty.StringVal("kloudfuse/kloudfuse")}
	if v := strings.TrimPrefix(version, "v"); v != "" && v != "dev" {
		attrs["version"] = cty.StringVal(v)
	}
	rp.Body().SetAttributeValue("kloudfuse", cty.ObjectVal(attrs))
	f.Body().AppendNewline()
	f.Body().AppendNewBlock("provider", []string{"kloudfuse"})
	return os.WriteFile(fpath, f.Bytes(), 0o644)
}

// writeImportsFile writes one import block per object.
func writeImportsFile(fpath string, objs []Object) error {
	f := hclwrite.NewEmptyFile()
	for i, o := range objs {
		if i > 0 {
			f.Body().AppendNewline()
		}
		b := f.Body().AppendNewBlock("import", nil)
		b.Body().SetAttributeTraversal("to", hcl.Traversal{
			hcl.TraverseRoot{Name: o.Type},
			hcl.TraverseAttr{Name: o.Name},
		})
		b.Body().SetAttributeValue("id", cty.StringVal(o.ID))
	}
	return os.WriteFile(fpath, f.Bytes(), 0o644)
}

// dropImportsWithoutResources removes the import blocks whose resource
// Terraform didn't generate, which happens when importing it failed, and
// returns the addresses of the import blocks it kept.
func dropImportsWithoutResources(importsPath, resourcesPath string) (map[string]bool, error) {
	have := map[string]bool{}
	if src, err := os.ReadFile(resourcesPath); err == nil {
		rf, diags := hclwrite.ParseConfig(src, resourcesPath, hcl.InitialPos)
		if diags.HasErrors() {
			return nil, fmt.Errorf("reading %s: %s", resourcesPath, diags.Error())
		}
		for _, b := range rf.Body().Blocks() {
			if b.Type() == "resource" && len(b.Labels()) == 2 {
				have[b.Labels()[0]+"."+b.Labels()[1]] = true
			}
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}

	kept := map[string]bool{}
	err := editImports(importsPath, func(addr string) bool {
		if have[addr] {
			kept[addr] = true
			return true
		}
		return false
	})
	return kept, err
}

// editImports keeps the import blocks whose address keep accepts and removes
// the rest.
func editImports(importsPath string, keep func(addr string) bool) error {
	src, err := os.ReadFile(importsPath)
	if err != nil {
		return err
	}
	f, diags := hclwrite.ParseConfig(src, importsPath, hcl.InitialPos)
	if diags.HasErrors() {
		return fmt.Errorf("reading %s: %s", importsPath, diags.Error())
	}
	for _, b := range f.Body().Blocks() {
		if b.Type() != "import" {
			continue
		}
		to := b.Body().GetAttribute("to")
		if to == nil {
			continue
		}
		if !keep(strings.TrimSpace(string(to.Expr().BuildTokens(nil).Bytes()))) {
			f.Body().RemoveBlock(b)
		}
	}
	out := hclwrite.Format(f.Bytes())
	for bytes.Contains(out, []byte("\n\n\n")) {
		out = bytes.ReplaceAll(out, []byte("\n\n\n"), []byte("\n\n"))
	}
	return os.WriteFile(importsPath, bytes.TrimLeft(out, "\n"), 0o644)
}

// removeImports removes the import blocks for addrs.
func removeImports(importsPath string, addrs map[string]bool) error {
	return editImports(importsPath, func(addr string) bool { return !addrs[addr] })
}
