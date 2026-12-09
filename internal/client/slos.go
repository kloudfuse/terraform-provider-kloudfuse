package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// ManagedTypeSLO is the lock marker type of an SLO, keyed by SLO id.
// trace-query-service reads it to refuse edits and deletes made without
// HeaderManagedBy.
const ManagedTypeSLO = "slo"

// SLO is trace-query-service's SLO, as getSLO returns it.
type SLO struct {
	ID                  string         `json:"id"`
	Name                string         `json:"name"`
	Type                string         `json:"type"`
	Service             *SLOService    `json:"service"`
	Matchers            *string        `json:"matchers"`
	LatencyThreshold    *float64       `json:"latencyThreshold"`
	Objective           float64        `json:"objective"`
	Description         *string        `json:"description"`
	TimeWindow          int            `json:"timeWindow"`
	AlertFolder         string         `json:"alertFolder"`
	AlertUID            *string        `json:"alertUid"`
	Labels              map[string]any `json:"labels"`
	Annotations         map[string]any `json:"annotations"`
	ContactPoints       []string       `json:"contactPoints"`
	GoodEventsSLIQuery  *string        `json:"goodEventsSLIQuery"`
	TotalEventsSLIQuery *string        `json:"totalEventsSLIQuery"`
	FolderUID           *string        `json:"folderUid"`
}

// SLOService is an SLO's APM service.
type SLOService struct {
	Name string `json:"name"`
	Hash string `json:"hash"`
}

// SLOInput is trace-query-service's SLOInput: what createSLO and editSLO take.
type SLOInput struct {
	Name                string
	Type                string
	ServiceName         string
	ServiceHash         string
	Matchers            string
	LatencyThreshold    *float64
	GoodEventsSLIQuery  string
	TotalEventsSLIQuery string
	Objective           float64
	Description         string
	TimeWindow          int
	Labels              map[string]string
	Annotations         map[string]string
	ContactPoints       []string
	FolderUID           string
}

const sloFields = `id name type folderUid alertFolder alertUid service { name hash } matchers latencyThreshold objective description timeWindow labels annotations contactPoints goodEventsSLIQuery totalEventsSLIQuery`

func gqlString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func gqlFloat(f float64) string { return strconv.FormatFloat(f, 'f', -1, 64) }

// gqlMap is a GraphQL object literal of string values, keys in order.
func gqlMap(m map[string]string) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+": "+gqlString(m[k]))
	}
	return "{" + strings.Join(parts, ", ") + "}"
}

// serialize is the sloParams literal, field for field as firebird's
// serializeSloInput writes it (optional fields only when set). Keys must
// already be valid GraphQL names: the resource validates them.
func (in SLOInput) serialize() string {
	cps, _ := json.Marshal(in.ContactPoints)
	if in.ContactPoints == nil {
		cps = []byte("[]")
	}
	f := []string{
		"name: " + gqlString(in.Name),
		"objective: " + gqlFloat(in.Objective),
		"contactPoints: " + string(cps),
	}
	if in.Type != "" {
		f = append(f, "type: "+in.Type)
	}
	if in.Description != "" {
		f = append(f, "description: "+gqlString(in.Description))
	}
	if in.FolderUID != "" {
		f = append(f, "folderUid: "+gqlString(in.FolderUID))
	}
	if in.TimeWindow != 0 {
		f = append(f, "timeWindow: "+strconv.Itoa(in.TimeWindow))
	}
	if in.LatencyThreshold != nil {
		f = append(f, "latencyThreshold: "+gqlFloat(*in.LatencyThreshold))
	}
	if in.Matchers != "" {
		f = append(f, "matchers: "+gqlString(in.Matchers))
	}
	if in.GoodEventsSLIQuery != "" {
		f = append(f, "goodEventsSLIQuery: "+gqlString(in.GoodEventsSLIQuery))
	}
	if in.TotalEventsSLIQuery != "" {
		f = append(f, "totalEventsSLIQuery: "+gqlString(in.TotalEventsSLIQuery))
	}
	if in.ServiceHash != "" {
		svc := []string{}
		if in.ServiceName != "" {
			svc = append(svc, "name: "+gqlString(in.ServiceName))
		}
		svc = append(svc, "hash: "+gqlString(in.ServiceHash))
		f = append(f, "service: {"+strings.Join(svc, ", ")+"}")
	}
	if len(in.Labels) > 0 {
		f = append(f, "labels: "+gqlMap(in.Labels))
	}
	if len(in.Annotations) > 0 {
		f = append(f, "annotations: "+gqlMap(in.Annotations))
	}
	return "{" + strings.Join(f, ", ") + "}"
}

// sloGraphQL posts one operation to trace-query-service (/v1/trace/query,
// as the UI does) and decodes data[field] into out. Mutations go through
// Post, so they carry HeaderManagedBy.
func (c *Client) sloGraphQL(ctx context.Context, mutation bool, query, field string, out any) error {
	var resp struct {
		Data   map[string]json.RawMessage `json:"data"`
		Errors []struct {
			Message    string `json:"message"`
			Extensions struct {
				ErrorType string `json:"errorType"`
			} `json:"extensions"`
		} `json:"errors"`
	}
	body := map[string]string{"query": query}
	var err error
	if mutation {
		err = c.Post(ctx, "/v1/trace/query", body, &resp)
	} else {
		err = c.DoReadPost(ctx, "/v1/trace/query", body, &resp)
	}
	if err != nil {
		return err
	}
	if len(resp.Errors) > 0 {
		return &SLOError{Message: resp.Errors[0].Message, Type: resp.Errors[0].Extensions.ErrorType}
	}
	raw, ok := resp.Data[field]
	if !ok || out == nil {
		return nil
	}
	return json.Unmarshal(raw, out)
}

// SLOError is a GraphQL error from trace-query-service: its message, and
// its extensions.errorType (kferr's GraphQLPresenter: NOT_FOUND, FORBIDDEN,
// BAD_REQUEST, INTERNAL, ...).
type SLOError struct {
	Message string
	Type    string
}

func (e *SLOError) Error() string { return e.Message }

// IsSLOManagedByTerraform reports whether err is trace-query-service's
// refusal of a write to a Terraform-managed SLO.
func IsSLOManagedByTerraform(err error) bool {
	var e *SLOError
	return errors.As(err, &e) && strings.HasPrefix(e.Message, "Managed by Terraform")
}

// GetSLO reads an SLO. A missing one is (nil, nil): trace-query-service
// answers NOT_FOUND for an unknown id. With SLOs disabled it answers an empty
// SLO (no id), which is returned as is for the caller to refuse.
func (c *Client) GetSLO(ctx context.Context, id string) (*SLO, error) {
	var slo *SLO
	q := fmt.Sprintf("{ getSLO(sloId: %s) { %s } }", gqlString(id), sloFields)
	if err := c.sloGraphQL(ctx, false, q, "getSLO", &slo); err != nil {
		var e *SLOError
		if errors.As(err, &e) && e.isNotFound() {
			return nil, nil
		}
		return nil, err
	}
	return slo, nil
}

// isNotFound reports trace-query-service's answer for an unknown SLO id:
// errorType NOT_FOUND (getSLO, editSLO and deleteSLO map go-pg's ErrNoRows to
// it). The message isn't matched: any other failure, whatever its wording,
// must not read as a deleted SLO.
func (e *SLOError) isNotFound() bool { return e.Type == "NOT_FOUND" }

// CreateSLO creates an SLO and returns it.
func (c *Client) CreateSLO(ctx context.Context, in SLOInput) (*SLO, error) {
	var slo *SLO
	q := fmt.Sprintf("mutation { createSLO(sloParams: %s) { %s } }", in.serialize(), sloFields)
	if err := c.sloGraphQL(ctx, true, q, "createSLO", &slo); err != nil {
		return nil, err
	}
	if slo == nil || slo.ID == "" {
		return nil, fmt.Errorf("createSLO returned no SLO")
	}
	return slo, nil
}

// EditSLO replaces an SLO's editable fields and returns it.
func (c *Client) EditSLO(ctx context.Context, id string, in SLOInput) (*SLO, error) {
	var slo *SLO
	q := fmt.Sprintf("mutation { editSLO(sloId: %s, sloParams: %s) { %s } }", gqlString(id), in.serialize(), sloFields)
	if err := c.sloGraphQL(ctx, true, q, "editSLO", &slo); err != nil {
		return nil, err
	}
	return slo, nil
}

// DeleteSLO deletes an SLO and its alert rules. Deleting a missing one succeeds.
func (c *Client) DeleteSLO(ctx context.Context, id string) error {
	q := fmt.Sprintf("mutation { deleteSLO(sloId: %s) }", gqlString(id))
	err := c.sloGraphQL(ctx, true, q, "deleteSLO", nil)
	var e *SLOError
	if errors.As(err, &e) && e.isNotFound() {
		return nil
	}
	return err
}
