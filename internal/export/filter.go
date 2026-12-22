package export

import (
	"bufio"
	"fmt"
	"io"
	"path"
	"sort"
	"strings"
)

// Filter picks the objects to export. Patterns are "type.name" globs
// (path.Match syntax), matched against both the object's resource name and
// its import ID: "kloudfuse_dashboard.*", "kloudfuse_folder.sre*". With
// neither patterns nor IDs, every supported object is exported.
type Filter struct {
	Include []string
	Exclude []string
	// IDs, when set, limits the export to exactly these objects: resource
	// type → import IDs.
	IDs map[string][]string
	// Folders, when set, limits the export to these folders, their
	// subfolders, and the objects in them, by folder uid or title path.
	Folders []string
}

func (f Filter) validate() error {
	for _, p := range append(append([]string{}, f.Include...), f.Exclude...) {
		typ, name, ok := strings.Cut(p, ".")
		if !ok || name == "" {
			return fmt.Errorf("pattern %q isn't type.name, such as kloudfuse_dashboard.*", p)
		}
		if _, err := path.Match(p, ""); err != nil {
			return fmt.Errorf("pattern %q: %w", p, err)
		}
		if !matchesAnyType(typ) {
			return fmt.Errorf("pattern %q matches no supported resource type (%s)", p, strings.Join(SupportedTypes(), ", "))
		}
	}
	for typ := range f.IDs {
		if !matchesAnyType(typ) {
			return fmt.Errorf("IDs file: %s isn't a supported resource type (%s)", typ, strings.Join(SupportedTypes(), ", "))
		}
	}
	return nil
}

func matchesAnyType(pattern string) bool {
	for _, t := range SupportedTypes() {
		if ok, _ := path.Match(pattern, t); ok {
			return true
		}
	}
	return false
}

// wantsType says whether any object of typ could be picked, so its lister
// needs to run.
func (f Filter) wantsType(typ string) bool {
	if f.IDs != nil {
		if len(f.IDs[typ]) == 0 {
			return false
		}
	}
	if len(f.Include) == 0 {
		return true
	}
	for _, p := range f.Include {
		t, _, _ := strings.Cut(p, ".")
		if ok, _ := path.Match(t, typ); ok {
			return true
		}
	}
	return false
}

// wants says whether the object of typ with resource name and import ID id is
// picked.
func (f Filter) wants(typ, name, id string) bool {
	if f.IDs != nil && !contains(f.IDs[typ], id) {
		return false
	}
	if len(f.Include) > 0 && !matchAny(f.Include, typ, name, id) {
		return false
	}
	return !matchAny(f.Exclude, typ, name, id)
}

func matchAny(patterns []string, typ, name, id string) bool {
	for _, p := range patterns {
		if matchOne(p, typ, name, id) {
			return true
		}
	}
	return false
}

// matchOne matches a pattern against the resource name, which is lower case,
// without regard to case, and against the import ID exactly.
func matchOne(p, typ, name, id string) bool {
	if ok, _ := path.Match(strings.ToLower(p), typ+"."+name); ok {
		return true
	}
	ok, _ := path.Match(p, typ+"."+id)
	return ok
}

// narrows says whether the filter picks less than everything.
func (f Filter) narrows() bool {
	return len(f.Include) > 0 || len(f.Exclude) > 0 || f.IDs != nil || len(f.Folders) > 0
}

// unmatchedPatterns returns the --include patterns that match no listed
// object, so a typo doesn't pass for an empty type.
func (f Filter) unmatchedPatterns(listed []Object) []string {
	var out []string
	for _, p := range f.Include {
		hit := false
		for _, o := range listed {
			if matchOne(p, o.Type, o.Name, o.ID) {
				hit = true
				break
			}
		}
		if !hit {
			out = append(out, p)
		}
	}
	return out
}

// missingIDs returns the [type, id] pairs of the IDs filter that no listed
// object has. Objects the patterns leave out still count as found.
func (f Filter) missingIDs(listed []Object) [][2]string {
	found := map[string]bool{}
	for _, o := range listed {
		found[o.Type+"\x00"+o.ID] = true
	}
	var out [][2]string
	for _, typ := range sortedTypes(f.IDs) {
		for _, id := range f.IDs[typ] {
			if !found[typ+"\x00"+id] {
				out = append(out, [2]string{typ, id})
			}
		}
	}
	return out
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// ParseIDs reads an IDs file: one object per line, its resource type, then
// whitespace, then its import ID, which runs to the end of the line and may
// contain spaces (contact point names do). Blank lines and lines starting
// with # are skipped.
func ParseIDs(r io.Reader) (map[string][]string, error) {
	out := map[string][]string{}
	sc := bufio.NewScanner(r)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		typ, id, ok := strings.Cut(line, " ")
		if t, i, tab := strings.Cut(line, "\t"); tab && (!ok || len(t) < len(typ)) {
			typ, id, ok = t, i, true
		}
		id = strings.TrimSpace(id)
		if !ok || id == "" {
			return nil, fmt.Errorf("line %d: want a resource type and an import ID, such as \"kloudfuse_dashboard sre-errors\"", n)
		}
		if !contains(out[typ], id) {
			out[typ] = append(out[typ], id)
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	for _, ids := range out {
		sort.Strings(ids)
	}
	return out, nil
}
