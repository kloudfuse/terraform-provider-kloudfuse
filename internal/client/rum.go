package client

import (
	"context"
	"errors"
	"sort"
)

// RumApplication is one RUM application as rum-query-service lists it.
type RumApplication struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Type string `json:"type"`
}

// ListRumApplications returns the RUM applications (rum-query-service's
// applicationList query at /rum/graph/api, as the UI's application picker
// reads it), sorted by name then id. None configured is an empty list:
// rum-query-service answers [] rather than an error.
func (c *Client) ListRumApplications(ctx context.Context) ([]RumApplication, error) {
	body := map[string]any{"operationName": nil, "query": "query {\n  applicationList {\n    id\n    name\n    type\n  }\n}", "variables": map[string]any{}}
	var out struct {
		Data struct {
			ApplicationList []RumApplication `json:"applicationList"`
		} `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := c.DoReadPost(ctx, "/rum/graph/api", body, &out); err != nil {
		return nil, err
	}
	if len(out.Errors) > 0 {
		return nil, errors.New(out.Errors[0].Message)
	}
	apps := out.Data.ApplicationList
	sort.Slice(apps, func(i, j int) bool {
		if apps[i].Name != apps[j].Name {
			return apps[i].Name < apps[j].Name
		}
		return apps[i].ID < apps[j].ID
	})
	return apps, nil
}
