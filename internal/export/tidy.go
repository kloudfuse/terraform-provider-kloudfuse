package export

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/hashicorp/hcl/v2/hclwrite"
	tfjson "github.com/hashicorp/terraform-json"
	"github.com/zclconf/go-cty/cty"
	ctyjson "github.com/zclconf/go-cty/cty/json"
)

// reference says that typ's attr holds the value of target's targetAttr, so
// tidying can write a reference instead of the literal. When whenAttr is set,
// it applies only to blocks whose whenAttr is whenValue.
type reference struct {
	typ, attr          string
	target, targetAttr string
	whenAttr, whenVal  string
}

// references lists the attributes that name another exported object.
// TestReferencesMatchSchema checks each against the provider's schema.
var references = []reference{
	{typ: "kloudfuse_folder", attr: "parent_folder_uid", target: "kloudfuse_folder", targetAttr: "uid"},
	{typ: "kloudfuse_dashboard", attr: "folder", target: "kloudfuse_folder", targetAttr: "uid"},
	{typ: "kloudfuse_folder_permission", attr: "folder_uid", target: "kloudfuse_folder", targetAttr: "uid"},
	{typ: "kloudfuse_contact_point", attr: "mute_timings", target: "kloudfuse_mute_timing", targetAttr: "name"},
	{typ: "kloudfuse_alert", attr: "folder", target: "kloudfuse_folder", targetAttr: "uid"},
	{typ: "kloudfuse_alert", attr: "contact_points", target: "kloudfuse_contact_point", targetAttr: "name"},
	{typ: "kloudfuse_team", attr: "members", target: "kloudfuse_user", targetAttr: "email"},
	{typ: "kloudfuse_team", attr: "policies", target: "kloudfuse_policy", targetAttr: "name"},
	{typ: "kloudfuse_user", attr: "policies", target: "kloudfuse_policy", targetAttr: "name"},
	{typ: "kloudfuse_service_account", attr: "policies", target: "kloudfuse_policy", targetAttr: "name"},
	{typ: "kloudfuse_service_account_token", attr: "service_account", target: "kloudfuse_service_account", targetAttr: "name"},
	{typ: "kloudfuse_slo", attr: "folder", target: "kloudfuse_folder", targetAttr: "uid"},
	{typ: "kloudfuse_slo", attr: "alert_folder_uid", target: "kloudfuse_folder", targetAttr: "uid"},
	{typ: "kloudfuse_slo", attr: "contact_points", target: "kloudfuse_contact_point", targetAttr: "name"},
	{typ: "kloudfuse_saved_query", attr: "folder", target: "kloudfuse_folder", targetAttr: "uid"},
	{typ: "kloudfuse_scheduled_search", attr: "folder", target: "kloudfuse_folder", targetAttr: "uid"},
	{typ: "kloudfuse_scheduled_view", attr: "folder", target: "kloudfuse_folder", targetAttr: "uid"},
	{typ: "kloudfuse_favorite_facet", attr: "folder", target: "kloudfuse_folder", targetAttr: "uid"},
	{typ: "kloudfuse_lookup_table", attr: "folder", target: "kloudfuse_folder", targetAttr: "uid"},
	{typ: "kloudfuse_derived_metric", attr: "folder", target: "kloudfuse_folder", targetAttr: "uid"},
	{typ: "kloudfuse_metric_shaping_rule", attr: "folder", target: "kloudfuse_folder", targetAttr: "uid"},
	{typ: "kloudfuse_rum_custom_facet", attr: "application", target: "kloudfuse_rum_application", targetAttr: "name"},
	{typ: "kloudfuse_query_priority", attr: "entity_name", target: "kloudfuse_team", targetAttr: "name",
		whenAttr: "entity_type", whenVal: "team"},
	{typ: "kloudfuse_query_priority", attr: "entity_name", target: "kloudfuse_user", targetAttr: "email",
		whenAttr: "entity_type", whenVal: "user"},
	{typ: "kloudfuse_query_priority", attr: "entity_name", target: "kloudfuse_service_account", targetAttr: "name",
		whenAttr: "entity_type", whenVal: "service_account"},
}

// jsonFiles lists the attributes whose JSON moves into a file of its own,
// loaded with file(), by resource type: the directory it goes in.
var jsonFiles = map[string]struct{ attr, dir string }{
	"kloudfuse_dashboard": {"config_json", "dashboards"},
}

const generatedComment = "__generated__ by Terraform"

// tidy rewrites the generated resources.tf into one file per area: it drops
// null and default attributes, writes references to the other exported
// objects instead of their IDs, and moves dashboard JSON into files. The
// references and the JSON come from the imported values, the plan's prior
// state: that is what Kloudfuse stores, byte for byte.
//
// Every file is written under a temporary name first and renamed once all are
// written, so a failure part way leaves resources.tf as it was and no other
// new file.
func tidy(dir string, objs []Object, kept map[string]bool, plan *tfjson.Plan) error {
	src, err := os.ReadFile(filepath.Join(dir, resourcesFile))
	if err != nil {
		return err
	}
	f, diags := hclwrite.ParseConfig(src, resourcesFile, hcl.InitialPos)
	if diags.HasErrors() {
		return fmt.Errorf("reading %s: %s", resourcesFile, diags.Error())
	}
	values := priorValues(plan)
	refIndex := referenceIndex(values)
	blocks := map[string]*hclwrite.Block{}
	for _, b := range f.Body().Blocks() {
		if b.Type() == "resource" && len(b.Labels()) == 2 {
			blocks[b.Labels()[0]+"."+b.Labels()[1]] = b
		}
	}
	schemas := providerSchemas()

	staged := &stagedFiles{dir: dir}
	files := map[string]*hclwrite.File{}
	var order []string
	for _, o := range objs {
		addr := o.address()
		b, ok := blocks[addr]
		if !ok || !kept[addr] {
			continue
		}
		rs := schemas[o.Type]
		stripDefaults(b.Body(), rs, "")
		writeReferences(b.Body(), o.Type, refIndex)
		if _, ok := destroyDeletes[o.Type]; ok {
			lc := b.Body().AppendNewBlock("lifecycle", nil)
			lc.Body().SetAttributeValue("prevent_destroy", cty.True)
		}
		if jf, ok := jsonFiles[o.Type]; ok {
			if err := moveJSONToFile(staged, b.Body(), jf.attr, jf.dir, o.Name, values[addr][jf.attr]); err != nil {
				staged.discard()
				return fmt.Errorf("%s: %w", addr, err)
			}
		}
		name := areaFile(o.Type)
		out, ok := files[name]
		if !ok {
			out = hclwrite.NewEmptyFile()
			files[name] = out
			order = append(order, name)
		} else {
			out.Body().AppendNewline()
		}
		out.Body().AppendBlock(withoutGeneratedComment(b))
	}
	for _, name := range order {
		if err := staged.write(name, hclwrite.Format(files[name].Bytes())); err != nil {
			staged.discard()
			return err
		}
	}
	// The tidied files replace resources.tf: either they're all installed and
	// it's gone, or the directory is left as generate wrote it.
	return staged.commit(func() error { return os.Remove(filepath.Join(dir, resourcesFile)) })
}

// stagedFiles writes files under temporary names, to rename them all at once.
type stagedFiles struct {
	dir   string
	names []string
	dirs  []string
}

const stagedSuffix = ".kloudfuse-tf-export-tmp"

func (s *stagedFiles) write(name string, content []byte) error {
	full := filepath.Join(s.dir, name)
	if sub := filepath.Dir(full); sub != s.dir {
		if _, err := os.Stat(sub); os.IsNotExist(err) {
			if err := os.MkdirAll(sub, 0o755); err != nil {
				return err
			}
			s.dirs = append(s.dirs, sub)
		}
	}
	if err := os.WriteFile(full+stagedSuffix, content, 0o644); err != nil {
		return err
	}
	s.names = append(s.names, name)
	return nil
}

// discard removes the staged files and the directories made for them.
func (s *stagedFiles) discard() {
	for _, n := range s.names {
		_ = os.Remove(filepath.Join(s.dir, n) + stagedSuffix)
	}
	for _, d := range s.dirs {
		_ = os.Remove(d)
	}
}

// commit renames the staged files into place, then runs finish. If a rename
// or finish fails, the files already installed are removed again, with the
// rest of the staged files, so the directory is as it was before staging.
// The staged names are new files: tidy writes into a directory holding only
// the generated configuration.
func (s *stagedFiles) commit(finish func() error) error {
	var installed []string
	rollback := func(err error) error {
		for _, full := range installed {
			_ = os.Remove(full)
		}
		s.discard()
		return err
	}
	for _, n := range s.names {
		full := filepath.Join(s.dir, n)
		if _, err := os.Lstat(full); err == nil {
			return rollback(fmt.Errorf("%s already exists", n))
		}
		if err := os.Rename(full+stagedSuffix, full); err != nil {
			return rollback(err)
		}
		installed = append(installed, full)
	}
	if err := finish(); err != nil {
		return rollback(err)
	}
	return nil
}

// priorValues returns each imported resource's values as Kloudfuse stores
// them, by address.
func priorValues(plan *tfjson.Plan) map[string]map[string]any {
	out := map[string]map[string]any{}
	if plan == nil {
		return out
	}
	for _, rc := range plan.ResourceChanges {
		if rc.Change == nil {
			continue
		}
		if before, ok := rc.Change.Before.(map[string]any); ok {
			out[rc.Address] = before
		}
	}
	return out
}

// referenceIndex maps each reference target's value to the expression that
// refers to it: "kloudfuse_folder" → "sre" → kloudfuse_folder.sre.uid.
func referenceIndex(values map[string]map[string]any) map[string]map[string]hcl.Traversal {
	out := map[string]map[string]hcl.Traversal{}
	ambiguous := map[string]map[string]bool{}
	for _, ref := range references {
		key := ref.target + "." + ref.targetAttr
		for _, addr := range sortedTypes(values) {
			typ, name, ok := strings.Cut(addr, ".")
			if !ok || typ != ref.target {
				continue
			}
			v, ok := values[addr][ref.targetAttr].(string)
			if !ok || v == "" {
				continue
			}
			if out[key] == nil {
				out[key] = map[string]hcl.Traversal{}
				ambiguous[key] = map[string]bool{}
			}
			t := hcl.Traversal{
				hcl.TraverseRoot{Name: typ},
				hcl.TraverseAttr{Name: name},
				hcl.TraverseAttr{Name: ref.targetAttr},
			}
			// Two targets with the value (two RUM applications of one name):
			// a reference couldn't tell which, so the value stays a literal.
			if prev, ok := out[key][v]; ok && !sameTraversal(prev, t) {
				ambiguous[key][v] = true
			}
			out[key][v] = t
		}
	}
	for key, vals := range ambiguous {
		for v := range vals {
			delete(out[key], v)
		}
	}
	return out
}

func sameTraversal(a, b hcl.Traversal) bool {
	return string(hclwrite.TokensForTraversal(a).Bytes()) == string(hclwrite.TokensForTraversal(b).Bytes())
}

// stripDefaults removes the attributes that are null or hold the schema's
// default, in body and its nested blocks.
func stripDefaults(body *hclwrite.Body, rs resourceSchema, prefix string) {
	for name, a := range body.Attributes() {
		v, ok := literalValue(a)
		if !ok {
			continue
		}
		if v.IsNull() {
			body.RemoveAttribute(name)
			continue
		}
		if d, ok := rs.defaults[prefix+name]; ok && sameValue(v, d) {
			body.RemoveAttribute(name)
			continue
		}
		// Rewrite a literal that holds null object attributes, or is an
		// empty list Terraform printed over two lines.
		if cleaned, changed := withoutNulls(v); changed {
			body.SetAttributeValue(name, cleaned)
		} else if isEmptyCollection(v) && strings.Contains(string(a.Expr().BuildTokens(nil).Bytes()), "\n") {
			body.SetAttributeValue(name, cty.EmptyTupleVal)
		}
	}
	for _, nb := range body.Blocks() {
		stripDefaults(nb.Body(), rs, prefix+nb.Type()+".")
	}
}

// literalValue evaluates an attribute whose expression is a literal: a
// string, number, bool, null, or a tuple or object of them.
func literalValue(a *hclwrite.Attribute) (cty.Value, bool) {
	src := a.Expr().BuildTokens(nil).Bytes()
	expr, diags := hclsyntax.ParseExpression(src, "", hcl.InitialPos)
	if diags.HasErrors() {
		return cty.NilVal, false
	}
	v, diags := expr.Value(nil)
	if diags.HasErrors() || !v.IsWhollyKnown() {
		return cty.NilVal, false
	}
	return v, true
}

// sameValue compares two values as JSON, so a tuple literal equals a list or
// set default with the same elements.
func sameValue(a, b cty.Value) bool {
	ja, err := ctyjson.SimpleJSONValue{Value: a}.MarshalJSON()
	if err != nil {
		return false
	}
	jb, err := ctyjson.SimpleJSONValue{Value: b}.MarshalJSON()
	if err != nil {
		return false
	}
	return bytes.Equal(ja, jb)
}

// writeReferences replaces typ's literal IDs of other exported objects with
// references to them. A value that isn't exported stays a literal.
func writeReferences(body *hclwrite.Body, typ string, index map[string]map[string]hcl.Traversal) {
	for _, ref := range references {
		if ref.typ != typ {
			continue
		}
		if ref.whenAttr != "" {
			w := body.GetAttribute(ref.whenAttr)
			if w == nil {
				continue
			}
			if v, ok := literalValue(w); !ok || v.Type() != cty.String || v.AsString() != ref.whenVal {
				continue
			}
		}
		a := body.GetAttribute(ref.attr)
		if a == nil {
			continue
		}
		v, ok := literalValue(a)
		if !ok || v.IsNull() {
			continue
		}
		targets := index[ref.target+"."+ref.targetAttr]
		switch {
		case v.Type() == cty.String:
			if t, ok := targets[v.AsString()]; ok {
				body.SetAttributeTraversal(ref.attr, t)
			}
		case v.Type().IsTupleType() || v.Type().IsListType() || v.Type().IsSetType():
			var elems []hclwrite.Tokens
			changed := false
			for it := v.ElementIterator(); it.Next(); {
				_, e := it.Element()
				if e.Type() == cty.String {
					if t, ok := targets[e.AsString()]; ok {
						elems = append(elems, hclwrite.TokensForTraversal(t))
						changed = true
						continue
					}
				}
				elems = append(elems, hclwrite.TokensForValue(e))
			}
			if changed {
				body.SetAttributeRaw(ref.attr, hclwrite.TokensForTuple(elems))
			}
		}
	}
}

// moveJSONToFile stages the attribute's stored JSON as <subdir>/<name>.json
// and loads it with file() instead. The file holds the JSON exactly as
// Kloudfuse stores it, not indented: Terraform compares the configured
// string with the state byte for byte when planning, so reformatted JSON
// would plan an update of each object (the provider's semantic equality
// applies only when it reads or applies).
func moveJSONToFile(staged *stagedFiles, body *hclwrite.Body, attr, subdir, name string, stored any) error {
	s, ok := stored.(string)
	if !ok || body.GetAttribute(attr) == nil {
		return nil
	}
	if !json.Valid([]byte(s)) {
		return fmt.Errorf("%s isn't JSON", attr)
	}
	if err := staged.write(filepath.Join(subdir, name+".json"), []byte(s)); err != nil {
		return err
	}
	body.SetAttributeRaw(attr, exprTokens(fmt.Sprintf(`file("${path.module}/%s/%s.json")`, subdir, name)))
	return nil
}

// exprTokens returns the tokens of an expression written as HCL source.
func exprTokens(src string) hclwrite.Tokens {
	f, diags := hclwrite.ParseConfig([]byte("x = "+src+"\n"), "", hcl.InitialPos)
	if diags.HasErrors() {
		panic(fmt.Sprintf("exprTokens(%q): %s", src, diags.Error()))
	}
	return f.Body().GetAttribute("x").Expr().BuildTokens(nil)
}

// withoutGeneratedComment returns a copy of b without Terraform's
// "__generated__" comment lines.
func withoutGeneratedComment(b *hclwrite.Block) *hclwrite.Block {
	var keep hclwrite.Tokens
	for _, t := range b.BuildTokens(nil) {
		if t.Type == hclsyntax.TokenComment && strings.Contains(string(t.Bytes), generatedComment) {
			continue
		}
		keep = append(keep, t)
	}
	f, diags := hclwrite.ParseConfig(keep.Bytes(), "", hcl.InitialPos)
	if diags.HasErrors() || len(f.Body().Blocks()) != 1 {
		return b
	}
	return f.Body().Blocks()[0]
}

// withoutNulls drops the null attributes of the objects in v, at any depth,
// and says whether it dropped any. Tuple and list elements stay, null or not:
// their positions matter.
func withoutNulls(v cty.Value) (cty.Value, bool) {
	if v.IsNull() || !v.IsKnown() {
		return v, false
	}
	t := v.Type()
	switch {
	case t.IsObjectType() || t.IsMapType():
		attrs := map[string]cty.Value{}
		changed := false
		for it := v.ElementIterator(); it.Next(); {
			k, e := it.Element()
			if e.IsNull() {
				changed = true
				continue
			}
			ce, c := withoutNulls(e)
			changed = changed || c
			attrs[k.AsString()] = ce
		}
		if !changed {
			return v, false
		}
		return cty.ObjectVal(attrs), true
	case t.IsTupleType() || t.IsListType() || t.IsSetType():
		var elems []cty.Value
		changed := false
		for it := v.ElementIterator(); it.Next(); {
			_, e := it.Element()
			ce, c := withoutNulls(e)
			changed = changed || c
			elems = append(elems, ce)
		}
		if !changed {
			return v, false
		}
		if len(elems) == 0 {
			return cty.EmptyTupleVal, true
		}
		return cty.TupleVal(elems), true
	}
	return v, false
}

// isEmptyCollection says whether v is an empty tuple, list, set, object or
// map.
func isEmptyCollection(v cty.Value) bool {
	t := v.Type()
	if !t.IsTupleType() && !t.IsListType() && !t.IsSetType() || v.IsNull() || !v.IsKnown() {
		return false
	}
	return v.LengthInt() == 0
}
