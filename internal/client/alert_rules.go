package client

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Alert rules are written the way the Kloudfuse UI writes them: through
// user-mgmt-service's AlertProxy, which turns provisioning-API writes into
// Ruler-API writes (so the rules stay editable in the UI). The provider keeps
// each alert in a rule group of its own and writes the whole group with the
// provisioning rule-group PUT, the one write that also sets the group's
// interval.

const (
	headerEnrichAlert = "X-Kloudfuse-Enrich-Alert"
	rulerBase         = "/grafana/api/ruler/grafana/api/v1/rules"
)

func alertRulePath(uid string) string {
	return provisioningBase + "/alert-rules/" + url.PathEscape(uid)
}

func ruleGroupPath(folderUID, group string) string {
	return provisioningBase + "/folder/" + url.PathEscape(folderUID) + "/rule-groups/" + url.PathEscape(group)
}

// GetAlertRuleInto decodes the provisioning-API rule with this uid into out
// (404 → IsNotFound).
func (c *Client) GetAlertRuleInto(ctx context.Context, uid string, out any) error {
	return c.Get(ctx, alertRulePath(uid), nil, out)
}

// DeleteAlertRuleByUID deletes one rule. Not found is success.
func (c *Client) DeleteAlertRuleByUID(ctx context.Context, uid string) error {
	err := c.DoWithHeaders(ctx, http.MethodDelete, alertRulePath(uid), disableProvenance, nil, nil)
	if err != nil && !IsNotFound(err) {
		return err
	}
	return nil
}

// RuleGroupInto decodes the provisioning-API rule group into out: its
// title, folderUid, interval (seconds) and rules (404 → IsNotFound).
func (c *Client) RuleGroupInto(ctx context.Context, folderUID, group string, out any) error {
	return c.Get(ctx, ruleGroupPath(folderUID, group), nil, out)
}

// PutRuleGroup writes a whole rule group: rules missing from body are
// deleted, and the interval is set. The AlertProxy writes it as a Ruler
// group, so the rules carry no provenance.
func (c *Client) PutRuleGroup(ctx context.Context, folderUID, group string, body any) error {
	return c.DoWithHeaders(ctx, http.MethodPut, ruleGroupPath(folderUID, group), disableProvenance, body, nil)
}

// DeleteRuleGroup deletes a rule group and its rules. Not found is success.
func (c *Client) DeleteRuleGroup(ctx context.Context, folderUID, group string) error {
	err := c.DoWithHeaders(ctx, http.MethodDelete, ruleGroupPath(folderUID, group), disableProvenance, nil, nil)
	if err != nil && !IsNotFound(err) {
		return err
	}
	return nil
}

// RulerRule is one rule of a Ruler-API group, as far as the provider reads it.
type RulerRule struct {
	GrafanaAlert struct {
		UID        string `json:"uid"`
		Title      string `json:"title"`
		Provenance string `json:"provenance"`
	} `json:"grafana_alert"`
	Annotations map[string]string `json:"annotations"`
}

// RulerGroup is a Ruler-API rule group.
type RulerGroup struct {
	Name     string      `json:"name"`
	Interval string      `json:"interval"`
	Rules    []RulerRule `json:"rules"`
}

// GetRulerGroup reads a rule group through the Ruler API, with the rules'
// real provenance (X-Kloudfuse-Enrich-Alert: false). It returns nil when the
// group doesn't exist or holds no rules.
func (c *Client) GetRulerGroup(ctx context.Context, folderUID, group string) (*RulerGroup, error) {
	var g RulerGroup
	q := url.Values{"subtype": {"cortex"}}
	path := rulerBase + "/" + url.PathEscape(folderUID) + "/" + url.PathEscape(group)
	err := c.do(ctx, http.MethodGet, path, q, map[string]string{headerEnrichAlert: "false"}, nil, &g, c.maxRetries, true)
	if err != nil {
		if IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	if len(g.Rules) == 0 {
		return nil, nil
	}
	return &g, nil
}

// Datasource is a Grafana datasource, as far as alerts need it.
type Datasource struct {
	UID      string `json:"uid"`
	Name     string `json:"name"`
	Type     string `json:"type"`
	JSONData struct {
		TimeInterval string `json:"timeInterval"`
	} `json:"jsonData"`
}

// defaultScrapeIntervalSecs is firebird's DEFAULT_SCRAPE_INTERVAL_SECS.
const defaultScrapeIntervalSecs = 15

// MinStepSecs is the datasource's minimum step, as firebird's
// fetchDatasourceStepSecs reads it: jsonData.timeInterval as one number
// and unit, else 15s.
func (d *Datasource) MinStepSecs() int64 {
	ti := strings.TrimSpace(d.JSONData.TimeInterval)
	if len(ti) >= 2 {
		units := map[byte]int64{'s': 1, 'm': 60, 'h': 3600, 'd': 86400, 'w': 604800}
		if mult, ok := units[ti[len(ti)-1]]; ok {
			n := int64(0)
			valid := true
			for _, r := range ti[:len(ti)-1] {
				if r < '0' || r > '9' {
					valid = false
					break
				}
				n = n*10 + int64(r-'0')
			}
			if valid && n > 0 {
				return n * mult
			}
		}
	}
	return defaultScrapeIntervalSecs
}

// DatasourceByName returns a datasource by name, cached for the provider
// run (404 → IsNotFound).
func (c *Client) DatasourceByName(ctx context.Context, name string) (*Datasource, error) {
	c.dsMu.Lock()
	defer c.dsMu.Unlock()
	if ds, ok := c.datasources[name]; ok {
		return ds, nil
	}
	var ds Datasource
	if err := c.Get(ctx, "/grafana/api/datasources/name/"+url.PathEscape(name), nil, &ds); err != nil {
		return nil, err
	}
	if c.datasources == nil {
		c.datasources = map[string]*Datasource{}
	}
	c.datasources[name] = &ds
	return &ds, nil
}

// AlertCreatedStamp is the created annotation's format (JavaScript's
// toISOString).
func AlertCreatedStamp(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z") }
