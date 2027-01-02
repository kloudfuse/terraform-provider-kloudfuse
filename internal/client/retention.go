package client

import (
	"context"
)

// Retention: config-mgmt-service's retention per stream, retention class and,
// for metrics, rollup resolution (retention_policy.graphqls:
// retentionPolicies and setRetentionPolicies). The chart's
// global.retentionPolicy owns the classes; only the values are set here. The
// Pinot controller's lifecycle manager deletes by them.

// ManagedTypeRetentionPolicy is keyed by ObjectStoreStreamKey. It locks a
// stream's retention rows (user-mgmt-service migration 000027).
const ManagedTypeRetentionPolicy = "retention_policy"

// Error extension codes of setRetentionPolicies, besides CONFLICT (a row's
// expectedUpdatedAt no longer matches; IsGraphQLConflict).
const (
	// RetentionCodeConfirmationNeeded: saved without confirm, Pinot's
	// deletion guards would refuse a rule (below the retention floor, or a
	// large cut of a table).
	RetentionCodeConfirmationNeeded = "CONFIRMATION_NEEDED"
	// RetentionCodePreviewUnavailable: the save without confirm couldn't ask
	// the Pinot controller whether it needs a confirmation.
	RetentionCodePreviewUnavailable = "PREVIEW_UNAVAILABLE"
)

// RetentionUnits are the units config-mgmt-service stores (WEEKS, MONTHS
// and YEARS are 7, 30 and 365 days).
var RetentionUnits = []string{"SECONDS", "MINUTES", "HOURS", "DAYS", "WEEKS", "MONTHS", "YEARS"}

// RetentionPolicy is one stored row: how long a stream's data of one class,
// and for metrics one resolution, is kept. Resolution is "" for the stream's
// data, else "rollup" or a rollup resolution in seconds. A retired row's
// class (or resolution) is gone from the chart: it can't be edited.
type RetentionPolicy struct {
	Stream     string `json:"stream"`
	Class      string `json:"class"`
	Name       string `json:"name"`
	IsDefault  bool   `json:"isDefault"`
	Resolution string `json:"resolution"`
	Value      int64  `json:"value"`
	Unit       string `json:"unit"`
	Retired    bool   `json:"retired"`
	Confirmed  bool   `json:"confirmed"`
	UpdatedAt  string `json:"updatedAt"`
	UpdatedBy  string `json:"updatedBy"`
}

// RetentionPolicyUpdate is a new value for one stored row. A non-nil
// ExpectedUpdatedAt makes the save fail with CONFLICT unless the row still
// has it.
type RetentionPolicyUpdate struct {
	Stream            string  `json:"stream"`
	Class             string  `json:"class"`
	Resolution        string  `json:"resolution"`
	Value             int64   `json:"value"`
	Unit              string  `json:"unit"`
	ExpectedUpdatedAt *string `json:"expectedUpdatedAt,omitempty"`
}

const retentionPolicyFields = `stream class name isDefault resolution value unit retired confirmed updatedAt updatedBy`

// GetRetentionPolicies reads a stream's rows, retired ones included, by
// class order then resolution.
func (c *Client) GetRetentionPolicies(ctx context.Context, stream string) ([]RetentionPolicy, error) {
	var out []RetentionPolicy
	if err := c.ConfigGraphQL(ctx, `query($stream: ObjectStoreStream) { retentionPolicies(stream: $stream) { `+
		retentionPolicyFields+` } }`, map[string]any{"stream": stream}, "retentionPolicies", &out); err != nil {
		return nil, err
	}
	return out, nil
}

// ListRetentionPolicies reads every stream's rows, in stream order.
func (c *Client) ListRetentionPolicies(ctx context.Context) ([]RetentionPolicy, error) {
	var out []RetentionPolicy
	if err := c.ConfigGraphQL(ctx, `query { retentionPolicies { `+retentionPolicyFields+` } }`, nil,
		"retentionPolicies", &out); err != nil {
		return nil, err
	}
	return out, nil
}

// SetRetentionPolicies sets stored rows' values, all or none, and returns the
// rows in input order. confirm saves them as confirmed; without it the save
// may be refused with RetentionCodeConfirmationNeeded or
// RetentionCodePreviewUnavailable. It can take as long as the Pinot
// controller's delete preview (up to 2 minutes), so it gets the long timeout.
func (c *Client) SetRetentionPolicies(ctx context.Context, rules []RetentionPolicyUpdate, confirm bool) ([]RetentionPolicy, error) {
	var out []RetentionPolicy
	ctx = context.WithValue(ctx, longRequestKey{}, true)
	err := c.ConfigGraphQL(ctx, `mutation($rules: [RetentionPolicyUpdateInput!]!, $confirm: Boolean) { `+
		`setRetentionPolicies(rules: $rules, confirm: $confirm) { `+retentionPolicyFields+` } }`,
		map[string]any{"rules": rules, "confirm": confirm}, "setRetentionPolicies", &out)
	if err != nil {
		return nil, err
	}
	return out, nil
}
