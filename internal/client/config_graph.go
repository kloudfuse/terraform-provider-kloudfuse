package client

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
)

// config-mgmt-service's GraphQL API (/config/graph/api): derived metrics,
// metric shaping rules, rate control, the remap config, ingest (auth) keys,
// and the log pipelines and admin parser settings (log_pipelines.go). Requests send their inputs as GraphQL variables.

// Marker types (user-mgmt-service managed_objects 000018) of the objects
// config-mgmt-service locks.
const (
	// ManagedTypeDerivedMetric is keyed by output metric name.
	ManagedTypeDerivedMetric = "derived_metric"
	// ManagedTypeMetricShapingRule is keyed by rule id.
	ManagedTypeMetricShapingRule = "metric_shaping_rule"
	// ManagedTypeRateControlPolicy is keyed by stream type, and covers the
	// stream's class label rules too.
	ManagedTypeRateControlPolicy = "rate_control_policy"
	// ManagedTypeRemapConfig is the singleton, named RemapConfigMarkerName.
	ManagedTypeRemapConfig = "remap_config"
	// ManagedTypeIngestKey is keyed by auth key id, and covers its tokens.
	ManagedTypeIngestKey = "ingest_key"

	// RemapConfigMarkerName names the remap config singleton's marker.
	RemapConfigMarkerName = "default"
)

// ConfigGraphQLCodeManagedByTerraform is the extensions.code of
// config-mgmt-service's refusal of a write to a Terraform-managed object
// made without the managed-by header.
const ConfigGraphQLCodeManagedByTerraform = "MANAGED_BY_TERRAFORM"

// ConfigGraphQLError is a GraphQL error from config-mgmt-service.
type ConfigGraphQLError struct {
	Message string
	// Code is extensions.code, when the server sets one.
	Code string
	// ErrorType is extensions.errorType, which services rendering errors
	// with kfuse-golib's kferr set (NOT_FOUND, CONFLICT, BAD_REQUEST, ...).
	ErrorType string
	// PipelineID and RuleIndex are extensions.pipelineId and
	// extensions.ruleIndex of a log pipeline error (PIPELINE_COMPILE_FAILED
	// and others): the pipeline and its rule the error is about (-1 for the
	// whole pipeline). RuleIndex is nil when the server sent none.
	PipelineID string
	RuleIndex  *int
}

func (e *ConfigGraphQLError) Error() string { return e.Message }

// IsConfigManagedByTerraform reports whether err is config-mgmt-service's
// lock refusal.
func IsConfigManagedByTerraform(err error) bool {
	var e *ConfigGraphQLError
	return errors.As(err, &e) && e.Code == ConfigGraphQLCodeManagedByTerraform
}

// IsGraphQLNotFound reports whether err is a GraphQL error saying the
// object doesn't exist (kferr's errorType NOT_FOUND, or code NOT_FOUND).
func IsGraphQLNotFound(err error) bool {
	var e *ConfigGraphQLError
	return errors.As(err, &e) && (e.ErrorType == "NOT_FOUND" || e.Code == "NOT_FOUND")
}

// IsGraphQLConflict reports whether err is a GraphQL error saying the
// object already exists (kferr's errorType CONFLICT, or code CONFLICT).
func IsGraphQLConflict(err error) bool {
	var e *ConfigGraphQLError
	return errors.As(err, &e) && (e.ErrorType == "CONFLICT" || e.Code == "CONFLICT")
}

// ConfigGraphQL runs a query or mutation on config-mgmt-service and decodes
// data.<field> into out (when out isn't nil). A query starting with
// "mutation" is a write (sent with the managed-by header, not retried); any
// other is a read, retried like a GET. The first GraphQL error is returned
// as a *ConfigGraphQLError.
func (c *Client) ConfigGraphQL(ctx context.Context, query string, vars map[string]any, field string, out any) error {
	return c.graphQLAt(ctx, capabilitiesPath, query, vars, field, out)
}

// graphQLAt is ConfigGraphQL against the GraphQL endpoint at path.
func (c *Client) graphQLAt(ctx context.Context, path, query string, vars map[string]any, field string, out any) error {
	var resp graphQLResponse
	body := map[string]any{"query": query}
	if len(vars) > 0 {
		body["variables"] = vars
	}
	var err error
	if strings.HasPrefix(strings.TrimSpace(query), "mutation") {
		err = c.Post(ctx, path, body, &resp)
	} else {
		err = c.DoReadPost(ctx, path, body, &resp)
	}
	return resp.result(err, field, out)
}

// graphQLResponse is a GraphQL response envelope.
type graphQLResponse struct {
	Data   map[string]json.RawMessage `json:"data"`
	Errors []struct {
		Message    string `json:"message"`
		Extensions struct {
			Code       string `json:"code"`
			ErrorType  string `json:"errorType"`
			PipelineID string `json:"pipelineId"`
			RuleIndex  *int   `json:"ruleIndex"`
		} `json:"extensions"`
	} `json:"errors"`
}

// result turns the request's error and the decoded response into the
// call's result: the first GraphQL error as a *ConfigGraphQLError, else
// data.<field> decoded into out (when out isn't nil).
func (resp *graphQLResponse) result(err error, field string, out any) error {
	if err != nil {
		// gqlgen answers some GraphQL errors with a non-2xx status (an
		// unknown field is a 422): keep the GraphQL error, not the HTTP one.
		if gerr := configGraphQLErrorFromBody(err); gerr != nil {
			return gerr
		}
		return err
	}
	if len(resp.Errors) > 0 {
		e := resp.Errors[0]
		return &ConfigGraphQLError{Message: e.Message, Code: e.Extensions.Code, ErrorType: e.Extensions.ErrorType,
			PipelineID: e.Extensions.PipelineID, RuleIndex: e.Extensions.RuleIndex}
	}
	raw, ok := resp.Data[field]
	if !ok || out == nil {
		return nil
	}
	return json.Unmarshal(raw, out)
}

// configGraphQLErrorFromBody returns the first GraphQL error in a non-2xx
// response's body, or nil when err isn't one carrying a GraphQL envelope.
func configGraphQLErrorFromBody(err error) *ConfigGraphQLError {
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		return nil
	}
	var env struct {
		Errors []struct {
			Message    string `json:"message"`
			Extensions struct {
				Code      string `json:"code"`
				ErrorType string `json:"errorType"`
			} `json:"extensions"`
		} `json:"errors"`
	}
	// A body that isn't a GraphQL envelope isn't one: the caller keeps the HTTP error.
	if err := json.Unmarshal([]byte(apiErr.RawBody), &env); err == nil && len(env.Errors) > 0 {
		return &ConfigGraphQLError{Message: env.Errors[0].Message, Code: env.Errors[0].Extensions.Code, ErrorType: env.Errors[0].Extensions.ErrorType}
	}
	return nil
}
