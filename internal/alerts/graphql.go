package alerts

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Shared by the GraphQL streams (events now; traces and RUM next). Their
// rules evaluate a GraphQL document through a prometheus-shimmed alerts
// datasource, so query A is that document in an envelope, built from the
// query builder's own JSON; extraData holds that JSON, and it is the only
// record the editors (firebird and legacy) reopen such a rule from. The
// document bakes in the time of the save, which the query services replace
// with the evaluation's own (kfuse-golib's prom adapter sets
// END_TIMESTAMP_OVERRIDE): it is written as firebird writes it, kept while
// nothing else changes, and ignored by drift and import.

// graphqlRuleTypes are the streams whose query A is a GraphQL document
// with a baked timestamp.
var graphqlRuleTypes = map[string]bool{"events": true, "traces": true, "rum": true}

// CheckQueryDatasource refuses a rule whose query A doesn't run on the
// stream's datasource (uid dsUID): its datasourceUid must name it, and so
// must its model's datasource uid when there is one. The legacy editor
// writes the model's datasource as { type } alone
// (ui: alertCreateJsonHelper.ts, getAlertPromqlExprQuery).
func CheckQueryDatasource(r Rule, stream Stream, dsUID string) error {
	q := r.query("A")
	if q == nil {
		return fmt.Errorf("alert rule %q has no query A", r.UID)
	}
	if q.DatasourceUID != dsUID {
		return fmt.Errorf("alert rule %q queries datasource %q, not %s (%q), which %s alerts run on", r.UID,
			q.DatasourceUID, stream.DatasourceName(), dsUID, stream.RuleType())
	}
	if m, ok := q.Model["datasource"].(map[string]any); ok {
		if modelUID, _ := m["uid"].(string); modelUID != "" && modelUID != dsUID {
			return fmt.Errorf("alert rule %q's query A names datasource %q in its model, not %s (%q), which %s alerts run on", r.UID,
				modelUID, stream.DatasourceName(), dsUID, stream.RuleType())
		}
	}
	return nil
}

// graphqlEnvelope is alertQueryExpr.ts's graphqlEnvelope.
func graphqlEnvelope(query string) string {
	return jsonStringify(struct {
		OperationName *string  `json:"operationName"`
		Query         string   `json:"query"`
		Variables     struct{} `json:"variables"`
	}{Query: query})
}

// queryTimestampRE finds the baked timestamp: `timestamp: "…"` in the
// document, which is a JSON string inside the envelope.
var queryTimestampRE = regexp.MustCompile(`timestamp: \\"([^"\\]*)\\"`)

// QueryTimestamp is the timestamp baked into a GraphQL stream's query A, ""
// when there is none.
func QueryTimestamp(expr string) string {
	if m := queryTimestampRE.FindStringSubmatch(expr); m != nil {
		return m[1]
	}
	return ""
}

// normalizeQueryTimestamp blanks the baked timestamp, for comparisons.
func normalizeQueryTimestamp(expr string) string {
	return queryTimestampRE.ReplaceAllString(expr, `timestamp: \"\"`)
}

// --- the shared filter model ---

// Filter is one filter block: an attribute, an operator, and the values it
// matches (several values of one block are separate chips in the editor).
type Filter struct {
	Attribute string
	Operator  string
	Values    []string
}

// Filter operators, as the schema spells them. The value-matching ones are
// the editor's own symbols.
const (
	FilterEq        = "="
	FilterNeq       = "!="
	FilterRegex     = "=~"
	FilterNotRegex  = "!~"
	FilterStarts    = "*~"
	FilterContains  = "**"
	FilterEnds      = "~*"
	FilterExists    = "exists"
	FilterNotExists = "not_exists"
	FilterSearch    = "search"
	FilterNotSearch = "not_search"
)

// The query builder's chip operators and the free-text key.
const (
	chipNotExists     = "nexists"
	chipTermsExist    = "termsExist"
	chipNotTermsExist = "ntermsExist"
	chipSearchKey     = "_search"
)

// chip is one query-builder filter chip.
type chip struct{ key, op, value string }

// isSearchFilter reports a free-text filter, which names no attribute.
func isSearchFilter(op string) bool { return op == FilterSearch || op == FilterNotSearch }

// isExistsFilter reports a presence filter, which takes no values.
func isExistsFilter(op string) bool { return op == FilterExists || op == FilterNotExists }

// joinRegexAlternatives turns each =~ filter with several values into one
// with a single alternation, (a)|(b): the query services AND separate regex
// chips (firebird writes one chip per value), so the values of one filter
// would otherwise have to match all at once. Where the service anchors a
// pattern as ^(?:...)$, each alternative still matches the whole value. The
// legacy editor's import reads several positive regex values the same way.
func joinRegexAlternatives(filters []Filter) []Filter {
	out := make([]Filter, len(filters))
	for i, f := range filters {
		if f.Operator == FilterRegex && len(f.Values) > 1 {
			parts := make([]string, len(f.Values))
			for j, v := range f.Values {
				parts[j] = "(" + v + ")"
			}
			f.Values = []string{strings.Join(parts, "|")}
		}
		out[i] = f
	}
	return out
}

// splitRegexAlternatives is joinRegexAlternatives' inverse: the
// alternatives of a pattern that is (a)|(b)|..., each a whole plain group,
// and nil for any other pattern. A group starting with (? is a
// non-capturing or flag group, (?:a) or (?i:a), which the join never
// writes: split, its parts would not be patterns on their own.
func splitRegexAlternatives(v string) []string {
	var parts []string
	depth, start, inClass := 0, 0, false
	for i := 0; i < len(v); i++ {
		switch c := v[i]; {
		case c == '\\':
			i++
		case inClass:
			if c == ']' {
				inClass = false
			}
		case c == '[':
			inClass = true
		case c == '(':
			depth++
		case c == ')':
			depth--
			if depth < 0 {
				return nil
			}
		case c == '|' && depth == 0:
			parts = append(parts, v[start:i])
			start = i + 1
		}
	}
	if depth != 0 || inClass || len(parts) == 0 {
		return nil
	}
	parts = append(parts, v[start:])
	out := make([]string, len(parts))
	for i, p := range parts {
		if len(p) < 2 || p[0] != '(' || p[len(p)-1] != ')' || strings.HasPrefix(p, "(?") || !wholeGroup(p) {
			return nil
		}
		out[i] = p[1 : len(p)-1]
	}
	return out
}

// wholeGroup reports whether p's first parenthesis closes at its end.
func wholeGroup(p string) bool {
	depth, inClass := 0, false
	for i := 0; i < len(p); i++ {
		switch c := p[i]; {
		case c == '\\':
			i++
		case inClass:
			if c == ']' {
				inClass = false
			}
		case c == '[':
			inClass = true
		case c == '(':
			depth++
		case c == ')':
			depth--
			if depth == 0 {
				return i == len(p)-1
			}
		}
	}
	return false
}

// unsafeQueryName reports a field name the GraphQL streams can't write
// into a query, which names it unescaped as the editors do: a quote, a
// backslash or any control character would break the document.
func unsafeQueryName(name string) bool {
	return strings.ContainsAny(name, "\"\\") || strings.ContainsFunc(name, func(c rune) bool { return c < 0x20 })
}

// chips turns filter blocks into the chips the editor would hold.
func chips(filters []Filter) []chip {
	var out []chip
	for _, f := range filters {
		op, key := f.Operator, f.Attribute
		switch f.Operator {
		case FilterNotExists:
			op = chipNotExists
		case FilterSearch:
			op, key = chipTermsExist, chipSearchKey
		case FilterNotSearch:
			op, key = chipNotTermsExist, chipSearchKey
		}
		values := f.Values
		if len(values) == 0 {
			values = []string{""}
		}
		for _, v := range values {
			out = append(out, chip{key, op, v})
		}
	}
	return out
}

// jsObject is a JSON object whose keys keep JavaScript's property order:
// integer-like keys first in ascending order, then the rest as inserted.
type jsObject struct {
	keys   []string
	values map[string]any
}

func newJSObject() *jsObject { return &jsObject{values: map[string]any{}} }

func (o *jsObject) set(k string, v any) {
	if _, ok := o.values[k]; !ok {
		o.keys = append(o.keys, k)
	}
	o.values[k] = v
}

// arrayIndex reports a key JavaScript orders as an array index.
func arrayIndex(k string) (uint64, bool) {
	if k == "" || (len(k) > 1 && k[0] == '0') {
		return 0, false
	}
	n, err := strconv.ParseUint(k, 10, 32)
	return n, err == nil && n < 1<<32-1
}

// orderedKeys is Object.keys order.
func (o *jsObject) orderedKeys() []string {
	var ints, rest []string
	for _, k := range o.keys {
		if _, ok := arrayIndex(k); ok {
			ints = append(ints, k)
		} else {
			rest = append(rest, k)
		}
	}
	sort.SliceStable(ints, func(i, j int) bool {
		a, _ := arrayIndex(ints[i])
		b, _ := arrayIndex(ints[j])
		return a < b
	})
	return append(ints, rest...)
}

// MarshalJSON writes the object in JavaScript's key order.
func (o *jsObject) MarshalJSON() ([]byte, error) {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, k := range o.orderedKeys() {
		if i > 0 {
			b.WriteByte(',')
		}
		kb, err := marshalNoEscape(k)
		if err != nil {
			return nil, err
		}
		vb, err := marshalNoEscape(o.values[k])
		if err != nil {
			return nil, err
		}
		b.Write(kb)
		b.WriteByte(':')
		b.Write(vb)
	}
	b.WriteByte('}')
	return b.Bytes(), nil
}

func marshalNoEscape(v any) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(b.Bytes(), []byte("\n")), nil
}

// orderedObjectKeys returns a JSON object's keys in document order.
func orderedObjectKeys(raw json.RawMessage) []string {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return nil
	}
	var keys []string
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return keys
		}
		k, _ := t.(string)
		keys = append(keys, k)
		var skip json.RawMessage
		if dec.Decode(&skip) != nil {
			return keys
		}
	}
	return keys
}

// escapeGraphQLValue escapes a string for GraphQL source text: events'
// escapeEventValue, plus the control characters it leaves raw (\b, \f,
// \u00XX), which make the GraphQL string invalid.
func escapeGraphQLValue(v string) string {
	var b strings.Builder
	for _, r := range v {
		switch r {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		default:
			if r < 0x20 {
				fmt.Fprintf(&b, `\u%04X`, r)
			} else {
				b.WriteRune(r)
			}
		}
	}
	return b.String()
}
