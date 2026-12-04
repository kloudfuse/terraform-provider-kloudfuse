package client

import (
	"context"
	"strings"
)

// agent-query-service's GraphQL API (/v1/agent/query): the LLM model price
// table that LLM Observability costs spans with. Kloudfuse ships built-in
// prices; a user price (one per model name) adds a model or replaces a
// built-in one. Its lock refusal is config-mgmt-service's (extensions.code
// MANAGED_BY_TERRAFORM, IsConfigManagedByTerraform).

// AgentGraphQLPath is agent-query-service's GraphQL endpoint.
const AgentGraphQLPath = "/v1/agent/query"

// ManagedTypeLlmModelPrice is keyed by model name.
const ManagedTypeLlmModelPrice = "llm_model_price"

// Model price sources.
const (
	LlmPriceSourceUser    = "user"
	LlmPriceSourceBuiltin = "builtin"
)

// AgentGraphQL runs a query or mutation on agent-query-service, as
// ConfigGraphQL does on config-mgmt-service.
func (c *Client) AgentGraphQL(ctx context.Context, query string, vars map[string]any, field string, out any) error {
	return c.graphQLAt(ctx, AgentGraphQLPath, query, vars, field, out)
}

// LlmModelPrice is a row of the effective price table. Rates are decimal
// strings of whole micro-cents per token.
type LlmModelPrice struct {
	ModelName          string `json:"modelName"`
	MatchPattern       string `json:"matchPattern"`
	Source             string `json:"source"`
	InputPerToken      string `json:"inputPerToken"`
	OutputPerToken     string `json:"outputPerToken"`
	CacheReadPerToken  string `json:"cacheReadPerToken"`
	CacheWritePerToken string `json:"cacheWritePerToken"`
	OverridesBuiltin   bool   `json:"overridesBuiltin"`
}

// LlmModelPriceInput is a GenaiModelPriceInput. A nil MatchPattern lets
// agent-query-service default it to the quoted model name.
type LlmModelPriceInput struct {
	ModelName          string  `json:"modelName"`
	MatchPattern       *string `json:"matchPattern,omitempty"`
	InputPerToken      string  `json:"inputPerToken"`
	OutputPerToken     string  `json:"outputPerToken"`
	CacheReadPerToken  string  `json:"cacheReadPerToken"`
	CacheWritePerToken string  `json:"cacheWritePerToken"`
}

const llmModelPriceFields = `modelName matchPattern source inputPerToken outputPerToken cacheReadPerToken cacheWritePerToken overridesBuiltin`

// GetLlmModelPrice reads the price in effect for a model: the user price,
// else the built-in one. (nil, nil) when the model has neither.
func (c *Client) GetLlmModelPrice(ctx context.Context, modelName string) (*LlmModelPrice, error) {
	var out *LlmModelPrice
	q := `query($modelName: String!) { genaiModelPrice(modelName: $modelName) { ` + llmModelPriceFields + ` } }`
	if err := c.AgentGraphQL(ctx, q, map[string]any{"modelName": modelName}, "genaiModelPrice", &out); err != nil {
		return nil, err
	}
	return out, nil
}

// UpsertLlmModelPrice saves the model's user price and returns its row of the
// table the write returns (nil if the table, unexpectedly, lacks it).
func (c *Client) UpsertLlmModelPrice(ctx context.Context, in LlmModelPriceInput) (*LlmModelPrice, error) {
	var table struct {
		Rows []LlmModelPrice `json:"rows"`
	}
	q := `mutation($input: GenaiModelPriceInput!) { upsertGenaiModelPrice(input: $input) { rows { ` + llmModelPriceFields + ` } } }`
	if err := c.AgentGraphQL(ctx, q, map[string]any{"input": in}, "upsertGenaiModelPrice", &table); err != nil {
		return nil, err
	}
	for i := range table.Rows {
		if table.Rows[i].ModelName == in.ModelName {
			return &table.Rows[i], nil
		}
	}
	return nil, nil
}

// DeleteLlmModelPrice removes the model's user price (a built-in price for
// the model applies again). No user price is success.
func (c *Client) DeleteLlmModelPrice(ctx context.Context, modelName string) error {
	q := `mutation($modelName: String!) { deleteGenaiModelPrice(modelName: $modelName) { version } }`
	if err := c.AgentGraphQL(ctx, q, map[string]any{"modelName": modelName}, "deleteGenaiModelPrice", nil); err != nil {
		if strings.Contains(err.Error(), "has no price of yours to delete") {
			return nil
		}
		return err
	}
	return nil
}
