package client

import (
	"context"
	"net/url"
)

// ManagedTypeSavedQuery is the lock marker type of a saved query (a beffe
// workbook), keyed by workbook id. beffe reads it to refuse edits and deletes
// made without HeaderManagedBy.
const ManagedTypeSavedQuery = "saved_logs_query"

// SavedQuery is a saved log query: a beffe workbook (/beffe/workbooks).
// LogsState is the explorer state the UI saved, as a JSON string.
type SavedQuery struct {
	ID            string  `json:"id"`
	Name          string  `json:"name"`
	LogsState     string  `json:"logsState"`
	FolderName    *string `json:"folderName"`
	SubfolderName *string `json:"subfolderName"`
	IsFreeText    *bool   `json:"isFreeText"`
	// FolderUID is the folder the workbook is filed in (from user-mgmt-service's
	// folder mappings); empty or missing outside any folder.
	FolderUID *string `json:"folderUid,omitempty"`
}

// SavedQueryWrite is the body of a create (no ID) or an edit. An edit
// replaces the whole row, so every field is sent. FolderUID "" removes the
// workbook from its folder.
type SavedQueryWrite struct {
	ID            string  `json:"id,omitempty"`
	Name          string  `json:"name"`
	LogsState     string  `json:"logsState"`
	FolderName    *string `json:"folderName"`
	SubfolderName *string `json:"subfolderName"`
	IsFreeText    bool    `json:"isFreeText"`
	FolderUID     *string `json:"folderUid,omitempty"`
}

func savedQueryPath(id string) string { return "/beffe/workbooks/" + url.PathEscape(id) }

// GetSavedQuery reads one saved query. A missing or deleted one, or one in a
// folder the caller can't see, is a not-found error.
func (c *Client) GetSavedQuery(ctx context.Context, id string) (*SavedQuery, error) {
	var q SavedQuery
	if err := c.Get(ctx, savedQueryPath(id), nil, &q); err != nil {
		return nil, err
	}
	return &q, nil
}

// CreateSavedQuery creates a saved query and returns it with its id.
func (c *Client) CreateSavedQuery(ctx context.Context, q SavedQueryWrite) (*SavedQuery, error) {
	q.ID = ""
	var out SavedQuery
	if err := c.Post(ctx, "/beffe/workbooks", q, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// UpdateSavedQuery replaces saved query q.ID. A missing one is a not-found error.
func (c *Client) UpdateSavedQuery(ctx context.Context, q SavedQueryWrite) error {
	return c.Put(ctx, "/beffe/workbooks", q, nil)
}

// DeleteSavedQuery deletes a saved query. Deleting a missing one succeeds.
func (c *Client) DeleteSavedQuery(ctx context.Context, id string) error {
	return c.Delete(ctx, savedQueryPath(id))
}
