package client

import (
	"context"
	"encoding/json"
	"net/url"
)

// Folders, dashboards and folder permissions live in Grafana and are reached
// through user-mgmt-service's Grafana proxy under /grafana. The folder proxy
// adds two rules: a title must be unique under its parent (409), and a folder
// holding Kloudfuse objects can't be deleted (409).

// Folder is a dashboard folder.
type Folder struct {
	UID       string `json:"uid"`
	ID        int64  `json:"id"`
	Title     string `json:"title"`
	ParentUID string `json:"parentUid"`
	URL       string `json:"url"`
	Version   int64  `json:"version"`
}

func folderPath(uid string) string { return "/grafana/api/folders/" + url.PathEscape(uid) }

// GetFolder returns a folder by uid (404 → IsNotFound).
func (c *Client) GetFolder(ctx context.Context, uid string) (*Folder, error) {
	var f Folder
	if err := c.Get(ctx, folderPath(uid), nil, &f); err != nil {
		return nil, err
	}
	return &f, nil
}

// CreateFolder creates a folder; uid and parentUID may be empty.
func (c *Client) CreateFolder(ctx context.Context, uid, title, parentUID string) (*Folder, error) {
	body := map[string]string{"title": title}
	if uid != "" {
		body["uid"] = uid
	}
	if parentUID != "" {
		body["parentUid"] = parentUID
	}
	var f Folder
	if err := c.Post(ctx, "/grafana/api/folders", body, &f); err != nil {
		return nil, err
	}
	return &f, nil
}

// UpdateFolderTitle renames a folder, overwriting any concurrent version.
func (c *Client) UpdateFolderTitle(ctx context.Context, uid, title string) (*Folder, error) {
	var f Folder
	body := map[string]any{"title": title, "overwrite": true}
	if err := c.Put(ctx, folderPath(uid), body, &f); err != nil {
		return nil, err
	}
	return &f, nil
}

// MoveFolder changes a folder's parent ("" = top level).
func (c *Client) MoveFolder(ctx context.Context, uid, parentUID string) error {
	return c.Post(ctx, folderPath(uid)+"/move", map[string]string{"parentUid": parentUID}, nil)
}

// DeleteFolder deletes a folder.
func (c *Client) DeleteFolder(ctx context.Context, uid string) error {
	return c.Delete(ctx, folderPath(uid))
}

// DashboardSaveResult is Grafana's answer to a dashboard save.
type DashboardSaveResult struct {
	UID     string `json:"uid"`
	ID      int64  `json:"id"`
	URL     string `json:"url"`
	Version int64  `json:"version"`
}

// DashboardWithMeta is a stored dashboard and its metadata.
type DashboardWithMeta struct {
	Dashboard map[string]any `json:"dashboard"`
	Meta      struct {
		FolderUID string `json:"folderUid"`
		URL       string `json:"url"`
	} `json:"meta"`
}

// SaveDashboard creates or updates a dashboard from its JSON model.
func (c *Client) SaveDashboard(ctx context.Context, model map[string]any, folderUID, message string, overwrite bool) (*DashboardSaveResult, error) {
	body := map[string]any{"dashboard": model, "overwrite": overwrite}
	if folderUID != "" {
		body["folderUid"] = folderUID
	}
	if message != "" {
		body["message"] = message
	}
	var out DashboardSaveResult
	if err := c.Post(ctx, "/grafana/api/dashboards/db", body, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func dashboardPath(uid string) string { return "/grafana/api/dashboards/uid/" + url.PathEscape(uid) }

// GetDashboard returns a dashboard by uid (404 → IsNotFound).
func (c *Client) GetDashboard(ctx context.Context, uid string) (*DashboardWithMeta, error) {
	var out DashboardWithMeta
	if err := c.Get(ctx, dashboardPath(uid), nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// DeleteDashboard deletes a dashboard.
func (c *Client) DeleteDashboard(ctx context.Context, uid string) error {
	return c.Delete(ctx, dashboardPath(uid))
}

// Folder permission levels.
const (
	PermissionView  = 1
	PermissionEdit  = 2
	PermissionAdmin = 4
)

// FolderPermission is one entry of a folder's permission list.
type FolderPermission struct {
	Role       string `json:"role,omitempty"`
	TeamID     int64  `json:"teamId,omitempty"`
	Team       string `json:"team,omitempty"`
	UserID     int64  `json:"userId,omitempty"`
	UserLogin  string `json:"userLogin,omitempty"`
	UserEmail  string `json:"userEmail,omitempty"`
	Permission int    `json:"permission"`
	Inherited  bool   `json:"inherited,omitempty"`
}

// GetFolderPermissions lists a folder's permissions.
func (c *Client) GetFolderPermissions(ctx context.Context, uid string) ([]FolderPermission, error) {
	var out []FolderPermission
	if err := c.Get(ctx, folderPath(uid)+"/permissions", nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// FolderPermissionItem is one grant to set: exactly one of Role, TeamID,
// UserID.
type FolderPermissionItem struct {
	Role       string `json:"role,omitempty"`
	TeamID     int64  `json:"teamId,omitempty"`
	UserID     int64  `json:"userId,omitempty"`
	Permission int    `json:"permission"`
}

// SetFolderPermissions replaces a folder's direct permissions with items.
func (c *Client) SetFolderPermissions(ctx context.Context, uid string, items []FolderPermissionItem) error {
	if items == nil {
		items = []FolderPermissionItem{}
	}
	return c.Post(ctx, folderPath(uid)+"/permissions", map[string]any{"items": items}, nil)
}

// NormalizeDashboardJSON returns a canonical form of a dashboard model for
// comparison: Grafana-managed fields (id, version) removed, and uid removed
// when keepUID is false. Keys come out sorted, so formatting differences
// disappear.
func NormalizeDashboardJSON(model map[string]any, keepUID bool) (string, error) {
	m := make(map[string]any, len(model))
	for k, v := range model {
		m[k] = v
	}
	delete(m, "id")
	delete(m, "version")
	if uid, ok := m["uid"].(string); !keepUID || !ok || uid == "" {
		delete(m, "uid")
	}
	b, err := json.Marshal(m)
	return string(b), err
}
