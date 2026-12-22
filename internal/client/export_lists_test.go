package client

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// ListMetricShapingRules pages by 200 until it has every rule.
func TestListMetricShapingRulesPages(t *testing.T) {
	const total = 450
	var offsets []int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Query     string         `json:"query"`
			Variables map[string]int `json:"variables"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || !strings.Contains(body.Query, "listMetricShapingRules") {
			t.Errorf("unexpected request %q: %v", body.Query, err)
		}
		limit, offset := body.Variables["limit"], body.Variables["offset"]
		offsets = append(offsets, offset)
		if offset == 200 {
			limit = 50 // a short page in the middle doesn't end the listing
		}
		var items []map[string]any
		for i := offset; i < min(offset+limit, total); i++ {
			items = append(items, map[string]any{"id": fmt.Sprint(i), "destinationMetricName": fmt.Sprintf("m%d", i)})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{
			"listMetricShapingRules": map[string]any{"items": items, "total": total}}})
	}))
	defer srv.Close()
	rules, err := newTestClient(t, srv, 0).ListMetricShapingRules(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(rules) != total || rules[total-1].ID != fmt.Sprint(total-1) {
		t.Errorf("got %d rules", len(rules))
	}
	if fmt.Sprint(offsets) != "[0 200 250]" {
		t.Errorf("offsets = %v", offsets)
	}
}

// Derived metrics and ingest keys page like shaping rules: config-mgmt-service
// answers at most 200 per request.
func TestPageConfigLists(t *testing.T) {
	const total = 230
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Query     string         `json:"query"`
			Variables map[string]int `json:"variables"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		field := "listDerivedMetrics"
		if strings.Contains(body.Query, "listAuthKeyLabels") {
			field = "listAuthKeyLabels"
		}
		offset := body.Variables["offset"]
		var items []map[string]any
		for i := offset; i < min(offset+min(body.Variables["limit"], 200), total); i++ {
			items = append(items, map[string]any{"outputMetricName": fmt.Sprint(i), "id": fmt.Sprint(i)})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{field: map[string]any{"items": items, "total": total}}})
	}))
	defer srv.Close()
	c := newTestClient(t, srv, 0)
	dms, err := c.ListDerivedMetrics(context.Background())
	if err != nil || len(dms) != total {
		t.Errorf("derived metrics: %d, %v", len(dms), err)
	}
	keys, err := c.ListIngestKeys(context.Background())
	if err != nil || len(keys) != total || keys[total-1].ID != fmt.Sprint(total-1) {
		t.Errorf("ingest keys: %d, %v", len(keys), err)
	}
}

// getScheduledViews has no offset: a full answer is an error, not a cut list.
func TestListScheduledViewsFull(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		views := make([]map[string]any, scheduledViewListLimit)
		for i := range views {
			views[i] = map[string]any{"Name": fmt.Sprint(i)}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"getScheduledViews": views}})
	}))
	defer srv.Close()
	if _, err := newTestClient(t, srv, 0).ListScheduledViews(context.Background()); err == nil {
		t.Error("want an error for a full answer")
	}
}

// A listing that stops short of the total is an error, not a partial list.
func TestListMetricShapingRulesShort(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Variables map[string]int `json:"variables"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		items := []map[string]any{}
		if body.Variables["offset"] == 0 {
			items = append(items, map[string]any{"id": "0"})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{
			"listMetricShapingRules": map[string]any{"items": items, "total": 5}}})
	}))
	defer srv.Close()
	if _, err := newTestClient(t, srv, 0).ListMetricShapingRules(context.Background()); err == nil || !strings.Contains(err.Error(), "1 of 5") {
		t.Errorf("want an incomplete-list error, got %v", err)
	}
}
