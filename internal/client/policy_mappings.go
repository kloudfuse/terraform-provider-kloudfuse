package client

import (
	"context"
	"fmt"
	"net/url"
)

// Policy mappings assign a policy to a user, team or service account.
// See user-mgmt-service api/policy_mapping.yaml.

// Entity types for policy mappings.
const (
	EntityTypeUser           = "user"
	EntityTypeTeam           = "group"
	EntityTypeServiceAccount = "service_account"
)

var entityCollection = map[string]string{
	EntityTypeUser:           "/rbac/users",
	EntityTypeTeam:           teamsPath,
	EntityTypeServiceAccount: "/rbac/service-accounts",
}

// GetEntityPolicyNames returns the names of the policies directly assigned to
// an entity (not inherited through teams).
func (c *Client) GetEntityPolicyNames(ctx context.Context, entityType, entityName string) ([]string, error) {
	var out struct {
		Policies []Policy `json:"policies"`
	}
	path := entityCollection[entityType] + "/" + url.PathEscape(entityName) + "/policies"
	if err := c.Get(ctx, path, nil, &out); err != nil {
		return nil, err
	}
	names := make([]string, 0, len(out.Policies))
	for _, p := range out.Policies {
		names = append(names, p.Name)
	}
	return names, nil
}

// AssignPolicy maps a policy to an entity. Assigning an existing mapping
// succeeds. A missing policy is a 404.
func (c *Client) AssignPolicy(ctx context.Context, policyName, entityType, entityName string) error {
	if err := checkMappingPathNames(policyName, entityName); err != nil {
		return err
	}
	body := struct {
		EntityType string `json:"entity_type"`
		EntityName string `json:"entity_name"`
	}{entityType, entityName}
	return c.Post(ctx, policyPath(policyName)+"/mappings", body, nil)
}

// UnassignPolicy removes a policy mapping.
func (c *Client) UnassignPolicy(ctx context.Context, policyName, entityType, entityName string) error {
	if err := checkMappingPathNames(policyName, entityName); err != nil {
		return err
	}
	return c.Delete(ctx, policyPath(policyName)+"/mappings/"+url.PathEscape(entityType)+"/"+url.PathEscape(entityName))
}

// checkMappingPathNames refuses "." and ".." as the policy or entity name of
// a mapping request. Both go into the path, where url.PathEscape leaves them
// as they are and a proxy or router can normalize them away, sending the
// request to another route (DELETE /rbac/policies/../mappings/group/x).
// Schema validation stops them in config; this also covers names read back
// from the server, such as a policy assigned in the UI.
func checkMappingPathNames(policyName, entityName string) error {
	for _, n := range []string{policyName, entityName} {
		if n == "." || n == ".." {
			return fmt.Errorf("can't send %q as a path segment in a policy mapping request (policy %q, entity %q); "+
				"change this assignment in the Kloudfuse UI instead", n, policyName, entityName)
		}
	}
	return nil
}
