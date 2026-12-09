package alerts

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
)

// Traces is the traces stream: an aggregate of the spans matching the
// filters, per group, written as firebird writes it: query A from
// buildTracesAlertExpr (src/domains/alerts/alertQueryExpr.ts) over the
// traces builder's JSON (tracesAdapter.buildQuery), whose filters
// extraData keeps in legacy's filter format (toLegacyTraceFilters).
type Traces struct {
	SpanFilter string
	Filters    []Filter
	// Aggregate is count, avg, sum, min, max or p50..p99. Measure is the
	// field it aggregates (duration_ns for all but count; with count, a
	// field makes it a distinct count).
	Aggregate string
	Measure   string
	GroupBy   []string
	// ErrorsOnly counts error spans only, as the APM Errors chart's panel
	// does; "create alert" on it hands that panel's query over as is.
	ErrorsOnly bool
	// Limit is the top/bottom-N cap on the groups (nil: none). Like RollUp
	// it is kept for the editors; a rule's query isn't capped.
	Limit  *EventsLimit
	RollUp string
}

// Options the traces builder offers.
var (
	SpanFilters           = []string{"all_spans", "root_span", "service_entry_span"}
	TraceAggregates       = []string{"count", "avg", "sum", "min", "max", "p50", "p75", "p90", "p95", "p99"}
	TracesFilterOperators = []string{FilterEq, FilterNeq, FilterRegex, FilterNotRegex, FilterExists, FilterNotExists, ">=", "<="}
)

// traceOperation is an aggregate's operation in the builder's JSON.
func traceOperation(aggregate string) string {
	switch aggregate {
	case "", "count":
		return "distinctcount"
	case "p50":
		return "median"
	}
	return aggregate
}

// durationFacetNs is the unit a bare number is read in (utils/duration.ts).
var durationFacetNs = map[string]float64{"duration_ms": 1e6, "duration_ns": 1}

var durationUnitNs = map[string]float64{"h": 3.6e12, "m": 6e10, "ms": 1e6, "ns": 1, "s": 1e9, "us": 1e3, "µs": 1e3}

var durationValueRE = regexp.MustCompile(`(?i)^([\d.]+)\s*(ns|us|µs|ms|s|m|h)?$`)

// durationToNs is utils/duration.ts's durationToNs.
// readableNs writes a nanosecond bound in the largest unit that keeps it
// whole, "500ms" for 500000000, so an imported bound reads as written.
func readableNs(ns string) string {
	n, err := strconv.ParseInt(ns, 10, 64)
	if err != nil || n == 0 {
		return ns + "ns"
	}
	for _, u := range []struct {
		name string
		ns   int64
	}{{"h", 3_600_000_000_000}, {"m", 60_000_000_000}, {"s", 1_000_000_000}, {"ms", 1_000_000}, {"us", 1_000}} {
		if n%u.ns == 0 {
			return strconv.FormatInt(n/u.ns, 10) + u.name
		}
	}
	return ns + "ns"
}

func durationToNs(raw, facet string) (int64, bool) {
	native, ok := durationFacetNs[facet]
	if !ok {
		return 0, false
	}
	m := durationValueRE.FindStringSubmatch(strings.TrimSpace(raw))
	if m == nil {
		return 0, false
	}
	amount, err := strconv.ParseFloat(m[1], 64)
	if err != nil || math.IsInf(amount, 0) || math.IsNaN(amount) {
		return 0, false
	}
	mult := native
	if m[2] != "" {
		mult = durationUnitNs[strings.ToLower(m[2])]
	}
	// Reject bounds outside int64 nanoseconds: the conversion would wrap to a
	// meaningless (often negative) bound. 2^63 is the first float64 past it.
	ns := math.Round(amount * mult)
	if math.IsInf(ns, 0) || math.IsNaN(ns) || ns < 0 || ns >= math.Exp2(63) {
		return 0, false
	}
	return int64(ns), true
}

// RuleType implements Stream.
func (Traces) RuleType() string { return "traces" }

// DatasourceName implements Stream.
func (Traces) DatasourceName() string { return "KfuseTraceAlertsDatasource" }

// StoredDatasourceType implements Stream: the resolved type (prometheus).
func (Traces) StoredDatasourceType(resolved string) string { return resolved }

// SupportsDefaultZero implements Stream.
func (Traces) SupportsDefaultZero(string) bool { return false }

// IntervalSecs implements Stream.
func (Traces) IntervalSecs(s *Spec, minStepSecs int64) int64 {
	return alertQueryIntervalSecs(queryLookbackSeconds(s.Window), minStepSecs)
}

// traceFilter is a TraceSearchFilter as readTraceFilters returns it, with
// the object it was read from (a duration bound is written back as read).
type traceFilter struct {
	disabled, keyExists, isExclude bool
	durationBound, name, operator  string
	value                          *string
	raw                            *jsObject
}

// builderFilters is tracesAdapter.buildQuery's filters for chips.
func builderFilters(cs []chip) []*jsObject {
	var out []*jsObject
	for _, c := range cs {
		name := strings.TrimPrefix(c.key, "@")
		o := newJSObject()
		switch c.op {
		case FilterExists, chipNotExists:
			o.set("isExclude", c.op == chipNotExists)
			o.set("keyExists", true)
			o.set("name", name)
			o.set("value", "")
		case ">=", "<=", ">", "<":
			ns, ok := durationToNs(c.value, name)
			if !ok {
				continue // numeric filters apply to duration facets only
			}
			bound := "upper"
			if c.op == ">=" || c.op == ">" {
				bound = "lower"
			}
			o.set("durationBound", bound)
			o.set("name", name)
			o.set("value", strconv.FormatInt(ns, 10))
		default:
			o.set("isExclude", c.op == FilterNeq || c.op == FilterNotRegex)
			o.set("name", name)
			if c.op == FilterRegex || c.op == FilterNotRegex {
				o.set("operator", "regex")
			}
			o.set("value", c.value)
		}
		out = append(out, o)
	}
	return out
}

// errorsOnlyFilters is the APM Errors panel's filter shape.
func errorsOnlyFilters(cs []chip) []*jsObject {
	var out []*jsObject
	for _, c := range cs {
		o := newJSObject()
		o.set("isExclude", c.op == FilterNeq || c.op == FilterNotRegex)
		o.set("name", c.key)
		if c.op == FilterRegex || c.op == FilterNotRegex {
			o.set("operator", "regex")
		}
		o.set("value", c.value)
		out = append(out, o)
	}
	return out
}

// --- legacyTraceFilters.ts ---

func objGet(o map[string]json.RawMessage, k string) (any, bool) {
	raw, ok := o[k]
	if !ok {
		return nil, false
	}
	var v any
	_ = json.Unmarshal(raw, &v)
	return v, true
}

// readFirebirdFilter is readFirebird: nil for a field combination firebird
// never writes.
func readFirebirdFilter(raw json.RawMessage, o map[string]json.RawMessage) []*traceFilter {
	f := &traceFilter{raw: newJSObject()}
	for _, k := range orderedObjectKeys(raw) {
		v, _ := objGet(o, k)
		f.raw.set(k, v)
	}
	if v, ok := objGet(o, "keyExists"); ok {
		b, isBool := v.(bool)
		if !isBool {
			return nil
		}
		f.keyExists = b
	}
	if v, ok := objGet(o, "durationBound"); ok {
		s, _ := v.(string)
		if s != "lower" && s != "upper" {
			return nil
		}
		f.durationBound = s
	}
	if v, ok := objGet(o, "operator"); ok {
		s, _ := v.(string)
		if s != "regex" {
			return nil
		}
		f.operator = s
	}
	if v, ok := objGet(o, "disabled"); ok {
		f.disabled = v == true
	}
	if v, ok := objGet(o, "isExclude"); ok {
		f.isExclude = v == true
	}
	nameV, _ := objGet(o, "name")
	f.name, _ = nameV.(string)
	switch v, _ := objGet(o, "value"); val := v.(type) {
	case nil:
	case string:
		f.value = &val
	case float64:
		s := JSNumber(val)
		f.value = &s
		f.raw.set("value", s)
	case bool:
		s := strconv.FormatBool(val)
		f.value = &s
		f.raw.set("value", s)
	default:
		return nil
	}
	return []*traceFilter{f}
}

func strPtr(s string) *string { return &s }

// regexValues: legacy ORs a positive regex's alternatives, so they become one pattern.
func regexValues(values []string, isExclude bool) []string {
	if isExclude || len(values) < 2 {
		return values
	}
	parts := make([]string, len(values))
	for i, v := range values {
		parts[i] = "(" + v + ")"
	}
	return []string{strings.Join(parts, "|")}
}

// readTraceFilter is readOne.
func readTraceFilter(raw json.RawMessage) []*traceFilter {
	var o map[string]json.RawMessage
	if json.Unmarshal(raw, &o) != nil || o == nil {
		return nil
	}
	if n, ok := objGet(o, "name"); ok {
		if _, isStr := n.(string); isStr {
			return readFirebirdFilter(raw, o)
		}
	}
	dv, _ := objGet(o, "disabled")
	disabled := dv == true
	tv, _ := objGet(o, "type")
	var v map[string]json.RawMessage
	_ = json.Unmarshal(o["value"], &v)
	str := func(k string) (string, bool) { x, _ := objGet(v, k); s, ok := x.(string); return s, ok }
	switch tv {
	case "selectedFacetValue":
		facet, _ := str("facet")
		values := orderedObjectKeys(v["values"])
		op, _ := str("operator")
		if facet == "" || len(values) == 0 || (op != "=" && op != "!=" && op != "=~" && op != "!~") {
			return nil
		}
		isExclude := op == "!=" || op == "!~"
		regex := op == "=~" || op == "!~"
		if regex {
			values = regexValues(values, isExclude)
		}
		var out []*traceFilter
		for _, val := range values {
			f := &traceFilter{disabled: disabled, isExclude: isExclude, name: facet, value: strPtr(val)}
			if regex {
				f.operator = "regex"
			}
			out = append(out, f)
		}
		return out
	case "facetRegex":
		name, okName := str("name")
		value, okValue := str("value")
		if !okName || name == "" || !okValue {
			return nil
		}
		eq, _ := objGet(v, "isEqual")
		isExclude := eq == false
		var out []*traceFilter
		for _, val := range regexValues(strings.Split(value, " OR "), isExclude) {
			out = append(out, &traceFilter{disabled: disabled, isExclude: isExclude, name: name, operator: "regex", value: strPtr(val)})
		}
		return out
	case "keyExists":
		facet, _ := str("facet")
		op, _ := str("operator")
		if facet == "" || (op != "=" && op != "!=") {
			return nil
		}
		return []*traceFilter{{disabled: disabled, isExclude: op == "!=", keyExists: true, name: facet, value: strPtr("")}}
	}
	return nil
}

// readTraceFilters reads filters in either shape; unreadable counts the
// entries it couldn't.
func readTraceFilters(raw []json.RawMessage) (filters []*traceFilter, unreadable int) {
	for _, entry := range raw {
		if read := readTraceFilter(entry); read != nil {
			filters = append(filters, read...)
		} else {
			unreadable++
		}
	}
	return filters, unreadable
}

func rawMessages(objs []*jsObject) []json.RawMessage {
	out := make([]json.RawMessage, len(objs))
	for i, o := range objs {
		b, _ := o.MarshalJSON()
		out[i] = b
	}
	return out
}

func valuesOf(values []string) *jsObject {
	o := newJSObject()
	for _, v := range values {
		o.set(v, 1)
	}
	return o
}

type legacyFacetValue struct {
	disabled        bool
	facet, operator string
	values          *jsObject
}

func (e *legacyFacetValue) object() *jsObject {
	value := newJSObject()
	value.set("facet", e.facet)
	value.set("operator", e.operator)
	value.set("values", e.values)
	o := newJSObject()
	o.set("disabled", e.disabled)
	o.set("type", "selectedFacetValue")
	o.set("value", value)
	return o
}

// toLegacyTraceFilters writes filters in legacy's filter state.
func toLegacyTraceFilters(filters []*traceFilter) []any {
	var out []any // *jsObject or *legacyFacetValue
	byFacetOp := map[string]*legacyFacetValue{}
	var order []string
	for _, f := range filters {
		if f.durationBound != "" {
			out = append(out, f.raw)
			continue
		}
		if f.keyExists {
			op := "="
			if f.isExclude {
				op = "!="
			}
			value := newJSObject()
			value.set("facet", f.name)
			value.set("operator", op)
			o := newJSObject()
			o.set("disabled", f.disabled)
			o.set("type", "keyExists")
			o.set("value", value)
			out = append(out, o)
			continue
		}
		if f.value == nil {
			continue
		}
		regex := f.operator == "regex"
		var operator string
		switch {
		case regex && f.isExclude:
			operator = "!~"
		case regex:
			operator = "=~"
		case f.isExclude:
			operator = "!="
		default:
			operator = "="
		}
		id := f.name + "\x00" + operator + "\x00" + strconv.FormatBool(f.disabled)
		if !regex {
			if existing, ok := byFacetOp[id]; ok {
				existing.values = valuesOf(append(existing.values.orderedKeys(), *f.value))
				continue
			}
		}
		e := &legacyFacetValue{disabled: f.disabled, facet: f.name, operator: operator, values: valuesOf([]string{*f.value})}
		if !regex {
			byFacetOp[id] = e
			order = append(order, id)
		}
		out = append(out, e)
	}
	// Enabled `facet = S` and `facet != T` run as `facet = S minus T`.
	for _, id := range order {
		eq, ok := byFacetOp[id]
		if !ok {
			continue
		}
		parts := strings.Split(id, "\x00")
		neID := parts[0] + "\x00!=\x00false"
		ne, hasNe := byFacetOp[neID]
		if parts[1] != "=" || parts[2] != "false" || !hasNe {
			continue
		}
		var kept []string
		for _, v := range eq.values.orderedKeys() {
			if _, excluded := ne.values.values[v]; !excluded {
				kept = append(kept, v)
			}
		}
		if len(kept) == 0 {
			continue
		}
		eq.values = valuesOf(kept)
		for i, e := range out {
			if e == ne {
				out = append(out[:i], out[i+1:]...)
				break
			}
		}
		delete(byFacetOp, neID)
	}
	rank := func(e *legacyFacetValue) int {
		r := 0
		if e.disabled {
			r += 2
		}
		if e.operator == "!=" {
			r++
		}
		return r
	}
	legacyShaped := map[string]*legacyFacetValue{}
	facetEntries := map[*legacyFacetValue]bool{}
	for _, id := range order {
		e, ok := byFacetOp[id]
		if !ok {
			continue
		}
		facetEntries[e] = true
		if kept, has := legacyShaped[e.facet]; !has || rank(e) < rank(kept) {
			legacyShaped[e.facet] = e
		}
	}
	result := []any{}
	for _, item := range out {
		e, isFacet := item.(*legacyFacetValue)
		switch {
		case !isFacet:
			result = append(result, item)
		case !facetEntries[e] || legacyShaped[e.facet] == e:
			result = append(result, e.object())
		default:
			for _, v := range e.values.orderedKeys() {
				o := newJSObject()
				if e.disabled {
					o.set("disabled", true)
				}
				o.set("isExclude", e.operator == "!=")
				o.set("name", e.facet)
				o.set("value", v)
				result = append(result, o)
			}
		}
	}
	return result
}

// unwritableTraceFacets: facets whose enabled `=` values an enabled `!=`
// all excludes, which match nothing and which legacy can't store.
func unwritableTraceFacets(filters []*traceFilter) []string {
	eq, ne := map[string]map[string]bool{}, map[string]map[string]bool{}
	var order []string
	for _, f := range filters {
		if f.disabled || f.keyExists || f.durationBound != "" || f.operator == "regex" || f.value == nil {
			continue
		}
		into := eq
		if f.isExclude {
			into = ne
		}
		if into[f.name] == nil {
			into[f.name] = map[string]bool{}
			if !f.isExclude {
				order = append(order, f.name)
			}
		}
		into[f.name][*f.value] = true
	}
	var out []string
	for _, facet := range order {
		excluded := ne[facet]
		if excluded == nil {
			continue
		}
		all := true
		for v := range eq[facet] {
			if !excluded[v] {
				all = false
			}
		}
		if all {
			out = append(out, facet)
		}
	}
	return out
}

// --- the query (api.ts buildFilterClauses / buildFilterString) ---

// escapeFilterValue is utils/fuseqlEscape.ts's escapeFilterValue.
func escapeFilterValue(v string) string {
	var b strings.Builder
	for _, r := range v {
		switch {
		case r == '\\':
			b.WriteString(`\\`)
		case r == '"':
			b.WriteString(`\"`)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case r < 0x20:
			fmt.Fprintf(&b, `\u%04X`, r)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// gql is a clause of the backend's filter tree, rendered as a GraphQL
// object literal in insertion order.
type gql struct {
	keys []string
	vals []any // gql, []gql, string or int64
}

func gqlObj(kv ...any) gql {
	g := gql{}
	for i := 0; i+1 < len(kv); i += 2 {
		g.keys = append(g.keys, kv[i].(string)) //nolint:forcetypeassert // keys are literals
		g.vals = append(g.vals, kv[i+1])
	}
	return g
}

func renderGql(v any) string {
	switch x := v.(type) {
	case string:
		return `"` + escapeFilterValue(x) + `"`
	case int64:
		return strconv.FormatInt(x, 10)
	case []gql:
		parts := make([]string, len(x))
		for i, e := range x {
			parts[i] = renderGql(e)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case gql:
		parts := make([]string, len(x.keys))
		for i, k := range x.keys {
			parts[i] = k + ": " + renderGql(x.vals[i])
		}
		return "{" + strings.Join(parts, ", ") + "}"
	}
	return ""
}

func traceAttrKey(name string) string {
	if name == "trace_id" {
		return "traceId"
	}
	return name
}

// traceFilterString is buildFilterString over the builder's span filter
// and filters (disabled ones dropped, as parseTraceExpr drops them).
func traceFilterString(spanFilter string, filters []*traceFilter) string {
	var clauses []gql
	switch spanFilter {
	case "service_entry_span":
		clauses = append(clauses, gqlObj("attributeFilter", gqlObj("eq", gqlObj("key", "span_service_entry", "value", "true"))))
	case "root_span":
		clauses = append(clauses, gqlObj("attributeFilter", gqlObj("eq", gqlObj("key", "parentSpanId", "value", ""))))
	}
	eqGroups := map[string][]gql{}
	var eqOrder []string
	var other []gql
	for _, f := range filters {
		if f.disabled || f.name == "" {
			continue
		}
		filterType, keyField := "attributeFilter", "key"
		if strings.HasPrefix(f.name, "$.") {
			filterType, keyField = "jsonFilter", "keyPath"
		}
		key := traceAttrKey(f.name)
		if f.keyExists {
			clause := gqlObj(filterType, gqlObj("keyExists", gqlObj(keyField, key)))
			if f.isExclude {
				clause = gqlObj("not", clause)
			}
			other = append(other, clause)
			continue
		}
		if f.durationBound != "" {
			v := ""
			if f.value != nil {
				v = *f.value
			}
			if n, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil && !math.IsInf(n, 0) && !math.IsNaN(n) {
				field := "upperBound"
				if f.durationBound == "lower" {
					field = "lowerBound"
				}
				other = append(other, gqlObj("durationFilter", gqlObj(field, int64(math.Round(n)))))
			}
			continue
		}
		if f.value == nil {
			continue
		}
		var op string
		switch {
		case f.operator == "regex" && f.isExclude:
			op = "nregex"
		case f.operator == "regex":
			op = "regex"
		case f.isExclude:
			op = "neq"
		default:
			op = "eq"
		}
		clause := gqlObj(filterType, gqlObj(op, gqlObj(keyField, key, "value", *f.value)))
		if op == "eq" {
			if _, ok := eqGroups[f.name]; !ok {
				eqOrder = append(eqOrder, f.name)
			}
			eqGroups[f.name] = append(eqGroups[f.name], clause)
		} else {
			other = append(other, clause)
		}
	}
	for _, name := range eqOrder {
		if g := eqGroups[name]; len(g) > 1 {
			clauses = append(clauses, gqlObj("or", g))
		} else {
			clauses = append(clauses, g[0])
		}
	}
	clauses = append(clauses, other...)
	parts := make([]string, len(clauses))
	for i, c := range clauses {
		parts[i] = renderGql(c)
	}
	return "{ and: [" + strings.Join(parts, ",") + "] }"
}

// rollUpBar is rollup.ts's bar bands (rollUpForDuration(d, 'bar'), at least 15s).
func rollUpBar(s int64) int64 {
	bands := [][2]int64{{1500, 20}, {3000, 30}, {6000, 60}, {15000, 120}, {30000, 300}, {60000, 600}, {90000, 1200},
		{180000, 1800}, {360000, 3600}, {720000, 7200}, {1440000, 14400}, {2160000, 28800}, {4320000, 43200},
		{31536000, 86400}, {63072000, 259200}}
	for _, b := range bands {
		if s <= b[0] {
			return max(b[1], 15)
		}
	}
	return 604800
}

var rollupWindowRE = regexp.MustCompile(`^(\d+)([smhdwMy])$`)

// rollupWindowToSeconds is timeRange.ts's: 0 for auto or unreadable.
func rollupWindowToSeconds(token string) int64 {
	m := rollupWindowRE.FindStringSubmatch(token)
	if token == "" || token == "auto" || m == nil {
		return 0
	}
	n, _ := strconv.ParseInt(m[1], 10, 64)
	units := map[string]int64{"s": 1, "m": 60, "h": 3600, "d": 86400, "w": 604800, "M": 2592000, "y": 31536000}
	return n * units[m[2]]
}

// builderExpr is the traces builder's JSON for t, as an ordered object.
func (t Traces) builderExpr() *jsObject {
	cs := chips(joinRegexAlternatives(t.Filters))
	o := newJSObject()
	measure := any(nil)
	if t.Measure != "" {
		measure = t.Measure
	}
	q := newJSObject()
	groupBys := t.GroupBy
	if groupBys == nil {
		groupBys = []string{}
	}
	if t.ErrorsOnly {
		q.set("groupBys", []string{})
		q.set("isActive", true)
		q.set("measure", nil)
		q.set("operation", "distinctcount")
		q.set("queryKey", "a")
		bar := newJSObject()
		bar.set("filters", errorsOnlyFilters(cs))
		bar.set("traceIdSearch", "")
		q.set("searchBarState", bar)
		q.set("visualizeAs", "timeseries")
		o.set("_errorsOnly", true)
		o.set("queries", []*jsObject{q})
		o.set("spanFilter", "all_spans")
		return o
	}
	q.set("groupBys", groupBys)
	q.set("isActive", true)
	q.set("measure", measure)
	q.set("operation", traceOperation(t.Aggregate))
	q.set("queryKey", "a")
	bar := newJSObject()
	filters := builderFilters(cs)
	if filters == nil {
		filters = []*jsObject{}
	}
	bar.set("filters", filters)
	bar.set("traceIdSearch", "")
	q.set("searchBarState", bar)
	q.set("visualizeAs", "list")
	spanFilter := t.SpanFilter
	if spanFilter == "" {
		spanFilter = "all_spans"
	}
	o.set("spanFilter", spanFilter)
	if t.Limit != nil {
		l := newJSObject()
		l.set("count", t.Limit.Count)
		l.set("direction", t.Limit.Direction)
		o.set("_seriesLimit", l)
	}
	rollup := t.RollUp
	if rollup == "" {
		rollup = "auto"
	}
	o.set("rollup", rollup)
	o.set("queries", []*jsObject{q})
	return o
}

// readBuilderFilters is the filters the query reads from the builder JSON.
func (t Traces) readBuilderFilters() []*traceFilter {
	cs := chips(joinRegexAlternatives(t.Filters))
	objs := builderFilters(cs)
	if t.ErrorsOnly {
		objs = errorsOnlyFilters(cs)
	}
	filters, _ := readTraceFilters(rawMessages(objs))
	return filters
}

// Expr implements Stream: buildTracesAlertExpr, text for text.
func (t Traces) Expr(s *Spec, _ int64) (string, error) {
	spanFilter := t.SpanFilter
	if spanFilter == "" || t.ErrorsOnly {
		spanFilter = "all_spans"
	}
	aggregation, field := "count", "*"
	if !t.ErrorsOnly {
		op := traceOperation(t.Aggregate)
		if op != "distinctcount" || t.Measure != "" {
			aggregation = op
		}
		if t.Measure != "" {
			field = t.Measure
		}
	}
	groupBy := []string{"*"}
	if len(t.GroupBy) > 0 && !t.ErrorsOnly {
		groupBy = t.GroupBy
	}
	quoted := make([]string, len(groupBy))
	for i, g := range groupBy {
		quoted[i] = `"` + g + `"`
	}
	durationSecs := queryLookbackSeconds(s.Window)
	rollUp := int64(0)
	if !t.ErrorsOnly {
		rollUp = rollupWindowToSeconds(t.RollUp)
	}
	if rollUp == 0 {
		rollUp = rollUpBar(durationSecs)
	}
	fieldName := "aggregateTimeSeries"
	if t.ErrorsOnly {
		fieldName = "aggregateTraceErrors"
	}
	const in = "\n        "
	args := `aggregation: "` + aggregation + `"` +
		in + `aggregationField: "` + field + `"` +
		in + "filter: " + traceFilterString(spanFilter, t.readBuilderFilters()) +
		in + "durationSecs: " + itoa(durationSecs) +
		in + "groupBy: [" + strings.Join(quoted, ",") + "]" +
		in + "rollUpSeconds: " + itoa(rollUp) +
		in + `timestamp: "` + s.QueryTimestamp + `"`
	query := "\n    {\n      " + fieldName + "(\n        " + args + "\n      ) {\n        data {\n          BucketStartSecs\n          GroupVal\n          Value\n        }\n      }\n    }\n  "
	return graphqlEnvelope(query), nil
}

// ExtraAnnotations implements Stream: extraData, the builder's JSON with
// its filters in legacy's format, plus formulas and queryType.
func (t Traces) ExtraAnnotations(*Spec) map[string]string {
	o := t.builderExpr()
	q, _ := o.values["queries"].([]*jsObject)
	bar, _ := q[0].values["searchBarState"].(*jsObject)
	legacy := toLegacyTraceFilters(t.readBuilderFilters())
	newBar := newJSObject()
	for _, k := range bar.keys {
		newBar.set(k, bar.values[k])
	}
	newBar.set("filters", legacy)
	nq := newJSObject()
	for _, k := range q[0].keys {
		nq.set(k, q[0].values[k])
	}
	nq.set("searchBarState", newBar)
	o.set("queries", []*jsObject{nq})
	o.set("formulas", []any{})
	o.set("queryType", "query")
	return map[string]string{"extraData": jsonStringify(o)}
}

// Validate implements Stream: what the traces builder and the editor accept.
func (t Traces) Validate(s *Spec) []error {
	var errs []error
	add := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }
	if s.Detection.Type != TypeThreshold {
		add("%s: traces alerts offer threshold detection only", s.Detection.Type)
	}
	if t.SpanFilter != "" && !contains(SpanFilters, t.SpanFilter) {
		add("traces.span_filter: must be one of %v", SpanFilters)
	}
	errs = append(errs, validateFilters("traces.filter", t.Filters, TracesFilterOperators)...)
	for i, f := range t.Filters {
		if f.Operator != ">=" && f.Operator != "<=" {
			continue
		}
		p := fmt.Sprintf("traces.filter[%d]", i)
		if _, ok := durationFacetNs[f.Attribute]; !ok {
			add("%s: %s compares span durations only: the attribute must be duration_ns or duration_ms", p, f.Operator)
			continue
		}
		if len(f.Values) != 1 {
			add("%s: a duration bound takes exactly one value", p)
			continue
		}
		if _, ok := durationToNs(f.Values[0], f.Attribute); !ok {
			add("%s: %q isn't a duration (a number, in the attribute's unit, or with ns, us, ms, s, m or h)", p, f.Values[0])
		}
	}
	if facets := unwritableTraceFacets(t.readBuilderFilters()); len(facets) > 0 {
		verb := "is"
		if len(facets) > 1 {
			verb = "are"
		}
		add("traces.filter: %s %s both included and excluded for every value, so the alert matches nothing; remove the include or the exclude", strings.Join(facets, ", "), verb)
	}
	if t.Aggregate != "" && !contains(TraceAggregates, t.Aggregate) {
		add("traces.aggregate: must be one of %v", TraceAggregates)
	}
	if t.Aggregate != "" && t.Aggregate != "count" && t.Measure != "duration_ns" {
		add("traces.measure: %s aggregates a numeric measure, and the only one traces have is duration_ns", t.Aggregate)
	}
	// Written unescaped into the query, as the editor writes them.
	for _, name := range append([]string{t.Measure}, t.GroupBy...) {
		if strings.ContainsAny(name, "\"\\\n\r") {
			add("traces: %q can't be a measure or group-by: the query names it unquoted-escaped, so a quote, backslash or line break would break it", name)
		}
	}
	for _, g := range t.GroupBy {
		if g == "" || g == "*" {
			add("traces.group_by: %q isn't a field to group by", g)
		}
	}
	if t.Limit != nil {
		if !contains(LimitDirections, t.Limit.Direction) {
			add("traces.limit: direction must be \"top\" or \"bottom\"")
		}
		if !containsInt(LimitCounts, t.Limit.Count) {
			add("traces.limit: count must be one of %v", LimitCounts)
		}
	}
	if t.RollUp != "" && !contains(RollUps, t.RollUp) {
		add("traces.roll_up: must be one of %v", RollUps)
	}
	if t.ErrorsOnly {
		if (t.SpanFilter != "" && t.SpanFilter != "all_spans") || (t.Aggregate != "" && t.Aggregate != "count") || t.Measure != "" ||
			len(t.GroupBy) > 0 || t.Limit != nil || t.RollUp != "" {
			add("traces.errors_only: an errors-only alert is the APM Errors chart's query (a count of error spans over all spans, " +
				"filtered): it takes no span_filter, aggregate, measure, group_by, limit or roll_up")
		}
		for i, f := range t.Filters {
			if !contains([]string{FilterEq, FilterNeq, FilterRegex, FilterNotRegex}, f.Operator) {
				add("traces.filter[%d]: an errors-only alert's filters are =, !=, =~ or !~", i)
			}
		}
	}
	return errs
}

// --- import ---

// readTraces reads a traces rule from extraData, the only record of its
// builder query.
func readTraces(s *Spec, ann map[string]string, expr string) error {
	var extra struct {
		SpanFilter  string `json:"spanFilter"`
		ErrorsOnly  bool   `json:"_errorsOnly"`
		SeriesLimit *struct {
			Count     *float64 `json:"count"`
			Direction string   `json:"direction"`
		} `json:"_seriesLimit"`
		Rollup   *string           `json:"rollup"`
		Formulas []any             `json:"formulas"`
		Queries  []json.RawMessage `json:"queries"`
	}
	if json.Unmarshal([]byte(ann["extraData"]), &extra) != nil || len(extra.Queries) == 0 {
		return errors.New("it has no readable traces extraData annotation, the only record of its query the editors reopen it from")
	}
	if len(extra.Queries) > 1 || len(extra.Formulas) > 0 {
		return errors.New("its query has several queries or a formula, which this provider doesn't write")
	}
	var q struct {
		IsActive       *bool    `json:"isActive"`
		GroupBys       []string `json:"groupBys"`
		Measure        *string  `json:"measure"`
		Operation      string   `json:"operation"`
		SearchBarState struct {
			Filters       []json.RawMessage `json:"filters"`
			TraceIDSearch string            `json:"traceIdSearch"`
		} `json:"searchBarState"`
	}
	if err := json.Unmarshal(extra.Queries[0], &q); err != nil {
		return fmt.Errorf("its extraData query isn't readable: %w", err)
	}
	if q.SearchBarState.TraceIDSearch != "" {
		return errors.New("it searches a trace id, which this provider doesn't write")
	}
	filters, unreadable := readTraceFilters(q.SearchBarState.Filters)
	if unreadable > 0 {
		return fmt.Errorf("%d of its filters can't be read (the editor can't read them either)", unreadable)
	}
	t := Traces{SpanFilter: extra.SpanFilter, ErrorsOnly: extra.ErrorsOnly, GroupBy: q.GroupBys}
	if extra.Rollup != nil && *extra.Rollup != "auto" {
		t.RollUp = *extra.Rollup
	}
	if t.SpanFilter == "all_spans" {
		t.SpanFilter = ""
	}
	switch q.Operation {
	case "", "distinctcount":
		t.Aggregate = "count"
	case "median":
		t.Aggregate = "p50"
	default:
		t.Aggregate = q.Operation
	}
	if q.Measure != nil {
		t.Measure = strings.TrimPrefix(*q.Measure, "@")
	}
	if l := extra.SeriesLimit; l != nil && l.Count != nil && (l.Direction == "top" || l.Direction == "bottom") {
		t.Limit = &EventsLimit{Direction: l.Direction, Count: int(*l.Count)}
	}
	for _, f := range filters {
		if f.disabled {
			return errors.New("it has a disabled filter, which this provider doesn't write")
		}
		value := ""
		if f.value != nil {
			value = *f.value
		}
		switch {
		case f.keyExists && f.isExclude:
			t.Filters = append(t.Filters, Filter{Attribute: f.name, Operator: FilterNotExists})
		case f.keyExists:
			t.Filters = append(t.Filters, Filter{Attribute: f.name, Operator: FilterExists})
		case f.durationBound == "lower":
			t.Filters = append(t.Filters, Filter{Attribute: f.name, Operator: ">=", Values: []string{readableNs(value)}})
		case f.durationBound == "upper":
			t.Filters = append(t.Filters, Filter{Attribute: f.name, Operator: "<=", Values: []string{readableNs(value)}})
		case f.operator == "regex" && f.isExclude:
			t.Filters = append(t.Filters, Filter{Attribute: f.name, Operator: FilterNotRegex, Values: []string{value}})
		case f.operator == "regex":
			values := []string{value}
			if alts := splitRegexAlternatives(value); alts != nil {
				values = alts
			}
			t.Filters = append(t.Filters, Filter{Attribute: f.name, Operator: FilterRegex, Values: values})
		case f.isExclude:
			t.Filters = append(t.Filters, Filter{Attribute: f.name, Operator: FilterNeq, Values: []string{value}})
		default:
			t.Filters = append(t.Filters, Filter{Attribute: f.name, Operator: FilterEq, Values: []string{value}})
		}
	}
	if t.ErrorsOnly {
		t.Aggregate, t.Measure, t.GroupBy, t.Limit, t.RollUp, t.SpanFilter = "", "", nil, nil, "", ""
	}
	s.Stream = t
	s.QueryTimestamp = QueryTimestamp(expr)
	return nil
}
