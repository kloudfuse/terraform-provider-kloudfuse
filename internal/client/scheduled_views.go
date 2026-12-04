package client

import (
	"context"
	"fmt"
	"time"
)

// ScheduledView is logs-query-service's scheduled view: a FuseQL
// aggregation evaluated continuously (from StartTime on) whose results are
// stored for fast querying. Its name is its identity, and its query can't
// be changed. The GraphQL type's fields are capitalized.
type ScheduledView struct {
	Name        string `json:"Name"`
	FuseQlQuery string `json:"FuseQlQuery"`
	// StartTime is where processing starts (the creation time when none
	// was given).
	StartTime *time.Time `json:"StartTime"`
	Created   time.Time  `json:"Created"`
	// Active is false when the view is paused or stopped.
	Active bool `json:"Active"`
	// FolderUID is the folder's uid; "" (or null) is the root folder.
	FolderUID *string             `json:"FolderUid"`
	Status    ScheduledViewStatus `json:"Status"`
}

// ScheduledViewStatus is a scheduled view's runtime state.
type ScheduledViewStatus struct {
	// State is running, catchingUp, paused or stopped.
	State string `json:"State"`
}

// Folder is the view's folder uid, "" for the root.
func (v *ScheduledView) Folder() string {
	if v.FolderUID == nil {
		return ""
	}
	return *v.FolderUID
}

const scheduledViewFields = `Name FuseQlQuery StartTime Created Active FolderUid Status { State }`

// GetScheduledView reads a scheduled view by name. A missing one (or one
// the caller can't see) is (nil, nil): getScheduledView answers null.
func (c *Client) GetScheduledView(ctx context.Context, name string) (*ScheduledView, error) {
	var v *ScheduledView
	q := `query($viewName: String!) { getScheduledView(viewName: $viewName) { ` + scheduledViewFields + ` } }`
	if err := c.LogsGraphQL(ctx, q, map[string]any{"viewName": name}, "getScheduledView", &v); err != nil {
		return nil, err
	}
	return v, nil
}

// CreateScheduledView creates a scheduled view (running). A nil startTime
// starts it now. logs-query-service dry-runs the query first, so a query it
// can't run is refused here.
func (c *Client) CreateScheduledView(ctx context.Context, name, query, folderUID string, startTime *time.Time) error {
	vars := map[string]any{"viewName": name, "fuseQlQuery": query, "folderUid": folderUID}
	if startTime != nil {
		// In UTC: the column is a timestamp without time zone.
		vars["startTime"] = startTime.UTC().Format(time.RFC3339Nano)
	}
	var ok bool
	q := `mutation($viewName: String!, $fuseQlQuery: String!, $folderUid: String, $startTime: Time) { createScheduledView(viewName: $viewName, fuseQlQuery: $fuseQlQuery, folderUid: $folderUid, startTime: $startTime) }`
	if err := c.LogsGraphQL(ctx, q, vars, "createScheduledView", &ok); err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("createScheduledView returned false")
	}
	return nil
}

// MoveScheduledView moves a scheduled view to another folder ("" is the root).
func (c *Client) MoveScheduledView(ctx context.Context, name, folderUID string) error {
	q := `mutation($viewName: String!, $editInfo: EditScheduledViewInput!) { editScheduledView(viewName: $viewName, editInfo: $editInfo) }`
	return c.LogsGraphQL(ctx, q, map[string]any{"viewName": name, "editInfo": map[string]any{"newFolderUid": folderUID}}, "editScheduledView", nil)
}

// SetScheduledViewEnabled resumes (true) or pauses (false) a scheduled view.
func (c *Client) SetScheduledViewEnabled(ctx context.Context, name string, enabled bool) error {
	field := "pauseScheduledView"
	if enabled {
		field = "resumeScheduledView"
	}
	q := `mutation($viewName: String!) { ` + field + `(viewName: $viewName) }`
	return c.LogsGraphQL(ctx, q, map[string]any{"viewName": name}, field, nil)
}

// DeleteScheduledView deletes a scheduled view. Deleting a missing one
// succeeds.
func (c *Client) DeleteScheduledView(ctx context.Context, name string) error {
	q := `mutation($viewName: String!) { deleteScheduledView(viewName: $viewName) }`
	return c.LogsGraphQL(ctx, q, map[string]any{"viewName": name}, "deleteScheduledView", nil)
}
