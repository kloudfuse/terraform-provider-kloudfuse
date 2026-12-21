package export

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

// Object is one existing object to import.
type Object struct {
	// Type is the resource type, such as kloudfuse_dashboard.
	Type string
	// ID is the import ID.
	ID string
	// Label is what people call it (a title or a name), for naming its block
	// and for the report.
	Label string
	// Name is the resource name in its address, set by assignNames.
	Name string
}

func (o Object) address() string { return o.Type + "." + o.Name }

// lister lists every object of one resource type.
type lister struct {
	typ string
	// list returns the objects, and problems for any it found but can't
	// export.
	list func(ctx context.Context, c *client.Client) ([]Object, []Problem, error)
}

// listers covers the resource types the exporter supports, in the order
// their objects depend on each other.
var listers = []lister{
	{typ: "kloudfuse_folder", list: listFolders},
	{typ: "kloudfuse_dashboard", list: listDashboards},
	{typ: "kloudfuse_contact_point", list: listContactPoints},
}

// SupportedTypes returns the resource types the exporter can list.
func SupportedTypes() []string {
	out := make([]string, len(listers))
	for i, l := range listers {
		out[i] = l.typ
	}
	return out
}

func listFolders(ctx context.Context, c *client.Client) ([]Object, []Problem, error) {
	hits, err := c.ListFolders(ctx)
	if err != nil {
		return nil, nil, err
	}
	out := make([]Object, 0, len(hits))
	for _, h := range hits {
		out = append(out, Object{Type: "kloudfuse_folder", ID: h.UID, Label: h.Title})
	}
	return out, nil, nil
}

func listDashboards(ctx context.Context, c *client.Client) ([]Object, []Problem, error) {
	hits, err := c.ListDashboards(ctx)
	if err != nil {
		return nil, nil, err
	}
	out := make([]Object, 0, len(hits))
	for _, h := range hits {
		out = append(out, Object{Type: "kloudfuse_dashboard", ID: h.UID, Label: h.Title})
	}
	return out, nil, nil
}

// listContactPoints returns one object per contact point name; its
// integrations share the name. Contact points provisioned from files can't be
// changed through the API, so they're reported instead.
func listContactPoints(ctx context.Context, c *client.Client) ([]Object, []Problem, error) {
	all, err := c.ListAllContactPointIntegrations(ctx)
	if err != nil {
		return nil, nil, err
	}
	var out []Object
	var problems []Problem
	seen := map[string]bool{}
	for _, ci := range all {
		if seen[ci.Name] {
			continue
		}
		seen[ci.Name] = true
		if ci.Provenance == "file" {
			problems = append(problems, Problem{Kind: NotExported, Type: "kloudfuse_contact_point", Object: ci.Name,
				Detail: "It's provisioned from a file, so it can't be changed through the API."})
			continue
		}
		out = append(out, Object{Type: "kloudfuse_contact_point", ID: ci.Name, Label: ci.Name})
	}
	return out, problems, nil
}

// discover runs the listers the filter needs and returns the objects it
// picks. A lister's error is reported, and the other types still export.
func discover(ctx context.Context, cfg Config, res *Result) []Object {
	var objs []Object
	for _, l := range listers {
		if !cfg.Filter.wantsType(l.typ) {
			continue
		}
		logf(cfg, "Listing %s.", l.typ)
		found, problems, err := l.list(ctx, cfg.Client)
		if err != nil {
			res.Problems = append(res.Problems, Problem{Kind: NotExported, Type: l.typ,
				Detail: fmt.Sprintf("Listing failed: %v", err)})
			continue
		}
		for _, p := range problems {
			if cfg.Filter.wants(l.typ, p.Object, p.Object) {
				res.Problems = append(res.Problems, p)
			}
		}
		objs = append(objs, found...)
	}
	// Names first, so the filter can match them.
	assignNames(objs)
	picked := objs[:0]
	for _, o := range objs {
		if cfg.Filter.wants(o.Type, o.Name, o.ID) {
			picked = append(picked, o)
		}
	}
	for _, missing := range cfg.Filter.missingIDs(picked) {
		res.Problems = append(res.Problems, Problem{Kind: NotExported, Type: missing[0], Object: missing[1],
			Detail: "It's in the IDs file, but the install has no such object, or the token can't see it."})
	}
	return picked
}

// assignNames gives each object a resource name made from its label: lower
// case, with runs of anything but letters and digits as one underscore.
// Objects of one type whose labels clean to the same name get _2, _3 and so
// on, in ID order, so a rerun names them the same.
func assignNames(objs []Object) {
	sort.SliceStable(objs, func(i, j int) bool {
		if objs[i].Type != objs[j].Type {
			return typeOrder(objs[i].Type) < typeOrder(objs[j].Type)
		}
		return objs[i].ID < objs[j].ID
	})
	taken := map[string]bool{}
	for i := range objs {
		base := cleanName(objs[i].Label)
		if base == "" {
			base = cleanName(objs[i].ID)
		}
		short := strings.TrimPrefix(objs[i].Type, "kloudfuse_")
		if base == "" || base[0] >= '0' && base[0] <= '9' {
			base = short + "_" + base
			base = strings.TrimSuffix(base, "_")
		}
		name := base
		for n := 2; taken[objs[i].Type+"."+name]; n++ {
			name = fmt.Sprintf("%s_%d", base, n)
		}
		taken[objs[i].Type+"."+name] = true
		objs[i].Name = name
	}
}

func cleanName(s string) string {
	var b strings.Builder
	underscore := false
	for _, r := range strings.ToLower(s) {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			b.WriteRune(r)
			underscore = false
			continue
		}
		if !underscore && b.Len() > 0 {
			b.WriteByte('_')
			underscore = true
		}
	}
	return strings.TrimSuffix(b.String(), "_")
}

func typeOrder(typ string) int {
	for i, l := range listers {
		if l.typ == typ {
			return i
		}
	}
	return len(listers)
}

// attentionNotes are the report's notes on exported objects that need a
// human before applying.
func attentionNotes(objs []Object, kept map[string]bool) []Problem {
	var out []Problem
	for _, o := range objs {
		if !kept[o.address()] {
			continue
		}
		if o.Type == "kloudfuse_contact_point" {
			out = append(out, Problem{Kind: NeedsAttention, Type: o.Type, Object: o.Label,
				Detail: "Secrets can't be read back, so `secure_settings` is empty. Applying keeps the secrets it has; " +
					"add `secure_settings` to manage them with Terraform."})
		}
	}
	return out
}
