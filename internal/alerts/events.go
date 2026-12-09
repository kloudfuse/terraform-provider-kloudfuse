package alerts

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// Events is the events stream: event counts (or distinct counts of a
// field) over the events matching the filters, per group, written as
// firebird writes them: query A from buildEventsAlertExpr
// (src/domains/alerts/alertQueryExpr.ts) over the events builder's JSON
// (eventsAdapter.buildQuery), which extraData keeps.
type Events struct {
	Filters     []Filter
	GroupBy     []string
	CountUnique string
	Limit       EventsLimit
	// RollUp is the builder's "roll up every" token. A rule takes one
	// count per group over its whole window, so it only rides in extraData.
	RollUp string
}

// EventsLimit is the top/bottom-N cap on the groups.
type EventsLimit struct {
	Direction string // top | bottom
	Count     int
}

// Options the events builder offers.
var (
	EventsFilterOperators = []string{FilterEq, FilterNeq, FilterRegex, FilterNotRegex, FilterStarts, FilterContains, FilterEnds,
		FilterExists, FilterNotExists, FilterSearch, FilterNotSearch}
	LimitDirections = []string{"top", "bottom"}
	LimitCounts     = []int{5, 10, 25, 50}
	RollUps         = []string{"auto", "10s", "30s", "1m", "5m", "10m", "15m", "30m", "1h"}
)

// eventFacets are the event columns (filtered with an @ prefix); every
// other name is a label (events/api.ts EVENT_FACET_NAMES).
var eventFacets = map[string]bool{
	"aggregation_key": true, "event_type": true, "host": true, "id": true, "priority": true, "severity": true, "source": true, "text": true,
}

func facetFilterName(name string) string {
	if eventFacets[name] {
		return "@" + name
	}
	return name
}

// RuleType implements Stream.
func (Events) RuleType() string { return "events" }

// DatasourceName implements Stream.
func (Events) DatasourceName() string { return "KfuseEventsAlertsDatasource" }

// StoredDatasourceType implements Stream: the resolved type (prometheus).
func (Events) StoredDatasourceType(resolved string) string { return resolved }

// SupportsDefaultZero implements Stream.
func (Events) SupportsDefaultZero(string) bool { return false }

// IntervalSecs implements Stream.
func (Events) IntervalSecs(s *Spec, minStepSecs int64) int64 {
	return alertQueryIntervalSecs(queryLookbackSeconds(s.Window), minStepSecs)
}

func (e Events) withDefaults() Events {
	if e.Limit.Direction == "" {
		e.Limit.Direction = "top"
	}
	if e.Limit.Count == 0 {
		e.Limit.Count = 5
	}
	if e.RollUp == "" {
		e.RollUp = "auto"
	}
	return e
}

// eventFilter is events/api.ts's EventFilter: chips merged by key and
// operator (their values OR), key-exists and free text unmerged.
type eventFilter struct {
	facet, operator string
	values          *jsObject
}

func eventFilters(cs []chip) []*eventFilter {
	var out []*eventFilter
	groups := map[string]*eventFilter{}
	for _, c := range cs {
		if c.key == chipSearchKey {
			v := newJSObject()
			v.set(c.value, 1)
			out = append(out, &eventFilter{c.key, c.op, v})
			continue
		}
		flag := 1
		if c.op == FilterNeq {
			flag = 0
		}
		exists := c.op == FilterExists || c.op == chipNotExists
		gk := c.key + "\x00" + c.op
		if g, ok := groups[gk]; ok {
			if !exists {
				g.values.set(c.value, flag)
			}
			continue
		}
		f := &eventFilter{c.key, c.op, newJSObject()}
		if !exists {
			f.values.set(c.value, flag)
		}
		groups[gk] = f
		out = append(out, f)
	}
	return out
}

var eventOpField = map[string]string{"!=": "neq", "!~": "nregex", "**": "contains", "*~": "startsWith", "=": "eq", "=~": "regex", "~*": "endsWith"}

// eventFilterClause is events/api.ts's eventFilterClause.
func eventFilterClause(f *eventFilter) string {
	if f.operator == chipTermsExist || f.operator == chipNotTermsExist {
		var clauses []string
		for _, v := range f.values.orderedKeys() {
			val := escapeGraphQLValue(v)
			anyColumn := `{or: [{contains: {name: "@text", value: "` + val + `"}}, {contains: {name: "@title", value: "` + val + `"}}]}`
			if f.operator == chipNotTermsExist {
				anyColumn = "{not: " + anyColumn + "}"
			}
			clauses = append(clauses, anyColumn)
		}
		switch len(clauses) {
		case 0:
			return ""
		case 1:
			return clauses[0]
		}
		return "{and: [" + strings.Join(clauses, ", ") + "]}"
	}
	name := facetFilterName(strings.TrimPrefix(f.facet, "@"))
	if f.operator == FilterExists || f.operator == chipNotExists {
		clause := `{keyExists: "` + escapeGraphQLValue(name) + `"}`
		if f.operator == chipNotExists {
			return "{not: " + clause + "}"
		}
		return clause
	}
	field, ok := eventOpField[f.operator]
	if !ok {
		field = "eq"
	}
	values := f.values.orderedKeys()
	if len(values) == 0 {
		return ""
	}
	parts := make([]string, len(values))
	for i, v := range values {
		parts[i] = "{" + field + `: {name: "` + escapeGraphQLValue(name) + `", value: "` + escapeGraphQLValue(v) + `"}}`
	}
	if len(parts) == 1 {
		return parts[0]
	}
	combiner := "or"
	if field == "neq" || field == "nregex" {
		combiner = "and"
	}
	return "{" + combiner + ": [" + strings.Join(parts, ", ") + "]}"
}

func eventFilterQuery(filters []*eventFilter) string {
	var clauses []string
	for _, f := range filters {
		if c := eventFilterClause(f); c != "" {
			clauses = append(clauses, c)
		}
	}
	return "{and: [" + strings.Join(clauses, ", ") + "]}"
}

// Expr implements Stream: buildEventsAlertExpr, text for text.
func (e Events) Expr(s *Spec, _ int64) (string, error) {
	e = e.withDefaults()
	countUnique := "null"
	if e.CountUnique != "" {
		countUnique = `"` + escapeGraphQLValue(facetFilterName(e.CountUnique)) + `"`
	}
	groupBys := ""
	if len(e.GroupBy) > 0 {
		quoted := make([]string, len(e.GroupBy))
		for i, g := range e.GroupBy {
			quoted[i] = `"` + escapeGraphQLValue(facetFilterName(g)) + `"`
		}
		groupBys = "groupBys: [" + strings.Join(quoted, ", ") + "],"
	}
	topType := "Top"
	if e.Limit.Direction == "bottom" {
		topType = "Bottom"
	}
	const in = "\n        "
	args := "countUnique: " + countUnique + "," +
		in + "durationSecs: " + itoa(queryLookbackSeconds(s.Window)) + "," +
		in + "filter: " + eventFilterQuery(eventFilters(chips(e.Filters))) + "," +
		in + groupBys +
		in + // no roundSecs: an alert wants the whole-window aggregate
		in + `timestamp: "` + s.QueryTimestamp + `",` +
		in + "topOrBottomK: { type: " + topType + ", k: " + strconv.Itoa(e.Limit.Count) + " }"
	query := "\n    {\n      eventCounts(\n        " + args + "\n      ) {\n        timestamp\n        count\n        keys\n        values\n      }\n    }\n  "
	return graphqlEnvelope(query), nil
}

// eventsExtraQuery is eventsAdapter.buildQuery's query, in its key order.
type eventsExtraQuery struct {
	AdvancedGroupBys  []eventsGroupBy     `json:"advancedGroupBys"`
	GroupBys          []string            `json:"groupBys"`
	IsActive          bool                `json:"isActive"`
	LimitTo           string              `json:"limitTo"`
	LimitToValue      int                 `json:"limitToValue"`
	Measure           *string             `json:"measure"`
	MultiAggregations []eventsAggregation `json:"multiAggregations"`
	Operation         string              `json:"operation"`
	QueryKey          string              `json:"queryKey"`
	Rollup            string              `json:"rollup"`
	SearchBarState    eventsSearchBar     `json:"searchBarState"`
	VisualizeAs       string              `json:"visualizeAs"`
}

type eventsGroupBy struct {
	By           string `json:"by"`
	LimitTo      string `json:"limitTo"`
	LimitToValue int    `json:"limitToValue"`
}

type eventsAggregation struct {
	Measure   *string `json:"measure"`
	Operation string  `json:"operation"`
}

type eventsSearchBar struct {
	EventIDSearch string              `json:"eventIdSearch"`
	Filters       []eventsExtraFilter `json:"filters"`
}

type eventsExtraFilter struct {
	Type  string           `json:"type"`
	Value eventsExtraValue `json:"value"`
}

type eventsExtraValue struct {
	Facet    string    `json:"facet"`
	Operator string    `json:"operator"`
	Values   *jsObject `json:"values"`
}

// builderQuery is the events builder's query for e.
func (e Events) builderQuery() eventsExtraQuery {
	e = e.withDefaults()
	groupBy := e.GroupBy
	if len(groupBy) == 0 {
		groupBy = []string{"*"}
	}
	var measure *string
	operation := "count"
	if e.CountUnique != "" {
		m := e.CountUnique
		measure, operation = &m, "distinctcount"
	}
	q := eventsExtraQuery{
		GroupBys: groupBy, IsActive: true, LimitTo: e.Limit.Direction, LimitToValue: e.Limit.Count,
		Measure: measure, MultiAggregations: []eventsAggregation{{measure, operation}}, Operation: operation,
		QueryKey: "a", Rollup: e.RollUp, SearchBarState: eventsSearchBar{Filters: []eventsExtraFilter{}}, VisualizeAs: "list",
	}
	for _, by := range groupBy {
		q.AdvancedGroupBys = append(q.AdvancedGroupBys, eventsGroupBy{by, e.Limit.Direction, e.Limit.Count})
	}
	for _, f := range eventFilters(chips(e.Filters)) {
		q.SearchBarState.Filters = append(q.SearchBarState.Filters, eventsExtraFilter{"selectedFacetValue", eventsExtraValue{f.facet, f.operator, f.values}})
	}
	return q
}

// ExtraAnnotations implements Stream: extraData, the builder's JSON with
// the alert-level keys ({...builderState, formulas: [], queryType}).
func (e Events) ExtraAnnotations(*Spec) map[string]string {
	return map[string]string{"extraData": jsonStringify(struct {
		Queries   []eventsExtraQuery `json:"queries"`
		Formulas  []any              `json:"formulas"`
		QueryType string             `json:"queryType"`
	}{[]eventsExtraQuery{e.builderQuery()}, []any{}, "query"})}
}

// Validate implements Stream: what the events builder can express.
func (e Events) Validate(s *Spec) []error {
	var errs []error
	add := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }
	if s.Detection.Type != TypeThreshold {
		add("%s: events alerts offer threshold detection only", s.Detection.Type)
	}
	errs = append(errs, validateFilters("events.filter", e.Filters, EventsFilterOperators)...)
	for _, g := range e.GroupBy {
		if g == "" || g == "*" {
			add("events.group_by: %q isn't a field to group by", g)
		}
	}
	if e.Limit.Direction != "" && !contains(LimitDirections, e.Limit.Direction) {
		add("events.limit: direction must be \"top\" or \"bottom\"")
	}
	if e.Limit.Count != 0 && !containsInt(LimitCounts, e.Limit.Count) {
		add("events.limit: count must be one of %v", LimitCounts)
	}
	if e.RollUp != "" && !contains(RollUps, e.RollUp) {
		add("events.roll_up: must be one of %v", RollUps)
	}
	return errs
}

func containsInt(list []int, n int) bool {
	for _, v := range list {
		if v == n {
			return true
		}
	}
	return false
}

// validateFilters checks filter blocks against a stream's operators.
func validateFilters(path string, filters []Filter, operators []string) []error {
	var errs []error
	for i, f := range filters {
		p := fmt.Sprintf("%s[%d]", path, i)
		switch {
		case !contains(operators, f.Operator):
			errs = append(errs, fmt.Errorf("%s: operator %q isn't one of %v", p, f.Operator, operators))
		case isSearchFilter(f.Operator) && f.Attribute != "":
			errs = append(errs, fmt.Errorf("%s: a %s filter searches the message text and names no attribute", p, f.Operator))
		case !isSearchFilter(f.Operator) && f.Attribute == "":
			errs = append(errs, fmt.Errorf("%s: attribute is required for operator %q", p, f.Operator))
		case isExistsFilter(f.Operator) && len(f.Values) > 0:
			errs = append(errs, fmt.Errorf("%s: an %s filter takes no values", p, f.Operator))
		case !isExistsFilter(f.Operator) && len(f.Values) == 0:
			errs = append(errs, fmt.Errorf("%s: at least one value is required for operator %q", p, f.Operator))
		}
	}
	return errs
}

// --- import ---

// readEvents reads an events rule from extraData, the only record of its
// builder query.
func readEvents(s *Spec, ann map[string]string, expr string) error {
	var extra struct {
		Queries  []json.RawMessage `json:"queries"`
		Formulas []any             `json:"formulas"`
	}
	if json.Unmarshal([]byte(ann["extraData"]), &extra) != nil || len(extra.Queries) == 0 {
		return errors.New("it has no readable events extraData annotation, the only record of its query the editors reopen it from")
	}
	if len(extra.Queries) > 1 || len(extra.Formulas) > 0 {
		return errors.New("its query has several queries or a formula, which this provider doesn't write")
	}
	var q struct {
		AdvancedGroupBys []struct {
			By           *string `json:"by"`
			LimitTo      string  `json:"limitTo"`
			LimitToValue any     `json:"limitToValue"`
		} `json:"advancedGroupBys"`
		GroupBys          []any  `json:"groupBys"`
		LimitTo           string `json:"limitTo"`
		LimitToValue      any    `json:"limitToValue"`
		Measure           any    `json:"measure"`
		MultiAggregations []struct {
			Measure any `json:"measure"`
		} `json:"multiAggregations"`
		Operation      string `json:"operation"`
		Rollup         string `json:"rollup"`
		SearchBarState struct {
			Filters []struct {
				Type  string `json:"type"`
				Value struct {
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
	e := Events{RollUp: q.Rollup}
	for _, f := range q.SearchBarState.Filters {
		if f.Type != "selectedFacetValue" || f.Value.Facet == "" {
			continue
		}
		op := "="
		if f.Value.Operator != nil {
			op = *f.Value.Operator
		}
		values := orderedObjectKeys(f.Value.Values)
		switch {
		case f.Value.Facet == chipSearchKey && (op == chipTermsExist || op == chipNotTermsExist || op == "grep" || op == "ngrep"):
			tfOp := FilterSearch
			if op == chipNotTermsExist || op == "ngrep" {
				tfOp = FilterNotSearch
			}
			e.Filters = append(e.Filters, Filter{Operator: tfOp, Values: values})
		case op == FilterExists:
			e.Filters = append(e.Filters, Filter{Attribute: f.Value.Facet, Operator: FilterExists})
		case op == chipNotExists:
			e.Filters = append(e.Filters, Filter{Attribute: f.Value.Facet, Operator: FilterNotExists})
		default:
			e.Filters = append(e.Filters, Filter{Attribute: f.Value.Facet, Operator: op, Values: values})
		}
	}
	var groupBy []string
	for _, g := range q.AdvancedGroupBys {
		if g.By != nil {
			groupBy = append(groupBy, *g.By)
		}
	}
	if len(groupBy) == 0 {
		for _, g := range q.GroupBys {
			if str, ok := g.(string); ok {
				groupBy = append(groupBy, str)
			}
		}
	}
	for _, g := range groupBy {
		if g != "*" {
			e.GroupBy = append(e.GroupBy, g)
		}
	}
	measure := q.Measure
	if measure == nil && len(q.MultiAggregations) > 0 {
		measure = q.MultiAggregations[0].Measure
	}
	if m, ok := measure.(string); ok && q.Operation == "distinctcount" {
		e.CountUnique = strings.TrimPrefix(m, "@")
	}
	limitTo, limitValue := q.LimitTo, q.LimitToValue
	if limitTo == "" && len(q.AdvancedGroupBys) > 0 {
		limitTo = q.AdvancedGroupBys[0].LimitTo
	}
	if limitValue == nil && len(q.AdvancedGroupBys) > 0 {
		limitValue = q.AdvancedGroupBys[0].LimitToValue
	}
	e.Limit.Direction = "top"
	if limitTo == "bottom" {
		e.Limit.Direction = "bottom"
	}
	switch v := limitValue.(type) {
	case float64:
		e.Limit.Count = int(v)
	case string:
		e.Limit.Count, _ = strconv.Atoi(v)
	}
	if e.Limit.Count == 0 {
		e.Limit.Count = 5
	}
	// Only what a configuration can say: an unusual editor rule would
	// otherwise import into state no valid configuration matches.
	if errs := e.Validate(&Spec{Detection: Detection{Type: TypeThreshold}}); len(errs) > 0 {
		return fmt.Errorf("its query isn't one the provider writes: %w", errs[0])
	}
	s.Stream = e
	s.QueryTimestamp = QueryTimestamp(expr)
	return nil
}
