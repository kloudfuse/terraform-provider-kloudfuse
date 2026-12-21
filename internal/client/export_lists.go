package client

import (
	"context"
	"fmt"
	"sort"
)

// List calls for kloudfuse-tf-export: each returns every object of a type,
// with the same fields as the type's get call. Each uses the list API the
// Kloudfuse UI uses for the type's list page.

// ListSLOs returns every SLO.
func (c *Client) ListSLOs(ctx context.Context) ([]SLO, error) {
	var out []SLO
	if err := c.sloGraphQL(ctx, false, "{ listSLOs { "+sloFields+" } }", "listSLOs", &out); err != nil {
		return nil, err
	}
	return out, nil
}

// ListSavedQueries returns every saved query (a workbook in beffe).
func (c *Client) ListSavedQueries(ctx context.Context) ([]SavedQuery, error) {
	var out []SavedQuery
	if err := c.Get(ctx, "/beffe/workbooks", nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// ListScheduledSearches returns every scheduled search, in any folder and
// state.
func (c *Client) ListScheduledSearches(ctx context.Context) ([]ScheduledSearch, error) {
	var out []ScheduledSearch
	q := `query { listScheduledSearches { ` + scheduledSearchFields + ` } }`
	if err := c.LogsGraphQL(ctx, q, nil, "listScheduledSearches", &out); err != nil {
		return nil, err
	}
	return out, nil
}

// ListScheduledViews returns every scheduled view.
func (c *Client) ListScheduledViews(ctx context.Context) ([]ScheduledView, error) {
	var out []ScheduledView
	q := `query { getScheduledViews { ` + scheduledViewFields + ` } }`
	if err := c.LogsGraphQL(ctx, q, nil, "getScheduledViews", &out); err != nil {
		return nil, err
	}
	return out, nil
}

// ListFavoriteFacets returns every favorite facet, in every group.
func (c *Client) ListFavoriteFacets(ctx context.Context) ([]FavoriteFacet, error) {
	var out []FavoriteFacet
	q := `query($limit: Int) { getFavoriteFacets(limit: $limit) { ` + favoriteFacetFields + ` } }`
	if err := c.LogsGraphQL(ctx, q, map[string]any{"limit": favoriteFacetListLimit}, "getFavoriteFacets", &out); err != nil {
		return nil, err
	}
	return out, nil
}

// ListLookupTables returns every lookup table.
func (c *Client) ListLookupTables(ctx context.Context) ([]LookupTable, error) {
	var out []LookupTable
	q := `query { getLookUpTables { TableName PrimaryKeyColumns FolderUid Dimensions { Name DataType } } }`
	if err := c.LogsGraphQL(ctx, q, nil, "getLookUpTables", &out); err != nil {
		return nil, err
	}
	return out, nil
}

// ListDerivedMetrics returns every derived metric. It fails rather than
// return part of the list, should the API ever answer with fewer items than
// its total.
func (c *Client) ListDerivedMetrics(ctx context.Context) ([]DerivedMetric, error) {
	var out struct {
		Items []DerivedMetric `json:"items"`
		Total int             `json:"total"`
	}
	q := `query { listDerivedMetrics { items { ` + derivedMetricFields + ` } total } }`
	if err := c.ConfigGraphQL(ctx, q, nil, "listDerivedMetrics", &out); err != nil {
		return nil, err
	}
	if out.Total > len(out.Items) {
		return nil, fmt.Errorf("listDerivedMetrics returned %d of %d derived metrics", len(out.Items), out.Total)
	}
	return out.Items, nil
}

// ListMetricShapingRules returns every metric shaping rule, paging by
// metricShapingRulePageSize until it has the total the API reports. A page
// shorter than asked for doesn't end the listing; an empty one before the
// total is an error rather than a partial list.
func (c *Client) ListMetricShapingRules(ctx context.Context) ([]MetricShapingRule, error) {
	q := `query($limit: Int, $offset: Int) { listMetricShapingRules(limit: $limit, offset: $offset) { items { ` + metricShapingRuleFields + ` } total } }`
	var all []MetricShapingRule
	for {
		var page struct {
			Items []MetricShapingRule `json:"items"`
			Total int                 `json:"total"`
		}
		vars := map[string]any{"limit": metricShapingRulePageSize, "offset": len(all)}
		if err := c.ConfigGraphQL(ctx, q, vars, "listMetricShapingRules", &page); err != nil {
			return nil, err
		}
		all = append(all, page.Items...)
		if len(all) >= page.Total {
			return all, nil
		}
		if len(page.Items) == 0 {
			return nil, fmt.Errorf("listMetricShapingRules returned %d of %d rules", len(all), page.Total)
		}
	}
}

// ingestKeyListLimit is the page firebird lists ingest keys by.
const ingestKeyListLimit = 1000

// ListIngestKeys returns every ingest key, those from the Helm values
// (source "yaml") included.
func (c *Client) ListIngestKeys(ctx context.Context) ([]IngestKey, error) {
	var out struct {
		Items []IngestKey `json:"items"`
		Total int         `json:"total"`
	}
	q := fmt.Sprintf(`query { listAuthKeyLabels(limit: %d) { items { %s } total } }`, ingestKeyListLimit, ingestKeyFields)
	if err := c.ConfigGraphQL(ctx, q, nil, "listAuthKeyLabels", &out); err != nil {
		return nil, err
	}
	if out.Total > len(out.Items) {
		return nil, fmt.Errorf("the install has %d ingest keys, more than the %d one list returns", out.Total, len(out.Items))
	}
	return out.Items, nil
}

// ListRumCustomFacets returns the custom facets of the application named
// app, or the global ones for "*".
func (c *Client) ListRumCustomFacets(ctx context.Context, app string) ([]RumCustomFacet, error) {
	var out []RumCustomFacet
	q := `query($applicationName: String!) { customFacetList(applicationName: $applicationName) { ` + rumCustomFacetFields + ` } }`
	if err := c.RumGraphQL(ctx, q, map[string]any{"applicationName": app}, "customFacetList", &out); err != nil {
		return nil, err
	}
	return out, nil
}

// ListLlmModelPrices returns every LLM model price, built-in ones included:
// the rows of the price table.
func (c *Client) ListLlmModelPrices(ctx context.Context) ([]LlmModelPrice, error) {
	var table struct {
		Rows []LlmModelPrice `json:"rows"`
	}
	if err := c.AgentGraphQL(ctx, `query { genaiModelPrices { rows { `+llmModelPriceFields+` } } }`, nil, "genaiModelPrices", &table); err != nil {
		return nil, err
	}
	out := table.Rows
	sort.Slice(out, func(i, j int) bool { return out[i].ModelName < out[j].ModelName })
	return out, nil
}

// ListRateControlPolicies returns every stream's rate control policy.
func (c *Client) ListRateControlPolicies(ctx context.Context) ([]RateControlPolicy, error) {
	var out []*RateControlPolicy
	q := `query { listRateControlPolicy { ` + rateControlPolicyFields + ` } }`
	if err := c.ConfigGraphQL(ctx, q, nil, "listRateControlPolicy", &out); err != nil {
		return nil, err
	}
	var ps []RateControlPolicy
	for _, p := range out {
		if p != nil {
			ps = append(ps, *p)
		}
	}
	return ps, nil
}
