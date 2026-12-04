package client

import (
	"context"
	"fmt"
)

// DerivedMetric is config-mgmt-service's derived metric (a recording rule):
// a PromQL expression evaluated on an interval and stored as a new metric.
type DerivedMetric struct {
	OutputMetricName string `json:"outputMetricName"`
	Expression       string `json:"expression"`
	Interval         string `json:"interval"`
	Enabled          bool   `json:"enabled"`
	// FolderID is the folder's uid; "" is the root (General) folder.
	FolderID string `json:"folderId"`
}

// DerivedMetricInput is createDerivedMetric's input. Interval "" leaves it
// to the server's default (1m).
type DerivedMetricInput struct {
	OutputMetricName string
	Expression       string
	Interval         string
	FolderID         string
}

// UpdateDerivedMetricInput is updateDerivedMetric's input: a full
// replacement of the mutable fields.
type UpdateDerivedMetricInput struct {
	Expression string `json:"expression"`
	Interval   string `json:"interval"`
	FolderID   string `json:"folderId"`
}

const derivedMetricFields = `outputMetricName expression interval enabled folderId`

// GetDerivedMetric reads a derived metric by output metric name. A missing
// one is (nil, nil): getDerivedMetric answers null.
func (c *Client) GetDerivedMetric(ctx context.Context, name string) (*DerivedMetric, error) {
	var dm *DerivedMetric
	q := `query($outputMetricName: String!) { getDerivedMetric(outputMetricName: $outputMetricName) { ` + derivedMetricFields + ` } }`
	if err := c.ConfigGraphQL(ctx, q, map[string]any{"outputMetricName": name}, "getDerivedMetric", &dm); err != nil {
		return nil, err
	}
	return dm, nil
}

// CreateDerivedMetric creates a derived metric (enabled) and returns it.
func (c *Client) CreateDerivedMetric(ctx context.Context, in DerivedMetricInput) (*DerivedMetric, error) {
	input := map[string]any{
		"outputMetricName": in.OutputMetricName,
		"expression":       in.Expression,
		"folderId":         in.FolderID,
	}
	if in.Interval != "" {
		input["interval"] = in.Interval
	}
	var dm *DerivedMetric
	q := `mutation($input: DerivedMetricInput!) { createDerivedMetric(input: $input) { ` + derivedMetricFields + ` } }`
	if err := c.ConfigGraphQL(ctx, q, map[string]any{"input": input}, "createDerivedMetric", &dm); err != nil {
		return nil, err
	}
	if dm == nil || dm.OutputMetricName == "" {
		return nil, fmt.Errorf("createDerivedMetric returned no derived metric")
	}
	return dm, nil
}

// UpdateDerivedMetric replaces a derived metric's expression, interval and
// folder, and returns it.
func (c *Client) UpdateDerivedMetric(ctx context.Context, name string, in UpdateDerivedMetricInput) (*DerivedMetric, error) {
	var dm *DerivedMetric
	q := `mutation($outputMetricName: String!, $input: UpdateDerivedMetricInput!) { updateDerivedMetric(outputMetricName: $outputMetricName, input: $input) { ` + derivedMetricFields + ` } }`
	if err := c.ConfigGraphQL(ctx, q, map[string]any{"outputMetricName": name, "input": in}, "updateDerivedMetric", &dm); err != nil {
		return nil, err
	}
	if dm == nil {
		return nil, fmt.Errorf("updateDerivedMetric returned no derived metric")
	}
	return dm, nil
}

// SetDerivedMetricEnabled resumes (true) or pauses (false) a derived metric.
// Both are idempotent.
func (c *Client) SetDerivedMetricEnabled(ctx context.Context, name string, enabled bool) (*DerivedMetric, error) {
	field := "pauseDerivedMetric"
	if enabled {
		field = "resumeDerivedMetric"
	}
	var dm *DerivedMetric
	q := `mutation($outputMetricName: String!) { ` + field + `(outputMetricName: $outputMetricName) { ` + derivedMetricFields + ` } }`
	if err := c.ConfigGraphQL(ctx, q, map[string]any{"outputMetricName": name}, field, &dm); err != nil {
		return nil, err
	}
	if dm == nil {
		return nil, fmt.Errorf("%s returned no derived metric", field)
	}
	return dm, nil
}

// DeleteDerivedMetric deletes a derived metric. Deleting a missing one
// succeeds (the server answers false).
func (c *Client) DeleteDerivedMetric(ctx context.Context, name string) error {
	q := `mutation($outputMetricName: String!) { deleteDerivedMetric(outputMetricName: $outputMetricName) }`
	return c.ConfigGraphQL(ctx, q, map[string]any{"outputMetricName": name}, "deleteDerivedMetric", nil)
}
