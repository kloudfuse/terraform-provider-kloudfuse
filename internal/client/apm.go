package client

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

// APMService is one APM service as trace-query-service lists it: its name,
// the labels that identify it among same-named services, and its hash.
type APMService struct {
	Name   string            `json:"name"`
	Hash   string            `json:"hash"`
	KfType string            `json:"kfType"`
	Labels map[string]string `json:"labels"`
}

// APMServicesWindow is how far back the service list looks by default, as
// the Kloudfuse alert editor's picker does.
const APMServicesWindow = time.Hour

// noServicesFound is trace-query-service's answer when no service reported.
const noServicesFound = "No services found"

// ListAPMServices returns the APM services (not the traced databases, which
// the same query lists unless kfType narrows it) that reported in the
// window before now (trace-query-service's services query at
// /v1/trace/query, as the UI reads it), sorted by name then hash. None
// reported is an empty list.
func (c *Client) ListAPMServices(ctx context.Context, now time.Time, window time.Duration) ([]APMService, error) {
	query := fmt.Sprintf(`{ services(durationSecs: %d, kfSource: "apm", timestamp: %q, service: { kfType: "service" }) { data { hash kfType labels name } } }`,
		int(window.Seconds()), now.UTC().Format(time.RFC3339))
	var out struct {
		Data struct {
			Services struct {
				Data []struct {
					Name   string         `json:"name"`
					Hash   string         `json:"hash"`
					KfType string         `json:"kfType"`
					Labels map[string]any `json:"labels"`
				} `json:"data"`
			} `json:"services"`
		} `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := c.DoReadPost(ctx, "/v1/trace/query", map[string]string{"query": query}, &out); err != nil {
		return nil, err
	}
	if len(out.Errors) > 0 {
		// trace-query-service reports an empty result as this error.
		if strings.EqualFold(strings.TrimSpace(out.Errors[0].Message), noServicesFound) {
			return nil, nil
		}
		return nil, errors.New(out.Errors[0].Message)
	}
	var services []APMService
	for _, s := range out.Data.Services.Data {
		if s.Name == "" || s.Hash == "" {
			continue // not selectable in the editor either
		}
		if s.KfType != "" && s.KfType != "service" {
			continue // a database entity
		}
		labels := map[string]string{}
		for k, v := range s.Labels {
			if v == nil {
				labels[k] = ""
			} else {
				labels[k] = fmt.Sprint(v)
			}
		}
		services = append(services, APMService{Name: s.Name, Hash: s.Hash, KfType: s.KfType, Labels: labels})
	}
	sort.Slice(services, func(i, j int) bool {
		if services[i].Name != services[j].Name {
			return services[i].Name < services[j].Name
		}
		return services[i].Hash < services[j].Hash
	})
	return services, nil
}

// NativeHistogram reports the install's apm.useNativeHistogram (the UI's
// platform config, conf/config.json), which selects the latency histogram
// family APM queries read. Cached for the provider run.
func (c *Client) NativeHistogram(ctx context.Context) (bool, error) {
	c.dsMu.Lock()
	defer c.dsMu.Unlock()
	if c.nativeHistogram != nil {
		return *c.nativeHistogram, nil
	}
	var cfg struct {
		APM struct {
			UseNativeHistogram bool `json:"useNativeHistogram"`
		} `json:"apm"`
	}
	if err := c.Get(ctx, "/conf/config.json", nil, &cfg); err != nil {
		return false, fmt.Errorf("reading the platform config (conf/config.json) for apm.useNativeHistogram: %w", err)
	}
	v := cfg.APM.UseNativeHistogram
	c.nativeHistogram = &v
	return v, nil
}
