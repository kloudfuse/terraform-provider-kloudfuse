package provider

import (
	"encoding/json"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

// The fake's APM side: trace-query-service's services query (as the UI
// sends it to /v1/trace/query) and the UI's platform config.

type fakeAPM struct {
	services        []client.APMService
	nativeHistogram bool
	// configMissing answers conf/config.json with 404.
	configMissing bool
	// servicesQueries counts services queries.
	servicesQueries int
	// lastDurationSecs is the last services query's durationSecs.
	lastDurationSecs int
}

func (f *fakeUMS) apm() *fakeAPM {
	if f.apmState == nil {
		f.apmState = &fakeAPM{services: []client.APMService{
			{Name: "checkout", Hash: "h-checkout-prod", KfType: "service", Labels: map[string]string{"cluster": "east", "namespace": "prod"}},
			{Name: "checkout", Hash: "h-checkout-dev", KfType: "service", Labels: map[string]string{"cluster": "east", "namespace": "dev"}},
			{Name: "payments", Hash: "h-payments", KfType: "service", Labels: map[string]string{}},
		}}
	}
	return f.apmState
}

// withAPM runs fn on the fake's APM state under the lock.
func (f *fakeUMS) withAPM(fn func(a *fakeAPM)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f.apm())
}

var durationSecsRE = regexp.MustCompile(`durationSecs: (\d+)`)

func (f *fakeUMS) serveTraceQuery(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Query string `json:"query"`
	}
	if !decodeBody(r, &body) {
		writeJSON(w, http.StatusOK, map[string]any{"errors": []map[string]string{{"message": "bad body"}}})
		return
	}
	if strings.Contains(body.Query, "SLO(") || strings.Contains(body.Query, "listSLOs") {
		f.serveSLOQuery(w, r, body.Query)
		return
	}
	if !strings.Contains(body.Query, "services(") || !strings.Contains(body.Query, `kfSource: "apm"`) {
		writeJSON(w, http.StatusOK, map[string]any{"errors": []map[string]string{{"message": "unexpected query: " + body.Query}}})
		return
	}
	dur := durationSecsRE.FindStringSubmatch(body.Query)
	if dur == nil {
		writeJSON(w, http.StatusOK, map[string]any{"errors": []map[string]string{{"message": "no durationSecs: " + body.Query}}})
		return
	}
	a := f.apm()
	a.servicesQueries++
	a.lastDurationSecs, _ = strconv.Atoi(dur[1])
	// As trace-query-service: services and databases unless kfType narrows it.
	onlyServices := strings.Contains(body.Query, `service: { kfType: "service" }`)
	var data []map[string]any
	for _, s := range a.services {
		if onlyServices && s.KfType != "service" {
			continue
		}
		labels := map[string]any{}
		for k, v := range s.Labels {
			labels[k] = v
		}
		data = append(data, map[string]any{"name": s.Name, "hash": s.Hash, "kfType": s.KfType, "labels": labels})
	}
	if len(data) == 0 {
		// As trace-query-service answers when no service reported.
		writeJSON(w, http.StatusOK, map[string]any{"data": map[string]any{"services": nil},
			"errors": []map[string]string{{"message": "No services found"}}})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": map[string]any{"services": map[string]any{"data": data}}})
}

func (f *fakeUMS) servePlatformConfig(w http.ResponseWriter) {
	a := f.apm()
	if a.configMissing {
		http.Error(w, "404 page not found", http.StatusNotFound)
		return
	}
	b, _ := json.Marshal(map[string]any{"apm": map[string]any{"useNativeHistogram": a.nativeHistogram}})
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(b)
}
