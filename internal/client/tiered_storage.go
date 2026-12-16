package client

import (
	"context"
	"strings"
)

// Tiered Storage: config-mgmt-service's object store policies (one per
// stream, objectstore.graphqls) and the Pinot servers' object-store read
// cache size (objectstore_cache.graphqls, set on the Pinot controller).

// Marker types (user-mgmt-service managed_objects 000024).
const (
	// ManagedTypeObjectStorePolicy is keyed by ObjectStoreStreamKey.
	ManagedTypeObjectStorePolicy = "objectstore_policy"
	// ManagedTypeObjectStoreCache is the singleton ObjectStoreCacheMarkerName.
	ManagedTypeObjectStoreCache = "objectstore_cache"
	// ObjectStoreCacheMarkerName names the cache singleton's marker.
	ObjectStoreCacheMarkerName = "default"
)

// ObjectStoreStreams are the ObjectStoreStream enum values, in enum order.
var ObjectStoreStreams = []string{"LOGS", "LOGS_VIEWS", "METRICS", "TRACES", "EVENTS", "RUM", "AGENTIC"}

// ObjectStoreModes are the ObjectStoreMode enum values: LOCAL is server disk
// only, BOTH keeps the server copy and the object store copy, OBJECTSTORE
// keeps the object store copy only.
var ObjectStoreModes = []string{"LOCAL", "BOTH", "OBJECTSTORE"}

// ObjectStoreStreamKey is a stream's key as configdb and its marker name it
// (lowercase, e.g. logs_views).
func ObjectStoreStreamKey(stream string) string { return strings.ToLower(stream) }

// ObjectStorePolicy is a stream's policy. A stream without a stored policy
// reads as the defaults with UpdatedAt nil.
type ObjectStorePolicy struct {
	Stream              string  `json:"stream"`
	Enabled             bool    `json:"enabled"`
	TargetMode          *string `json:"targetMode"`
	MinAge              string  `json:"minAge"`
	MaxAge              *string `json:"maxAge"`
	MaxTasks            int64   `json:"maxTasks"`
	Paused              bool    `json:"paused"`
	QueryUseObjectStore bool    `json:"queryUseObjectStore"`
	UpdatedBy           *string `json:"updatedBy"`
	UpdatedAt           *string `json:"updatedAt"`
}

// ObjectStorePolicyInput is setObjectStorePolicy's input: the whole policy.
// ExpectNew makes the write fail with CONFLICT if the stream already has a
// stored policy; ExpectedUpdatedAt makes it fail unless the stored policy's
// updatedAt still matches. At most one of the two is set.
type ObjectStorePolicyInput struct {
	Stream              string  `json:"stream"`
	TargetMode          *string `json:"targetMode"`
	MinAge              string  `json:"minAge"`
	MaxAge              *string `json:"maxAge"`
	MaxTasks            int64   `json:"maxTasks"`
	Paused              bool    `json:"paused"`
	QueryUseObjectStore bool    `json:"queryUseObjectStore"`
	ExpectedUpdatedAt   *string `json:"expectedUpdatedAt,omitempty"`
	ExpectNew           *bool   `json:"expectNew,omitempty"`
}

const objectStorePolicyFields = `stream enabled targetMode minAge maxAge maxTasks paused queryUseObjectStore updatedBy updatedAt`

// GetObjectStorePolicies reads every stream's policy, in enum order.
func (c *Client) GetObjectStorePolicies(ctx context.Context) ([]ObjectStorePolicy, error) {
	var out []ObjectStorePolicy
	if err := c.ConfigGraphQL(ctx, `query { objectStorePolicies { `+objectStorePolicyFields+` } }`, nil,
		"objectStorePolicies", &out); err != nil {
		return nil, err
	}
	return out, nil
}

// GetObjectStorePolicy reads one stream's policy; nil when the install
// doesn't list the stream.
func (c *Client) GetObjectStorePolicy(ctx context.Context, stream string) (*ObjectStorePolicy, error) {
	all, err := c.GetObjectStorePolicies(ctx)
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

// SetObjectStorePolicy saves a stream's whole policy. A save that changes no
// value writes nothing and returns the stored policy, updatedAt unchanged.
func (c *Client) SetObjectStorePolicy(ctx context.Context, in ObjectStorePolicyInput) (*ObjectStorePolicy, error) {
	var out ObjectStorePolicy
	err := c.ConfigGraphQL(ctx,
		`mutation($input: ObjectStorePolicyInput!) { setObjectStorePolicy(input: $input) { `+objectStorePolicyFields+` } }`,
		map[string]any{"input": in}, "setObjectStorePolicy", &out)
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
