package client

import (
	"context"
	"fmt"
)

// Rate control (config-mgmt-service): per stream, a policy (an ingestion
// cap, a burst, a default class and named custom classes, each with a rate)
// and the class label rules that route traffic into the custom classes, in
// order. The two are separate objects server-side, written by separate
// mutations; firebird's rate-control editor saves them together, and so does
// the provider.

// RateControlStreamTypes are config-mgmt-service's StreamType values.
var RateControlStreamTypes = []string{"METRICS", "EVENTS", "LOGS", "TRACES", "RUM", "AGENT"}

// RateControlDefaultClass is the only name config-mgmt-service accepts for
// a policy's default class (and a name custom classes can't use).
const RateControlDefaultClass = "default"

// RateControlActionDrop is the only RateControlAction.
const RateControlActionDrop = "DROP"

// RateControlPolicy is a stream's policy, as listRateControlPolicy returns
// it (and RateControlPolicyInput takes it).
type RateControlPolicy struct {
	StreamType    string              `json:"streamType"`
	IngestionRate int64               `json:"ingestionRate"`
	Burst         int64               `json:"burst"`
	DefaultClass  *RateControlClass   `json:"defaultClass"`
	CustomClasses []*RateControlClass `json:"customClasses"`
}

// RateControlClass is a policy's class. Rate is absolute, in the stream's
// units per second.
type RateControlClass struct {
	Name   string `json:"name"`
	Rate   int64  `json:"rate"`
	Action string `json:"action"`
}

// RateControlLabelRule routes traffic whose labels match every selector
// (values are regexes) into ClassName. A stream's rules are evaluated in
// order.
type RateControlLabelRule struct {
	ClassName string                `json:"className"`
	Labels    []RateControlLabelSel `json:"labels"`
}

// RateControlLabelSel is a LabelSelector: a label key and a value regex.
type RateControlLabelSel struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

const rateControlPolicyFields = `streamType ingestionRate burst defaultClass { name rate action } customClasses { name rate action }`

// GetRateControlPolicy reads a stream's policy; (nil, nil) when it has none.
func (c *Client) GetRateControlPolicy(ctx context.Context, streamType string) (*RateControlPolicy, error) {
	var out []*RateControlPolicy
	q := `query($streamType: StreamType) { listRateControlPolicy(streamType: $streamType) { ` + rateControlPolicyFields + ` } }`
	if err := c.ConfigGraphQL(ctx, q, map[string]any{"streamType": streamType}, "listRateControlPolicy", &out); err != nil {
		return nil, err
	}
	for _, p := range out {
		if p != nil && p.StreamType == streamType {
			return p, nil
		}
	}
	return nil, nil
}

// GetRateControlLabelRules reads a stream's class label rules, in evaluation
// order; none (or no rules object) is an empty list.
func (c *Client) GetRateControlLabelRules(ctx context.Context, streamType string) ([]RateControlLabelRule, error) {
	var out []struct {
		StreamType string                 `json:"streamType"`
		LabelRules []RateControlLabelRule `json:"labelRules"`
	}
	q := `query($streamType: StreamType) { listRateControlClassLabelRules(streamType: $streamType) { streamType labelRules { className labels { key value } } } }`
	if err := c.ConfigGraphQL(ctx, q, map[string]any{"streamType": streamType}, "listRateControlClassLabelRules", &out); err != nil {
		return nil, err
	}
	for _, r := range out {
		if r.StreamType == streamType {
			return r.LabelRules, nil
		}
	}
	return nil, nil
}

// PutRateControlPolicy creates or replaces a stream's policy.
func (c *Client) PutRateControlPolicy(ctx context.Context, p RateControlPolicy) error {
	if p.CustomClasses == nil {
		p.CustomClasses = []*RateControlClass{}
	}
	q := `mutation($p: RateControlPolicyInput!) { addOrUpdateRateControlPolicy(rateControlPolicy: $p) { streamType } }`
	var out struct {
		StreamType string `json:"streamType"`
	}
	if err := c.ConfigGraphQL(ctx, q, map[string]any{"p": p}, "addOrUpdateRateControlPolicy", &out); err != nil {
		return err
	}
	if out.StreamType != p.StreamType {
		return fmt.Errorf("addOrUpdateRateControlPolicy returned stream %q, want %q", out.StreamType, p.StreamType)
	}
	return nil
}

// PutRateControlLabelRules replaces a stream's class label rules (an empty
// list stores no rules, as the rate-control editor saves a policy without
// any).
func (c *Client) PutRateControlLabelRules(ctx context.Context, streamType string, rules []RateControlLabelRule) error {
	if rules == nil {
		rules = []RateControlLabelRule{}
	}
	q := `mutation($r: RateControlClassLabelRulesInput!) { addOrUpdateRateControlClassLabelRules(rateControlClassLabelRules: $r) { streamType } }`
	vars := map[string]any{"r": map[string]any{"streamType": streamType, "labelRules": rules}}
	return c.ConfigGraphQL(ctx, q, vars, "addOrUpdateRateControlClassLabelRules", nil)
}

// DeleteRateControlPolicy deletes a stream's policy. Idempotent.
func (c *Client) DeleteRateControlPolicy(ctx context.Context, streamType string) error {
	q := `mutation($streamType: StreamType!) { deleteRateControlPolicy(streamType: $streamType) }`
	return c.ConfigGraphQL(ctx, q, map[string]any{"streamType": streamType}, "deleteRateControlPolicy", nil)
}

// DeleteRateControlLabelRules deletes a stream's class label rules. Idempotent.
func (c *Client) DeleteRateControlLabelRules(ctx context.Context, streamType string) error {
	q := `mutation($streamType: StreamType!) { deleteRateControlClassLabelRules(streamType: $streamType) }`
	return c.ConfigGraphQL(ctx, q, map[string]any{"streamType": streamType}, "deleteRateControlClassLabelRules", nil)
}
