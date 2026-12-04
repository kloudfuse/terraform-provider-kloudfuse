package client

import (
	"context"
	"net/http"
	"net/url"
	"sort"
)

// archive-writer's REST API (reached at /archive-writer): the log archives,
// each a routing rule (filters) plus where in the install's archive bucket
// its objects go (prefix). Archives are ordered by a dense priority,
// 0..N-1; a log goes to the first archive (lowest priority) whose filters
// match. Creating or deleting an archive shifts the priorities after it.
// Errors are {"error": "..."}; its lock refusal is user-mgmt-service's 409
// shape (IsManagedConflict).

// ArchivesPath is archive-writer's archives collection.
const ArchivesPath = "/archive-writer/archives"

// ManagedTypeArchiveConfig is the marker type of the archive list, a
// singleton named ArchiveConfigMarkerName: archive-writer refuses every
// archive write without the managed-by header while it is set.
const (
	ManagedTypeArchiveConfig = "archive_config"
	ArchiveConfigMarkerName  = "default"
)

// Archive lifecycle states (GET /archives lists started and stopped ones).
const (
	ArchiveStateStarted = "started"
	ArchiveStateStopped = "stopped"
)

// ArchiveCondition is one filter condition; an archive's conditions are ANDed.
type ArchiveCondition struct {
	Field string `json:"field"`
	Op    string `json:"op"`
	Value string `json:"value"`
}

// ArchiveFilters is an archive's routing predicate (no conditions match
// every log).
type ArchiveFilters struct {
	Conditions []ArchiveCondition `json:"conditions"`
}

// Archive is an archive as archive-writer returns it (the stats it also
// returns aren't kept).
type Archive struct {
	Name              string         `json:"archive_name"`
	LifecycleState    string         `json:"lifecycle_state"`
	Prefix            string         `json:"prefix"`
	Filters           ArchiveFilters `json:"filters"`
	Priority          int            `json:"priority"`
	IndexLogs         bool           `json:"index_logs"`
	CompressionFormat string         `json:"compression_format"`
	// FullPath is <scheme://bucket/>[<prefix>/]v2/data/<name>/; empty when
	// archive-writer has no cloud location configured.
	FullPath string `json:"full_path"`
}

// ArchiveCreate is POST /archives' body. Every field is sent: the body is
// decoded strictly, and an omitted index_logs or compression_format would
// take archive-writer's default rather than the configured value.
type ArchiveCreate struct {
	Name              string         `json:"archive_name"`
	Prefix            string         `json:"prefix"`
	Filters           ArchiveFilters `json:"filters"`
	Priority          int            `json:"priority"`
	IndexLogs         bool           `json:"index_logs"`
	CompressionFormat string         `json:"compression_format"`
}

// ArchivePatch is PATCH /archives/{name}'s body: any non-empty subset.
// archive-writer applies the content fields, then the priority move.
type ArchivePatch struct {
	Priority          *int            `json:"priority,omitempty"`
	Filters           *ArchiveFilters `json:"filters,omitempty"`
	IndexLogs         *bool           `json:"index_logs,omitempty"`
	CompressionFormat *string         `json:"compression_format,omitempty"`
}

func archivePath(name string) string { return ArchivesPath + "/" + url.PathEscape(name) }

func (f *ArchiveFilters) normalize() {
	if f.Conditions == nil {
		f.Conditions = []ArchiveCondition{}
	}
}

// ListArchives returns the archives (started and stopped), in priority
// order.
func (c *Client) ListArchives(ctx context.Context) ([]Archive, error) {
	var out []Archive
	if err := c.Get(ctx, ArchivesPath, nil, &out); err != nil {
		return nil, err
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Priority != out[j].Priority {
			return out[i].Priority < out[j].Priority
		}
		return out[i].Name < out[j].Name
	})
	for i := range out {
		out[i].Filters.normalize()
	}
	return out, nil
}

// CreateArchive creates an archive at in.Priority (0..N), shifting the
// archives from there on down one. A new archive is started. An archive of
// the name with the same definition is returned as is (moved, if the
// priority differs); with a different one, it's a 409.
func (c *Client) CreateArchive(ctx context.Context, in ArchiveCreate) (*Archive, error) {
	in.Filters.normalize()
	var out Archive
	if err := c.Post(ctx, ArchivesPath, in, &out); err != nil {
		return nil, err
	}
	out.Filters.normalize()
	return &out, nil
}

// PatchArchive changes an archive's content and/or priority (0..N-1).
func (c *Client) PatchArchive(ctx context.Context, name string, in ArchivePatch) (*Archive, error) {
	if in.Filters != nil {
		in.Filters.normalize()
	}
	var out Archive
	if err := c.Do(ctx, http.MethodPatch, archivePath(name), nil, in, &out); err != nil {
		return nil, err
	}
	out.Filters.normalize()
	return &out, nil
}

// StartArchive starts an archive. archive-writer treats a start of a started
// archive as a resume (it restarts its consumer), so call it only on a
// stopped one.
func (c *Client) StartArchive(ctx context.Context, name string) error {
	return c.Post(ctx, archivePath(name)+"/start", nil, nil)
}

// StopArchive stops an archive, flushing what it has buffered. Older
// releases refuse to stop a stopped archive, so call it only on a started
// one.
func (c *Client) StopArchive(ctx context.Context, name string) error {
	return c.Post(ctx, archivePath(name)+"/stop", nil, nil)
}

// DeleteArchive deletes an archive; the objects it wrote stay in the
// bucket. Not finding it is success.
func (c *Client) DeleteArchive(ctx context.Context, name string) error {
	if err := c.Delete(ctx, archivePath(name)); err != nil && !IsNotFound(err) {
		return err
	}
	return nil
}
