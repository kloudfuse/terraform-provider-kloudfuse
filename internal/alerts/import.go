package alerts

import (
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// CheckVersion refuses a rule whose kfuseAlertVersion this package doesn't
// know: a newer editor may store queries differently.
func CheckVersion(r Rule) error {
	v, ok := r.Annotations["kfuseAlertVersion"]
	if !ok || v == "" {
		return fmt.Errorf("alert rule %q has no kfuseAlertVersion annotation, so it wasn't written by the Kloudfuse alert editor", r.UID)
	}
	if !contains(KnownAlertVersions, v) {
		known := strings.Join(KnownAlertVersions, ", ")
		if older, ok := versionBefore(v, KnownAlertVersions[0]); ok && older {
			return fmt.Errorf("alert rule %q has kfuseAlertVersion %q, older than any this provider reads (%s): "+
				"it was written by an older alert editor, or by another tool. Open it in the Kloudfuse alert editor "+
				"and save it, then import it", r.UID, v, known)
		}
		return fmt.Errorf("alert rule %q has kfuseAlertVersion %q, which this provider doesn't know (it reads %s); "+
			"it was written by a newer Kloudfuse release. Upgrade the Kloudfuse provider", r.UID, v, known)
	}
	return nil
}

// versionBefore reports whether version a is before b, comparing their
// dot-separated numbers; ok is false when either isn't such a version.
func versionBefore(a, b string) (before, ok bool) {
	pa, pb := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < len(pa) || i < len(pb); i++ {
		var x, y int
		var err error
		if i < len(pa) {
			if x, err = strconv.Atoi(pa[i]); err != nil {
				return false, false
			}
		}
		if i < len(pb) {
			if y, err = strconv.Atoi(pb[i]); err != nil {
				return false, false
			}
		}
		if x != y {
			return x < y, true
		}
	}
	return false, true
}

// anomalyMathRE reads the threshold of query D. The number is any finite
// JavaScript number literal, so every value JSNumber writes (1e-7, 1e+21)
// reads back.
var anomalyMathRE = regexp.MustCompile(`^\s*\$B\s*/\s*\$C\s*\*\s*100\s*>\s*(-?(?:\d+(?:\.\d*)?|\.\d+)(?:[eE][+-]?\d+)?)\s*$`)

func (r Rule) query(ref string) *Query {
	for i := range r.Data {
		if r.Data[i].RefID == ref {
			return &r.Data[i]
		}
	}
	return nil
}

// stepSecs is the query's step: its interval, else intervalMs.
func (q *Query) stepSecs() int64 {
	if s, ok := q.Model["interval"].(string); ok && s != "" {
		if secs := durationToSeconds(s); secs > 0 {
			return secs
		}
	}
	if ms, ok := q.Model["intervalMs"].(float64); ok && ms >= 1000 {
		return int64(ms) / 1000
	}
	return 0
}

func floatParam(v any) (float64, bool) {
	params, _ := v.(map[string]any)["params"].([]any)
	if len(params) == 0 {
		return 0, false
	}
	f, ok := params[0].(float64)
	return f, ok
}

func nameFor(m map[string]string, v string) string {
	for k, mv := range m {
		if mv == v {
			return k
		}
	}
	return ""
}

// FromRules reads a spec back from a main rule (and its warning child), as
// the editor reopens one. intervalSecs is the rule group's interval.
// userTrueLabels are labels whose value is "true" that are labels, not
// contact points. Fields it can't derive are listed in the error.
// ReadOptions is what FromRules needs besides the rules.
type ReadOptions struct {
	// IntervalSecs is the rule group's interval.
	IntervalSecs int64
	// MinStepSecs is the stream datasource's minimum step.
	MinStepSecs int64
	// UserTrueLabels are labels whose value is "true" that are labels, not
	// contact points.
	UserTrueLabels map[string]bool
	// NativeHistogram is the cluster's APM histogram family.
	NativeHistogram bool
	// DatasourceUID is the uid of the stream's datasource, which a GraphQL
	// stream's query A must run on.
	DatasourceUID string
}

// FromRules reads a spec back from a main rule (and its warning child).
func FromRules(main Rule, warning *Rule, o ReadOptions) (Spec, error) {
	intervalSecs, minStepSecs, userTrueLabels := o.IntervalSecs, o.MinStepSecs, o.UserTrueLabels
	if err := CheckVersion(main); err != nil {
		return Spec{}, err
	}
	var problems []string
	ann := main.Annotations
	s := Spec{
		UID:          main.UID,
		Title:        main.Title,
		FolderUID:    main.FolderUID,
		ExecErrState: main.ExecErrState,
		IsPaused:     main.IsPaused,
		Summary:      ann["summary"],
		Description:  ann["description"],
		RunbookURL:   ann["runbook_url"],
		Created:      ann["created"],
		Labels:       map[string]string{},
	}
	if warning != nil {
		s.WarningUID = warning.UID
	}
	for k, v := range ann {
		if !ReservedAnnotations[k] {
			if s.Annotations == nil {
				s.Annotations = map[string]string{}
			}
			s.Annotations[k] = v
		}
	}
	if ns := main.NotificationSettings; ns != nil && ns.Receiver != "" {
		s.NotificationSettings = ns.clone()
	}
	// Grafana's default reads back as unset, so a rule Terraform wrote
	// without it imports without it.
	if m := EffectiveMissingSeriesEvals(main.MissingSeriesEvalsToResolve); m != DefaultMissingSeriesEvalsToResolve {
		s.MissingSeriesEvalsToResolve = ptr(m)
	}
	ruleType := ann["ruleType"]
	if StreamFor(ruleType) == nil {
		return Spec{}, fmt.Errorf("alert rule %q is a %q alert; this provider version manages metrics, logs, APM, events, traces and RUM alerts only", main.UID, ruleType)
	}
	alertType := ann["alertType"]
	if !contains([]string{TypeThreshold, TypeChange, TypeOutliers, TypeForecast, TypeAnomaly}, alertType) {
		return Spec{}, fmt.Errorf("alert rule %q has an unknown alertType %q", main.UID, alertType)
	}
	s.Detection.Type = alertType

	for _, k := range sortedKeys(main.Labels) {
		v := main.Labels[k]
		// Dropped as firebird drops them on save: the retired policy labels
		// (rules written by editor versions before 2.0.4), and a direct
		// receiver's label, which simplified routing ignores.
		if k == "kfuse_policy" || k == "kfuse_policy_group" ||
			(s.NotificationSettings != nil && k == s.NotificationSettings.Receiver && v == "true") {
			continue
		}
		if v == "true" && !userTrueLabels[k] {
			s.ContactPoints = append(s.ContactPoints, k)
			continue
		}
		s.Labels[k] = v
	}

	s.Window = ann["forWindow"]
	if s.Window == "" {
		s.Window = main.For
	}
	if !contains(Windows, s.Window) {
		problems = append(problems, fmt.Sprintf("window: %q isn't one of %v", s.Window, Windows))
	}
	every := secondsLabel(intervalSecs)
	if intervalSecs > 0 && contains(EvalIntervals, every) {
		s.EvaluateEvery = every
	} else {
		problems = append(problems, fmt.Sprintf("evaluate_every: the rule group runs every %ds, which isn't one of %v", intervalSecs, EvalIntervals))
	}

	defaultZero := ruleType == "metrics" && main.NoDataState == "OK" && ann["defaultZero"] == "true" && Metrics{}.SupportsDefaultZero(alertType)
	s.NoDataState = main.NoDataState
	if defaultZero {
		s.NoDataState = EvaluateAsZero
	}

	qa := main.query("A")
	if qa == nil {
		return Spec{}, fmt.Errorf("alert rule %q has no query A", main.UID)
	}
	expr, _ := qa.Model["expr"].(string)
	step := qa.stepSecs()
	switch ruleType {
	case "logs":
		p, err := readLogs(&s, ann, expr, step, minStepSecs)
		if err != nil {
			return Spec{}, fmt.Errorf("alert rule %q can't be managed: %w", main.UID, err)
		}
		problems = append(problems, p...)
	case "rum":
		if err := CheckQueryDatasource(main, Rum{}, o.DatasourceUID); err != nil {
			return Spec{}, err
		}
		if alertType != TypeThreshold {
			return Spec{}, fmt.Errorf("alert rule %q is a RUM %s alert; RUM alerts offer threshold detection only", main.UID, alertType)
		}
		if err := readRum(&s, ann, expr); err != nil {
			return Spec{}, fmt.Errorf("alert rule %q can't be managed: %w", main.UID, err)
		}
	case "traces":
		if err := CheckQueryDatasource(main, Traces{}, o.DatasourceUID); err != nil {
			return Spec{}, err
		}
		if alertType != TypeThreshold {
			return Spec{}, fmt.Errorf("alert rule %q is a traces %s alert; traces alerts offer threshold detection only", main.UID, alertType)
		}
		if err := readTraces(&s, ann, expr); err != nil {
			return Spec{}, fmt.Errorf("alert rule %q can't be managed: %w", main.UID, err)
		}
	case "events":
		if err := CheckQueryDatasource(main, Events{}, o.DatasourceUID); err != nil {
			return Spec{}, err
		}
		if alertType != TypeThreshold {
			return Spec{}, fmt.Errorf("alert rule %q is an events %s alert; events alerts offer threshold detection only", main.UID, alertType)
		}
		if err := readEvents(&s, ann, expr); err != nil {
			return Spec{}, fmt.Errorf("alert rule %q can't be managed: %w", main.UID, err)
		}
	case "apm":
		if alertType != TypeThreshold && alertType != TypeAnomaly {
			return Spec{}, fmt.Errorf("alert rule %q is an APM %s alert; APM alerts offer threshold and anomaly detection", main.UID, alertType)
		}
		base := expr
		if alertType == TypeAnomaly {
			p := parseMetricsAnomalyExpr(expr)
			if p == nil {
				problems = append(problems, "anomaly: query A isn't an anomaly function the editor writes")
				break
			}
			readAnomaly(&s, p, step, &problems)
			base = p.expr
		}
		p, err := readAPM(&s, ann, base, o.NativeHistogram)
		if err != nil {
			return Spec{}, fmt.Errorf("alert rule %q can't be managed: %w", main.UID, err)
		}
		problems = append(problems, p...)
	default:
		problems = append(problems, readMetrics(&s, expr, step, defaultZero)...)
	}

	// The condition.
	c := &s.Condition
	if alertType == TypeAnomaly {
		c.Reducer, c.Operator = "last", OpGT
		qd := main.query("D")
		var m []string
		if qd != nil {
			e, _ := qd.Model["expression"].(string)
			m = anomalyMathRE.FindStringSubmatch(e)
		}
		if m == nil {
			problems = append(problems, "condition.threshold: query D isn't the editor's anomaly percentage")
		} else if f, err := strconv.ParseFloat(m[1], 64); err != nil || math.IsInf(f, 0) || math.IsNaN(f) {
			problems = append(problems, fmt.Sprintf("condition.threshold: %q isn't a finite number", m[1]))
		} else {
			c.Threshold = &f
		}
	} else {
		if qb := main.query("B"); qb != nil {
			c.Reducer, _ = qb.Model["reducer"].(string)
		}
		var entry map[string]any
		if qc := main.query("C"); qc != nil {
			conds, _ := qc.Model["conditions"].([]any)
			if len(conds) > 0 {
				entry, _ = conds[0].(map[string]any)
			}
		}
		if entry == nil {
			problems = append(problems, "condition: query C has no threshold condition")
		} else {
			ev, _ := entry["evaluator"].(map[string]any)
			c.Operator, _ = ev["type"].(string)
			if f, ok := floatParam(ev); ok && alertType != TypeOutliers {
				c.Threshold = &f
			}
			if ue, ok := entry["unloadEvaluator"].(map[string]any); ok && alertType == TypeThreshold {
				if f, ok := floatParam(ue); ok {
					c.Recovery = &f
				}
			}
		}
		if !contains(Reducers, c.Reducer) {
			problems = append(problems, fmt.Sprintf("condition.reducer: %q isn't one of %v", c.Reducer, Reducers))
		}
		if !contains(Operators, c.Operator) {
			problems = append(problems, fmt.Sprintf("condition.operator: %q isn't one of %v", c.Operator, Operators))
		}
	}

	// The warning tier.
	if wv, ok := ann[annotationWarnValue]; ok {
		f, err := strconv.ParseFloat(wv, 64)
		if err != nil {
			problems = append(problems, fmt.Sprintf("warning.threshold: %q isn't a number", wv))
		}
		s.Warning = &Warning{Threshold: f}
		if rv, ok := ann[annotationWarnRecover]; ok {
			if rf, err := strconv.ParseFloat(rv, 64); err == nil {
				s.Warning.Recovery = &rf
			} else {
				problems = append(problems, fmt.Sprintf("warning.recovery_threshold: %q isn't a number", rv))
			}
		}
		if wc, ok := ann[annotationWarnContact]; ok {
			if err := json.Unmarshal([]byte(wc), &s.Warning.ContactPoints); err != nil {
				problems = append(problems, "warning.contact_points: the warningContacts annotation isn't a JSON list")
			}
			sort.Strings(s.Warning.ContactPoints)
		}
		if warning == nil {
			problems = append(problems, "warning: the rule has a warning threshold but its warning rule wasn't found")
		}
	}
	// Only a query this spec writes again is read: anything else (a seasonal
	// band that doesn't follow the operator, a defaultZero marker without its
	// wrapper) would be silently rewritten by the first apply.
	if len(problems) == 0 {
		if rebuilt, err := s.Stream.Expr(ptr(s.withDefaults()), step); err != nil || rebuilt != expr {
			problems = append(problems, fmt.Sprintf("query A %q isn't what the editor writes for the settings read from it (that would be %q)", expr, rebuilt))
		}
	}
	if len(problems) > 0 {
		return s, fmt.Errorf("alert rule %q can't be read as a Terraform alert: %s", main.UID, strings.Join(problems, "; "))
	}
	return s, nil
}

// readMetrics reads a metrics rule's base query and detection settings
// from query A.
func readMetrics(s *Spec, expr string, step int64, defaultZero bool) []string {
	var problems []string
	alertType := s.Detection.Type
	d := &s.Detection
	base := ""
	switch alertType {
	case TypeThreshold:
		base = expr
		if defaultZero {
			base, _ = StripDefaultZero(expr)
		}
	case TypeOutliers:
		p := parseOutlierExpr(expr)
		switch {
		case p == nil:
			problems = append(problems, "outliers: query A isn't a dbscan() the editor writes")
		case p.defaultZero != defaultZero:
			problems = append(problems, "outliers: the default_zero() wrapper doesn't match no_data_state")
		default:
			base, d.Tolerance = p.expr, p.tolerance
		}
	case TypeChange:
		if p := parseChangeExpr(expr); p != nil {
			base, d.ChangeType, d.CompareTo = p.expr, p.changeType, p.period
		} else {
			problems = append(problems, "change: query A isn't a change query the editor writes")
		}
	case TypeForecast:
		if p := parseForecastExpr(expr); p != nil {
			base, d.Algorithm, d.Duration = p.expr, p.algorithm, p.duration
			if p.algorithm == ForecastSeasonal {
				d.Seasonality = nameFor(seasonalityOrdinal, p.seasonalityOrdinal)
				if d.Seasonality == "" {
					problems = append(problems, fmt.Sprintf("forecast.seasonality: unknown ordinal %q", p.seasonalityOrdinal))
				} else if iv := seasonalForecastIntervals[d.Seasonality]; step != iv.def {
					d.Interval = secondsLabel(step)
				}
			}
		} else {
			problems = append(problems, "forecast: query A isn't a forecast the editor writes")
		}
	case TypeAnomaly:
		if p := parseMetricsAnomalyExpr(expr); p != nil {
			base = p.expr
			readAnomaly(s, p, step, &problems)
		} else {
			problems = append(problems, "anomaly: query A isn't an anomaly function the editor writes")
		}
	}
	s.Stream = Metrics{Query: base}
	return problems
}

// readAnomaly reads a PromQL anomaly function's settings (metrics, APM).
func readAnomaly(s *Spec, p *parsedAnomaly, step int64, problems *[]string) {
	d := &s.Detection
	d.Algorithm, d.Band, d.Bound = p.algorithm, p.band, p.bound
	if p.algorithm == AnomalyBasic || p.algorithm == AnomalyRobust {
		d.AnomalyWindow = p.window
	}
	switch p.algorithm {
	case AnomalyRobust:
		if step > 0 {
			for name, secs := range seasonalitySecs {
				if max(int64(1), secs/step) == p.period {
					d.Seasonality = name
				}
			}
		}
		if d.Seasonality == "" {
			*problems = append(*problems, fmt.Sprintf("anomaly.seasonality: a period of %d points at a %ds step isn't hourly, daily or weekly", p.period, step))
		}
	case AnomalyAgileRobust:
		d.Seasonality = nameFor(seasonalityOrdinal, p.prophetOrdinal)
		if d.Seasonality == "" {
			*problems = append(*problems, fmt.Sprintf("anomaly.seasonality: unknown ordinal %q", p.prophetOrdinal))
		}
	}
}

// FindWarningChild returns the rule among rules whose parentRuleUid is uid.
func FindWarningChild(rules []Rule, uid string) *Rule {
	for i := range rules {
		if rules[i].Annotations[annotationParentRule] == uid && rules[i].UID != uid {
			return &rules[i]
		}
	}
	return nil
}

func ptr[T any](v T) *T { return &v }
