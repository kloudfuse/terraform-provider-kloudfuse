// Package alerts builds Grafana alert rules exactly as the Kloudfuse alert
// editor (firebird) writes them, so a rule written by Terraform reopens in the
// editor, and reads such rules back. It holds no Terraform types.
package alerts

import (
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/prometheus/common/model"
)

// Spec is one alert as the provider's schema describes it.
type Spec struct {
	UID        string
	WarningUID string
	Title      string
	FolderUID  string
	Stream     Stream
	Detection  Detection
	Condition  Condition
	// Window is the query lookback ("Over the last"); stored as forWindow.
	Window string
	// EvaluateEvery is the rule group's interval.
	EvaluateEvery string
	NoDataState   string
	ExecErrState  string
	Warning       *Warning
	ContactPoints []string
	Labels        map[string]string
	// Annotations are the custom annotations: any key not in
	// ReservedAnnotations, carried into notifications.
	Annotations map[string]string
	Summary     string
	Description string
	RunbookURL  string
	IsPaused    bool
	// Created is the created annotation: set on create, kept on update.
	Created string
	// QueryTimestamp is the time a GraphQL stream bakes into query A (the
	// query services replace it with the evaluation's own).
	QueryTimestamp string
	// NotificationSettings is Grafana's simplified routing (a direct
	// receiver); nil routes by the contact point labels.
	NotificationSettings *NotificationSettings
	// MissingSeriesEvalsToResolve is how many evaluations a series must be
	// missing before its alert resolves; nil leaves Grafana's default.
	MissingSeriesEvalsToResolve *int64
}

// Detection is the detection method and its settings; Type threshold has none.
type Detection struct {
	Type string
	// change
	ChangeType string
	CompareTo  string
	// outliers
	Tolerance string
	// forecast and anomaly
	Algorithm   string
	Seasonality string
	// forecast
	Duration string
	Interval string // seasonal only
	// anomaly
	Bound         string
	Band          string
	AnomalyWindow string
}

// Condition is the alert condition.
type Condition struct {
	Reducer   string
	Operator  string
	Threshold *float64
	Recovery  *float64
}

// Warning is the optional warning tier, a second rule in the same group.
type Warning struct {
	Threshold     float64
	Recovery      *float64
	ContactPoints []string
}

// Datasource is the datasource a stream's rules evaluate against.
type Datasource struct {
	UID  string
	Type string
	// MinStepSecs is the datasource's minimum step (jsonData.timeInterval).
	MinStepSecs int64
}

// Stream is a query stream (metrics now; logs, APM and traces later): what
// differs between streams is the query a rule stores and the step it runs at.
type Stream interface {
	// RuleType is the ruleType annotation.
	RuleType() string
	// DatasourceName is the Grafana datasource the stream's rules use.
	DatasourceName() string
	// StoredDatasourceType is the model.datasource.type a rule stores.
	StoredDatasourceType(resolved string) string
	// SupportsDefaultZero reports whether "Evaluate as zero" applies.
	SupportsDefaultZero(alertType string) bool
	// IntervalSecs is the step the rule's query runs at.
	IntervalSecs(s *Spec, minStepSecs int64) int64
	// Expr is query A as stored.
	Expr(s *Spec, intervalSecs int64) (string, error)
	// Validate checks the stream's own settings against the spec.
	Validate(s *Spec) []error
	// ExtraAnnotations are the stream's own annotations (logs: extraData).
	ExtraAnnotations(s *Spec) map[string]string
}

// Metrics is the metrics stream: a PromQL query on KfuseDatasource.
type Metrics struct {
	Query string
}

// RuleType implements Stream.
func (Metrics) RuleType() string { return "metrics" }

// DatasourceName implements Stream (firebird's KFUSE_DATASOURCE_NAMES.prometheus).
func (Metrics) DatasourceName() string { return "KfuseDatasource" }

// StoredDatasourceType implements Stream: metrics rules store the logical type.
func (Metrics) StoredDatasourceType(string) string { return "prometheus" }

// SupportsDefaultZero implements Stream: only threshold and outliers wrap
// their query in default_zero().
func (Metrics) SupportsDefaultZero(alertType string) bool {
	return alertType == TypeThreshold || alertType == TypeOutliers
}

// IntervalSecs implements Stream (firebird's alertRuleIntervalSecs, metrics).
func (Metrics) IntervalSecs(s *Spec, minStepSecs int64) int64 {
	d := s.Detection
	switch {
	case d.Type == TypeAnomaly && d.Algorithm == AnomalyRobust:
		return max(robustAnomalyStepSecs, minStepSecs)
	case d.Type == TypeForecast && d.Algorithm == ForecastSeasonal:
		return seasonalIntervalSecs(d)
	case d.Type == TypeForecast:
		return defaultForecastIntervalSecs
	}
	return alertQueryIntervalSecs(queryLookbackSeconds(s.Window), minStepSecs)
}

// wrapped reports whether the stored query wraps the base query in a
// function (a detection method, or default_zero for "Evaluate as zero").
func (Metrics) wrapped(s *Spec) bool {
	return s.Detection.Type != TypeThreshold && s.Detection.Type != "" || s.NoDataState == EvaluateAsZero
}

// Expr implements Stream (firebird's buildStoredAlertExpr, metrics). A
// wrapped base query is trimmed: import reads the base back from the
// wrapper's argument, which has no surrounding whitespace (a heredoc's
// trailing newline would otherwise never read back).
func (m Metrics) Expr(s *Spec, intervalSecs int64) (string, error) {
	d := s.Detection
	dz := s.NoDataState == EvaluateAsZero
	if m.wrapped(s) {
		m.Query = strings.TrimSpace(m.Query)
	}
	switch d.Type {
	case TypeOutliers:
		return BuildOutlierExpr(m.Query, d.Tolerance, dz), nil
	case TypeAnomaly:
		return BuildMetricsAnomalyExpr(m.Query, d.Algorithm, d.Band, d.Bound, d.AnomalyWindow,
			seasonalitySecs[d.Seasonality], seasonalityOrdinal[d.Seasonality], intervalSecs), nil
	case TypeChange:
		if r := ChangeExprRejection(m.Query, d.CompareTo); r != "" {
			return "", errors.New(r)
		}
		return BuildChangeExpr(m.Query, d.ChangeType, d.CompareTo), nil
	case TypeForecast:
		return BuildForecastExpr(m.Query, d.Algorithm, d.Duration, seasonalityOrdinal[d.Seasonality], s.Condition.Operator), nil
	}
	return WrapDefaultZero(m.Query, dz), nil
}

// ExtraAnnotations implements Stream: a metrics rule written from one query
// has none (the editor adds extraData only for a multi-query formula).
func (Metrics) ExtraAnnotations(*Spec) map[string]string { return nil }

// Validate implements Stream.
func (m Metrics) Validate(s *Spec) []error {
	if err := CheckPromQL(m.Query); err != nil {
		return []error{fmt.Errorf("metrics.query: the query doesn't parse: %s", err)}
	}
	// The wrappers are built by text: a comment would swallow the rest of
	// the stored expression (dbscan(up # note, ...) or up # note - ...).
	if q, _ := parsePromQL(m.Query); q != nil && q.hasComment && m.wrapped(s) {
		return []error{fmt.Errorf("metrics.query: remove the # comment: %s wraps the query, and the comment would hide the rest of the stored expression", wrapperName(s))}
	}
	if s.Detection.Type == TypeChange {
		if r := ChangeExprRejection(m.Query, s.Detection.CompareTo); r != "" {
			return []error{fmt.Errorf("metrics.query: %s", r)}
		}
	}
	return nil
}

func wrapperName(s *Spec) string {
	if s.Detection.Type == TypeThreshold || s.Detection.Type == "" {
		return "no_data_state \"EvaluateAsZero\""
	}
	return s.Detection.Type + " detection"
}

func seasonalIntervalSecs(d Detection) int64 {
	iv, ok := seasonalForecastIntervals[d.Seasonality]
	if !ok {
		iv = seasonalForecastIntervals[Daily]
	}
	if d.Interval != "" {
		secs := durationToSeconds(d.Interval)
		for _, o := range iv.options {
			if o == secs {
				return secs
			}
		}
	}
	return iv.def
}

// reservedHint names the attribute that sets a reserved annotation.
var reservedHint = map[string]string{
	"summary": "; use summary", "description": "; use description", "runbook_url": "; use runbook_url",
}

// Validate checks the combinations the editor allows. Every error names the
// attribute it concerns.
func (s Spec) Validate() []error {
	s = s.withDefaults()
	var errs []error
	add := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }
	d, c := s.Detection, s.Condition
	if s.Stream == nil {
		add("exactly one stream block (metrics or logs) is required")
		return errs
	}
	errs = append(errs, s.Stream.Validate(&s)...)
	for _, k := range sortedKeys(s.Annotations) {
		switch {
		case k == "":
			add("annotations: a key can't be empty")
		case ReservedAnnotations[k]:
			add("annotations: %q is reserved: the alert editor sets it from the alert's own settings%s", k, reservedHint[k])
		}
	}

	if c.Operator != "" && !contains(Operators, c.Operator) {
		add("condition.operator: must be one of %v", Operators)
	}
	switch d.Type {
	case TypeOutliers:
		if c.Threshold != nil {
			add("condition.threshold: outliers detection has no threshold (the rule fires on the outlier mask)")
		}
	case TypeAnomaly:
		if c.Operator != OpGT {
			add("condition.operator: anomaly detection only supports \"gt\" (the threshold is the percentage of anomalous points)")
		}
		if c.Threshold == nil {
			add("condition.threshold: required (the percentage of anomalous points that fires the alert)")
		}
	default:
		if c.Threshold == nil {
			add("condition.threshold: required for %s detection", d.Type)
		}
	}
	if c.Recovery != nil && d.Type != TypeThreshold {
		add("condition.recovery_threshold: only threshold detection has a recovery threshold")
	}
	if s.NoDataState == EvaluateAsZero && !s.Stream.SupportsDefaultZero(d.Type) {
		add("no_data_state: \"EvaluateAsZero\" is only available for metrics threshold and outliers detection")
	}
	if s.Warning != nil && (d.Type != TypeThreshold || (c.Operator != OpGT && c.Operator != OpLT)) {
		add("warning: a warning tier is only available for threshold detection with operator \"gt\" or \"lt\"")
	}
	if s.Warning != nil {
		// Each becomes the label <name>="true" on the warning rule.
		for _, cp := range s.Warning.ContactPoints {
			if _, ok := s.Labels[cp]; ok {
				add("warning.contact_points: %q is also a custom label; a contact point is selected by the label %s=\"true\", which would overwrite it", cp, cp)
			}
			if cp == "kfuse_policy" || cp == "kfuse_policy_group" {
				add("warning.contact_points: %q is reserved for Kloudfuse's notification policies", cp)
			}
		}
	}
	if ns := s.NotificationSettings; ns != nil {
		if strings.TrimSpace(ns.Receiver) == "" {
			add("notification_settings.receiver: required")
		}
		if contains(s.ContactPoints, ns.Receiver) {
			add("notification_settings.receiver: %q is also in contact_points; the receiver is notified directly, so don't also select it by label", ns.Receiver)
		}
		for _, d := range []struct{ name, v string }{{"group_wait", ns.GroupWait}, {"group_interval", ns.GroupInterval}, {"repeat_interval", ns.RepeatInterval}} {
			if d.v == "" {
				continue
			}
			if _, err := model.ParseDuration(d.v); err != nil {
				add("notification_settings.%s: %q isn't a duration such as 30s, 5m or 1h30m", d.name, d.v)
			}
		}
	}
	if m := s.MissingSeriesEvalsToResolve; m != nil && *m < 1 {
		add("missing_series_evals_to_resolve: must be at least 1")
	}
	switch d.Type {
	case TypeForecast:
		switch d.Algorithm {
		case ForecastLinear:
			if !contains(LinearForecastDurations, d.Duration) {
				add("forecast.duration: linear forecasts offer %v", LinearForecastDurations)
			}
			if d.Seasonality != "" {
				add("forecast.seasonality: only seasonal forecasts have a seasonality")
			}
			if d.Interval != "" {
				add("forecast.interval: only seasonal forecasts have an interval")
			}
		case ForecastSeasonal:
			if !contains(SeasonalForecastDurations, d.Duration) {
				add("forecast.duration: seasonal forecasts offer %v", SeasonalForecastDurations)
			}
			if d.Interval != "" {
				opts, _ := SeasonalForecastIntervals(d.Seasonality)
				if !contains(opts, d.Interval) {
					add("forecast.interval: a %s seasonal forecast offers %v", d.Seasonality, opts)
				}
			}
		}
	case TypeAnomaly:
		usesWindow := d.Algorithm == AnomalyBasic || d.Algorithm == AnomalyRobust
		usesSeason := d.Algorithm == AnomalyRobust || d.Algorithm == AnomalyAgileRobust
		if !usesWindow && d.AnomalyWindow != "" {
			add("anomaly.window: only the basic and robust algorithms learn from a window")
		}
		if !usesSeason && d.Seasonality != "" {
			add("anomaly.seasonality: only the robust and agile-robust algorithms have a seasonality")
		}
	}
	return errs
}

// sortedKeys returns m's keys in order.
func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
