package export

import (
	"bytes"
	"fmt"
	"os"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclwrite"
	tfjson "github.com/hashicorp/terraform-json"
	"github.com/zclconf/go-cty/cty"
)

const (
	providerFile  = "provider.tf"
	importsFile   = "imports.tf"
	resourcesFile = "resources.tf"
	reportFile    = "REPORT.md"
)

// writeProviderFile writes the required_providers block, pinned to version
// unless unreleased says no release has it, and an empty provider block: the
// provider reads the install from KLOUDFUSE_URL and KLOUDFUSE_TOKEN.
func writeProviderFile(fpath, version string, unreleased bool) error {
	f := hclwrite.NewEmptyFile()
	tf := f.Body().AppendNewBlock("terraform", nil)
	rp := tf.Body().AppendNewBlock("required_providers", nil)
	attrs := map[string]cty.Value{"source": cty.StringVal("kloudfuse/kloudfuse")}
	// A development or snapshot build pins nothing: no release has its
	// version.
	if v := strings.TrimPrefix(version, "v"); !unreleased && v != "" && v != "dev" {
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

// keepStoredStrings rewrites, in the generated resourcesPath, every
// jsonencode(...) attribute whose planned value differs from the imported
// one into the imported string. Terraform renders jsonencode with its own
// spelling (30 where Kloudfuse stores 3e1), and a plan compares strings byte
// for byte, so the generated expression would plan an update. Attributes of
// nested blocks are matched by position.
func keepStoredStrings(resourcesPath string, plan *tfjson.Plan) error {
	src, err := os.ReadFile(resourcesPath)
	if err != nil {
		return err
	}
	f, diags := hclwrite.ParseConfig(src, resourcesPath, hcl.InitialPos)
	if diags.HasErrors() {
		return fmt.Errorf("reading %s: %s", resourcesPath, diags.Error())
	}
	blocks := map[string]*hclwrite.Block{}
	for _, b := range f.Body().Blocks() {
		if b.Type() == "resource" && len(b.Labels()) == 2 {
			blocks[b.Labels()[0]+"."+b.Labels()[1]] = b
		}
	}
	changed := false
	for _, rc := range plan.ResourceChanges {
		if rc.Change == nil || rc.Change.Importing == nil {
			continue
		}
		b, ok := blocks[rc.Address]
		if !ok {
			continue
		}
		before, _ := rc.Change.Before.(map[string]any)
		after, _ := rc.Change.After.(map[string]any)
		if pinStoredStrings(b.Body(), before, after) {
			changed = true
		}
	}
	if !changed {
		return nil
	}
	return os.WriteFile(resourcesPath, hclwrite.Format(f.Bytes()), 0o644)
}

func pinStoredStrings(body *hclwrite.Body, before, after map[string]any) bool {
	changed := false
	for name, a := range body.Attributes() {
		was, ok := before[name].(string)
		if !ok || was == after[name] {
			continue
		}
		if !strings.HasPrefix(strings.TrimSpace(string(a.Expr().BuildTokens(nil).Bytes())), "jsonencode(") {
			continue
		}
		body.SetAttributeValue(name, cty.StringVal(was))
		changed = true
	}
	index := map[string]int{}
	for _, nb := range body.Blocks() {
		i := index[nb.Type()]
		index[nb.Type()]++
		bl, _ := before[nb.Type()].([]any)
		al, _ := after[nb.Type()].([]any)
		if i >= len(bl) || i >= len(al) {
			continue
		}
		bm, _ := bl[i].(map[string]any)
		am, _ := al[i].(map[string]any)
		if pinStoredStrings(nb.Body(), bm, am) {
			changed = true
		}
	}
	return changed
}
