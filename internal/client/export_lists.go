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

// configListPage is config-mgmt-service's largest list page
// (maxRequestLimit); a larger limit is cut to it.
const configListPage = 200

// pageConfigList reads every item of a config-mgmt-service list query that
// takes limit and offset and answers { items total }, a page at a time, until
// it has the total. An empty page before the total is an error rather than a
// partial list. extraArgs are more arguments, written into the query as is.
func pageConfigList[T any](ctx context.Context, c *Client, field, fields, extraArgs string) ([]T, error) {
	q := fmt.Sprintf(`query($limit: Int, $offset: Int) { %s(limit: $limit, offset: $offset%s) { items { %s } total } }`,
		field, extraArgs, fields)
	var all []T
	for {
		var page struct {
			Items []T `json:"items"`
			Total int `json:"total"`
		}
		vars := map[string]any{"limit": configListPage, "offset": len(all)}
		if err := c.ConfigGraphQL(ctx, q, vars, field, &page); err != nil {
			return nil, err
		}
		all = append(all, page.Items...)
		if len(all) >= page.Total {
			return all, nil
		}
		if len(page.Items) == 0 {
			return nil, fmt.Errorf("%s returned %d of %d items", field, len(all), page.Total)
		}
	}
}

// ListDerivedMetrics returns every derived metric.
func (c *Client) ListDerivedMetrics(ctx context.Context) ([]DerivedMetric, error) {
	return pageConfigList[DerivedMetric](ctx, c, "listDerivedMetrics", derivedMetricFields, "")
}

// ListMetricShapingRules returns every metric shaping rule.
func (c *Client) ListMetricShapingRules(ctx context.Context) ([]MetricShapingRule, error) {
	return pageConfigList[MetricShapingRule](ctx, c, "listMetricShapingRules", metricShapingRuleFields, "")
}

// ListIngestKeys returns every ingest key, those from the Helm values
// (source "yaml") included.
func (c *Client) ListIngestKeys(ctx context.Context) ([]IngestKey, error) {
	return pageConfigList[IngestKey](ctx, c, "listAuthKeyLabels", ingestKeyFields, "")
}

// scheduledViewListLimit is asked of getScheduledViews, which has no offset
// and otherwise stops at 200 (logs-query-service's PaginationLimit).
const scheduledViewListLimit = 10000

// ListScheduledViews returns every scheduled view. A full answer means there
// may be more than it can list, which is an error rather than a partial list.
func (c *Client) ListScheduledViews(ctx context.Context) ([]ScheduledView, error) {
	var out []ScheduledView
	q := fmt.Sprintf(`query { getScheduledViews(limit: %d) { %s } }`, scheduledViewListLimit, scheduledViewFields)
	if err := c.LogsGraphQL(ctx, q, nil, "getScheduledViews", &out); err != nil {
		return nil, err
	}
	if len(out) >= scheduledViewListLimit {
		return nil, fmt.Errorf("getScheduledViews returned %d views, its limit: there may be more", len(out))
	}
	return out, nil
}
