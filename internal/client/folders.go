package client

import (
	"context"
	"net/url"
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
