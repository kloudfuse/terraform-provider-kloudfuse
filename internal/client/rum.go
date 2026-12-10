package client

import (
	"context"
	"fmt"
	"sort"
)

// rum-query-service's GraphQL API (/rum/graph/api): RUM applications and
// custom facets. Its lock refusal is the same as config-mgmt-service's
// (extensions.code MANAGED_BY_TERRAFORM), so IsConfigManagedByTerraform
// recognizes it too; its other errors carry kferr's extensions.errorType
// (IsGraphQLNotFound, IsGraphQLConflict).

// RumGraphQLPath is rum-query-service's GraphQL endpoint.
const RumGraphQLPath = "/rum/graph/api"

// Marker types (user-mgmt-service managed_objects) of the objects
// rum-query-service locks.
const (
	// ManagedTypeRumApplication is keyed by application id.
	ManagedTypeRumApplication = "rum_application"
	// ManagedTypeRumCustomFacet is keyed by the full json path,
	// RumCustomFacetKey(application, path).
	ManagedTypeRumCustomFacet = "rum_custom_facet"
)

// RumGlobalApplication is the application name of custom facets that apply
// to every application.
const RumGlobalApplication = "*"

// RumGraphQL runs a query or mutation on rum-query-service, as
// ConfigGraphQL does on config-mgmt-service.
func (c *Client) RumGraphQL(ctx context.Context, query string, vars map[string]any, field string, out any) error {
	return c.graphQLAt(ctx, RumGraphQLPath, query, vars, field, out)
}

// RumApplication is one RUM application as rum-query-service lists it.
type RumApplication struct {
	ID              string `json:"id"`
	Name            string `json:"name"`
	Type            string `json:"type"`
	CollectClientIP bool   `json:"collectClientIP"`
	// ClientToken is the public token the browser SDK sends ("pub...").
	ClientToken string `json:"clientToken"`
}

const rumApplicationFields = `id name type collectClientIP clientToken`

// ListRumApplications returns the RUM applications (rum-query-service's
// applicationList query, as the UI's application picker reads it), sorted
// by name then id. None configured is an empty list: rum-query-service
// answers [] rather than an error.
func (c *Client) ListRumApplications(ctx context.Context) ([]RumApplication, error) {
	var apps []RumApplication
	if err := c.RumGraphQL(ctx, `query { applicationList { `+rumApplicationFields+` } }`, nil, "applicationList", &apps); err != nil {
		return nil, err
	}
	sort.Slice(apps, func(i, j int) bool {
		if apps[i].Name != apps[j].Name {
			return apps[i].Name < apps[j].Name
		}
		return apps[i].ID < apps[j].ID
	})
	return apps, nil
}

// GetRumApplication reads a RUM application by id. A missing one is
// (nil, nil): applicationDetail answers NOT_FOUND.
func (c *Client) GetRumApplication(ctx context.Context, id string) (*RumApplication, error) {
	var app *RumApplication
	q := `query($applicationId: String!) { applicationDetail(applicationId: $applicationId) { ` + rumApplicationFields + ` } }`
	if err := c.RumGraphQL(ctx, q, map[string]any{"applicationId": id}, "applicationDetail", &app); err != nil {
		if IsGraphQLNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	return app, nil
}

// AddRumApplication creates a RUM application; the server generates its id
// and client token.
func (c *Client) AddRumApplication(ctx context.Context, name, typ string, collectClientIP bool) (*RumApplication, error) {
	var app *RumApplication
	q := `mutation($application: ApplicationInput!) { addApplication(application: $application) { ` + rumApplicationFields + ` } }`
	vars := map[string]any{"application": map[string]any{"name": name, "type": typ, "collectClientIP": collectClientIP}}
	if err := c.RumGraphQL(ctx, q, vars, "addApplication", &app); err != nil {
		return nil, err
	}
	if app == nil || app.ID == "" {
		return nil, fmt.Errorf("addApplication answered no application")
	}
	return app, nil
}

// UpdateRumApplication sets a RUM application's collectClientIP, the only
// field that can change. A missing application is a NOT_FOUND error
// (IsGraphQLNotFound).
func (c *Client) UpdateRumApplication(ctx context.Context, id string, collectClientIP bool) (*RumApplication, error) {
	var app *RumApplication
	q := `mutation($applicationId: String!, $collectClientIP: Boolean) { updateApplication(applicationId: $applicationId, collectClientIP: $collectClientIP) { ` + rumApplicationFields + ` } }`
	if err := c.RumGraphQL(ctx, q, map[string]any{"applicationId": id, "collectClientIP": collectClientIP}, "updateApplication", &app); err != nil {
		return nil, err
	}
	if app == nil {
		return nil, fmt.Errorf("updateApplication answered no application")
	}
	return app, nil
}

// DeleteRumApplication deletes a RUM application. Deleting a missing one
// succeeds.
func (c *Client) DeleteRumApplication(ctx context.Context, id string) error {
	q := `mutation($applicationId: String!) { deleteApplication(applicationId: $applicationId) }`
	return c.RumGraphQL(ctx, q, map[string]any{"applicationId": id}, "deleteApplication", nil)
}

// RumCustomFacet is a RUM custom facet: an attribute of the events' usr.
// or context. object, shown in the RUM explorer under a friendly name.
type RumCustomFacet struct {
	ID int `json:"id"`
	// JSONPath is "<application name>:<path>", the identity
	// (RumCustomFacetKey); the application is "*" for a global facet.
	JSONPath     string `json:"jsonPath"`
	FriendlyName string `json:"friendlyName"`
}

// RumCustomFacetKey is a custom facet's full json path, and its marker key:
// "<application>:<path>".
func RumCustomFacetKey(application, path string) string { return application + ":" + path }

const rumCustomFacetFields = `id jsonPath friendlyName`

// GetRumCustomFacet reads a custom facet by its full json path. A missing
// one is (nil, nil): customFacet answers null.
func (c *Client) GetRumCustomFacet(ctx context.Context, jsonPath string) (*RumCustomFacet, error) {
	var f *RumCustomFacet
	q := `query($jsonPath: String!) { customFacet(jsonPath: $jsonPath) { ` + rumCustomFacetFields + ` } }`
	if err := c.RumGraphQL(ctx, q, map[string]any{"jsonPath": jsonPath}, "customFacet", &f); err != nil {
		if IsGraphQLNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	return f, nil
}

// AddRumCustomFacet creates a custom facet. One with the same json path is
// refused.
func (c *Client) AddRumCustomFacet(ctx context.Context, jsonPath, friendlyName string) (*RumCustomFacet, error) {
	return c.writeRumCustomFacet(ctx, "addCustomFacet", jsonPath, friendlyName)
}

// UpdateRumCustomFacet changes a custom facet's friendly name, the only
// field that can change. A missing facet is a NOT_FOUND error
// (IsGraphQLNotFound).
func (c *Client) UpdateRumCustomFacet(ctx context.Context, jsonPath, friendlyName string) (*RumCustomFacet, error) {
	return c.writeRumCustomFacet(ctx, "updateCustomFacet", jsonPath, friendlyName)
}

func (c *Client) writeRumCustomFacet(ctx context.Context, field, jsonPath, friendlyName string) (*RumCustomFacet, error) {
	var f *RumCustomFacet
	q := `mutation($customFacet: CustomFacetInput!) { ` + field + `(customFacet: $customFacet) { ` + rumCustomFacetFields + ` } }`
	vars := map[string]any{"customFacet": map[string]any{"jsonPath": jsonPath, "friendlyName": friendlyName}}
	if err := c.RumGraphQL(ctx, q, vars, field, &f); err != nil {
		return nil, err
	}
	if f == nil {
		return nil, fmt.Errorf("%s answered no custom facet", field)
	}
	return f, nil
}

// DeleteRumCustomFacet deletes a custom facet. Deleting a missing one
// succeeds.
func (c *Client) DeleteRumCustomFacet(ctx context.Context, jsonPath string) error {
	q := `mutation($jsonPath: String!) { deleteCustomFacet(jsonPath: $jsonPath) }`
	return c.RumGraphQL(ctx, q, map[string]any{"jsonPath": jsonPath}, "deleteCustomFacet", nil)
}
