package alerts

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// APM is the APM stream: a service KPI (request rate, errors, latency,
// apdex) composed into PromQL over the span metrics on KfuseDatasource, as
// firebird's alert editor composes it from its service and KPI pickers
// (apmAlertExpr in src/domains/apm/kpiQueries.ts), with the extraData
// annotation legacy's APM editor rebuilds its form from
// (src/domains/apm/alertExtraData.ts).
type APM struct {
	Service APMService
	KPI     string
	// Filters are the extra label filters (the editor's key/value rows); an
	// empty value is kept in extraData but adds no matcher.
	Filters map[string]string
	// NativeHistogram selects the edge_latency (native) histogram family over
	// edge_latency_bucket: the cluster's apm.useNativeHistogram.
	NativeHistogram bool
}

// APMService identifies one service: its name and the labels it registered
// under (two same-named services differ in those), and its hash.
type APMService struct {
	Name   string
	Labels map[string]string
	Hash   string
}

// The KPIs an APM alert can watch, in the editor's menu order.
const (
	KPIRequestsPerSecond = "requests-per-second"
	KPIErrorsPerSecond   = "errors-per-second"
	KPIErrorPercent      = "error-percent"
	KPIApdex             = "apdex"
)

// APMKPIs lists them (firebird's APM_ALERT_KPIS).
var APMKPIs = []string{
	KPIRequestsPerSecond, KPIErrorsPerSecond, KPIErrorPercent,
	"latency-p50", "latency-p75", "latency-p90", "latency-p95", "latency-p99",
	"latency-avg", "latency-min", "latency-max", KPIApdex,
}

// apmTriggerTypes is extraData's vocabulary (KPI_TO_TRIGGER); errors/s has none.
var apmTriggerTypes = map[string]string{
	KPIApdex: "apdex", KPIErrorPercent: "ErrorRate", "latency-avg": "avg", "latency-max": "max", "latency-min": "min",
	"latency-p50": "p50", "latency-p75": "p75", "latency-p90": "p90", "latency-p95": "p95", "latency-p99": "p99",
	KPIRequestsPerSecond: "RequestPerSecond",
}

var validLabelName = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

// RuleType implements Stream.
func (APM) RuleType() string { return "apm" }

// DatasourceName implements Stream.
func (APM) DatasourceName() string { return "KfuseDatasource" }

// StoredDatasourceType implements Stream.
func (APM) StoredDatasourceType(string) string { return "prometheus" }

// SupportsDefaultZero implements Stream: "Evaluate as zero" is metrics only.
func (APM) SupportsDefaultZero(string) bool { return false }

// IntervalSecs implements Stream: as for metrics.
func (APM) IntervalSecs(s *Spec, minStepSecs int64) int64 {
	return Metrics{}.IntervalSecs(s, minStepSecs)
}

// apmScrapeSecs and apmRateIntervalScrapes are rollup.ts's SCRAPE_SECONDS
// and DEFAULT_RATE_INTERVAL_SCRAPES.
const (
	apmScrapeSecs          = 15
	apmRateIntervalScrapes = 8
)

// apmRateWindowSecs is rateIntervalSeconds(every): the rule's rate window.
func apmRateWindowSecs(everySecs int64) int64 {
	return max(everySecs+apmScrapeSecs, apmRateIntervalScrapes*apmScrapeSecs)
}

// escapeLabelValue escapes a PromQL string literal's content.
func escapeLabelValue(v string) string {
	return strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`, "\r", `\r`, "\t", `\t`).Replace(v)
}

// sortedFilterKeys is the order filters are written in: by key.
func sortedFilterKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// serviceLabelNames are the service's valid label names, in key order.
func serviceLabelNames(labels map[string]string) []string {
	var out []string
	for _, k := range sortedFilterKeys(labels) {
		if validLabelName.MatchString(k) {
			out = append(out, k)
		}
	}
	return out
}

// selector is the matcher list the KPI queries filter on (buildFilters with
// kf_source="apm", spanTypeScope all, service_name, the service's labels
// with empty values kept, then the extra filters with empty values dropped).
func (a APM) selector() string {
	// Escaped, unlike firebird's buildFilters, which writes the name raw: a
	// quote there makes a query that doesn't parse (the editor refuses to
	// save it) and a backslash reads as an escape (`\b` matches a different
	// service). For every name without either, the two are identical.
	parts := []string{`kf_source="apm"`, `service_name="` + escapeLabelValue(a.Service.Name) + `"`}
	for _, k := range serviceLabelNames(a.Service.Labels) {
		parts = append(parts, k+`="`+escapeLabelValue(a.Service.Labels[k])+`"`)
	}
	for _, k := range sortedFilterKeys(a.Filters) {
		if v := a.Filters[k]; v != "" && validLabelName.MatchString(k) {
			parts = append(parts, k+`="`+escapeLabelValue(v)+`"`)
		}
	}
	return strings.Join(parts, ", ")
}

// KPIExpr is the query for the KPI (firebird's apmAlertExpr).
func (a APM) KPIExpr(everySecs int64) (string, error) {
	if a.Service.Name == "" {
		return "", fmt.Errorf("the service has no name")
	}
	f := a.selector()
	groupBy := strings.Join(append([]string{"service_name"}, serviceLabelNames(a.Service.Labels)...), ", ")
	win := fmt.Sprintf("%ds", apmRateWindowSecs(everySecs))
	latency := "edge_latency_bucket"
	if a.NativeHistogram {
		latency = "edge_latency"
	}
	errF := `error="true", ` + f
	noErrF := `error!="true", ` + f
	count := func(filters string) string {
		return fmt.Sprintf("sum by (%s) (rate(edge_latency_count{%s}[%s]))", groupBy, filters, win)
	}
	quantile := func(q string) string {
		return fmt.Sprintf("histogram_quantile(%s, sum(rate(%s{%s}[%s])) by (%s, le))", q, latency, f, win, groupBy)
	}
	switch a.KPI {
	case KPIRequestsPerSecond:
		return count(f), nil
	case KPIErrorsPerSecond:
		return fmt.Sprintf("(%s) OR (%s * 0)", count(errF), count(f)), nil
	case KPIErrorPercent:
		return fmt.Sprintf("(%s OR %s * 0) * 100 / %s", count(errF), count(f), count(f)), nil
	case "latency-p50":
		return quantile("0.50"), nil
	case "latency-p75":
		return quantile("0.75"), nil
	case "latency-p90":
		return quantile("0.90"), nil
	case "latency-p95":
		return quantile("0.95"), nil
	case "latency-p99":
		return quantile("0.99"), nil
	case "latency-avg":
		return fmt.Sprintf("sum by (%s) (rate(edge_latency_sum{%s}[%s])) / %s", groupBy, f, win, count(f)), nil
	case "latency-min":
		return fmt.Sprintf("min by (%s) (min_over_time(edge_latency_min{%s}[%s]))", groupBy, f, win), nil
	case "latency-max":
		return fmt.Sprintf("max by (%s) (max_over_time(edge_latency_max{%s}[%s]))", groupBy, f, win), nil
	case KPIApdex:
		increase := func(metric, filters string) string {
			return fmt.Sprintf("sum by (%s) (increase(%s{%s}[%s]))", groupBy, metric, filters, win)
		}
		if a.NativeHistogram {
			satisfied := fmt.Sprintf("histogram_fraction(0, 500, %s)", increase("edge_latency", noErrF))
			tolerable := fmt.Sprintf("histogram_fraction(500, 2000, %s)", increase("edge_latency", noErrF))
			return fmt.Sprintf("((%s + 0.5 * %s) * %s) / %s", satisfied, tolerable, increase("edge_latency_count", noErrF), increase("edge_latency_count", f)), nil
		}
		return fmt.Sprintf("(%s + %s) / (2 * %s)",
			increase("edge_latency_bucket", `le="2000", `+noErrF), increase("edge_latency_bucket", `le="500", `+noErrF),
			increase("edge_latency_count", f)), nil
	}
	return "", fmt.Errorf("unknown APM KPI %q", a.KPI)
}

// everySecsOf is the cadence the rate window is sized from (60s when unset).
func everySecsOf(s *Spec) int64 {
	if secs := durationToSeconds(s.EvaluateEvery); secs > 0 {
		return secs
	}
	return 60
}

// Expr implements Stream: the KPI query, wrapped for anomaly detection.
func (a APM) Expr(s *Spec, intervalSecs int64) (string, error) {
	expr, err := a.KPIExpr(everySecsOf(s))
	if err != nil {
		return "", err
	}
	d := s.Detection
	if d.Type == TypeAnomaly {
		return BuildMetricsAnomalyExpr(expr, d.Algorithm, d.Band, d.Bound, d.AnomalyWindow,
			seasonalitySecs[d.Seasonality], seasonalityOrdinal[d.Seasonality], intervalSecs), nil
	}
	return expr, nil
}

// apmExtraData is buildApmAlertExtraData, in its key order.
type apmExtraData struct {
	APMTriggerType   string            `json:"apmTriggerType"`
	AdditionalLabels []string          `json:"additionalLabels"`
	ServiceName      string            `json:"serviceName"`
	UniqueLabels     map[string]string `json:"uniqueLabels"`
	ServiceHash      string            `json:"serviceHash"`
}

// ExtraAnnotations implements Stream: extraData, which the editors reopen
// the pickers from. A KPI without a trigger code (errors/s) gets none, as
// in the editor.
func (a APM) ExtraAnnotations(*Spec) map[string]string {
	trigger, ok := apmTriggerTypes[a.KPI]
	if !ok {
		return nil
	}
	extra := apmExtraData{APMTriggerType: trigger, AdditionalLabels: []string{}, ServiceName: a.Service.Name,
		UniqueLabels: a.Service.Labels, ServiceHash: a.Service.Hash}
	if extra.UniqueLabels == nil {
		extra.UniqueLabels = map[string]string{}
	}
	for _, k := range sortedFilterKeys(a.Filters) {
		if k != "" {
			extra.AdditionalLabels = append(extra.AdditionalLabels, k+`="`+a.Filters[k]+`"`)
		}
	}
	return map[string]string{"extraData": jsonStringify(extra)}
}

// jsonStringify encodes v as JSON.stringify does.
func jsonStringify(v any) string {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
	return unescapeLineSeparators(strings.TrimSuffix(b.String(), "\n"))
}

// UsesHistogramFamily reports whether the KPI's query depends on the
// latency histogram family (native or classic): the latency quantiles and
// apdex. The others read edge_latency_count/_sum/_min/_max either way.
func UsesHistogramFamily(kpi string) bool {
	return kpi == KPIApdex || strings.HasPrefix(kpi, "latency-p")
}

// APMKPIOf is the KPI an APM rule's extraData names, "" when none.
func APMKPIOf(r Rule) string {
	var extra struct {
		APMTriggerType string `json:"apmTriggerType"`
	}
	if json.Unmarshal([]byte(r.Annotations["extraData"]), &extra) != nil {
		return ""
	}
	for k, t := range apmTriggerTypes {
		if t == extra.APMTriggerType {
			return k
		}
	}
	return ""
}

// HasExtraData reports whether the KPI's rules carry extraData (and so can
// be reopened in the editors' pickers, and imported).
func HasExtraData(kpi string) bool { _, ok := apmTriggerTypes[kpi]; return ok }

// Validate implements Stream: what the editor refuses.
func (a APM) Validate(s *Spec) []error {
	var errs []error
	add := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }
	d, c := s.Detection, s.Condition
	if a.Service.Name == "" {
		add("apm.service: the service needs a name")
	}
	if !contains(APMKPIs, a.KPI) {
		add("apm.kpi: must be one of %v", APMKPIs)
	}
	for _, k := range sortedFilterKeys(a.Filters) {
		if !validLabelName.MatchString(k) {
			add("apm.filters: %q isn't a valid label name (letters, digits and underscores, not starting with a digit)", k)
		}
	}
	// The editor's query drops a label it can't match on while its extraData
	// keeps it, which would match more than this service.
	for _, k := range sortedFilterKeys(a.Service.Labels) {
		if !validLabelName.MatchString(k) {
			add("apm.service: label %q isn't a valid label name (letters, digits and underscores, not starting with a digit), so the alert couldn't match on it", k)
		}
	}
	if d.Type != TypeThreshold && d.Type != TypeAnomaly {
		add("%s: APM alerts offer threshold and anomaly detection", d.Type)
	}
	if d.Type == TypeThreshold && c.Reducer == "last" {
		add("condition.reducer: \"last\" never fires on APM data, which lands about a minute late; use \"max\" or \"min\"")
	}
	if d.Type == TypeThreshold && a.KPI == KPIApdex {
		inRange := func(name string, v *float64) {
			if v != nil && (*v < 0 || *v > 1) {
				add("%s: an apdex threshold must be between 0 and 1", name)
			}
		}
		inRange("condition.threshold", c.Threshold)
		inRange("condition.recovery_threshold", c.Recovery)
		if s.Warning != nil {
			inRange("warning.threshold", &s.Warning.Threshold)
			inRange("warning.recovery_threshold", s.Warning.Recovery)
		}
	}
	return errs
}

// APMDefaultReducer is the reducer the editor ends on for an operator (it
// re-picks min for gt/gte and max for lt/lte, so the whole window must
// cross the threshold).
func APMDefaultReducer(operator string) string {
	if operator == OpLT || operator == OpLTE {
		return "max"
	}
	return "min"
}

// --- import ---

// readAPM reads an APM rule from its extraData, the only record the editors
// reopen it from. nativeHistogram is the cluster's setting, tried first.
func readAPM(s *Spec, ann map[string]string, expr string, nativeHistogram bool) ([]string, error) {
	var extra struct {
		APMTriggerType   string            `json:"apmTriggerType"`
		AdditionalLabels []string          `json:"additionalLabels"`
		ServiceName      string            `json:"serviceName"`
		UniqueLabels     map[string]string `json:"uniqueLabels"`
		ServiceHash      string            `json:"serviceHash"`
	}
	raw, ok := ann["extraData"]
	if !ok || json.Unmarshal([]byte(raw), &extra) != nil || extra.ServiceName == "" {
		return nil, fmt.Errorf("it has no readable APM extraData annotation (an errors/s alert, or one written outside the " +
			"Kloudfuse editors), so its service and KPI can't be read back; the editors open such an alert only as a raw query")
	}
	kpi := ""
	for k, t := range apmTriggerTypes {
		if t == extra.APMTriggerType {
			kpi = k
		}
	}
	if kpi == "" {
		return nil, fmt.Errorf("its APM trigger %q isn't one the editor writes", extra.APMTriggerType)
	}
	a := APM{Service: APMService{Name: extra.ServiceName, Labels: extra.UniqueLabels, Hash: extra.ServiceHash}, KPI: kpi, Filters: map[string]string{}}
	if a.Service.Labels == nil {
		a.Service.Labels = map[string]string{}
	}
	for _, l := range extra.AdditionalLabels {
		m := additionalLabelRE.FindStringSubmatch(l)
		if m == nil {
			return []string{fmt.Sprintf("apm.filters: extraData filter %q isn't name=\"value\"", l)}, nil
		}
		a.Filters[strings.TrimSpace(m[1])] = m[2]
	}
	// The cluster's histogram family first, then the other one, judged on
	// the KPI query (expr is query A without any anomaly wrapper). When
	// neither rebuilds it, FromRules reports it.
	every := everySecsOf(ptr(s.withDefaults()))
	for _, native := range []bool{nativeHistogram, !nativeHistogram} {
		a.NativeHistogram = native
		s.Stream = a
		if rebuilt, err := a.KPIExpr(every); err == nil && rebuilt == expr {
			return nil, nil
		}
	}
	a.NativeHistogram = nativeHistogram
	s.Stream = a
	return nil, nil
}

var additionalLabelRE = regexp.MustCompile(`^([^=]+)=\s*"(.*)"$`)
