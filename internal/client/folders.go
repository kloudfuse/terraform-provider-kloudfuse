package client

import (
	"context"
	"fmt"
	"net/url"
	"strconv"
)

// SearchHit is one entry from Grafana's /api/search, proxied by UMS at
// /grafana/api/search.
type SearchHit struct {
	ID          int64  `json:"id"`
	UID         string `json:"uid"`
	Title       string `json:"title"`
	URL         string `json:"url"`
	Type        string `json:"type"`
	FolderUID   string `json:"folderUid"`
	FolderTitle string `json:"folderTitle"`
}

const searchTypeFolder = "dash-folder"

// SearchFolders returns folders whose title matches query (Grafana does a
// case-insensitive substring match; callers filter for exact titles).
func (c *Client) SearchFolders(ctx context.Context, query string) ([]SearchHit, error) {
	q := url.Values{}
	q.Set("type", searchTypeFolder)
	q.Set("query", query)
	q.Set("limit", "5000")

	var hits []SearchHit
	if err := c.Get(ctx, "/grafana/api/search", q, &hits); err != nil {
		return nil, err
	}
	return hits, nil
}

const (
	searchTypeDashboard = "dash-db"
	// searchPageSize is the page size for SearchAll; firebird pages the same
	// search by 1000.
	searchPageSize = 1000
	// searchMaxPages stops a search whose pages never come back short.
	searchMaxPages = 1000
)

// SearchAll returns every search hit of type typ ("dash-folder" or "dash-db"),
// nested folders and their dashboards included, paging through Grafana's
// /api/search.
func (c *Client) SearchAll(ctx context.Context, typ string) ([]SearchHit, error) {
	var all []SearchHit
	seen := map[string]bool{}
	for page := 1; page <= searchMaxPages; page++ {
		q := url.Values{}
		q.Set("type", typ)
		q.Set("limit", strconv.Itoa(searchPageSize))
		q.Set("page", strconv.Itoa(page))
		var hits []SearchHit
		if err := c.Get(ctx, "/grafana/api/search", q, &hits); err != nil {
			return nil, err
		}
		// A hit can repeat across pages when objects are added while
		// paging; keep each uid once.
		for _, h := range hits {
			if !seen[h.UID] {
				seen[h.UID] = true
				all = append(all, h)
			}
		}
		if len(hits) < searchPageSize {
			return all, nil
		}
	}
	return nil, fmt.Errorf("search for %s returned more than %d pages", typ, searchMaxPages)
}

// ListFolders returns every folder the token can see, nested ones included.
func (c *Client) ListFolders(ctx context.Context) ([]SearchHit, error) {
	return c.SearchAll(ctx, searchTypeFolder)
}

// ListDashboards returns every dashboard the token can see, in any folder.
func (c *Client) ListDashboards(ctx context.Context) ([]SearchHit, error) {
	return c.SearchAll(ctx, searchTypeDashboard)
}
