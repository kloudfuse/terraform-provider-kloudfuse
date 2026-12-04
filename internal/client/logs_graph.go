package client

import "context"

// logs-query-service's GraphQL API (/query): scheduled searches, scheduled
// views, favorite facets and lookup tables. Its lock refusal is the same as
// config-mgmt-service's (extensions.code MANAGED_BY_TERRAFORM), so
// IsConfigManagedByTerraform recognizes it too.

// LogsGraphQLPath is logs-query-service's GraphQL endpoint.
const LogsGraphQLPath = "/query"

// Marker types (user-mgmt-service managed_objects 000019) of the objects
// logs-query-service locks. The keys are its folder-mapping keys.
const (
	// ManagedTypeScheduledSearch is keyed by name.
	ManagedTypeScheduledSearch = "scheduled_search"
	// ManagedTypeScheduledView is keyed by view name.
	ManagedTypeScheduledView = "scheduled_view"
	// ManagedTypeFavoriteFacet is keyed by FavoriteFacetKey.
	ManagedTypeFavoriteFacet = "favorite_facet"
	// ManagedTypeLookupTable is keyed by table name.
	ManagedTypeLookupTable = "lookup_table"
)

// FavoriteFacetKey is a favorite facet's marker key: "<display name>::<group>".
func FavoriteFacetKey(displayName, group string) string {
	return displayName + "::" + group
}

// LogsGraphQL runs a query or mutation on logs-query-service, as
// ConfigGraphQL does on config-mgmt-service.
func (c *Client) LogsGraphQL(ctx context.Context, query string, vars map[string]any, field string, out any) error {
	return c.graphQLAt(ctx, LogsGraphQLPath, query, vars, field, out)
}
