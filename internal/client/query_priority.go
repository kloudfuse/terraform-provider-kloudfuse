package client

import (
	"context"
	"net/http"
	"net/url"
)

// Query priority and timeouts, per entity and as cluster-wide class
// defaults. See user-mgmt-service api/query_priority.yaml.
//
// Slots are keyed by class then stream. A PUT merges: a slot object writes
// only the fields present, null deletes the row, and omitted keys are left
// alone. UMS validates and writes slot by slot without a transaction, so
// callers should validate everything before sending.

// Query classes.
const (
	QueryClassInteractive = "interactive"
	QueryClassMachine     = "machine"
	QueryClassScheduled   = "scheduled"
)

// QueryStreamAll is the wildcard stream: the fallback for streams without
// their own row. For class defaults it can't be deleted.
const QueryStreamAll = "*"

// QueryStreams are the streams UMS accepts in a slot ("*" = every stream
// without its own row). UMS rejects others partway through a
// non-transactional PUT, so they're validated before sending.
var QueryStreams = []string{"agent", "apm", "events", "logs", "metrics", "rum", QueryStreamAll}

// QueryPriorities in descending rank; "blocked" rejects the query.
var QueryPriorities = []string{"blocked", "high", "medium", "low"}

// QuerySlot is one (class, stream) row. Either field may be unset for
// per-entity rows; class defaults need both.
type QuerySlot struct {
	Priority  *string `json:"priority,omitempty"`
	TimeoutMs *int64  `json:"timeout_ms,omitempty"`
	// UpdatedBy is read-only: who last wrote the row through the API. UMS
	// records the caller (never empty for an authenticated user or service
	// account); rows only ever set by Kloudfuse's migrations have none.
	UpdatedBy string `json:"updated_by,omitempty"`
}

// QuerySlots maps class -> stream -> slot.
type QuerySlots map[string]map[string]QuerySlot

// QuerySlotsUpdate maps class -> stream -> slot, where a nil slot deletes
// the row.
type QuerySlotsUpdate map[string]map[string]*QuerySlot

var queryPriorityEntityPath = map[string]string{
	EntityTypeUser:           "/rbac/users",
	EntityTypeTeam:           teamsPath,
	EntityTypeServiceAccount: serviceAccountsPath,
}

func queryPriorityPath(entityType, entityName string) string {
	return queryPriorityEntityPath[entityType] + "/" + url.PathEscape(entityName) + "/query-priority"
}

// GetQueryPriority returns the rows configured directly on an entity (not
// the effective, inherited values).
func (c *Client) GetQueryPriority(ctx context.Context, entityType, entityName string) (QuerySlots, error) {
	var out struct {
		Slots QuerySlots `json:"slots"`
	}
	if err := c.Get(ctx, queryPriorityPath(entityType, entityName), nil, &out); err != nil {
		return nil, err
	}
	if out.Slots == nil {
		out.Slots = QuerySlots{}
	}
	return out.Slots, nil
}

// UpdateQueryPriority applies a merge update to an entity's rows. It isn't
// retried automatically: callers reconcile from a fresh read, so a lost
// response is safely resolved by the next apply.
func (c *Client) UpdateQueryPriority(ctx context.Context, entityType, entityName string, update QuerySlotsUpdate) error {
	return c.DoOnce(ctx, http.MethodPut, queryPriorityPath(entityType, entityName), nil, update, nil)
}

// RewriteQueryPriority is UpdateQueryPriority with automatic retries, for
// the write that follows a delete PUT (rows that lose a field are deleted,
// then written again). Until it lands the rows are missing, so it's worth
// retrying, and it's safe to: every slot carries absolute values.
func (c *Client) RewriteQueryPriority(ctx context.Context, entityType, entityName string, update QuerySlotsUpdate) error {
	return c.Put(ctx, queryPriorityPath(entityType, entityName), update, nil)
}

const classDefaultsPath = "/rbac/admin/class-defaults"

// GetClassDefaults returns the cluster-wide class defaults.
func (c *Client) GetClassDefaults(ctx context.Context) (QuerySlots, error) {
	var out QuerySlots
	if err := c.Get(ctx, classDefaultsPath, nil, &out); err != nil {
		return nil, err
	}
	if out == nil {
		out = QuerySlots{}
	}
	return out, nil
}

// UpdateClassDefaults applies a merge update to the class defaults. The "*"
// row of a class can't be deleted. Not retried automatically (see
// UpdateQueryPriority).
func (c *Client) UpdateClassDefaults(ctx context.Context, update QuerySlotsUpdate) error {
	return c.DoOnce(ctx, http.MethodPut, classDefaultsPath, nil, update, nil)
}

// Markers for query priority. user-mgmt-service locks the class defaults as
// one object, and each owner's rows by their own key, so rows Terraform sets
// on a user, team or service account it doesn't otherwise manage still lock.
const (
	ManagedTypeQueryClassDefaults = "query_class_defaults"
	// QueryClassDefaultsMarkerName is the class defaults' singleton name.
	QueryClassDefaultsMarkerName = "default"
	// ManagedTypeQueryPriority is keyed QueryPriorityKey(entityType, name).
	ManagedTypeQueryPriority = "query_priority"
)

// QueryPriorityKey is the query_priority marker name of one owner's rows:
// "<entity type>:<name>", with user-mgmt-service's entity type ("group" for
// a team).
func QueryPriorityKey(entityType, name string) string { return entityType + ":" + name }
