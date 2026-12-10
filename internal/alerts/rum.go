package alerts

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Rum is the RUM stream: an aggregate of one application's (or every
// application's) RUM events of one type, per group, written as firebird
// writes it: query A from buildRumAlertExpr (src/domains/alerts/
// alertQueryExpr.ts) over the RUM builder's JSON (rumAdapter.buildQuery),
// which extraData keeps with its scope nested under rumSpecificData.
type Rum struct {
	// Application is the RUM application's id ("" for every application).
	Application string
	// EventType is one of RumEventTypes ("" is VIEW).
	EventType string
	Filters   []Filter
	// Aggregate is count, distinctcount, avg, sum, min, max or p50..p99
	// ("" is count). Measure is the field it aggregates.
	Aggregate string
	Measure   string
	GroupBy   []string
	// Limit is the top/bottom-N cap on each group-by (nil: top 10, the
	// builder's default), which the RUM backend applies.
	Limit  *EventsLimit
	RollUp string
}

// Options the RUM builder offers.
var (
	RumEventTypes      = []string{"SESSION", "VIEW", "ACTION", "ERROR", "RESOURCE", "LONGTASK", "VITAL"}
	RumAggregates      = []string{"count", "distinctcount", "avg", "sum", "min", "max", "p50", "p75", "p90", "p95", "p99"}
	RumFilterOperators = []string{FilterEq, FilterNeq, FilterRegex, FilterNotRegex, ">=", "<="}
)

// rumMeasures is RUM_MEASURES (src/domains/rum/rumMeasures.ts): the numeric
// fields, the only ones the editor takes a >= or <= filter on.
var rumMeasures = setOf(
	"action.crash.count", "action.error.count", "action.loading_time", "action.long_task.count", "action.resource.count",
	"display.scroll.max_depth", "display.scroll.max_depth_pct", "display.scroll.max_depth_scroll_top",
	"display.scroll.max_scroll_height", "display.scroll.max_scroll_height_time", "display.viewport.height",
	"display.viewport.width", "error.time_since_app_start", "freeze.duration", "issue.age", "long_task.blocking_duration",
	"long_task.duration", "long_task.scripts.duration", "long_task.scripts.forced_style_and_layout_duration",
	"long_task.scripts.pause_duration", "resource.connect.duration", "resource.connect.start", "resource.decoded_body_size",
	"resource.dns.duration", "resource.dns.start", "resource.download.duration", "resource.download.start",
	"resource.duration", "resource.encoded_body_size", "resource.first_byte.duration", "resource.first_byte.start",
	"resource.redirect.duration", "resource.redirect.start", "resource.size", "resource.ssl.duration", "resource.ssl.start",
	"resource.transfer_size", "session.action.count", "session.crash.count", "session.error.count",
	"session.frustration.count", "session.time_spent", "session.view.count", "view.action.count", "view.crash.count",
	"view.cpu_ticks_count", "view.cpu_ticks_per_second", "view.cumulative_layout_shift", "view.cumulative_layout_shift_time",
	"view.dom_complete", "view.dom_content_loaded", "view.dom_interactive", "view.error.count", "view.first_byte",
	"view.first_contentful_paint", "view.first_input_delay", "view.first_input_time", "view.flutter_build_time",
	"view.flutter_raster_time", "view.frozen_frame.count", "view.frustration.count", "view.in_foreground_periods.duration",
	"view.in_foreground_periods.start", "view.interaction_to_next_paint", "view.interaction_to_next_paint_time",
	"view.js_refresh_rate", "view.largest_contentful_paint", "view.load_event", "view.loading_time", "view.long_task.count",
	"view.memory_average", "view.memory_max", "view.refresh_rate_average", "view.refresh_rate_min", "view.resource.count",
	"view.time_spent", "vital.duration",
)

// rumDimensions is RUM_FACETS' fields (src/domains/rum/rumFacets.ts): the
// string dimensions, which the measure picker types as strings, so they
// don't unlock the numeric aggregates.
var rumDimensions = setOf(
	"action.target.name", "action.type", "application.id", "browser.name", "browser.version", "browser.version_major",
	"device.brand", "device.model", "device.type", "env", "error.handling", "error.source", "error.type", "geo.city",
	"geo.continent", "geo.country", "geo.country_iso_code", "geo.country_subdivision", "os.name", "os.version",
	"os.version_major", "resource.status_code", "resource.type", "resource.url", "sdk_version", "service",
	"session.has_replay", "session.ip", "session.type", "source", "usr.email", "usr.id", "usr.name", "version",
	"view.loading_type", "view.name", "view.referrer_url.url_host", "view.referrer_url.url_path", "view.url_path",
	"view.url_scheme",
)

func setOf(names ...string) map[string]bool {
	m := make(map[string]bool, len(names))
	for _, n := range names {
		m[n] = true
	}
	return m
}

// RuleType implements Stream.
func (Rum) RuleType() string { return "rum" }

// DatasourceName implements Stream.
func (Rum) DatasourceName() string { return "KfuseRumAlertsDatasource" }

// StoredDatasourceType implements Stream: RUM keeps its logical type,
// `rum`, which legacy reads back as the rule type (storedDatasourceType).
func (Rum) StoredDatasourceType(string) string { return "rum" }

// SupportsDefaultZero implements Stream.
func (Rum) SupportsDefaultZero(string) bool { return false }

// IntervalSecs implements Stream.
func (Rum) IntervalSecs(s *Spec, minStepSecs int64) int64 {
	return alertQueryIntervalSecs(queryLookbackSeconds(s.Window), minStepSecs)
}

// rumOperation is an aggregate's operation in the builder's JSON.
func rumOperation(aggregate string) string {
	switch aggregate {
	case "":
		return "count"
	case "p50", "p75", "p90", "p95", "p99":
		return "percentile" + aggregate[1:]
	}
	return aggregate
}

func (r Rum) eventType() string {
	if r.EventType == "" {
		return "VIEW"
	}
	return r.EventType
}

func (r Rum) limit() (string, int) {
	if r.Limit == nil {
		return "top", 10
	}
	dir := "top"
	if r.Limit.Direction == "bottom" {
		dir = "bottom"
	}
	count := r.Limit.Count
	if count == 0 {
		count = 10
	}
	return dir, count
}

// jsParseFloatRE is the prefix JavaScript's parseFloat reads.
var jsParseFloatRE = regexp.MustCompile(`^[\t\n\v\f\r \x{a0}\x{feff}]*[+-]?(Infinity|(\d+\.?\d*|\.\d+)([eE][+-]?\d+)?)`)

// jsParseFloat is parseFloat, with Number.isFinite's answer.
func jsParseFloat(s string) (float64, bool) {
	m := jsParseFloatRE.FindString(s)
	if m == "" {
		return 0, false
	}
	f, err := strconv.ParseFloat(strings.TrimLeft(m, "\t\n\v\f\r \u00a0\ufeff"), 64)
	if err != nil && !errors.Is(err, strconv.ErrRange) {
		return 0, false
	}
	if math.IsInf(f, 0) || math.IsNaN(f) {
		return 0, false
	}
	if f == 0 {
		f = 0 // -0 prints as 0 in JavaScript
	}
	return f, true
}

// jsNumber is a number as JavaScript prints it (String(n), JSON.stringify).
type jsNumber float64

// MarshalJSON writes n as JSON.stringify does, which Go's float encoding
// matches for finite numbers.
func (n jsNumber) MarshalJSON() ([]byte, error) { return json.Marshal(float64(n)) }

func (n jsNumber) String() string {
	b, _ := n.MarshalJSON()
	return string(b)
}

// rumRegex is one facetRegex entry.
type rumRegex struct {
	isEqual     bool
	name, value string
}

// rumFilterMaps is queryFiltersToRumFilter's result: value selections
// (1 include, 0 exclude), ranges and regexes, in JavaScript's key order.
type rumFilterMaps struct {
	values *jsObject // facet -> *jsObject(value -> 0|1)
	ranges *jsObject // facet -> *jsObject(lower|upper -> jsNumber)
	regex  []rumRegex
}

// rumFilterMapsOf is queryFiltersToRumFilter (src/domains/rum/api.ts).
func rumFilterMapsOf(cs []chip) rumFilterMaps {
	m := rumFilterMaps{values: newJSObject(), ranges: newJSObject()}
	for _, c := range cs {
		if c.key == "" || c.key == chipSearchKey {
			continue
		}
		switch c.op {
		case "", FilterEq, FilterNeq:
			v, _ := m.values.values[c.key].(*jsObject)
			if v == nil {
				v = newJSObject()
				m.values.set(c.key, v)
			}
			sel := 1
			if c.op == FilterNeq {
				sel = 0
			}
			v.set(c.value, sel)
		case FilterRegex, FilterNotRegex:
			m.regex = append(m.regex, rumRegex{isEqual: c.op == FilterRegex, name: c.key, value: c.value})
		case ">", ">=", "<", "<=":
			n, ok := jsParseFloat(c.value)
			if !ok {
				continue
			}
			r, _ := m.ranges.values[c.key].(*jsObject)
			if r == nil {
				r = newJSObject()
				m.ranges.set(c.key, r)
			}
			if c.op == ">" || c.op == ">=" {
				r.set("lower", jsNumber(n))
			} else {
				r.set("upper", jsNumber(n))
			}
		}
	}
	return m
}

// set writes the maps into o as buildQuery spreads them: only those with entries.
func (m rumFilterMaps) setInto(o *jsObject) {
	if len(m.regex) > 0 {
		var list []*jsObject
		for _, r := range m.regex {
			e := newJSObject()
			e.set("isEqual", r.isEqual)
			e.set("name", r.name)
			e.set("value", r.value)
			list = append(list, e)
		}
		o.set("facetRegex", list)
	}
	if len(m.ranges.keys) > 0 {
		o.set("selectedFacetRangeByName", m.ranges)
	}
	if len(m.values.keys) > 0 {
		o.set("selectedFacetValuesByName", m.values)
	}
}

// chips are the editor's chips for the filters. Several =~ values become one
// chip, "a OR b": the query ORs the parts of a regex chip split on " OR "
// (buildFilterQuery), while separate regex chips, which firebird's form
// writes one per value, AND.
func (r Rum) chips() []chip {
	filters := make([]Filter, len(r.Filters))
	for i, f := range r.Filters {
		if f.Operator == FilterRegex && len(f.Values) > 1 {
			f.Values = []string{strings.Join(f.Values, rumRegexOr)}
		}
		filters[i] = f
	}
	return chips(filters)
}

// rumRegexOr separates the alternatives of one RUM regex chip.
const rumRegexOr = " OR "

// rumFilterQuery is buildFilterQuery (src/domains/rum/api.ts), escaping
// every control character rather than only \n, \r and \t.
func rumFilterQuery(m rumFilterMaps, application string) string {
	esc := escapeGraphQLValue
	var clauses []string
	for _, name := range m.values.orderedKeys() {
		values, _ := m.values.values[name].(*jsObject)
		keys := values.orderedKeys()
		if len(keys) == 0 {
			continue
		}
		op, combiner := "eq", "or"
		for _, k := range keys {
			if values.values[k] == 0 {
				op, combiner = "neq", "and"
			}
		}
		var parts []string
		for _, k := range keys {
			parts = append(parts, `{attributeFilter: {`+op+`: {key: "`+esc(name)+`", value: "`+esc(k)+`"}}}`)
		}
		if len(parts) > 1 {
			clauses = append(clauses, "{"+combiner+": ["+strings.Join(parts, "")+"]}")
		} else {
			clauses = append(clauses, parts[0])
		}
	}
	for _, name := range m.ranges.orderedKeys() {
		r, _ := m.ranges.values[name].(*jsObject)
		bound := func(k string) string {
			if n, ok := r.values[k].(jsNumber); ok {
				return n.String()
			}
			return "null"
		}
		clauses = append(clauses, `{rangeFilter: {key: "`+esc(name)+`", min: `+bound("lower")+`, max: `+bound("upper")+`}}`)
	}
	if application != "" {
		clauses = append(clauses, `{attributeFilter: {eq: {key: "application.id", value: "`+esc(application)+`"}}}`)
	}
	for _, term := range m.regex {
		op := "regex"
		if !term.isEqual {
			op = "nregex"
		}
		values := strings.Split(term.value, rumRegexOr)
		if len(values) > 1 {
			var parts []string
			for _, v := range values {
				parts = append(parts, `{attributeFilter: {`+op+`: {key: "`+esc(term.name)+`", value: "`+esc(v)+`"}}}`)
			}
			clauses = append(clauses, "{or: ["+strings.Join(parts, "")+"]}")
		} else {
			clauses = append(clauses, `{attributeFilter: {`+op+`: {key: "`+esc(term.name)+`", value: "`+esc(values[0])+`"}}}`)
		}
	}
	return "{and: [" + strings.Join(clauses, "") + "]}"
}

// builderQuery is the builder's query object (queries[0]).
func (r Rum) builderQuery() *jsObject {
	operation := rumOperation(r.Aggregate)
	measure := any(nil)
	sortField := "*"
	if r.Measure != "" {
		measure, sortField = r.Measure, r.Measure
	}
	groupBy := r.GroupBy
	if len(groupBy) == 0 {
		groupBy = []string{"*"}
	}
	limitTo, limitToValue := r.limit()
	var adv []*jsObject
	for _, by := range groupBy {
		g := newJSObject()
		g.set("by", by)
		g.set("limitTo", limitTo)
		g.set("limitToValue", limitToValue)
		g.set("sortAggregation", operation)
		g.set("sortField", sortField)
		adv = append(adv, g)
	}
	var filters []*jsObject
	for _, c := range r.chips() {
		values := newJSObject()
		values.set(c.value, 1)
		v := newJSObject()
		v.set("facet", c.key)
		v.set("operator", c.op)
		v.set("values", values)
		f := newJSObject()
		f.set("type", "selectedFacetValue")
		f.set("value", v)
		filters = append(filters, f)
	}
	if filters == nil {
		filters = []*jsObject{}
	}
	agg := newJSObject()
	agg.set("measure", measure)
	agg.set("operation", operation)
	bar := newJSObject()
	bar.set("filters", filters)
	rollup := r.RollUp
	if rollup == "" {
		rollup = "auto"
	}
	q := newJSObject()
	q.set("advancedGroupBys", adv)
	q.set("groupBys", groupBy)
	q.set("isActive", true)
	q.set("limitTo", limitTo)
	q.set("limitToValue", limitToValue)
	q.set("measure", measure)
	q.set("multiAggregations", []*jsObject{agg})
	q.set("operation", operation)
	q.set("queryKey", "a")
	q.set("rollup", rollup)
	q.set("searchBarState", bar)
	q.set("visualizeAs", "list")
	return q
}

// scope is the builder JSON's scope keys, as buildQuery writes them before `queries`.
func (r Rum) scope() *jsObject {
	o := newJSObject()
	o.set("applicationFilter", r.Application)
	o.set("eventType", r.eventType())
	rumFilterMapsOf(r.chips()).setInto(o)
	return o
}

// Expr implements Stream: buildRumAlertExpr's timeSeries document.
func (r Rum) Expr(s *Spec, _ int64) (string, error) {
	operation := rumOperation(r.Aggregate)
	field, aggregation := "*", "count"
	if r.Measure != "" {
		field, aggregation = r.Measure, operation
	}
	limitTo, limitToValue := r.limit()
	var groups []string
	for _, by := range r.GroupBy {
		if by == "*" {
			continue
		}
		sortField := "*"
		if r.Measure != "" {
			sortField = r.Measure
		}
		groups = append(groups, `{ field: "`+by+`", limit: `+itoa(int64(limitToValue))+`, sort: { order: "`+limitTo+
			`", aggregation: "`+operation+`", field: "`+sortField+`" } }`)
	}
	durationSecs := queryLookbackSeconds(s.Window)
	rollUp := rollupWindowToSeconds(r.RollUp)
	if rollUp == 0 {
		rollUp = rollUpBar(durationSecs)
	}
	const in = ",\n        "
	args := "eventType: " + r.eventType() +
		in + `timestamp: "` + s.QueryTimestamp + `"` +
		in + "durationSecs: " + itoa(durationSecs) +
		in + "filter: " + rumFilterQuery(rumFilterMapsOf(r.chips()), r.Application) +
		in + "rollupSeconds: " + itoa(rollUp) +
		in + `aggregate: { field: "` + field + `", aggregation: "` + aggregation + `" }` +
		in + "groupBy: [" + strings.Join(groups, ", ") + "]"
	query := "\n    query {\n      timeSeries(\n        " + args +
		"\n      ) {\n        dimensions,\n        points {\n          ts,\n          value,\n        }\n      }\n    }\n  "
	return graphqlEnvelope(query), nil
}

// ExtraAnnotations implements Stream: extraData in legacy's RUM shape, the
// scope nested under rumSpecificData with the queries again as `searches`.
func (r Rum) ExtraAnnotations(*Spec) map[string]string {
	queries := []*jsObject{r.builderQuery()}
	scope := r.scope()
	scope.set("rumQueryType", "query")
	scope.set("searches", queries)
	o := newJSObject()
	o.set("formulas", []any{})
	o.set("queries", queries)
	o.set("queryType", "query")
	o.set("rumSpecificData", scope)
	return map[string]string{"extraData": jsonStringify(o)}
}

// rumNumberRE is a plain decimal number, as a >= or <= value must be.
var rumNumberRE = regexp.MustCompile(`^[+-]?(\d+\.?\d*|\.\d+)([eE][+-]?\d+)?$`)

// Validate implements Stream: what the RUM builder and the editor accept.
func (r Rum) Validate(s *Spec) []error {
	var errs []error
	add := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }
	if s.Detection.Type != TypeThreshold {
		add("%s: RUM alerts offer threshold detection only", s.Detection.Type)
	}
	if r.EventType != "" && !contains(RumEventTypes, r.EventType) {
		add("rum.event_type: must be one of %v", RumEventTypes)
	}
	errs = append(errs, validateFilters("rum.filter", r.Filters, RumFilterOperators)...)
	bounds := map[string]bool{}
	include, exclude := map[string]bool{}, map[string]bool{}
	for i, f := range r.Filters {
		p := fmt.Sprintf("rum.filter[%d]", i)
		switch f.Operator {
		case FilterEq:
			include[f.Attribute] = true
		case FilterNeq:
			exclude[f.Attribute] = true
		case FilterRegex:
			// The values are joined into one chip that the editor splits at
			// " OR ": a value ending in " OR" would merge with the next one
			// ("x OR" and "y" read back as "x" and "OR y").
			if len(f.Values) > 1 {
				var want []string
				for _, v := range f.Values {
					want = append(want, strings.Split(v, rumRegexOr)...)
				}
				joined := strings.Join(f.Values, rumRegexOr)
				if got := strings.Split(joined, rumRegexOr); !slices.Equal(got, want) {
					add("%s: the values are written as one chip, %q, which the editor splits at \" OR \" into %q; "+
						"remove the trailing OR from a value", p, joined, got)
				}
			}
		case FilterNotRegex:
			for _, v := range f.Values {
				if strings.Contains(v, " OR ") {
					add("%s: %q: the editor splits a regex at \" OR \" and ORs the parts, which for !~ matches nearly everything; "+
						"write one !~ filter per pattern", p, v)
				}
			}
		case ">=", "<=":
			if !rumMeasures[f.Attribute] {
				add("%s: %s compares a numeric measure (such as view.loading_time), and %q isn't one", p, f.Operator, f.Attribute)
				continue
			}
			if len(f.Values) != 1 {
				add("%s: a %s bound takes exactly one value", p, f.Operator)
				continue
			}
			if !rumNumberRE.MatchString(f.Values[0]) {
				add("%s: %q isn't a number", p, f.Values[0])
			} else if _, ok := jsParseFloat(f.Values[0]); !ok {
				add("%s: %q is out of range (the editor drops a bound that isn't a finite number)", p, f.Values[0])
			}
			key := f.Attribute + " " + f.Operator
			if bounds[key] {
				add("%s: %s already has a %s bound; the editor keeps only the last", p, f.Attribute, f.Operator)
			}
			bounds[key] = true
		}
	}
	for attr := range include {
		if exclude[attr] {
			add("rum.filter: %s has both = and != filters, which the editor runs as != for every value (it excludes the "+
				"included values too); use = or != on it, not both", attr)
		}
	}
	if r.Aggregate != "" && !contains(RumAggregates, r.Aggregate) {
		add("rum.aggregate: must be one of %v", RumAggregates)
	}
	// Without a measure the editor's query counts events, not distinct values.
	if r.Aggregate == "distinctcount" && r.Measure == "" {
		add("rum.measure: distinctcount counts the distinct values of a field; set measure (without one the query would count events instead)")
	}
	if r.Aggregate != "" && r.Aggregate != "count" && r.Aggregate != "distinctcount" {
		switch {
		case r.Measure == "":
			add("rum.measure: %s aggregates a numeric measure, such as view.loading_time", r.Aggregate)
		case rumDimensions[r.Measure]:
			add("rum.measure: %s aggregates a numeric measure, and %s is a string dimension", r.Aggregate, r.Measure)
		}
	}
	// Written unescaped into the query, as the editor writes them.
	for _, name := range append([]string{r.Measure}, r.GroupBy...) {
		if unsafeQueryName(name) {
			add("rum: %q can't be a measure or group-by: the query names it unescaped, so a quote, backslash or control character would break it", name)
		}
	}
	for _, g := range r.GroupBy {
		if g == "" || g == "*" {
			add("rum.group_by: %q isn't a field to group by", g)
		}
	}
	if r.Limit != nil {
		if !contains(LimitDirections, r.Limit.Direction) {
			add("rum.limit: direction must be \"top\" or \"bottom\"")
		}
		if !containsInt(LimitCounts, r.Limit.Count) {
			add("rum.limit: count must be one of %v", LimitCounts)
		}
	}
	if r.RollUp != "" && !contains(RollUps, r.RollUp) {
		add("rum.roll_up: must be one of %v", RollUps)
	}
	return errs
}

// --- import ---

type rumExtraScope struct {
	ApplicationFilter         *string         `json:"applicationFilter"`
	EventType                 *string         `json:"eventType"`
	SeriesOperation           string          `json:"seriesOperation"`
	IDSearch                  string          `json:"idSearch"`
	FacetRegex                []rumExtraRegex `json:"facetRegex"`
	SelectedFacetRangeByName  json.RawMessage `json:"selectedFacetRangeByName"`
	SelectedFacetValuesByName json.RawMessage `json:"selectedFacetValuesByName"`
}

type rumExtraRegex struct {
	IsEqual *bool  `json:"isEqual"`
	Name    string `json:"name"`
	Value   string `json:"value"`
}

// mergeFrom overlays the scope fields o sets (`{...builderState, ...rum}`).
func (s *rumExtraScope) mergeFrom(o rumExtraScope, raw json.RawMessage) {
	keys := map[string]bool{}
	for _, k := range orderedObjectKeys(raw) {
		keys[k] = true
	}
	if keys["applicationFilter"] {
		s.ApplicationFilter = o.ApplicationFilter
	}
	if keys["eventType"] {
		s.EventType = o.EventType
	}
	if keys["seriesOperation"] {
		s.SeriesOperation = o.SeriesOperation
	}
	if keys["idSearch"] {
		s.IDSearch = o.IDSearch
	}
	if keys["facetRegex"] {
		s.FacetRegex = o.FacetRegex
	}
	if keys["selectedFacetRangeByName"] {
		s.SelectedFacetRangeByName = o.SelectedFacetRangeByName
	}
	if keys["selectedFacetValuesByName"] {
		s.SelectedFacetValuesByName = o.SelectedFacetValuesByName
	}
}

// rumSeriesOperations names the performance-chart endpoints.
var rumSeriesOperations = map[string]string{
	"crashSeries": "crash rate", "errorSeries": "error rate", "frozenFrameSeries": "frozen-frame rate", "slowRenderSeries": "slow-render rate",
}

// readRum reads a RUM rule from extraData, the only record of its builder
// query: the scope from rumSpecificData over the top level, as firebird
// reopens it, and the query from queries[0].
func readRum(s *Spec, ann map[string]string, expr string) error {
	raw := ann["extraData"]
	var extra struct {
		rumExtraScope
		Formulas        []any             `json:"formulas"`
		Queries         []json.RawMessage `json:"queries"`
		RumSpecificData json.RawMessage   `json:"rumSpecificData"`
	}
	if json.Unmarshal([]byte(raw), &extra) != nil || len(extra.Queries) == 0 {
		return errors.New("it has no readable RUM extraData annotation, the only record of its query the editors reopen it from")
	}
	scope := extra.rumExtraScope
	if len(extra.RumSpecificData) > 0 && string(extra.RumSpecificData) != "null" {
		var nested rumExtraScope
		if err := json.Unmarshal(extra.RumSpecificData, &nested); err != nil {
			return fmt.Errorf("its extraData rumSpecificData isn't readable: %w", err)
		}
		scope.mergeFrom(nested, extra.RumSpecificData)
	}
	if op := scope.SeriesOperation; op != "" {
		what := rumSeriesOperations[op]
		if what == "" {
			what = op
		}
		return fmt.Errorf("it was created from a RUM performance chart and watches the %s (%s), which this provider "+
			"doesn't write; it manages RUM alerts on event counts and aggregates only", what, op)
	}
	if scope.IDSearch != "" {
		return errors.New("it searches a view id, which this provider doesn't write")
	}
	if len(extra.Queries) > 1 || len(extra.Formulas) > 0 {
		return errors.New("its query has several queries or a formula, which this provider doesn't write")
	}
	var q struct {
		AdvancedGroupBys []struct {
			By           *string  `json:"by"`
			LimitTo      *string  `json:"limitTo"`
			LimitToValue *float64 `json:"limitToValue"`
		} `json:"advancedGroupBys"`
		GroupBys          []string `json:"groupBys"`
		LimitTo           *string  `json:"limitTo"`
		LimitToValue      *float64 `json:"limitToValue"`
		Measure           *string  `json:"measure"`
		Operation         *string  `json:"operation"`
		MultiAggregations []struct {
			Measure   *string `json:"measure"`
			Operation *string `json:"operation"`
		} `json:"multiAggregations"`
		Rollup         *string `json:"rollup"`
		SearchBarState struct {
			Filters []struct {
				Type  string `json:"type"`
				Value *struct {
					Facet    string          `json:"facet"`
					Operator *string         `json:"operator"`
					Values   json.RawMessage `json:"values"`
				} `json:"value"`
			} `json:"filters"`
		} `json:"searchBarState"`
	}
	if err := json.Unmarshal(extra.Queries[0], &q); err != nil {
		return fmt.Errorf("its extraData query isn't readable: %w", err)
	}
	r := Rum{}
	if scope.ApplicationFilter != nil {
		r.Application = *scope.ApplicationFilter
	}
	if scope.EventType != nil && *scope.EventType != "VIEW" {
		r.EventType = *scope.EventType
	}
	// Filters: searchBarState's chips, else the flat maps (rumFilterToQueryFilters).
	var cs []chip
	for _, f := range q.SearchBarState.Filters {
		if f.Type != "selectedFacetValue" || f.Value == nil || f.Value.Facet == "" {
			continue
		}
		op := FilterEq
		if f.Value.Operator != nil {
			op = *f.Value.Operator
		}
		value := ""
		if keys := orderedObjectKeys(f.Value.Values); len(keys) > 0 {
			value = keys[0]
		}
		cs = append(cs, chip{f.Value.Facet, op, value})
	}
	if len(cs) == 0 {
		cs = rumChipsFromMaps(scope)
	}
	for _, c := range cs {
		op := c.op
		switch op {
		case ">":
			op = ">="
		case "<":
			op = "<="
		}
		if !contains(RumFilterOperators, op) {
			return fmt.Errorf("it has a filter with operator %q, which the editor doesn't run on RUM", c.op)
		}
		// A regex chip's alternatives are one filter's values; separate regex
		// chips AND, so they stay separate filters.
		if op == FilterRegex {
			r.Filters = append(r.Filters, Filter{Attribute: c.key, Operator: op, Values: strings.Split(c.value, rumRegexOr)})
			continue
		}
		if n := len(r.Filters); n > 0 && r.Filters[n-1].Attribute == c.key && r.Filters[n-1].Operator == op && op != ">=" && op != "<=" {
			r.Filters[n-1].Values = append(r.Filters[n-1].Values, c.value)
			continue
		}
		r.Filters = append(r.Filters, Filter{Attribute: c.key, Operator: op, Values: []string{c.value}})
	}
	operation, measure := q.Operation, q.Measure
	if len(q.MultiAggregations) > 0 {
		if q.MultiAggregations[0].Operation != nil {
			operation = q.MultiAggregations[0].Operation
		}
		measure = q.MultiAggregations[0].Measure
	}
	switch op := ptrOr(operation, "count"); op {
	case "count":
	case "distinctcount", "avg", "sum", "min", "max":
		r.Aggregate = op
	case "percentile50", "percentile75", "percentile90", "percentile95", "percentile99":
		r.Aggregate = "p" + strings.TrimPrefix(op, "percentile")
	default:
		return fmt.Errorf("its aggregate %q isn't one the editor offers", op)
	}
	r.Measure = strings.TrimPrefix(ptrOr(measure, ""), "@")
	var groupBy []string
	if len(q.AdvancedGroupBys) > 0 {
		for _, g := range q.AdvancedGroupBys {
			groupBy = append(groupBy, ptrOr(g.By, ""))
		}
	} else {
		groupBy = q.GroupBys
	}
	for _, g := range groupBy {
		if g != "" && g != "*" {
			r.GroupBy = append(r.GroupBy, g)
		}
	}
	limitTo, limitToValue := q.LimitTo, q.LimitToValue
	if len(q.AdvancedGroupBys) > 0 {
		if limitTo == nil {
			limitTo = q.AdvancedGroupBys[0].LimitTo
		}
		if limitToValue == nil {
			limitToValue = q.AdvancedGroupBys[0].LimitToValue
		}
	}
	for _, g := range q.AdvancedGroupBys {
		if d := ptrOr(g.LimitTo, ""); d != "" && d != "top" && d != "bottom" {
			return fmt.Errorf("its group-by limit direction, %q, isn't top or bottom", d)
		}
	}
	dir, count := "top", 10
	switch d := ptrOr(limitTo, ""); d {
	case "", "top":
	case "bottom":
		dir = "bottom"
	default:
		return fmt.Errorf("its group-by limit direction, %q, isn't top or bottom", d)
	}
	if limitToValue != nil && *limitToValue != 0 {
		count = int(*limitToValue)
		if float64(count) != *limitToValue || !containsInt(LimitCounts, count) {
			return fmt.Errorf("its group-by limit, %v, isn't one the editor offers (%v)", *limitToValue, LimitCounts)
		}
	}
	if dir != "top" || count != 10 {
		r.Limit = &EventsLimit{Direction: dir, Count: count}
	}
	if rollup := ptrOr(q.Rollup, "auto"); rollup != "auto" {
		r.RollUp = rollup
	}
	if errs := r.Validate(&Spec{Detection: Detection{Type: TypeThreshold}}); len(errs) > 0 {
		return fmt.Errorf("its query isn't one the provider writes: %w", errs[0])
	}
	s.Stream = r
	s.QueryTimestamp = QueryTimestamp(expr)
	return nil
}

// rumChipsFromMaps is rumFilterToQueryFilters (src/domains/rum/api.ts).
func rumChipsFromMaps(s rumExtraScope) []chip {
	var out []chip
	// Object.entries order: JSON.parse's key order, integer-like keys first.
	byName := map[string]json.RawMessage{}
	_ = json.Unmarshal(s.SelectedFacetValuesByName, &byName)
	for _, key := range jsKeyOrder(s.SelectedFacetValuesByName) {
		values := map[string]float64{}
		_ = json.Unmarshal(byName[key], &values)
		for _, v := range jsKeyOrder(byName[key]) {
			op := FilterEq
			if values[v] == 0 {
				op = FilterNeq
			}
			out = append(out, chip{key, op, v})
		}
	}
	for _, r := range s.FacetRegex {
		op := FilterNotRegex
		if r.IsEqual != nil && *r.IsEqual {
			op = FilterRegex
		}
		out = append(out, chip{r.Name, op, r.value()})
	}
	ranges := map[string]json.RawMessage{}
	_ = json.Unmarshal(s.SelectedFacetRangeByName, &ranges)
	for _, key := range jsKeyOrder(s.SelectedFacetRangeByName) {
		var b struct {
			Lower *float64 `json:"lower"`
			Upper *float64 `json:"upper"`
		}
		_ = json.Unmarshal(ranges[key], &b)
		if b.Lower != nil {
			out = append(out, chip{key, ">=", jsNumber(*b.Lower).String()})
		}
		if b.Upper != nil {
			out = append(out, chip{key, "<=", jsNumber(*b.Upper).String()})
		}
	}
	return out
}

func (r rumExtraRegex) value() string { return r.Value }

// jsKeyOrder is a JSON object's keys in the order JSON.parse leaves them.
func jsKeyOrder(raw json.RawMessage) []string {
	o := newJSObject()
	for _, k := range orderedObjectKeys(raw) {
		o.set(k, nil)
	}
	return o.orderedKeys()
}

func ptrOr(p *string, def string) string {
	if p == nil {
		return def
	}
	return *p
}
