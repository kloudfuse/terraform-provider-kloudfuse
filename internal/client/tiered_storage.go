package client

import (
	"context"
	"strings"
)

// Tiered Storage: config-mgmt-service's tiering on segment format v4 (one
// per stream, objectstore.graphqls: objectStoreTiering and
// setObjectStoreTiering) and the Pinot servers' object-store read cache size
// (objectstore_cache.graphqls, set on the Pinot controller).

// Marker types (user-mgmt-service managed_objects 000024).
const (
	// ManagedTypeObjectStorePolicy is keyed by ObjectStoreStreamKey. It locks
	// a stream's tiering: setObjectStoreTiering checks the same marker as the
	// older setObjectStorePolicy.
	ManagedTypeObjectStorePolicy = "objectstore_policy"
	// ManagedTypeObjectStoreCache is the singleton ObjectStoreCacheMarkerName.
	ManagedTypeObjectStoreCache = "objectstore_cache"
	// ObjectStoreCacheMarkerName names the cache singleton's marker.
	ObjectStoreCacheMarkerName = "default"
)

// ObjectStoreStreams are the ObjectStoreStream enum values, in enum order.
// AGENT is the agent spans (kf_genai_traces) and AGENT_EVALUATIONS their
// evaluations (kf_genai_evaluations): two policies, shown together under the
// Tiered Storage page's Agent section.
var ObjectStoreStreams = []string{"LOGS", "LOGS_VIEWS", "METRICS", "TRACES", "EVENTS", "RUM", "AGENT", "AGENT_EVALUATIONS"}

const (
	// ObjectStoreDefaultClass is a stream's default retention class, whose
	// rule segments with no class follow.
	ObjectStoreDefaultClass = "__kf_default"
	// ObjectStoreResolutionRollup is a metrics rule's resolution for every
	// rollup resolution without a rule of its own.
	ObjectStoreResolutionRollup = "rollup"
	// ObjectStoreStreamMetrics is the only stream whose rules take a
	// resolution.
	ObjectStoreStreamMetrics = "METRICS"
)

// ObjectStoreStreamKey is a stream's key as configdb and its marker name it
// (lowercase, e.g. logs_views).
func ObjectStoreStreamKey(stream string) string { return strings.ToLower(stream) }

// ObjectStoreAge is an age: a whole number of a unit (SECONDS, MINUTES,
// HOURS, DAYS, WEEKS, MONTHS or YEARS; the last three are 7, 30 and 365
// days). config-mgmt-service stores the unit in that plural upper-case form.
type ObjectStoreAge struct {
	Value int64  `json:"value"`
	Unit  string `json:"unit"`
}

// ObjectStoreTierRule is when one retention class's data, of one
// resolution, moves to the object store. Resolution is "" for the stream's
// data; metrics also take "rollup" or a rollup resolution in seconds. A nil
// ObjectStoreAfter is never: the data stays on Server disk.
type ObjectStoreTierRule struct {
	Class            string          `json:"class"`
	Resolution       string          `json:"resolution"`
	ObjectStoreAfter *ObjectStoreAge `json:"objectStoreAfter"`
}

// ObjectStoreTiering is a stream's tiering. A stream without a stored
// tiering reads as the defaults (maxTasks 4, not paused, no rules) with
// UpdatedAt nil. Rules come ordered by class, then resolution.
type ObjectStoreTiering struct {
	Stream    string                `json:"stream"`
	MaxTasks  int64                 `json:"maxTasks"`
	Paused    bool                  `json:"paused"`
	Rules     []ObjectStoreTierRule `json:"rules"`
	UpdatedBy *string               `json:"updatedBy"`
	UpdatedAt *string               `json:"updatedAt"`
}

// ObjectStoreTieringInput is setObjectStoreTiering's input: the stream's
// whole tiering, every rule (a stored rule not listed is removed).
// ExpectNew makes the write fail with CONFLICT if the stream already has a
// stored tiering; ExpectedUpdatedAt makes it fail unless the stored
// tiering's updatedAt still matches. At most one of the two is set.
type ObjectStoreTieringInput struct {
	Stream            string                `json:"stream"`
	MaxTasks          int64                 `json:"maxTasks"`
	Paused            bool                  `json:"paused"`
	Rules             []ObjectStoreTierRule `json:"rules"`
	ExpectedUpdatedAt *string               `json:"expectedUpdatedAt,omitempty"`
	ExpectNew         *bool                 `json:"expectNew,omitempty"`
}

const objectStoreTieringFields = `stream maxTasks paused rules { class resolution objectStoreAfter { value unit } } updatedBy updatedAt`

// GetObjectStoreTierings reads every stream's tiering, in enum order.
func (c *Client) GetObjectStoreTierings(ctx context.Context) ([]ObjectStoreTiering, error) {
	var out []ObjectStoreTiering
	if err := c.ConfigGraphQL(ctx, `query { objectStoreTiering { `+objectStoreTieringFields+` } }`, nil,
		"objectStoreTiering", &out); err != nil {
		return nil, err
	}
	return out, nil
}

// GetObjectStoreTiering reads one stream's tiering; nil when the install
// doesn't list the stream.
func (c *Client) GetObjectStoreTiering(ctx context.Context, stream string) (*ObjectStoreTiering, error) {
	all, err := c.GetObjectStoreTierings(ctx)
	if err != nil {
		return nil, err
	}
	for i := range all {
		if all[i].Stream == stream {
			return &all[i], nil
		}
	}
	return nil, nil
}

// SetObjectStoreTiering replaces a stream's whole tiering. A save that
// changes nothing (ages compare by length) writes nothing and returns the
// stored tiering, updatedAt unchanged.
func (c *Client) SetObjectStoreTiering(ctx context.Context, in ObjectStoreTieringInput) (*ObjectStoreTiering, error) {
	if in.Rules == nil {
		in.Rules = []ObjectStoreTierRule{} // rules is [ObjectStoreTierRuleInput!]!
	}
	var out ObjectStoreTiering
	err := c.ConfigGraphQL(ctx,
		`mutation($input: ObjectStoreTieringInput!) { setObjectStoreTiering(input: $input) { `+objectStoreTieringFields+` } }`,
		map[string]any{"input": in}, "setObjectStoreTiering", &out)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// ObjectStoreServerCache is one Pinot server's read cache.
type ObjectStoreServerCache struct {
	InstanceID       string  `json:"instanceId"`
	Enabled          bool    `json:"enabled"`
	RequestedPercent float64 `json:"requestedPercent"`
	CacheBytes       float64 `json:"cacheBytes"`
	MaxCacheBytes    float64 `json:"maxCacheBytes"`
}

// ObjectStoreCache is the read cache size, a percentage of each Pinot
// server's data volume (Percent nil: not set, servers use DefaultPercent),
// with the controller's bounds and each server's cache.
type ObjectStoreCache struct {
	Percent        *float64                 `json:"percent"`
	DefaultPercent float64                  `json:"defaultPercent"`
	MinPercent     float64                  `json:"minPercent"`
	MaxPercent     float64                  `json:"maxPercent"`
	Servers        []ObjectStoreServerCache `json:"servers"`
	Unreachable    []string                 `json:"unreachable"`
}

// Effective is the percentage the servers use.
func (c *ObjectStoreCache) Effective() float64 {
	if c.Percent != nil {
		return *c.Percent
	}
	return c.DefaultPercent
}

const objectStoreCacheFields = `percent defaultPercent minPercent maxPercent ` +
	`servers { instanceId enabled requestedPercent cacheBytes maxCacheBytes } unreachable`

// GetObjectStoreCache reads the cache size from the Pinot controller (through
// config-mgmt-service, which reuses a read for up to 10 s).
func (c *Client) GetObjectStoreCache(ctx context.Context) (*ObjectStoreCache, error) {
	var out *ObjectStoreCache
	if err := c.ConfigGraphQL(ctx, `query { objectStoreCache { `+objectStoreCacheFields+` } }`, nil,
		"objectStoreCache", &out); err != nil {
		return nil, err
	}
	if out == nil {
		return nil, &ConfigGraphQLError{Message: "objectStoreCache returned null: the Pinot controller couldn't be read"}
	}
	return out, nil
}

// SetObjectStoreCachePercent sets the cache size on every Pinot server; nil
// resets it to the default. The controller checks the bounds.
func (c *Client) SetObjectStoreCachePercent(ctx context.Context, percent *float64) (*ObjectStoreCache, error) {
	var out ObjectStoreCache
	err := c.ConfigGraphQL(ctx,
		`mutation($percent: Float) { setObjectStoreCachePercent(percent: $percent) { `+objectStoreCacheFields+` } }`,
		map[string]any{"percent": percent}, "setObjectStoreCachePercent", &out)
	if err != nil {
		return nil, err
	}
	return &out, nil
}
