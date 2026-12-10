package alerts

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// Logs is the logs stream: a FuseQL query on KfuseQLDatasource. Detection
// is a pipe stage appended to the query (firebird's buildLogsOutlierExpr,
// buildLogsAnomalyExpr and buildLogsForecastExpr), and `timeslice auto` is
// baked to the bucket the rule's window calls for. LogQL rules, which the
// Kloudfuse editor can't edit, aren't supported.
type Logs struct {
	Query string
}

// logsBand is the band the editor carries, unedited, into the logs outlier
// and anomaly stages (its INITIAL_VALUES.band).
const logsBand = "3"

// RuleType implements Stream.
func (Logs) RuleType() string { return "logs" }

// DatasourceName implements Stream (firebird's KFUSE_DATASOURCE_NAMES.kfuseql).
func (Logs) DatasourceName() string { return "KfuseQLDatasource" }

// StoredDatasourceType implements Stream: a logs rule stores the resolved
// datasource's real type (firebird's storedDatasourceType).
func (Logs) StoredDatasourceType(resolved string) string { return resolved }

// SupportsDefaultZero implements Stream: "Evaluate as zero" is metrics only.
func (Logs) SupportsDefaultZero(string) bool { return false }

// IntervalSecs implements Stream (firebird's alertRuleIntervalSecs, logs).
func (Logs) IntervalSecs(s *Spec, minStepSecs int64) int64 {
	d := s.Detection
	switch {
	case d.Type == TypeForecast && d.Algorithm == ForecastSeasonal:
		return max(seasonalIntervalSecs(d), minStepSecs)
	case d.Type == TypeForecast:
		return alertQueryIntervalSecs(forToSeconds(d.Duration), minStepSecs)
	}
	return alertQueryIntervalSecs(queryLookbackSeconds(s.Window), minStepSecs)
}

// cadenceStepSecs is the outlier and anomaly stages' step: the rule's own
// evaluation cadence, as the editor uses it.
func cadenceStepSecs(s *Spec) int64 {
	if secs := durationToSeconds(s.EvaluateEvery); secs > 0 {
		return secs
	}
	return 60
}

// logsColumn is the column the detection stage reads, _count when the
// aggregation names none.
func logsColumn(expr string) string {
	if c := aggregationColumn(expr); c != "" {
		return c
	}
	return "_count"
}

// BuildLogsOutlierExpr is firebird's buildLogsOutlierExpr.
func BuildLogsOutlierExpr(expr, algorithm, tolerance, band string, stepSecs int64) string {
	if expr == "" {
		return ""
	}
	return fmt.Sprintf("%s | outlier (%s) by %ds, model=%s, eps=%s, band=%s", expr, logsColumn(expr), stepSecs, strings.ToLower(algorithm), tolerance, band)
}

// BuildLogsAnomalyExpr is firebird's buildLogsAnomalyExpr for the models
// alerts offer (basic, agile).
func BuildLogsAnomalyExpr(expr, algorithm, bounds, window, band string, stepSecs int64) string {
	if expr == "" {
		return ""
	}
	col := logsColumn(expr)
	switch algorithm {
	case AnomalyBasic:
		return fmt.Sprintf("%s | anomaly (%s) by %ds, model=basic, bounds=%s, window=%s, band=%s", expr, col, stepSecs, bounds, window, band)
	case AnomalyAgile:
		return fmt.Sprintf("%s | anomaly (%s) by %ds, model=agile, bounds=%s, band=%s", expr, col, stepSecs, bounds, band)
	}
	return expr
}

// BuildLogsForecastExpr is firebird's buildLogsForecastExpr for alerts: the
// band follows the operator (gt: 4, else 5).
func BuildLogsForecastExpr(expr, algorithm, duration, seasonality, operator string, stepSecs int64) string {
	if expr == "" {
		return ""
	}
	col := logsColumn(expr)
	band := "5"
	if operator == OpGT {
		band = "4"
	}
	switch algorithm {
	case ForecastLinear:
		return fmt.Sprintf("%s | predict (%s) by %ds, model=linear, forecast=%s, band=%s", expr, col, stepSecs, duration, band)
	case ForecastSeasonal:
		if seasonality == "" {
			seasonality = Daily
		}
		return fmt.Sprintf("%s | predict (%s) by %ds, model=seasonal, seasonality=%s, forecast=%s, band=%s", expr, col, stepSecs, seasonality, duration, band)
	}
	return expr
}

// Expr implements Stream (firebird's buildStoredAlertExpr, logs).
func (l Logs) Expr(s *Spec, intervalSecs int64) (string, error) {
	d := s.Detection
	expr := l.Query
	switch d.Type {
	case TypeOutliers:
		expr = BuildLogsOutlierExpr(l.Query, "DBSCAN", d.Tolerance, logsBand, cadenceStepSecs(s))
	case TypeAnomaly:
		expr = BuildLogsAnomalyExpr(l.Query, d.Algorithm, d.Bound, d.AnomalyWindow, logsBand, cadenceStepSecs(s))
	case TypeForecast:
		expr = BuildLogsForecastExpr(l.Query, d.Algorithm, d.Duration, d.Seasonality, s.Condition.Operator, intervalSecs)
	case TypeChange:
		return "", fmt.Errorf("logs alerts have no change detection")
	}
	return bakeAutoRollup(expr, s.Window), nil
}

// ExtraAnnotations implements Stream: extraData, the query the editors
// reopen (firebird's buildLogsAlertExtraData), with `timeslice auto` kept.
func (l Logs) ExtraAnnotations(*Spec) map[string]string {
	return map[string]string{"extraData": buildLogsExtraData(l.Query)}
}

// logsExtraDataQuery is logsAlertExtraDataQuery, in its key order.
type logsExtraDataQuery struct {
	Expr                    string         `json:"expr"`
	Filters                 []any          `json:"filters"`
	FiltersState            map[string]any `json:"filtersState"`
	Functions               []any          `json:"functions"`
	FuseQL                  string         `json:"fuseql"`
	IsActive                bool           `json:"isActive"`
	Limit                   logsLimit      `json:"limit"`
	Metric                  string         `json:"metric"`
	NormalizeFunction       string         `json:"normalizeFunction"`
	QueryKey                string         `json:"queryKey"`
	RangeAggregate          string         `json:"rangeAggregate"`
	RangeAggregateExclude   bool           `json:"rangeAggregateExclude"`
	RangeAggregateGrouping  []any          `json:"rangeAggregateGrouping"`
	RefID                   string         `json:"refId"`
	ShowInput               bool           `json:"showInput"`
	Step                    string         `json:"step"`
	VectorAggregate         string         `json:"vectorAggregate"`
	VectorAggregateExclude  bool           `json:"vectorAggregateExclude"`
	VectorAggregateGrouping []any          `json:"vectorAggregateGrouping"`
}

type logsLimit struct {
	Count     string `json:"count"`
	Direction string `json:"direction"`
}

type logsExtraData struct {
	Formulas      []any                `json:"formulas"`
	Queries       []logsExtraDataQuery `json:"queries"`
	QueryKey      string               `json:"queryKey"`
	QueryLangType string               `json:"queryLangType"`
	QueryType     string               `json:"queryType"`
}

// logsQueryLangType is legacyLogsQueryLangType("kfuseql").
const logsQueryLangType = "advanced_kfuseql_search"

func buildLogsExtraData(expr string) string {
	v := logsExtraData{
		Formulas: []any{},
		Queries: []logsExtraDataQuery{{
			Expr: expr, Filters: []any{}, FiltersState: map[string]any{"state": []any{}}, Functions: []any{},
			FuseQL: expr, IsActive: true, Limit: logsLimit{Count: "10", Direction: "topk"}, Metric: "*",
			NormalizeFunction: "number", QueryKey: "a", RangeAggregate: "count_over_time",
			RangeAggregateGrouping: []any{}, RefID: "A", VectorAggregate: "count", VectorAggregateGrouping: []any{},
		}},
		QueryKey:      "Query (a)",
		QueryLangType: logsQueryLangType,
		QueryType:     "query",
	}
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false) // as JSON.stringify
	_ = enc.Encode(v)
	return unescapeLineSeparators(strings.TrimSuffix(b.String(), "\n"))
}

// unescapeLineSeparators undoes the one escape Go's encoder adds that
// JSON.stringify doesn't: U+2028 and U+2029 as \u2028 / \u2029. Only real
// escapes are replaced (an odd run of backslashes before the u), not text
// that spells them out (encoded as \\u2028).
func unescapeLineSeparators(s string) string {
	if !strings.Contains(s, `\u202`) {
		return s
	}
	var b strings.Builder
	backslashes := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '\\' {
			backslashes++
			if backslashes%2 == 1 && i+5 < len(s) && (s[i+1:i+6] == "u2028" || s[i+1:i+6] == "u2029") {
				if s[i+5] == '8' {
					b.WriteString("\u2028")
				} else {
					b.WriteString("\u2029")
				}
				i += 5
				backslashes = 0
				continue
			}
		} else {
			backslashes = 0
		}
		b.WriteByte(c)
	}
	return b.String()
}

// Validate implements Stream. FuseQL syntax isn't checked here: Grafana or
// the logs query service reports it when the rule is written or evaluated.
func (l Logs) Validate(s *Spec) []error {
	var errs []error
	d := s.Detection
	if strings.TrimSpace(l.Query) == "" {
		return []error{fmt.Errorf("logs.query: the query is empty")}
	}
	if hasLegacyEscape(l.Query) {
		errs = append(errs, fmt.Errorf("logs.query: a backslash outside quotes is the escaped form older Kloudfuse UIs stored; write the query unescaped"))
	}
	switch d.Type {
	case TypeChange:
		errs = append(errs, fmt.Errorf("change: logs alerts offer threshold, outliers, forecast and anomaly detection"))
	case TypeAnomaly:
		if d.Algorithm != AnomalyBasic && d.Algorithm != AnomalyAgile {
			errs = append(errs, fmt.Errorf("anomaly.algorithm: logs alerts offer the basic and agile algorithms"))
		}
	}
	if d.Type != TypeThreshold && d.Type != "" && !stageSurvives(l.Query) {
		errs = append(errs, fmt.Errorf("logs.query: the query ends in a comment (or an unclosed quote), which would hide the %s stage appended after it; remove the comment", d.Type))
	}
	if holdsDetectionStage(l.Query) {
		errs = append(errs, fmt.Errorf("logs.query: the query holds a detection stage (outlier, anomaly or predict); give the base query and choose detection with an outliers, forecast or anomaly block"))
	}
	return errs
}

// --- import ---

var (
	logsOutlierStage  = regexp.MustCompile(`^outlier \((.+)\) by (\d+)s, model=dbscan, eps=([^,\s]+), band=(\S+)$`)
	logsBasicStage    = regexp.MustCompile(`^anomaly \((.+)\) by (\d+)s, model=basic, bounds=([^,\s]+), window=([^,\s]+), band=(\S+)$`)
	logsAgileStage    = regexp.MustCompile(`^anomaly \((.+)\) by (\d+)s, model=agile, bounds=([^,\s]+), band=(\S+)$`)
	logsLinearStage   = regexp.MustCompile(`^predict \((.+)\) by (\d+)s, model=linear, forecast=([^,\s]+), band=(\S+)$`)
	logsSeasonalStage = regexp.MustCompile(`^predict \((.+)\) by (\d+)s, model=seasonal, seasonality=([^,\s]+), forecast=([^,\s]+), band=(\S+)$`)
)

// splitLogsDetection splits a stored logs query at its last stage: the base
// before " | " and the stage after it.
func splitLogsDetection(expr string) (base, stage string, ok bool) {
	last := -1
	for _, t := range lexFuseQL(expr) {
		if t.kind == fusePipe {
			last = t.start
		}
	}
	if last < 0 {
		return "", "", false
	}
	return strings.TrimRight(expr[:last], " "), strings.TrimSpace(expr[last+1:]), true
}

// logsQueryLang reads extraData's queryLangType ("" when absent).
func logsQueryLang(ann map[string]string) (lang, base string) {
	var extra struct {
		QueryLangType string `json:"queryLangType"`
		Queries       []struct {
			Expr   string `json:"expr"`
			FuseQL string `json:"fuseql"`
		} `json:"queries"`
	}
	if json.Unmarshal([]byte(ann["extraData"]), &extra) != nil {
		return "", ""
	}
	if len(extra.Queries) > 0 {
		base = extra.Queries[0].Expr
		if base == "" {
			base = extra.Queries[0].FuseQL
		}
	}
	return extra.QueryLangType, base
}

// readLogs reads a logs rule's base query and detection settings. step is
// query A's step and minStep the datasource's.
// A LogQL rule is an error: no setting of this provider writes one.
func readLogs(s *Spec, ann map[string]string, expr string, step, minStep int64) ([]string, error) {
	lang, extraBase := logsQueryLang(ann)
	if lang == "logql" || ann["logQL"] != "" {
		return nil, errors.New("it is a LogQL alert; the Kloudfuse alert editor no longer edits LogQL alerts, and the provider manages FuseQL logs alerts only")
	}
	d := &s.Detection
	storedBase := expr
	var problems []string
	if d.Type != TypeThreshold {
		base, stage, ok := splitLogsDetection(expr)
		if !ok {
			return []string{d.Type + ": query A has no detection stage"}, nil
		}
		storedBase = base
		switch d.Type {
		case TypeOutliers:
			if m := logsOutlierStage.FindStringSubmatch(stage); m != nil {
				d.Tolerance = m[3]
			} else {
				problems = append(problems, "outliers: query A doesn't end in the outlier stage the editor writes")
			}
		case TypeAnomaly:
			if m := logsBasicStage.FindStringSubmatch(stage); m != nil {
				d.Algorithm, d.Bound, d.AnomalyWindow = AnomalyBasic, m[3], m[4]
			} else if m := logsAgileStage.FindStringSubmatch(stage); m != nil {
				d.Algorithm, d.Bound = AnomalyAgile, m[3]
			} else {
				problems = append(problems, "anomaly: query A doesn't end in an anomaly stage the editor writes")
			}
			d.Band = BandBoth
		case TypeForecast:
			if m := logsLinearStage.FindStringSubmatch(stage); m != nil {
				d.Algorithm, d.Duration = ForecastLinear, m[3]
			} else if m := logsSeasonalStage.FindStringSubmatch(stage); m != nil {
				d.Algorithm, d.Seasonality, d.Duration = ForecastSeasonal, m[3], m[4]
				d.Interval = seasonalIntervalFor(d.Seasonality, step, minStep)
			} else {
				problems = append(problems, "forecast: query A doesn't end in a predict stage the editor writes")
			}
		case TypeChange:
			problems = append(problems, "change: logs alerts have no change detection")
		}
	}
	// The editors reopen the query from extraData, which keeps `timeslice auto`.
	base := storedBase
	if extraBase != "" {
		base = extraBase
	}
	s.Stream = Logs{Query: base}
	return problems, nil
}

// seasonalIntervalFor is the interval option a logs seasonal forecast's step
// came from (the step is never under the datasource's minimum), "" for the
// default.
func seasonalIntervalFor(seasonality string, step, minStep int64) string {
	iv, ok := seasonalForecastIntervals[seasonality]
	if !ok || max(iv.def, minStep) == step {
		return ""
	}
	for _, o := range iv.options {
		if max(o, minStep) == step {
			return secondsLabel(o)
		}
	}
	return ""
}

// StreamFor returns the (empty) stream of a ruleType annotation, nil for
// streams this package doesn't write.
func StreamFor(ruleType string) Stream {
	switch ruleType {
	case "metrics":
		return Metrics{}
	case "logs":
		return Logs{}
	case "apm":
		return APM{}
	case "events":
		return Events{}
	case "traces":
		return Traces{}
	case "rum":
		return Rum{}
	}
	return nil
}

// QueryDatasourceUID is the datasource uid of a rule's query A.
func QueryDatasourceUID(r Rule) string {
	if q := r.query("A"); q != nil {
		return q.DatasourceUID
	}
	return ""
}
