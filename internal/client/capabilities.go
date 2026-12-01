package client

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"sync"
)

// Capabilities describe what a Kloudfuse install supports, from the
// `capabilities` GraphQL query on config-mgmt-service (/config/graph/api).

// SupportedCapabilitiesAPIVersion is the highest capabilities apiVersion this
// provider understands. A server reporting a higher one changed the
// contract incompatibly, so the provider refuses to guess.
const SupportedCapabilitiesAPIVersion = 1

const capabilitiesPath = "/config/graph/api"

const capabilitiesQuery = `{ capabilities { kfuseVersion apiVersion features resources { type kind schemaVersion available reason } } }`

// Capabilities is the install's capability report.
type Capabilities struct {
	KfuseVersion string               `json:"kfuseVersion"`
	APIVersion   int                  `json:"apiVersion"`
	Features     []string             `json:"features"`
	Resources    []ResourceCapability `json:"resources"`
}

// ResourceCapability is one Terraform type's availability.
type ResourceCapability struct {
	Type          string  `json:"type"`
	Kind          string  `json:"kind"`
	SchemaVersion int     `json:"schemaVersion"`
	Available     bool    `json:"available"`
	Reason        *string `json:"reason"`
}

// Lookup returns the entry for a Terraform type and kind ("resource" or
// "data_source"), or nil.
func (c *Capabilities) Lookup(typ, kind string) *ResourceCapability {
	for i := range c.Resources {
		if c.Resources[i].Type == typ && c.Resources[i].Kind == kind {
			return &c.Resources[i]
		}
	}
	return nil
}

// ErrCapabilitiesUnsupported means the install has no capabilities query:
// a release older than the Terraform provider support.
type ErrCapabilitiesUnsupported struct{ Detail string }

func (e *ErrCapabilitiesUnsupported) Error() string {
	return "this Kloudfuse install doesn't report its capabilities: " + e.Detail
}

type capsCache struct {
	mu   sync.Mutex
	caps *Capabilities
}

// GetCapabilities fetches the capability report, once per client: the
// result is cached for the life of the provider (one Terraform run).
func (c *Client) GetCapabilities(ctx context.Context) (*Capabilities, error) {
	c.caps.mu.Lock()
	defer c.caps.mu.Unlock()
	if c.caps.caps != nil {
		return c.caps.caps, nil
	}

	var out struct {
		Data *struct {
			Capabilities *Capabilities `json:"capabilities"`
		} `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	body := map[string]string{"query": capabilitiesQuery}
	// A read, though sent as POST (GraphQL): retried like a GET.
	if err := c.DoReadPost(ctx, capabilitiesPath, body, &out); err != nil {
		if IsNotFound(err) {
			return nil, &ErrCapabilitiesUnsupported{Detail: "config-mgmt-service has no GraphQL endpoint at " + capabilitiesPath}
		}
		// gqlgen answers a query for an unknown field with 422 and the
		// GraphQL error in the body.
		if strings.Contains(err.Error(), "Cannot query field") && strings.Contains(err.Error(), "capabilities") {
			return nil, &ErrCapabilitiesUnsupported{Detail: "the capabilities query doesn't exist on this release"}
		}
		return nil, fmt.Errorf("querying capabilities: %w", err)
	}
	if len(out.Errors) > 0 {
		msgs := make([]string, 0, len(out.Errors))
		for _, e := range out.Errors {
			msgs = append(msgs, e.Message)
		}
		msg := strings.Join(msgs, "; ")
		if strings.Contains(msg, "Cannot query field") && strings.Contains(msg, "capabilities") {
			return nil, &ErrCapabilitiesUnsupported{Detail: msg}
		}
		return nil, fmt.Errorf("querying capabilities: %s", msg)
	}
	if out.Data == nil || out.Data.Capabilities == nil {
		return nil, &ErrCapabilitiesUnsupported{Detail: "empty capabilities response"}
	}
	c.caps.caps = out.Data.Capabilities
	return c.caps.caps, nil
}

// HasManagedObjectsLock reports whether user-mgmt-service has the
// managed-objects endpoint (the "Managed by Terraform" edit lock). It's
// checked directly with UMS rather than trusted from the capabilities
// report, since UMS is what enforces it.
func (c *Client) HasManagedObjectsLock(ctx context.Context) (bool, error) {
	var out struct {
		ManagedObjects []any `json:"managed_objects"`
	}
	if err := c.Get(ctx, "/rbac/managed-objects", nil, &out); err != nil {
		if IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// DetachManagedObject removes the "Managed by Terraform" marker of an
// object (DELETE /rbac/managed-objects/{type}/{name}). Used where destroying
// a resource leaves the object in place, e.g. a folder's permissions. A
// marker that doesn't exist is not an error.
func (c *Client) DetachManagedObject(ctx context.Context, entityType, name string) error {
	err := c.Delete(ctx, "/rbac/managed-objects/"+url.PathEscape(entityType)+"/"+url.PathEscape(name))
	if err != nil && IsNotFound(err) {
		return nil
	}
	return err
}
