package client

import (
	"context"
	"fmt"
)

// FavoriteFacet is logs-query-service's favorite facet: a log facet pinned,
// under a display name, to a group of the logs explorer's side bar.
// (DisplayName, Group) identifies it.
type FavoriteFacet struct {
	// Name is the facet (its path, e.g. "@kube.pod_name").
	Name        string `json:"name"`
	DataType    string `json:"dataType"`
	Group       string `json:"group"`
	DisplayName string `json:"displayName"`
	Source      string `json:"source"`
	// FolderUID is the folder's uid; nil when folder mapping is off.
	FolderUID *string `json:"folderUid"`
}

// FavoriteFacetRecentsGroup is the group logs-query-service fills itself
// with recently used facets (and prunes).
const FavoriteFacetRecentsGroup = "Recents"

// favoriteFacetListLimit is the limit sent to getFavoriteFacets: its
// default (200) could leave out the facet looked for in a large group.
const favoriteFacetListLimit = 100000

const favoriteFacetFields = `name dataType group displayName source folderUid`

// GetFavoriteFacet reads a favorite facet. There's no get-one query: it
// lists the group's facets and picks the one with the display name exactly.
// A missing one is (nil, nil).
func (c *Client) GetFavoriteFacet(ctx context.Context, displayName, group string) (*FavoriteFacet, error) {
	var list []*FavoriteFacet
	q := `query($group: String, $limit: Int) { getFavoriteFacets(group: $group, limit: $limit) { ` + favoriteFacetFields + ` } }`
	if err := c.LogsGraphQL(ctx, q, map[string]any{"group": group, "limit": favoriteFacetListLimit}, "getFavoriteFacets", &list); err != nil {
		return nil, err
	}
	for _, f := range list {
		if f != nil && f.DisplayName == displayName && f.Group == group {
			return f, nil
		}
	}
	return nil, nil
}

// FavoriteFacetInput is addFavoriteFacet's arguments.
type FavoriteFacetInput struct {
	DisplayName string
	Facet       string
	DataType    string
	Group       string
	Source      string
	FolderUID   string
}

// AddFavoriteFacet adds a favorite facet. The server ignores an add over an
// existing (display name, group) and still answers true: check first.
func (c *Client) AddFavoriteFacet(ctx context.Context, in FavoriteFacetInput) error {
	var ok bool
	q := `mutation($displayName: String!, $facet: String!, $datatype: String!, $facetGroup: String!, $source: String, $folderUid: String) {
  addFavoriteFacet(displayName: $displayName, facet: $facet, datatype: $datatype, facetGroup: $facetGroup, source: $source, folderUid: $folderUid)
}`
	vars := map[string]any{
		"displayName": in.DisplayName, "facet": in.Facet, "datatype": in.DataType,
		"facetGroup": in.Group, "source": in.Source, "folderUid": in.FolderUID,
	}
	if err := c.LogsGraphQL(ctx, q, vars, "addFavoriteFacet", &ok); err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("addFavoriteFacet answered false")
	}
	return nil
}

// EditFavoriteFacetInput is editFavoriteFacet's editInfo. A nil field is
// left as it is. NewFolderUID "" also means "no change" to the server, so a
// facet can't be moved to the root folder by an edit.
type EditFavoriteFacetInput struct {
	NewSource    *string
	NewFolderUID *string
}

// EditFavoriteFacet changes a favorite facet's source or folder.
func (c *Client) EditFavoriteFacet(ctx context.Context, displayName, group string, in EditFavoriteFacetInput) error {
	edit := map[string]any{}
	if in.NewSource != nil {
		edit["newSource"] = *in.NewSource
	}
	if in.NewFolderUID != nil {
		edit["newFolderUid"] = *in.NewFolderUID
	}
	var ok bool
	q := `mutation($displayName: String!, $facetGroup: String!, $editInfo: EditFavoriteFacetInput!) {
  editFavoriteFacet(display_name: $displayName, facetGroup: $facetGroup, editInfo: $editInfo)
}`
	if err := c.LogsGraphQL(ctx, q, map[string]any{"displayName": displayName, "facetGroup": group, "editInfo": edit}, "editFavoriteFacet", &ok); err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("editFavoriteFacet answered false")
	}
	return nil
}

// RemoveFavoriteFacet removes a favorite facet. Removing a missing one
// succeeds.
func (c *Client) RemoveFavoriteFacet(ctx context.Context, displayName, group string) error {
	q := `mutation($displayName: String!, $facetGroup: String!) { removeFavoriteFacet(display_name: $displayName, facetGroup: $facetGroup) }`
	return c.LogsGraphQL(ctx, q, map[string]any{"displayName": displayName, "facetGroup": group}, "removeFavoriteFacet", nil)
}
