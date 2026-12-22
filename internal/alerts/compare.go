package alerts

import (
	"encoding/json"
	"fmt"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"time"

	"github.com/prometheus/common/model"
)

// Diff lists the spec-controlled fields where actual (a rule as Grafana
// returns it) differs from expected (as BuildRules writes it). Fields
// Grafana assigns or defaults (id, orgID, updated, provenance,
// keep_firing_for, keys it adds to a query model) and the created stamp are
// ignored; missingSeriesEvalsToResolve is compared with Grafana's default
// filled in.
func Diff(expected, actual Rule) []string {
	var out []string
	add := func(field string, want, got any) {
		out = append(out, fmt.Sprintf("%s: want %s, have %s", field, compact(want), compact(got)))
	}
	if expected.UID != actual.UID {
		add("uid", expected.UID, actual.UID)
	}
	if expected.Title != actual.Title {
		add("title", expected.Title, actual.Title)
	}
	if expected.FolderUID != actual.FolderUID {
		add("folderUID", expected.FolderUID, actual.FolderUID)
	}
	if expected.RuleGroup != actual.RuleGroup {
		add("ruleGroup", expected.RuleGroup, actual.RuleGroup)
	}
	if expected.Condition != actual.Condition {
		add("condition", expected.Condition, actual.Condition)
	}
	if expected.NoDataState != actual.NoDataState {
		add("noDataState", expected.NoDataState, actual.NoDataState)
	}
	if expected.ExecErrState != actual.ExecErrState {
		add("execErrState", expected.ExecErrState, actual.ExecErrState)
	}
	if durationSecs(expected.For) != durationSecs(actual.For) {
		add("for", expected.For, actual.For)
	}
	if expected.IsPaused != actual.IsPaused {
		add("isPaused", expected.IsPaused, actual.IsPaused)
	}
	if em, am := EffectiveMissingSeriesEvals(expected.MissingSeriesEvalsToResolve), EffectiveMissingSeriesEvals(actual.MissingSeriesEvalsToResolve); em != am {
		add("missingSeriesEvalsToResolve", em, am)
	}
	if !reflect.DeepEqual(normalizeJSON(canonicalSettings(expected.NotificationSettings)), normalizeJSON(canonicalSettings(actual.NotificationSettings))) {
		add("notification_settings", expected.NotificationSettings, actual.NotificationSettings)
	}
	if !sameStrings(expected.Labels, actual.Labels) {
		add("labels", expected.Labels, actual.Labels)
	}
	if !sameAnnotations(expected.Annotations, actual.Annotations) {
		add("annotations", withoutCreated(expected.Annotations), withoutCreated(actual.Annotations))
	}
	if len(expected.Data) != len(actual.Data) {
		add("data", len(expected.Data), len(actual.Data))
		return out
	}
	for i := range expected.Data {
		e, a := expected.Data[i], actual.Data[i]
		p := fmt.Sprintf("data[%d]", i)
		if e.RefID != a.RefID {
			add(p+".refId", e.RefID, a.RefID)
		}
		if e.QueryType != a.QueryType {
			add(p+".queryType", e.QueryType, a.QueryType)
		}
		if normalizeDatasourceUID(e.DatasourceUID) != normalizeDatasourceUID(a.DatasourceUID) {
			add(p+".datasourceUid", e.DatasourceUID, a.DatasourceUID)
		}
		if timeRange(e.RelativeTimeRange) != timeRange(a.RelativeTimeRange) {
			add(p+".relativeTimeRange", e.RelativeTimeRange, a.RelativeTimeRange)
		}
		em, am := normalizeJSON(e.Model), normalizeJSON(a.Model)
		emap, _ := em.(map[string]any)
		amap, _ := am.(map[string]any)
		if equivalentThreshold(emap, amap) {
			continue
		}
		emap, amap = equivalentModels(emap, amap)
		for _, k := range sortedKeys(emap) {
			ev, av := emap[k], amap[k]
			if k == "expr" && graphqlRuleTypes[expected.Annotations["ruleType"]] {
				// A GraphQL stream's baked timestamp is replaced at evaluation.
				if es, ok := ev.(string); ok {
					ev = normalizeQueryTimestamp(es)
				}
				if as, ok := av.(string); ok {
					av = normalizeQueryTimestamp(as)
				}
			}
			if !reflect.DeepEqual(ev, av) {
				add(p+".model."+k, emap[k], amap[k])
			}
		}
	}
	return out
}

// EffectiveMissingSeriesEvals is the value Grafana applies: unset and 0
// mean its default.
func EffectiveMissingSeriesEvals(v *int64) int64 {
	if v == nil || *v <= 0 {
		return DefaultMissingSeriesEvalsToResolve
	}
	return *v
}

func compact(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprint(v)
	}
	return string(b)
}

func durationSecs(d string) int64 {
	if d == "" {
		return 0
	}
	dur, err := model.ParseDuration(d)
	if err != nil {
		if td, terr := time.ParseDuration(d); terr == nil {
			return int64(td / time.Second)
		}
		return -1
	}
	return int64(time.Duration(dur) / time.Second)
}

// canonicalSettings returns ns with its durations as Grafana reads them
// back: they are stored as Prometheus model.Duration, whose String() is
// canonical (24h reads back as 1d, 60s as 1m, 90m as 1h30m).
func canonicalSettings(ns *NotificationSettings) *NotificationSettings {
	if ns == nil {
		return nil
	}
	c := ns.clone()
	for _, d := range []*string{&c.GroupWait, &c.GroupInterval, &c.RepeatInterval} {
		*d = CanonicalDuration(*d)
	}
	return c
}

// CanonicalDuration is d as a Prometheus model.Duration prints it, or d
// unchanged when it doesn't parse as one.
func CanonicalDuration(d string) string {
	if d == "" {
		return d
	}
	md, err := model.ParseDuration(d)
	if err != nil {
		return d
	}
	return md.String()
}

func normalizeDatasourceUID(uid string) string {
	if uid == expressionDatasourceUID {
		return "__expr__"
	}
	return uid
}

func timeRange(tr *TimeRange) TimeRange {
	if tr == nil {
		return TimeRange{}
	}
	return *tr
}

func sameStrings(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if bv, ok := b[k]; !ok || bv != v {
			return false
		}
	}
	return true
}

func withoutCreated(m map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range m {
		if k != "created" {
			out[k] = v
		}
	}
	return out
}

// editorStateAnnotations are annotations an older editor wrote that don't
// change what the alert evaluates or who it notifies: the notification
// link, whose template changed over editor releases, and every. Rewriting
// the rule brings them up to date.
var editorStateAnnotations = map[string]bool{
	"every":            true, // firebird wrote it until 2026-10 (#1053)
	KfSourceAnnotation: true,
	// Retired policy routing (firebird #273, 2026-09): the editor strips it
	// on save, and nothing routes by it.
	"kfuse_policy_group_id": true,
}

// extraDataIsFormState are the rule types whose extraData annotation is
// only the editor's form state: their query is the rule's own. For the
// others (APM, events, RUM, traces) it holds the query, so it's compared.
var extraDataIsFormState = map[string]bool{"logs": true, "metrics": true}

// emptyMeansAbsent are annotations an editor stores as "" where the provider
// writes none.
var emptyMeansAbsent = map[string]bool{"summary": true, "description": true, "runbook_url": true, "defaultZero": true}

// sameAnnotations compares annotations without the created stamp and the
// editor's own state, an empty value as none, and the warning's contact
// points as a set.
func sameAnnotations(a, b map[string]string) bool {
	// An older editor version this package reads isn't a difference; an
	// unknown one is, since that editor may store the query differently.
	ignoreVersion := contains(KnownAlertVersions, b["kfuseAlertVersion"])
	formState := extraDataIsFormState[a["ruleType"]] && a["ruleType"] == b["ruleType"]
	clean := func(m map[string]string) map[string]string {
		out := map[string]string{}
		for k, v := range withoutCreated(m) {
			switch {
			case editorStateAnnotations[k], emptyMeansAbsent[k] && v == "",
				// Warning contact points live on the main rule; an older
				// editor also left them on the warning rule, and "[]" is none.
				k == annotationWarnContact && (m[annotationParentRule] != "" || len(jsonStrings(v)) == 0),
				k == "kfuseAlertVersion" && ignoreVersion, k == "extraData" && formState:
				continue
			}
			out[k] = v
		}
		return out
	}
	a, b = clean(a), clean(b)
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		bv, ok := b[k]
		if !ok {
			return false
		}
		if k == annotationWarnContact {
			if !sameSet(jsonStrings(v), jsonStrings(bv)) {
				return false
			}
			continue
		}
		if bv != v {
			return false
		}
	}
	return true
}

func jsonStrings(s string) []string {
	var out []string
	if json.Unmarshal([]byte(s), &out) != nil {
		return []string{"\x00" + s}
	}
	return out
}

func sameSet(a, b []string) bool {
	a, b = append([]string(nil), a...), append([]string(nil), b...)
	sort.Strings(a)
	sort.Strings(b)
	return reflect.DeepEqual(a, b)
}

func normalizeJSON(v any) any {
	b, err := json.Marshal(v)
	if err != nil {
		return v
	}
	var out any
	_ = json.Unmarshal(b, &out)
	return out
}

// thresholdMathRE reads an older editor's condition, a math node comparing
// the reduced series B with a number.
var thresholdMathRE = regexp.MustCompile(`^\s*\$B\s*(>=|<=|>|<)\s*(-?(?:\d+(?:\.\d*)?|\.\d+)(?:[eE][+-]?\d+)?)\s*$`)

var mathOperator = map[string]string{">": OpGT, "<": OpLT, ">=": OpGTE, "<=": OpLTE}

// equivalentThreshold reports whether actual is an older editor's math
// condition ("$B > 90") that fires exactly when expected, the threshold node
// the provider writes for it, does: same operator and value, and no
// recovery threshold, which a math node can't express.
func equivalentThreshold(expected, actual map[string]any) bool {
	if expected["type"] != "threshold" || actual["type"] != "math" || expected["expression"] != "B" {
		return false
	}
	conds, _ := expected["conditions"].([]any)
	if len(conds) != 1 {
		return false
	}
	c, _ := conds[0].(map[string]any)
	if _, ok := c["unloadEvaluator"]; ok {
		return false
	}
	ev, _ := c["evaluator"].(map[string]any)
	params, _ := ev["params"].([]any)
	if len(params) != 1 {
		return false
	}
	want, _ := params[0].(float64)
	expr, _ := actual["expression"].(string)
	m := thresholdMathRE.FindStringSubmatch(expr)
	if m == nil {
		return false
	}
	got, err := strconv.ParseFloat(m[2], 64)
	return err == nil && got == want && mathOperator[m[1]] == ev["type"]
}

// equivalentModels returns copies of a query model pair with the
// differences that change nothing taken out: a conditions list on a node
// that doesn't use it (only threshold and classic conditions nodes do), a
// datasource stored without its uid but of the same type, hide unset
// rather than false, and whitespace in a math expression.
func equivalentModels(expected, actual map[string]any) (map[string]any, map[string]any) {
	e, a := map[string]any{}, map[string]any{}
	for k, v := range expected {
		e[k] = v
	}
	for k, v := range actual {
		a[k] = v
	}
	if t := e["type"]; t != "threshold" && t != "classic_conditions" {
		delete(e, "conditions")
		delete(a, "conditions")
	}
	if ed, ok := e["datasource"].(map[string]any); ok {
		if ad, ok := a["datasource"].(map[string]any); ok {
			if _, has := ad["uid"]; !has && ad["type"] == ed["type"] {
				a["datasource"] = ed
			}
		}
	}
	if e["type"] == "threshold" {
		a["conditions"] = withoutEmptyRecovery(a["conditions"])
	}
	if e["hide"] == false && a["hide"] == nil {
		a["hide"] = false
	}
	if e["type"] == "math" {
		es, _ := e["expression"].(string)
		as, _ := a["expression"].(string)
		if et, at := mathTokens(es), mathTokens(as); et != nil && reflect.DeepEqual(et, at) {
			a["expression"] = es
		}
	}
	return e, a
}

// withoutEmptyRecovery returns a threshold node's conditions with an
// unloadEvaluator that has no number taken out: an older editor stored
// {"params":[null]} for no recovery threshold, which Grafana reads as none.
func withoutEmptyRecovery(v any) any {
	conds, ok := v.([]any)
	if !ok {
		return v
	}
	out := make([]any, len(conds))
	for i, c := range conds {
		out[i] = c
		cm, ok := c.(map[string]any)
		if !ok {
			continue
		}
		ue, ok := cm["unloadEvaluator"].(map[string]any)
		if !ok {
			continue
		}
		if _, has := floatParam(ue); has {
			continue
		}
		params, _ := ue["params"].([]any)
		empty := true
		for _, p := range params {
			if p != nil {
				empty = false
			}
		}
		if !empty {
			continue
		}
		cc := map[string]any{}
		for k, v := range cm {
			if k != "unloadEvaluator" {
				cc[k] = v
			}
		}
		out[i] = cc
	}
	return out
}

// mathTokenRE splits a math expression into its tokens: a $ref, a number,
// a name, a two-character operator, or any other single character.
var mathTokenRE = regexp.MustCompile(`\$\w+|(?:\d+(?:\.\d*)?|\.\d+)(?:[eE][+-]?\d+)?|[A-Za-z_]\w*|>=|<=|==|!=|&&|\|\||\S`)

// mathTokens returns a math expression's tokens, so two that differ only in
// the spaces between tokens compare equal, while a space inside one (a
// number written "1 00") still counts. It returns nil for "".
func mathTokens(expr string) []string {
	return mathTokenRE.FindAllString(expr, -1)
}
