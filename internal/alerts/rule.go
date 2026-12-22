package alerts

import (
	"encoding/json"
	"math"
	"strconv"
	"strings"
)

// Rule is a provisioning-API alert rule in the shape firebird's
// buildAlertProvisionPayload writes.
type Rule struct {
	UID          string            `json:"uid,omitempty"`
	Title        string            `json:"title"`
	FolderUID    string            `json:"folderUID"`
	RuleGroup    string            `json:"ruleGroup"`
	Condition    string            `json:"condition"`
	Data         []Query           `json:"data"`
	NoDataState  string            `json:"noDataState"`
	ExecErrState string            `json:"execErrState"`
	For          string            `json:"for"`
	IsPaused     bool              `json:"isPaused"`
	Labels       map[string]string `json:"labels"`
	Annotations  map[string]string `json:"annotations"`
	// The two below are written only when set, as firebird does: Grafana
	// treats a missing key as its default.
	MissingSeriesEvalsToResolve *int64                `json:"missingSeriesEvalsToResolve,omitempty"`
	NotificationSettings        *NotificationSettings `json:"notification_settings,omitempty"`
}

// NotificationSettings is Grafana's simplified routing: the rule notifies
// Receiver directly and the notification policy tree isn't consulted.
type NotificationSettings struct {
	Receiver            string   `json:"receiver"`
	GroupBy             []string `json:"group_by,omitempty"`
	GroupWait           string   `json:"group_wait,omitempty"`
	GroupInterval       string   `json:"group_interval,omitempty"`
	RepeatInterval      string   `json:"repeat_interval,omitempty"`
	MuteTimeIntervals   []string `json:"mute_time_intervals,omitempty"`
	ActiveTimeIntervals []string `json:"active_time_intervals,omitempty"`
}

// DefaultMissingSeriesEvalsToResolve is what Grafana (through
// user-mgmt-service's rule conversion) stores when a rule leaves it unset.
const DefaultMissingSeriesEvalsToResolve = 2

func (n *NotificationSettings) clone() *NotificationSettings {
	if n == nil {
		return nil
	}
	c := *n
	c.GroupBy = append([]string(nil), n.GroupBy...)
	c.MuteTimeIntervals = append([]string(nil), n.MuteTimeIntervals...)
	c.ActiveTimeIntervals = append([]string(nil), n.ActiveTimeIntervals...)
	return &c
}

// Query is one entry of a rule's data.
type Query struct {
	RefID             string         `json:"refId"`
	QueryType         string         `json:"queryType"`
	DatasourceUID     string         `json:"datasourceUid"`
	RelativeTimeRange *TimeRange     `json:"relativeTimeRange,omitempty"`
	Model             map[string]any `json:"model"`
}

// TimeRange is a query's relative time range in seconds.
type TimeRange struct {
	From int64 `json:"from"`
	To   int64 `json:"to"`
}

// The annotations firebird stamps on every rule.
const (
	// KfuseAlertVersion moves in step with legacy (alertPayload.ts).
	KfuseAlertVersion = "2.0.4"
	// KfSourceAnnotation is legacy's getKfSourceAnnotation, byte for byte.
	KfSourceAnnotation    = "Kloudfuse Source"
	kfSourceTemplate      = `{{ reReplaceAll pathPrefix "" externalURL }}/#/alerts/details/{{ $labels.__alert_rule_uid__ }}?folderTitle={{ urlquery $labels.grafana_folder }}{{ range $key, $value := $labels }}&matcher={{ urlquery $key }}%3D{{ urlquery $value }}{{ end }}`
	annotationParentRule  = "parentRuleUid"
	annotationWarnValue   = "warningValue"
	annotationWarnContact = "warningContacts"
	annotationWarnRecover = "warningRecoveryValue"
	// WarningTitleSuffix is appended to the main rule's title.
	WarningTitleSuffix = " [Warning]"
)

// KfSourceTemplate is the "Kloudfuse Source" annotation's value (legacy's
// getKfSourceAnnotation), which SLOs carry too, as Kloudfuse_Source.
const KfSourceTemplate = kfSourceTemplate

// ReservedAnnotations are the annotation keys the alert editor owns
// (firebird's RESERVED_ANNOTATION_KEYS): its fields and its own state. Every
// other key is a custom annotation.
var ReservedAnnotations = map[string]bool{
	"description": true, "summary": true, "ruleType": true, "alertType": true, "runbook_url": true,
	"kfuseAlertVersion": true, KfSourceAnnotation: true, "forWindow": true, "every": true,
	annotationWarnValue: true, annotationWarnContact: true, annotationWarnRecover: true,
	"defaultZero": true, "extraData": true, "created": true,
	"kfuse_policy_group_id": true, annotationParentRule: true,
}

// KnownAlertVersions are the kfuseAlertVersion values this package reads.
var KnownAlertVersions = []string{"2.0.1", "2.0.2", "2.0.3", KfuseAlertVersion}

var expressionDatasource = map[string]any{"name": "Expression", "type": "__expr__", "uid": "__expr__"}

const expressionDatasourceUID = "-100"

// zeroForQueryLookbackSecs: Grafana rejects a zero relative time range.
const zeroForQueryLookbackSecs = 300

// queryLookbackSeconds is the window the rule's query covers.
func queryLookbackSeconds(window string) int64 {
	secs := forToSeconds(window)
	if secs == 0 {
		return zeroForQueryLookbackSecs
	}
	return secs
}

// forToSeconds is alertPayload.ts's forToSeconds (300 when unreadable).
func forToSeconds(d string) int64 {
	if len(d) < 2 || !strings.ContainsRune("smhd", rune(d[len(d)-1])) {
		return 300
	}
	for _, r := range d[:len(d)-1] {
		if r < '0' || r > '9' {
			return 300
		}
	}
	return durationToSeconds(d)
}

// rollupByWindow is legacy's line-chart rollup: [largest window, step] seconds.
var rollupByWindow = [][2]int64{
	{75 * 60, 20}, {150 * 60, 30}, {5 * 3600, 60}, {12.5 * 3600, 120}, {25 * 3600, 300},
	{50 * 3600, 600}, {75 * 3600, 1200}, {150 * 3600, 1800}, {300 * 3600, 3600},
	{25 * 86400, 7200}, {50 * 86400, 14400}, {75 * 86400, 28800}, {150 * 86400, 43200},
	{365 * 86400, 86400}, {730 * 86400, 3 * 86400},
}

func alertQueryIntervalSecs(lookbackSecs, minStepSecs int64) int64 {
	step := int64(7 * 86400)
	for _, r := range rollupByWindow {
		if lookbackSecs <= r[0] {
			step = r[1]
			break
		}
	}
	return max(step, minStepSecs)
}

const (
	robustAnomalyStepSecs       = 60
	defaultForecastIntervalSecs = 600
)

// GroupName is the rule group Terraform keeps an alert and its warning in.
func GroupName(uid string) string { return "tf_" + uid }

// IntervalSeconds converts an evaluate_every option to seconds.
func IntervalSeconds(every string) int64 { return durationToSeconds(every) }

// JSNumber formats f as JavaScript's String(number) does.
func JSNumber(f float64) string {
	if f == 0 {
		return "0"
	}
	abs := math.Abs(f)
	if abs >= 1e21 || abs < 1e-6 {
		s := strconv.FormatFloat(f, 'e', -1, 64)
		mant, exp, _ := strings.Cut(s, "e")
		sign := exp[:1]
		exp = strings.TrimLeft(exp[1:], "0")
		return mant + "e" + sign + exp
	}
	return strconv.FormatFloat(f, 'f', -1, 64)
}

// inverseOperator: Grafana negates the recovery side, so the stored
// operator is the inverse of the main one.
var inverseOperator = map[string]string{"eq": "neq", OpGT: OpLT, OpGTE: OpLTE, OpLT: OpGT, OpLTE: OpGTE, "neq": "eq"}

func inverse(op string) string {
	if inv, ok := inverseOperator[op]; ok {
		return inv
	}
	return op
}

// BuildRules returns the main rule and, when the spec has a warning tier,
// its warning child, as firebird's form submit and saveAlert write them.
func BuildRules(s Spec, ds Datasource) (Rule, *Rule, error) {
	s = s.withDefaults()
	d, c := s.Detection, s.Condition
	interval := s.Stream.IntervalSecs(&s, ds.MinStepSecs)
	expr, err := s.Stream.Expr(&s, interval)
	if err != nil {
		return Rule{}, nil, err
	}

	defaultZero := s.NoDataState == EvaluateAsZero && s.Stream.SupportsDefaultZero(d.Type)
	noData := s.NoDataState
	if noData == EvaluateAsZero {
		noData = "OK"
	}

	ann := map[string]string{}
	// Custom annotations first, so none can stand in for a field's own
	// (Validate refuses a reserved key anyway).
	for k, v := range s.Annotations {
		if !ReservedAnnotations[k] {
			ann[k] = v
		}
	}
	for k, v := range map[string]string{
		KfSourceAnnotation:  kfSourceTemplate,
		"kfuseAlertVersion": KfuseAlertVersion,
		"alertType":         d.Type,
		"ruleType":          s.Stream.RuleType(),
		"forWindow":         s.Window,
	} {
		ann[k] = v
	}
	if s.Created != "" {
		ann["created"] = s.Created
	}
	if s.Description != "" {
		ann["description"] = s.Description
	}
	if s.RunbookURL != "" {
		ann["runbook_url"] = s.RunbookURL
	}
	if s.Summary != "" {
		ann["summary"] = s.Summary
	}
	if s.Stream.RuleType() == "metrics" {
		ann["defaultZero"] = ""
		if defaultZero {
			ann["defaultZero"] = "true"
		}
	}
	for k, v := range s.Stream.ExtraAnnotations(&s) {
		ann[k] = v
	}
	if s.Warning != nil {
		ann[annotationWarnValue] = JSNumber(s.Warning.Threshold)
		if len(s.Warning.ContactPoints) > 0 {
			b, _ := json.Marshal(s.Warning.ContactPoints)
			ann[annotationWarnContact] = string(b)
		}
		if s.Warning.Recovery != nil {
			ann[annotationWarnRecover] = JSNumber(*s.Warning.Recovery)
		}
	}

	labels := map[string]string{}
	for k, v := range s.Labels {
		labels[k] = v
	}
	for _, cp := range s.ContactPoints {
		// A direct receiver isn't also a label (firebird's form submit).
		if s.NotificationSettings == nil || cp != s.NotificationSettings.Receiver {
			labels[cp] = "true"
		}
	}
	delete(labels, "kfuse_policy")
	delete(labels, "kfuse_policy_group")

	value := 0.0
	if d.Type != TypeOutliers && c.Threshold != nil {
		value = *c.Threshold
	}
	var recovery *float64
	if d.Type == TypeThreshold {
		recovery = c.Recovery
	}
	lookback := queryLookbackSeconds(s.Window)
	queryA := Query{
		RefID:         "A",
		DatasourceUID: ds.UID,
		Model: map[string]any{
			"datasource": map[string]any{"type": s.Stream.StoredDatasourceType(ds.Type), "uid": ds.UID},
			"expr":       expr,
			"hide":       false,
			"interval":   itoa(interval) + "s",
			"intervalMs": interval * 1000,
			"range":      true,
			"refId":      "A",
		},
		RelativeTimeRange: &TimeRange{From: lookback},
	}

	main := Rule{
		UID:                  s.UID,
		Title:                s.Title,
		FolderUID:            s.FolderUID,
		RuleGroup:            GroupName(s.UID),
		Condition:            "C",
		NoDataState:          noData,
		ExecErrState:         s.ExecErrState,
		For:                  "0s",
		IsPaused:             s.IsPaused,
		Labels:               labels,
		Annotations:          ann,
		NotificationSettings: s.NotificationSettings.clone(),
	}
	// Grafana coerces 0 to its default, so only a positive value is sent.
	if m := s.MissingSeriesEvalsToResolve; m != nil && *m > 0 {
		main.MissingSeriesEvalsToResolve = ptr(*m)
	}
	if d.Type == TypeOutliers {
		main.For = s.Window
	}
	if d.Type == TypeAnomaly {
		main.Condition = "D"
		main.Data = []Query{queryA, reduceQuery("B", "A", "sum"), reduceQuery("C", "A", "count"), {
			RefID:         "D",
			DatasourceUID: expressionDatasourceUID,
			Model: map[string]any{
				"conditions": []any{},
				"datasource": copyMap(expressionDatasource),
				"expression": "$B / $C * 100 > " + JSNumber(value),
				"hide":       false,
				"refId":      "D",
				"type":       "math",
			},
		}}
	} else {
		main.Data = []Query{queryA, reduceQuery("B", "A", c.Reducer), thresholdQuery(c.Operator, c.Reducer, value, recovery)}
	}

	if s.Warning == nil {
		return main, nil, nil
	}
	return main, buildWarning(main, s, labels), nil
}

// buildWarning is firebird's buildWarningPayload.
func buildWarning(main Rule, s Spec, baseLabels map[string]string) *Rule {
	w := main
	w.UID = s.WarningUID
	w.Title = main.Title + WarningTitleSuffix
	w.Data = make([]Query, len(main.Data))
	for i, q := range main.Data {
		q.Model = deepCopy(q.Model)
		if q.RelativeTimeRange != nil {
			tr := *q.RelativeTimeRange
			q.RelativeTimeRange = &tr
		}
		w.Data[i] = q
	}
	for i := range w.Data {
		if w.Data[i].RefID != "C" {
			continue
		}
		conds, _ := w.Data[i].Model["conditions"].([]any)
		if len(conds) == 0 {
			break
		}
		entry, _ := conds[0].(map[string]any)
		ev, _ := entry["evaluator"].(map[string]any)
		ev["params"] = []any{s.Warning.Threshold}
		if s.Warning.Recovery != nil {
			op, _ := ev["type"].(string)
			if op == "" {
				op = OpGT
			}
			entry["unloadEvaluator"] = map[string]any{"params": []any{*s.Warning.Recovery}, "type": inverse(op)}
		} else {
			delete(entry, "unloadEvaluator")
		}
	}
	// Inherited simplified routing would page the parent's receiver, so it
	// stays only while the warning routes there too (firebird's
	// buildWarningPayload).
	ns := main.NotificationSettings
	if len(s.Warning.ContactPoints) > 0 {
		ns = resolveNotificationSettings(s.Warning.ContactPoints, ns)
	}
	w.NotificationSettings = ns.clone()
	w.Labels = warningRuleLabels(baseLabels, s.Warning.ContactPoints)
	if ns != nil && ns.Receiver != "" {
		delete(w.Labels, ns.Receiver)
	}
	ann := map[string]string{}
	for k, v := range main.Annotations {
		ann[k] = v
	}
	delete(ann, annotationWarnValue)
	delete(ann, annotationWarnContact)
	delete(ann, annotationWarnRecover)
	ann[annotationParentRule] = main.UID
	w.Annotations = ann
	return &w
}

// resolveNotificationSettings is firebird's: settings name one receiver, so
// they survive only while that receiver is the sole selection.
func resolveNotificationSettings(contactPoints []string, previous *NotificationSettings) *NotificationSettings {
	if previous == nil {
		return nil
	}
	receiver := strings.TrimSpace(previous.Receiver)
	var selected []string
	for _, cp := range contactPoints {
		if cp != "" {
			selected = append(selected, cp)
		}
	}
	if receiver == "" || len(selected) != 1 || selected[0] != receiver {
		return nil
	}
	return previous
}

// warningRuleLabels: the warning goes to its own contact points when it has
// any (dropping every other label whose value is "true"), else the alert's.
func warningRuleLabels(base map[string]string, cps []string) map[string]string {
	out := map[string]string{}
	for k, v := range base {
		if len(cps) == 0 || v != "true" || contains(cps, k) {
			out[k] = v
		}
	}
	for _, cp := range cps {
		out[cp] = "true"
	}
	return out
}

func reduceQuery(ref, source, reducer string) Query {
	return Query{
		RefID:         ref,
		DatasourceUID: expressionDatasourceUID,
		Model: map[string]any{
			"conditions": []any{},
			"datasource": copyMap(expressionDatasource),
			"expression": source,
			"hide":       false,
			"reducer":    reducer,
			"refId":      ref,
			"settings":   map[string]any{"mode": "dropNN"},
			"type":       "reduce",
		},
	}
}

func thresholdQuery(op, reducer string, value float64, recovery *float64) Query {
	entry := map[string]any{
		"evaluator": map[string]any{"params": []any{value}, "type": op},
		"operator":  map[string]any{"type": "and"},
		"query":     map[string]any{"params": []any{"C"}},
		"reducer":   map[string]any{"params": []any{}, "type": reducer},
		"type":      "query",
	}
	if recovery != nil && !math.IsNaN(*recovery) {
		entry["unloadEvaluator"] = map[string]any{"params": []any{*recovery}, "type": inverse(op)}
	}
	return Query{
		RefID:         "C",
		DatasourceUID: expressionDatasourceUID,
		Model: map[string]any{
			"conditions": []any{entry},
			"datasource": copyMap(expressionDatasource),
			"expression": "B",
			"hide":       false,
			"refId":      "C",
			"type":       "threshold",
		},
	}
}

func copyMap(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func deepCopy(m map[string]any) map[string]any {
	b, _ := json.Marshal(m)
	var out map[string]any
	_ = json.Unmarshal(b, &out)
	return out
}

// withDefaults fills the settings the editor defaults.
func (s Spec) withDefaults() Spec {
	d := &s.Detection
	if d.Type == "" {
		d.Type = TypeThreshold
	}
	if s.Window == "" {
		s.Window = "5m"
	}
	if s.EvaluateEvery == "" {
		s.EvaluateEvery = "1m"
	}
	if s.NoDataState == "" {
		s.NoDataState = "NoData"
	}
	if s.ExecErrState == "" {
		s.ExecErrState = "Error"
	}
	if s.Condition.Operator == "" {
		s.Condition.Operator = OpGT
	}
	if s.Condition.Reducer == "" {
		s.Condition.Reducer = "last"
		if _, isAPM := s.Stream.(APM); isAPM && d.Type == TypeThreshold {
			s.Condition.Reducer = APMDefaultReducer(s.Condition.Operator)
		}
	}
	switch d.Type {
	case TypeChange:
		if d.ChangeType == "" {
			d.ChangeType = ChangeAbsolute
		}
		if d.CompareTo == "" {
			d.CompareTo = "1h"
		}
	case TypeOutliers:
		if d.Tolerance == "" {
			d.Tolerance = "0.6"
		}
	case TypeForecast:
		if d.Duration == "" {
			d.Duration = "1d"
		}
		if d.Algorithm == ForecastSeasonal && d.Seasonality == "" {
			d.Seasonality = Daily
		}
	case TypeAnomaly:
		if d.Bound == "" {
			d.Bound = "1"
		}
		if d.Band == "" {
			d.Band = BandBoth
		}
		if (d.Algorithm == AnomalyBasic || d.Algorithm == AnomalyRobust) && d.AnomalyWindow == "" {
			d.AnomalyWindow = "5m"
		}
		if (d.Algorithm == AnomalyRobust || d.Algorithm == AnomalyAgileRobust) && d.Seasonality == "" {
			d.Seasonality = Hourly
		}
	}
	if s.WarningUID == "" {
		s.WarningUID = WarningUID(s.UID)
	}
	return s
}

// WarningUID is the uid Terraform gives a new warning child: the main uid
// plus "-w" (Grafana uids are at most 40 characters).
func WarningUID(mainUID string) string {
	if len(mainUID)+2 <= 40 {
		return mainUID + "-w"
	}
	return mainUID[:38] + "-w"
}
