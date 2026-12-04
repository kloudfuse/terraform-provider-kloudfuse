package client

import (
	"context"
	"encoding/json"
)

// The remap config: config-mgmt-service's single global, ordered list of
// rules the ingester uses to normalize raw agent payloads (which payload
// paths become the message, source, timestamp and labels). There is no
// draft; updateRemapConfig validates and replaces the live document.

// RemapCondition is a matcher/op/value predicate; a rule's conditions are
// ANDed.
type RemapCondition struct {
	Matcher string `json:"matcher"`
	Op      string `json:"op"`
	Value   string `json:"value"`
}

// RemapRule is a rule as remapConfig returns it. Args is the free-form
// args object, kept as raw JSON.
type RemapRule struct {
	ID         string           `json:"id"`
	Enabled    bool             `json:"enabled"`
	Args       json.RawMessage  `json:"args"`
	Conditions []RemapCondition `json:"conditions"`
}

// RemapRuleInput is a RemapRuleInput. The id is left out, so the server
// assigns one.
type RemapRuleInput struct {
	Enabled    bool             `json:"enabled"`
	Args       json.RawMessage  `json:"args"`
	Conditions []RemapCondition `json:"conditions"`
}

// RemapConfig is the singleton. Rules is empty both when the config has
// never been written (config is null) and when it has no rules.
type RemapConfig struct {
	Config *struct {
		Rules []RemapRule `json:"rules"`
	} `json:"config"`
	UpdatedAt *string `json:"updatedAt"`
	UpdatedBy *string `json:"updatedBy"`
}

// Rules is the config's rules (none when it has never been written).
func (c *RemapConfig) Rules() []RemapRule {
	if c == nil || c.Config == nil {
		return nil
	}
	return c.Config.Rules
}

const remapConfigFields = `config { rules { id enabled args conditions { matcher op value } } } updatedAt updatedBy`

// GetRemapConfig reads the remap config.
func (c *Client) GetRemapConfig(ctx context.Context) (*RemapConfig, error) {
	var out RemapConfig
	if err := c.ConfigGraphQL(ctx, `query { remapConfig { `+remapConfigFields+` } }`, nil, "remapConfig", &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// UpdateRemapConfig replaces the remap config's rules (none clears it).
func (c *Client) UpdateRemapConfig(ctx context.Context, rules []RemapRuleInput) (*RemapConfig, error) {
	if rules == nil {
		rules = []RemapRuleInput{}
	}
	for i := range rules {
		if rules[i].Conditions == nil {
			rules[i].Conditions = []RemapCondition{}
		}
		if len(rules[i].Args) == 0 {
			rules[i].Args = json.RawMessage(`{}`)
		}
	}
	var out RemapConfig
	err := c.ConfigGraphQL(ctx,
		`mutation($config: RemapDocumentInput!) { updateRemapConfig(config: $config) { `+remapConfigFields+` } }`,
		map[string]any{"config": map[string]any{"rules": rules}}, "updateRemapConfig", &out)
	if err != nil {
		return nil, err
	}
	return &out, nil
}
