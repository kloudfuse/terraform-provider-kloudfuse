package client

import (
	"context"
	"encoding/json"
	"fmt"
)

// config-mgmt-service's log parser pipelines and admin parser settings. Every
// pipeline write is live and checked against the live set of pipelines; there
// is no draft and no batch write. A pipeline's rule arguments are typed: on
// read a union (RuleArguments, by __typename), on write a one-of input keyed by
// the rule type (grok, dissect, ...). Both are kept here as JSON objects, in
// the API's field names; the provider maps them to its attributes.

// ParserCondition is a matcher/op/value predicate; a pipeline's or a setting's
// conditions are ANDed.
type ParserCondition struct {
	Matcher string `json:"matcher"`
	Op      string `json:"op"`
	Value   string `json:"value"`
}

// ParserPipelineRule is a rule as parserPipelines returns it. Type is nil for
// a rule the typed form can't show (its pipeline isn't editable). Arguments
// holds the union's fields and __typename.
type ParserPipelineRule struct {
	Type        *string        `json:"type"`
	Enabled     bool           `json:"enabled"`
	Description string         `json:"description"`
	Arguments   map[string]any `json:"arguments"`
}

// ParserPipeline is a pipeline as parserPipelines returns it.
type ParserPipeline struct {
	ID          string               `json:"id"`
	Name        string               `json:"name"`
	Description string               `json:"description"`
	Conditions  []ParserCondition    `json:"conditions"`
	Rules       []ParserPipelineRule `json:"rules"`
	Enabled     bool                 `json:"enabled"`
	Editable    bool                 `json:"editable"`
	Version     int                  `json:"version"`
}

// ParserPipelineRuleInput is a ParserPipelineRuleInput. Arguments is the
// one-of input: one key (grok, dissect, ...) whose value is that type's
// arguments.
type ParserPipelineRuleInput struct {
	Arguments   map[string]any `json:"arguments"`
	Enabled     bool           `json:"enabled"`
	Description string         `json:"description"`
}

// ParserPipelineInput is a ParserPipelineInput. Examples are left out, so a
// save keeps the stored ones.
type ParserPipelineInput struct {
	Name        string                    `json:"name"`
	Description string                    `json:"description"`
	Conditions  []ParserCondition         `json:"conditions"`
	Rules       []ParserPipelineRuleInput `json:"rules"`
}

// ParserSetting is an admin setting row as parserSettings returns it.
// Arguments holds the union's fields and __typename: TruncateArguments,
// LimitFacetsArguments, AutoExtractArguments, LogLevelSettingArguments,
// TimestampSettingArguments, SourceSettingArguments, or RawArguments for a
// stored row the typed form can't show.
type ParserSetting struct {
	Conditions []ParserCondition `json:"conditions"`
	Arguments  map[string]any    `json:"arguments"`
}

// ParserSettingInput is a ParserSettingInput: Arguments has one key,
// truncate, limitFacets, autoExtract, logLevel, timestamp or source.
type ParserSettingInput struct {
	Conditions []ParserCondition `json:"conditions"`
	Arguments  map[string]any    `json:"arguments"`
}

const (
	// ManagedTypeLogPipelines is the singleton covering the whole ordered list
	// of pipelines, named LogPipelinesMarkerName.
	ManagedTypeLogPipelines = "log_pipelines"
	// ManagedTypeLogParserSettings is the admin settings' singleton, named
	// LogParserSettingsMarkerName.
	ManagedTypeLogParserSettings = "log_parser_settings"
	// LogPipelinesMarkerName names the pipelines' marker.
	LogPipelinesMarkerName = "default"
	// LogParserSettingsMarkerName names the settings' marker.
	LogParserSettingsMarkerName = "default"
)

// The fields of every rule argument type, selected on the union. No two types
// share a field name with a different type, so one selection covers all.
const ruleArgumentFields = `__typename
  ... on GrokArguments { patterns facet patternDefinitions { name pattern } }
  ... on DissectArguments { tokenizer facet seekTo patternDefinitions { name pattern } }
  ... on LogfmtArguments { facet maxFacets }
  ... on AutoExtractArguments { enabled json logfmt kv typeDetection jsonDepth maxFacets maxLogLineLength separators valueTerminators expandMessage messageKeys }
  ... on TransformArguments { op target value from regex case ifAbsent match to keepSource except }
  ... on AddTagArguments { tag }
  ... on DropLogLineArguments { drop }
  ... on SetSourceArguments { chain { kind value } }
  ... on SetLogLevelArguments { chain { kind value } }
  ... on SetTimestampArguments { chain { kind value } }`

const parserPipelineFields = `id name description conditions { matcher op value } enabled editable version
  rules { type enabled description arguments { ` + ruleArgumentFields + ` } }`

// parserPipelinesPage is the API's largest page.
const parserPipelinesPage = 200

// ListParserPipelines reads every pipeline, in run order.
func (c *Client) ListParserPipelines(ctx context.Context) ([]ParserPipeline, error) {
	var all []ParserPipeline
	var cursor *string
	for {
		var page struct {
			Items      []ParserPipeline `json:"items"`
			NextCursor *string          `json:"nextCursor"`
		}
		err := c.ConfigGraphQL(ctx, `query($limit: Int, $cursor: String) { parserPipelines(limit: $limit, cursor: $cursor) {
  items { `+parserPipelineFields+` } nextCursor } }`,
			map[string]any{"limit": parserPipelinesPage, "cursor": cursor}, "parserPipelines", &page)
		if err != nil {
			return nil, err
		}
		all = append(all, page.Items...)
		if page.NextCursor == nil || *page.NextCursor == "" {
			return all, nil
		}
		// A page that adds nothing, or a cursor that doesn't move, would page forever: stop with an error
		// rather than return part of the list, which an apply would read as pipelines gone.
		if len(page.Items) == 0 || (cursor != nil && *page.NextCursor == *cursor) {
			return nil, fmt.Errorf("the pipelines API's paging didn't advance (cursor %q after %d pipelines)", *page.NextCursor, len(all))
		}
		cursor = page.NextCursor
	}
}

// CreateParserPipeline creates a pipeline at the bottom of the list. The API
// creates it disabled.
func (c *Client) CreateParserPipeline(ctx context.Context, in ParserPipelineInput) (*ParserPipeline, error) {
	var out ParserPipeline
	err := c.ConfigGraphQL(ctx, `mutation($pipeline: ParserPipelineInput!) { createParserPipeline(pipeline: $pipeline) { `+parserPipelineFields+` } }`,
		map[string]any{"pipeline": in.withEmptyLists()}, "createParserPipeline", &out)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// UpdateParserPipeline replaces a pipeline's content. expectedVersion is the
// version the caller read; a newer one is refused (PIPELINE_CONFLICT).
func (c *Client) UpdateParserPipeline(ctx context.Context, id string, in ParserPipelineInput, expectedVersion int) (*ParserPipeline, error) {
	var out ParserPipeline
	err := c.ConfigGraphQL(ctx, `mutation($id: ID!, $pipeline: ParserPipelineInput!, $expectedVersion: Int!) {
  updateParserPipeline(id: $id, pipeline: $pipeline, expectedVersion: $expectedVersion) { `+parserPipelineFields+` } }`,
		map[string]any{"id": id, "pipeline": in.withEmptyLists(), "expectedVersion": expectedVersion}, "updateParserPipeline", &out)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// MoveParserPipeline puts a pipeline right after another, and returns the whole
// list in its new order. after "" is the top: the API's own spelling (an
// after of "" is the top, a before of "" the bottom).
func (c *Client) MoveParserPipeline(ctx context.Context, id, after string) ([]ParserPipeline, error) {
	var out []ParserPipeline
	err := c.ConfigGraphQL(ctx, `mutation($id: ID!, $after: ID) { moveParserPipeline(id: $id, after: $after) { `+parserPipelineFields+` } }`,
		map[string]any{"id": id, "after": after}, "moveParserPipeline", &out)
	if err != nil {
		return nil, err
	}
	return out, nil
}

// SetParserPipelineEnabled enables or disables a pipeline, and returns its version.
func (c *Client) SetParserPipelineEnabled(ctx context.Context, id string, enabled bool) (int, error) {
	var out struct {
		Version int `json:"version"`
	}
	err := c.ConfigGraphQL(ctx, `mutation($id: ID!, $enabled: Boolean!) { setParserPipelineEnabled(id: $id, enabled: $enabled) { version } }`,
		map[string]any{"id": id, "enabled": enabled}, "setParserPipelineEnabled", &out)
	return out.Version, err
}

// DeleteParserPipeline deletes a pipeline and its versions.
func (c *Client) DeleteParserPipeline(ctx context.Context, id string, expectedVersion int) error {
	return c.ConfigGraphQL(ctx, `mutation($id: ID!, $expectedVersion: Int!) { deleteParserPipeline(id: $id, expectedVersion: $expectedVersion) }`,
		map[string]any{"id": id, "expectedVersion": expectedVersion}, "deleteParserPipeline", nil)
}

const parserSettingFields = `conditions { matcher op value }
  arguments { __typename
    ... on TruncateArguments { maxBytes }
    ... on LimitFacetsArguments { max scope }
    ... on AutoExtractArguments { enabled json logfmt kv typeDetection jsonDepth maxFacets maxLogLineLength separators valueTerminators expandMessage messageKeys }
    ... on LogLevelSettingArguments { levelSources { kind name } words { token level } defaultLevel lookaheadBytes }
    ... on TimestampSettingArguments { timestampSources formats maxPastMs maxFutureMs maxCachedFormats maxDetectionEvents maxUnproductiveScans }
    ... on SourceSettingArguments { defaultSource }
    ... on RawArguments { reason storedAction } }`

// GetParserSettings reads the admin settings: every kind's rows, in stored order.
func (c *Client) GetParserSettings(ctx context.Context) ([]ParserSetting, error) {
	var out []ParserSetting
	if err := c.ConfigGraphQL(ctx, `query { parserSettings { `+parserSettingFields+` } }`, nil, "parserSettings", &out); err != nil {
		return nil, err
	}
	return out, nil
}

// SetParserSettings replaces the admin settings (none removes them).
func (c *Client) SetParserSettings(ctx context.Context, settings []ParserSettingInput) ([]ParserSetting, error) {
	if settings == nil {
		settings = []ParserSettingInput{}
	}
	for i := range settings {
		if settings[i].Conditions == nil {
			settings[i].Conditions = []ParserCondition{}
		}
	}
	var out []ParserSetting
	err := c.ConfigGraphQL(ctx, `mutation($settings: [ParserSettingInput!]!) { setParserSettings(settings: $settings) { `+parserSettingFields+` } }`,
		map[string]any{"settings": settings}, "setParserSettings", &out)
	if err != nil {
		return nil, err
	}
	return out, nil
}

// withEmptyLists sends absent lists as [], which the API reads as "none".
func (in ParserPipelineInput) withEmptyLists() ParserPipelineInput {
	if in.Conditions == nil {
		in.Conditions = []ParserCondition{}
	}
	if in.Rules == nil {
		in.Rules = []ParserPipelineRuleInput{}
	}
	return in
}

// Equal reports whether two inputs write the same content (JSON-equal).
func (in ParserPipelineInput) Equal(o ParserPipelineInput) bool {
	a, _ := json.Marshal(in.withEmptyLists())
	b, _ := json.Marshal(o.withEmptyLists())
	return string(a) == string(b)
}
