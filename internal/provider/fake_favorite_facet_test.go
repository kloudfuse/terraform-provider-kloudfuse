package provider

import (
	"fmt"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

// The fake's favorite facets: logs-query-service's getFavoriteFacets,
// addFavoriteFacet, editFavoriteFacet and removeFavoriteFacet, with their
// quirks: an add over an existing (display name, group) changes nothing and
// answers true; a remove of a missing one answers true; an edit's
// newFolderUid "" is "no change"; an edit of a missing one answers true; a
// rename onto an existing one is a conflict. The lock is on every write
// (add: the new key; edit: the old key, and the new one on a rename).

type fakeFavoriteFacets struct {
	// facets by client.FavoriteFacetKey.
	facets map[string]*client.FavoriteFacet
	// folderMappingOff answers folderUid null, as an install without
	// folder mapping does.
	folderMappingOff bool
	// hiddenFolders leaves facets in these folders out of
	// getFavoriteFacets, as folder RBAC does for a token that can't see
	// them.
	hiddenFolders map[string]bool
	// lastEdit is the editInfo of the last edit.
	lastEdit map[string]any
	// writes counts the mutations that changed something.
	writes int
}

func favoriteFacetState(f *fakeUMS) *fakeFavoriteFacets {
	return configState(f, "favorite_facet", func() *fakeFavoriteFacets {
		return &fakeFavoriteFacets{facets: map[string]*client.FavoriteFacet{}}
	})
}

// withFavoriteFacets runs fn on the fake's favorite facets, with f.mu held.
func (f *fakeUMS) withFavoriteFacets(fn func(s *fakeFavoriteFacets)) {
	f.withConfig(func() { fn(favoriteFacetState(f)) })
}

func init() {
	str := func(vars map[string]any, k string) string {
		var v string
		_ = decodeVar(vars, k, &v)
		return v
	}
	registerLogsOp("getFavoriteFacets", func(f *fakeUMS, vars map[string]any, _ bool) (any, *configErr) {
		s := favoriteFacetState(f)
		var group *string
		_ = decodeVar(vars, "group", &group)
		limit := 200
		_ = decodeVar(vars, "limit", &limit)
		out := []client.FavoriteFacet{}
		for _, ff := range s.facets {
			if group != nil && ff.Group != *group {
				continue
			}
			if ff.FolderUID != nil && s.hiddenFolders[*ff.FolderUID] {
				continue
			}
			c := *ff
			if s.folderMappingOff {
				c.FolderUID = nil
			}
			out = append(out, c)
		}
		if len(out) > limit {
			out = out[:limit]
		}
		return out, nil
	})
	registerLogsOp("addFavoriteFacet", func(f *fakeUMS, vars map[string]any, terraform bool) (any, *configErr) {
		s := favoriteFacetState(f)
		dn, group := str(vars, "displayName"), str(vars, "facetGroup")
		if dn == "" || group == "" {
			return nil, &configErr{msg: "facet group and displayName cannot be empty"}
		}
		key := client.FavoriteFacetKey(dn, group)
		if e := f.logsLocked(client.ManagedTypeFavoriteFacet, key, terraform); e != nil {
			return nil, e
		}
		if s.facets[key] != nil {
			return true, nil // ON CONFLICT DO NOTHING
		}
		folder := str(vars, "folderUid")
		s.facets[key] = &client.FavoriteFacet{Name: str(vars, "facet"), DataType: str(vars, "datatype"), Group: group,
			DisplayName: dn, Source: str(vars, "source"), FolderUID: &folder}
		s.writes++
		return true, nil
	})
	registerLogsOp("editFavoriteFacet", func(f *fakeUMS, vars map[string]any, terraform bool) (any, *configErr) {
		s := favoriteFacetState(f)
		key := client.FavoriteFacetKey(str(vars, "displayName"), str(vars, "facetGroup"))
		if e := f.logsLocked(client.ManagedTypeFavoriteFacet, key, terraform); e != nil {
			return nil, e
		}
		var edit struct {
			NewDisplayName string  `json:"newDisplayName"`
			NewGroup       string  `json:"newGroup"`
			NewSource      *string `json:"newSource"`
			NewFolderUID   *string `json:"newFolderUid"`
		}
		_ = decodeVar(vars, "editInfo", &edit)
		_ = decodeVar(vars, "editInfo", &s.lastEdit)
		ff := s.facets[key]
		if ff == nil {
			return true, nil // an update matching no rows answers true
		}
		newDN, newGroup := ff.DisplayName, ff.Group
		if edit.NewDisplayName != "" {
			newDN = edit.NewDisplayName
		}
		if edit.NewGroup != "" {
			newGroup = edit.NewGroup
		}
		if newKey := client.FavoriteFacetKey(newDN, newGroup); newKey != key {
			if e := f.logsLocked(client.ManagedTypeFavoriteFacet, newKey, terraform); e != nil {
				return nil, e
			}
			if s.facets[newKey] != nil {
				return nil, &configErr{msg: fmt.Sprintf("favorite facet %q already exists in group %q", newDN, newGroup), code: "CONFLICT"}
			}
			delete(s.facets, key)
			ff.DisplayName, ff.Group = newDN, newGroup
			s.facets[newKey] = ff
		}
		if edit.NewSource != nil {
			ff.Source = *edit.NewSource
		}
		if edit.NewFolderUID != nil && *edit.NewFolderUID != "" {
			uid := *edit.NewFolderUID
			ff.FolderUID = &uid
		}
		s.writes++
		return true, nil
	})
	registerLogsOp("removeFavoriteFacet", func(f *fakeUMS, vars map[string]any, terraform bool) (any, *configErr) {
		s := favoriteFacetState(f)
		key := client.FavoriteFacetKey(str(vars, "displayName"), str(vars, "facetGroup"))
		if e := f.logsLocked(client.ManagedTypeFavoriteFacet, key, terraform); e != nil {
			return nil, e
		}
		if s.facets[key] != nil {
			delete(s.facets, key)
			s.writes++
		}
		return true, nil
	})
}
