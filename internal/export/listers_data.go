package export

import (
	"context"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

// Listers for logs, metrics, ingest, RUM, SLOs, LLM prices, and the
// install-wide settings.

func strOr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func listSavedQueries(ctx context.Context, c *client.Client) ([]Object, error) {
	qs, err := c.ListSavedQueries(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]Object, 0, len(qs))
	for _, q := range qs {
		out = append(out, Object{Type: "kloudfuse_saved_query", ID: q.ID, Label: q.Name, Folder: strOr(q.FolderUID)})
	}
	return out, nil
}

func listScheduledSearches(ctx context.Context, c *client.Client) ([]Object, error) {
	ss, err := c.ListScheduledSearches(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]Object, 0, len(ss))
	for _, s := range ss {
		out = append(out, Object{Type: "kloudfuse_scheduled_search", ID: s.Name, Label: s.Name, Folder: s.FolderUID})
	}
	return out, nil
}

func listScheduledViews(ctx context.Context, c *client.Client) ([]Object, error) {
	vs, err := c.ListScheduledViews(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]Object, 0, len(vs))
	for _, v := range vs {
		out = append(out, Object{Type: "kloudfuse_scheduled_view", ID: v.Name, Label: v.Name, Folder: strOr(v.FolderUID)})
	}
	return out, nil
}

func listFavoriteFacets(ctx context.Context, c *client.Client) ([]Object, error) {
	fs, err := c.ListFavoriteFacets(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]Object, 0, len(fs))
	for _, f := range fs {
		// Kloudfuse fills and prunes the Recents group itself; the resource
		// refuses it.
		if f.Group == client.FavoriteFacetRecentsGroup {
			continue
		}
		out = append(out, Object{Type: "kloudfuse_favorite_facet", ID: f.DisplayName + "::" + f.Group,
			Label: f.Group + " " + f.DisplayName, Folder: strOr(f.FolderUID)})
	}
	return out, nil
}

func listLookupTables(ctx context.Context, c *client.Client) ([]Object, error) {
	ts, err := c.ListLookupTables(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]Object, 0, len(ts))
	for _, t := range ts {
		// The resource loads its rows from a CSV file it names, and rows can't
		// be read back, so Terraform can't write its block.
		out = append(out, Object{Type: "kloudfuse_lookup_table", ID: t.TableName, Label: t.TableName, Folder: strOr(t.FolderUID),
			Skip: "Its rows can't be read back, and the resource loads them from a CSV file it names. Write its block " +
				"with `file` set to that CSV, then import it: `terraform import kloudfuse_lookup_table.<name> " + t.TableName + "`."})
	}
	return out, nil
}

func listDerivedMetrics(ctx context.Context, c *client.Client) ([]Object, error) {
	ms, err := c.ListDerivedMetrics(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]Object, 0, len(ms))
	for _, m := range ms {
		out = append(out, Object{Type: "kloudfuse_derived_metric", ID: m.OutputMetricName, Label: m.OutputMetricName, Folder: m.FolderID})
	}
	return out, nil
}

func listMetricShapingRules(ctx context.Context, c *client.Client) ([]Object, error) {
	rs, err := c.ListMetricShapingRules(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]Object, 0, len(rs))
	for _, r := range rs {
		out = append(out, Object{Type: "kloudfuse_metric_shaping_rule", ID: r.ID, Label: r.DestinationMetricName, Folder: r.FolderID})
	}
	return out, nil
}

// listIngestKeys returns the ingest keys; those from the Helm values are
// skipped, as they're managed there.
func listIngestKeys(ctx context.Context, c *client.Client) ([]Object, error) {
	ks, err := c.ListIngestKeys(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]Object, 0, len(ks))
	for _, k := range ks {
		o := Object{Type: "kloudfuse_ingest_key", ID: k.ID, Label: k.DisplayName}
		if k.Source == client.IngestKeySourceYAML {
			o.Skip = "It comes from the Helm values, so it's managed there."
		}
		out = append(out, o)
	}
	return out, nil
}

func listRumApplications(ctx context.Context, c *client.Client) ([]Object, error) {
	apps, err := c.ListRumApplications(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]Object, 0, len(apps))
	for _, a := range apps {
		out = append(out, Object{Type: "kloudfuse_rum_application", ID: a.ID, Label: a.Name})
	}
	return out, nil
}

// listRumCustomFacets returns every application's custom facets, and the
// global ones ("*"), by their json path "<application>:<path>".
func listRumCustomFacets(ctx context.Context, c *client.Client) ([]Object, error) {
	apps, err := c.ListRumApplications(ctx)
	if err != nil {
		return nil, err
	}
	names := []string{"*"}
	for _, a := range apps {
		names = append(names, a.Name)
	}
	seen := map[string]bool{}
	var out []Object
	for _, app := range names {
		fs, err := c.ListRumCustomFacets(ctx, app)
		if err != nil {
			return nil, err
		}
		for _, f := range fs {
			if f.JSONPath == "" || seen[f.JSONPath] {
				continue
			}
			seen[f.JSONPath] = true
			out = append(out, Object{Type: "kloudfuse_rum_custom_facet", ID: f.JSONPath, Label: f.JSONPath})
		}
	}
	return out, nil
}

// listLlmModelPrices returns the prices an admin added or overrode; the
// built-in ones aren't objects to manage.
func listLlmModelPrices(ctx context.Context, c *client.Client) ([]Object, error) {
	ps, err := c.ListLlmModelPrices(ctx)
	if err != nil {
		return nil, err
	}
	var out []Object
	for _, p := range ps {
		if p.Source != client.LlmPriceSourceUser {
			continue
		}
		out = append(out, Object{Type: "kloudfuse_llm_model_price", ID: p.ModelName, Label: p.ModelName})
	}
	return out, nil
}

func listSLOs(ctx context.Context, c *client.Client) ([]Object, error) {
	slos, err := c.ListSLOs(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]Object, 0, len(slos))
	for _, s := range slos {
		out = append(out, Object{Type: "kloudfuse_slo", ID: s.ID, Label: s.Name, Folder: strOr(s.FolderUID)})
	}
	return out, nil
}

func listRateControlPolicies(ctx context.Context, c *client.Client) ([]Object, error) {
	ps, err := c.ListRateControlPolicies(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]Object, 0, len(ps))
	for _, p := range ps {
		out = append(out, Object{Type: "kloudfuse_rate_control_policy", ID: p.StreamType, Label: p.StreamType})
	}
	return out, nil
}

func listTieredStoragePolicies(ctx context.Context, c *client.Client) ([]Object, error) {
	ts, err := c.GetObjectStoreTierings(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]Object, 0, len(ts))
	for _, t := range ts {
		out = append(out, Object{Type: "kloudfuse_tiered_storage_policy", ID: t.Stream, Label: t.Stream})
	}
	return out, nil
}

// listRetentionPolicies lists one object per stream that has retention
// rows.
func listRetentionPolicies(ctx context.Context, c *client.Client) ([]Object, error) {
	rows, err := c.ListRetentionPolicies(ctx)
	if err != nil {
		return nil, err
	}
	var out []Object
	seen := map[string]bool{}
	for _, r := range rows {
		if seen[r.Stream] {
			continue
		}
		seen[r.Stream] = true
		out = append(out, Object{Type: "kloudfuse_retention_policy", ID: r.Stream, Label: r.Stream})
	}
	return out, nil
}

// singleton lists the one object of an install-wide resource type.
func singleton(typ, id, label string) func(context.Context, *client.Client) ([]Object, error) {
	return func(context.Context, *client.Client) ([]Object, error) {
		return []Object{{Type: typ, ID: id, Label: label}}, nil
	}
}
