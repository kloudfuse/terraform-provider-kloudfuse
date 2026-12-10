package client

import (
	"context"
	"fmt"
)

// MetricShapingRule is config-mgmt-service's MetricShapingRule: a rollup of a
// source metric, by or without some labels, that the rulemanager records as
// <destination>:<aggregation>.
type MetricShapingRule struct {
	ID                    string                `json:"id"`
	DestinationMetricName string                `json:"destinationMetricName"`
	SourceMetricName      string                `json:"sourceMetricName"`
	SourceMetricType      string                `json:"sourceMetricType"`
	Aggregations          []string              `json:"aggregations"`
	Labels                []string              `json:"labels"`
	LabelOperation        string                `json:"labelOperation"`
	Filters               []MetricShapingFilter `json:"filters"`
	Interval              string                `json:"interval"`
	KeepOriginal          bool                  `json:"keepOriginal"`
	Enabled               bool                  `json:"enabled"`
	FolderID              string                `json:"folderId"`
}

// MetricShapingFilter is one label matcher of a shaping rule.
type MetricShapingFilter struct {
	Label string `json:"label"`
	Op    string `json:"op"`
	Value string `json:"value"`
}

// MetricShapingRuleInput is what createMetricShapingRule takes
// (MetricShapingRuleInput) and, without the three create-only fields,
// updateMetricShapingRule (UpdateMetricShapingRuleInput).
type MetricShapingRuleInput struct {
	DestinationMetricName string
	SourceMetricName      string
	SourceMetricType      string
	Aggregations          []string
	Labels                []string
	LabelOperation        string
	Filters               []MetricShapingFilter
	FolderID              string
	Interval              string
	KeepOriginal          bool
}

// vars is the input variable. Every optional field is sent: filters as []
// when there are none (on update, null would leave the old ones in place)
// and keepOriginal explicitly (null would leave it unchanged).
func (in MetricShapingRuleInput) vars(create bool) map[string]any {
	filters := in.Filters
	if filters == nil {
		filters = []MetricShapingFilter{}
	}
	aggs, labels := in.Aggregations, in.Labels
	if aggs == nil {
		aggs = []string{}
	}
	if labels == nil {
		labels = []string{}
	}
	v := map[string]any{
		"aggregations":   aggs,
		"labels":         labels,
		"labelOperation": in.LabelOperation,
		"filters":        filters,
		"folderId":       in.FolderID,
		"interval":       in.Interval,
		"keepOriginal":   in.KeepOriginal,
	}
	if create {
		v["destinationMetricName"] = in.DestinationMetricName
		v["sourceMetricName"] = in.SourceMetricName
		v["sourceMetricType"] = in.SourceMetricType
	}
	return v
}

const metricShapingRuleFields = `id destinationMetricName sourceMetricName sourceMetricType aggregations labels labelOperation filters { label op value } interval keepOriginal enabled folderId`

// metricShapingRulePageSize is listMetricShapingRules' maximum limit.
const metricShapingRulePageSize = 200

// GetMetricShapingRule reads a rule by destination metric name: the only
// lookup config-mgmt-service has besides the list. A missing one is (nil, nil).
func (c *Client) GetMetricShapingRule(ctx context.Context, destinationMetricName string) (*MetricShapingRule, error) {
	var r *MetricShapingRule
	q := `query($destinationMetricName: String!) { getMetricShapingRule(destinationMetricName: $destinationMetricName) { ` + metricShapingRuleFields + ` } }`
	if err := c.ConfigGraphQL(ctx, q, map[string]any{"destinationMetricName": destinationMetricName}, "getMetricShapingRule", &r); err != nil {
		return nil, err
	}
	return r, nil
}

// FindMetricShapingRule finds a rule by id, paging through the list (there
// is no lookup by id). A missing one is (nil, nil).
func (c *Client) FindMetricShapingRule(ctx context.Context, id string) (*MetricShapingRule, error) {
	return c.findMetricShapingRule(ctx, func(r *MetricShapingRule) bool { return r.ID == id })
}

// EnabledMetricShapingRuleOnSource returns an enabled rule on the source
// metric, or nil. config-mgmt-service requires every enabled rule on one
// source to agree on keepOriginal.
func (c *Client) EnabledMetricShapingRuleOnSource(ctx context.Context, source string) (*MetricShapingRule, error) {
	return c.findMetricShapingRule(ctx, func(r *MetricShapingRule) bool { return r.Enabled && r.SourceMetricName == source })
}

// findMetricShapingRule pages through the list for the first rule match
// accepts. None is (nil, nil).
func (c *Client) findMetricShapingRule(ctx context.Context, match func(*MetricShapingRule) bool) (*MetricShapingRule, error) {
	q := `query($limit: Int, $offset: Int) { listMetricShapingRules(limit: $limit, offset: $offset) { items { ` + metricShapingRuleFields + ` } total } }`
	for offset := 0; ; offset += metricShapingRulePageSize {
		var page struct {
			Items []MetricShapingRule `json:"items"`
			Total int                 `json:"total"`
		}
		vars := map[string]any{"limit": metricShapingRulePageSize, "offset": offset}
		if err := c.ConfigGraphQL(ctx, q, vars, "listMetricShapingRules", &page); err != nil {
			return nil, err
		}
		for i := range page.Items {
			if match(&page.Items[i]) {
				return &page.Items[i], nil
			}
		}
		if len(page.Items) < metricShapingRulePageSize || offset+len(page.Items) >= page.Total {
			return nil, nil
		}
	}
}

// CreateMetricShapingRule creates a rule (enabled) and returns it.
func (c *Client) CreateMetricShapingRule(ctx context.Context, in MetricShapingRuleInput) (*MetricShapingRule, error) {
	var r *MetricShapingRule
	q := `mutation($input: MetricShapingRuleInput!) { createMetricShapingRule(input: $input) { ` + metricShapingRuleFields + ` } }`
	if err := c.ConfigGraphQL(ctx, q, map[string]any{"input": in.vars(true)}, "createMetricShapingRule", &r); err != nil {
		return nil, err
	}
	if r == nil || r.ID == "" {
		return nil, fmt.Errorf("createMetricShapingRule returned no rule")
	}
	return r, nil
}

// UpdateMetricShapingRule replaces a rule's editable fields (all but the
// destination, source and source type) and returns it.
func (c *Client) UpdateMetricShapingRule(ctx context.Context, id string, in MetricShapingRuleInput) (*MetricShapingRule, error) {
	var r *MetricShapingRule
	q := `mutation($id: ID!, $input: UpdateMetricShapingRuleInput!) { updateMetricShapingRule(id: $id, input: $input) { ` + metricShapingRuleFields + ` } }`
	if err := c.ConfigGraphQL(ctx, q, map[string]any{"id": id, "input": in.vars(false)}, "updateMetricShapingRule", &r); err != nil {
		return nil, err
	}
	return r, nil
}

// SetMetricShapingRuleEnabled resumes (true) or pauses (false) a rule.
func (c *Client) SetMetricShapingRuleEnabled(ctx context.Context, id string, enabled bool) (*MetricShapingRule, error) {
	field := "pauseMetricShapingRule"
	if enabled {
		field = "resumeMetricShapingRule"
	}
	var r *MetricShapingRule
	q := `mutation($id: ID!) { ` + field + `(id: $id) { ` + metricShapingRuleFields + ` } }`
	if err := c.ConfigGraphQL(ctx, q, map[string]any{"id": id}, field, &r); err != nil {
		return nil, err
	}
	return r, nil
}

// DeleteMetricShapingRule deletes a rule. Deleting a missing one succeeds
// (the mutation answers false).
func (c *Client) DeleteMetricShapingRule(ctx context.Context, id string) error {
	q := `mutation($id: ID!) { deleteMetricShapingRule(id: $id) }`
	return c.ConfigGraphQL(ctx, q, map[string]any{"id": id}, "deleteMetricShapingRule", nil)
}
