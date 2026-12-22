package client

import (
	"context"
	"net/url"
)

// RBAC policy API of user-mgmt-service, reached at /rbac/policies.
// See user-mgmt-service api/rbacpolicy.yaml and pkg/types/policy.go.

const policiesPath = "/rbac/policies"

// PolicyStreamKey is the filter key that lists the streams a policy applies
// to. Every policy must have exactly one; only "custom" policies may have
// other (data) filters.
const PolicyStreamKey = "kf_stream"

// Policy scope types.
const (
	PolicyTypeCustom = "custom"
	PolicyTypeAll    = "all"
	PolicyTypeNone   = "none"
)

// Policy is an RBAC policy.
type Policy struct {
	Name  string       `json:"name"`
	Scope *PolicyScope `json:"scope,omitempty"`
}

// PolicyScope is the policy's type and filters.
type PolicyScope struct {
	Type    string         `json:"type,omitempty"`
	Filters []PolicyFilter `json:"filters,omitempty"`
}

// PolicyFilter is one label filter.
type PolicyFilter struct {
	Key   string `json:"key"`
	Op    string `json:"op"`
	Value string `json:"value"`
}

func policyPath(name string) string {
	return policiesPath + "/" + url.PathEscape(name)
}

// GetPolicy returns the named policy. A missing policy is an APIError with
// IsNotFound.
func (c *Client) GetPolicy(ctx context.Context, name string) (*Policy, error) {
	var p Policy
	if err := c.Get(ctx, policyPath(name), nil, &p); err != nil {
		return nil, err
	}
	return &p, nil
}

// ListPolicies returns every RBAC policy.
func (c *Client) ListPolicies(ctx context.Context) ([]Policy, error) {
	var out struct {
		Policies []Policy `json:"policies"`
	}
	if err := c.Get(ctx, policiesPath, nil, &out); err != nil {
		return nil, err
	}
	return out.Policies, nil
}

// CreatePolicy creates p. An existing name is an APIError with IsConflict.
func (c *Client) CreatePolicy(ctx context.Context, p Policy) (*Policy, error) {
	var out Policy
	if err := c.Post(ctx, policiesPath, p, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// UpdatePolicy replaces the scope of the named policy. Policies can't be
// renamed.
func (c *Client) UpdatePolicy(ctx context.Context, p Policy) (*Policy, error) {
	var out Policy
	if err := c.Put(ctx, policyPath(p.Name), p, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// DeletePolicy deletes the named policy. Its mappings are removed with it.
func (c *Client) DeletePolicy(ctx context.Context, name string) error {
	return c.Delete(ctx, policyPath(name))
}
