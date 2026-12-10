package alerts

import (
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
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

// sameAnnotations compares annotations without the created stamp, and the
// warning's contact points as a set.
func sameAnnotations(a, b map[string]string) bool {
	a, b = withoutCreated(a), withoutCreated(b)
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
