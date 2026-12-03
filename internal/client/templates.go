package client

import (
	"context"
	"fmt"
	"net/url"
)

// Notification templates use Grafana's k8s-style API, as firebird does: the
// provisioning templates API doesn't rename in place and has no
// resourceVersion. The API version is negotiated (Grafana 12.4 serves only
// v0alpha1, 13 only v1beta1).

const templatesGroup = "notifications.alerting.grafana.app"

// knownTemplatesVersions, newest first.
var knownTemplatesVersions = []string{"v1beta1", "v0alpha1"}

// TemplateGroup is a notification template (a "template group" in Grafana's
// k8s API). Metadata.Name is its uid, derived by Grafana from the title.
type TemplateGroup struct {
	Metadata TemplateMetadata `json:"metadata"`
	Spec     TemplateSpec     `json:"spec"`
}

// TemplateMetadata is the k8s object metadata the provider uses.
type TemplateMetadata struct {
	Name            string            `json:"name,omitempty"`
	ResourceVersion string            `json:"resourceVersion,omitempty"`
	Annotations     map[string]string `json:"annotations,omitempty"`
}

// TemplateSpec is the template itself.
type TemplateSpec struct {
	Title   string `json:"title"`
	Content string `json:"content"`
	Kind    string `json:"kind,omitempty"`
}

func (c *Client) templatesPath(ctx context.Context) (string, error) {
	c.tmplMu.Lock()
	defer c.tmplMu.Unlock()
	if c.tmplPath != "" {
		return c.tmplPath, nil
	}
	var discovery struct {
		PreferredVersion struct {
			Version string `json:"version"`
		} `json:"preferredVersion"`
		Versions []struct {
			Version string `json:"version"`
		} `json:"versions"`
	}
	if err := c.Get(ctx, "/grafana/apis/"+templatesGroup, nil, &discovery); err != nil {
		return "", fmt.Errorf("discovering Grafana's %s API: %w", templatesGroup, err)
	}
	served := map[string]bool{}
	for _, v := range discovery.Versions {
		served[v.Version] = true
	}
	version := ""
	for _, v := range knownTemplatesVersions {
		if served[v] {
			version = v
			break
		}
	}
	if version == "" {
		version = discovery.PreferredVersion.Version
	}
	if version == "" {
		return "", fmt.Errorf("grafana doesn't serve the %s API that notification templates need", templatesGroup)
	}
	c.tmplPath = "/grafana/apis/" + templatesGroup + "/" + version + "/namespaces/default/templategroups"
	return c.tmplPath, nil
}

// ListTemplates returns every notification template.
func (c *Client) ListTemplates(ctx context.Context) ([]TemplateGroup, error) {
	p, err := c.templatesPath(ctx)
	if err != nil {
		return nil, err
	}
	var out struct {
		Items []TemplateGroup `json:"items"`
	}
	if err := c.Get(ctx, p, nil, &out); err != nil {
		return nil, err
	}
	return out.Items, nil
}

// GetTemplate returns a template by uid (404 → IsNotFound).
func (c *Client) GetTemplate(ctx context.Context, uid string) (*TemplateGroup, error) {
	p, err := c.templatesPath(ctx)
	if err != nil {
		return nil, err
	}
	var out TemplateGroup
	if err := c.Get(ctx, p+"/"+url.PathEscape(uid), nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// FindTemplateByTitle returns the template with that title, or nil.
func (c *Client) FindTemplateByTitle(ctx context.Context, title string) (*TemplateGroup, error) {
	all, err := c.ListTemplates(ctx)
	if err != nil {
		return nil, err
	}
	for i := range all {
		if all[i].Spec.Title == title {
			return &all[i], nil
		}
	}
	return nil, nil
}

// CreateTemplate creates a template. Grafana derives the uid from the title
// and rejects a caller-supplied one.
func (c *Client) CreateTemplate(ctx context.Context, title, content string) (*TemplateGroup, error) {
	p, err := c.templatesPath(ctx)
	if err != nil {
		return nil, err
	}
	var out TemplateGroup
	body := map[string]any{"metadata": map[string]any{}, "spec": TemplateSpec{Title: title, Content: content}}
	if err := c.Post(ctx, p, body, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// UpdateTemplate writes a template: PUT to the current uid with the new
// title renames it in place. Never retried automatically: a rename changes
// the uid, so a retry after a lost response would target a uid that no
// longer exists. Callers reconcile ambiguous failures by title.
func (c *Client) UpdateTemplate(ctx context.Context, uid, resourceVersion, title, content string) (*TemplateGroup, error) {
	p, err := c.templatesPath(ctx)
	if err != nil {
		return nil, err
	}
	var out TemplateGroup
	body := TemplateGroup{
		Metadata: TemplateMetadata{Name: uid, ResourceVersion: resourceVersion},
		Spec:     TemplateSpec{Title: title, Content: content},
	}
	if err := c.DoOnce(ctx, "PUT", p+"/"+url.PathEscape(uid), nil, body, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// DeleteTemplate deletes a template.
func (c *Client) DeleteTemplate(ctx context.Context, uid string) error {
	p, err := c.templatesPath(ctx)
	if err != nil {
		return err
	}
	return c.Delete(ctx, p+"/"+url.PathEscape(uid))
}
