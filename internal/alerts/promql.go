package alerts

import (
	"errors"
	"sort"
	"strings"

	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/promql/parser"
)

// PromQL handling for metrics alerts.
//
// Firebird parses queries with Kloudfuse's own Prometheus parser compiled to
// wasm, in a mode that also accepts Grafana's template variables. This file
// gets the same answers from the upstream Prometheus parser:
//
//   - the Kloudfuse functions a query may call (Kloudfuse's prometheus fork,
//     promql/parser/functions.go; firebird's kloudfuseFunctions.ts lists the
//     same ten) are registered in parser.Functions;
//   - every template variable ($__rate_interval, ${x}, [[x]]) is replaced by
//     a stand-in of exactly the same length before parsing, so every position
//     the parser reports is also a position in the original text and an
//     insertion point maps back without bookkeeping.

// kloudfuseFunctions are the functions Kloudfuse's PromQL adds, with the
// signatures its parser declares.
var kloudfuseFunctions = map[string]*parser.Function{
	"apdex": {Name: "apdex", ArgTypes: []parser.ValueType{parser.ValueTypeScalar, parser.ValueTypeScalar, parser.ValueTypeVector}, ReturnType: parser.ValueTypeVector},
	"kf_rolling_quantile": {Name: "kf_rolling_quantile", ArgTypes: []parser.ValueType{
		parser.ValueTypeVector, parser.ValueTypeScalar, parser.ValueTypeScalar, parser.ValueTypeScalar,
	}, ReturnType: parser.ValueTypeVector},
	"dbscan": {Name: "dbscan", ArgTypes: []parser.ValueType{
		parser.ValueTypeVector, parser.ValueTypeScalar, parser.ValueTypeScalar, parser.ValueTypeScalar,
	}, Variadic: 1, ReturnType: parser.ValueTypeVector},
	"default_zero": {Name: "default_zero", ArgTypes: []parser.ValueType{parser.ValueTypeVector}, Variadic: 1, ReturnType: parser.ValueTypeVector},
	"last_consecutive_values_match": {Name: "last_consecutive_values_match", ArgTypes: []parser.ValueType{
		parser.ValueTypeMatrix, parser.ValueTypeScalar, parser.ValueTypeScalar, parser.ValueTypeScalar, parser.ValueTypeScalar,
	}, ReturnType: parser.ValueTypeVector},
	"prophet": {Name: "prophet", ArgTypes: []parser.ValueType{
		parser.ValueTypeVector, parser.ValueTypeScalar, parser.ValueTypeScalar, parser.ValueTypeScalar,
	}, Variadic: 1, ReturnType: parser.ValueTypeVector},
	"rrcf": {Name: "rrcf", ArgTypes: []parser.ValueType{
		parser.ValueTypeVector, parser.ValueTypeScalar, parser.ValueTypeScalar, parser.ValueTypeScalar,
	}, ReturnType: parser.ValueTypeVector},
	"sarima": {Name: "sarima", ArgTypes: []parser.ValueType{
		parser.ValueTypeVector, parser.ValueTypeScalar, parser.ValueTypeScalar, parser.ValueTypeScalar, parser.ValueTypeScalar,
		parser.ValueTypeScalar, parser.ValueTypeScalar, parser.ValueTypeScalar, parser.ValueTypeScalar, parser.ValueTypeScalar,
	}, Variadic: 1, ReturnType: parser.ValueTypeVector},
	"seasonal_decompose": {Name: "seasonal_decompose", ArgTypes: []parser.ValueType{
		parser.ValueTypeVector, parser.ValueTypeScalar, parser.ValueTypeScalar, parser.ValueTypeScalar, parser.ValueTypeScalar, parser.ValueTypeScalar,
	}, Variadic: 1, ReturnType: parser.ValueTypeVector},
	"seasonal_forecast": {Name: "seasonal_forecast", ArgTypes: []parser.ValueType{
		parser.ValueTypeVector, parser.ValueTypeScalar, parser.ValueTypeScalar, parser.ValueTypeScalar,
	}, ReturnType: parser.ValueTypeVector},
}

func init() {
	for name, fn := range kloudfuseFunctions {
		parser.Functions[name] = fn
	}
}

var promParser = parser.NewParser(parser.Options{EnableExperimentalFunctions: true})

// Grafana's system variables (firebird's systemVariables.ts): the ones that
// stand for a number rather than a duration.
var numericSystemVariables = map[string]bool{
	"__interval_ms": true, "__rate_interval_ms": true, "__range_ms": true, "__range_s": true,
	"__from": true, "__to": true, "__step": true,
}

type span struct{ start, end int }

// Stand-in kinds.
const (
	standDuration = iota
	standNumber
	standIdentifier
)

// variable is a template variable's span and the stand-in it gets.
type variable struct {
	span
	kind int
}

// standIns finds each template variable outside strings and comments and
// picks its stand-in: a duration in a range, subquery step or offset; a
// number for a numeric system variable; an identifier otherwise (parse
// retries one as a number where the grammar wants a scalar, as in
// topk($limit, m)).
func standIns(text string) []variable {
	var vars []variable
	for i := 0; i < len(text); {
		switch text[i] {
		case '"', '\'', '`':
			i = skipString(text, i)
			continue
		case '#':
			for i < len(text) && text[i] != '\n' {
				i++
			}
			continue
		}
		end, name := variableAt(text, i)
		if end < 0 {
			i++
			continue
		}
		kind := standIdentifier
		switch {
		case durationContext(text, i) && end-i >= 2:
			kind = standDuration
		case numericSystemVariables[name]:
			kind = standNumber
		}
		vars = append(vars, variable{span{i, end}, kind})
		i = end
	}
	return vars
}

// render replaces each variable by a same-length stand-in of its kind.
func render(text string, vars []variable) string {
	out := []byte(text)
	for _, v := range vars {
		n := v.end - v.start
		var stand string
		switch v.kind {
		case standDuration:
			stand = strings.Repeat("0", n-2) + "1s"
		case standNumber:
			stand = strings.Repeat("0", n-1) + "1"
		default:
			stand = "v" + strings.Repeat("_", n-1)
		}
		copy(out[v.start:v.end], stand)
	}
	return string(out)
}

// parseStandIns parses text with its variables stood in. When the parse
// fails, an identifier stand-in is retried as a number, keeping each flip
// that parses or moves the error further on, so a variable in a scalar
// position (topk($limit, m), m * $factor) reads as a number.
func parseStandIns(text string) (parser.Expr, string, []variable, error) {
	vars := standIns(text)
	sub := render(text, vars)
	ast, err := promParser.ParseExpr(sub)
	if err == nil {
		return ast, sub, vars, nil
	}
	errPos := parseErrorPos(err)
	for i := range vars {
		if vars[i].kind != standIdentifier {
			continue
		}
		vars[i].kind = standNumber
		trySub := render(text, vars)
		tryAST, tryErr := promParser.ParseExpr(trySub)
		if tryErr == nil {
			return tryAST, trySub, vars, nil
		}
		if p := parseErrorPos(tryErr); p > errPos {
			errPos = p
			continue
		}
		vars[i].kind = standIdentifier
	}
	return nil, "", nil, err
}

func parseErrorPos(err error) int {
	var errs parser.ParseErrors
	if errors.As(err, &errs) && len(errs) > 0 {
		return int(errs[0].PositionRange.Start)
	}
	return -1
}

func skipString(text string, i int) int {
	q := text[i]
	i++
	for i < len(text) {
		switch {
		case text[i] == '\\' && q != '`':
			i += 2
		case text[i] == q:
			return i + 1
		default:
			i++
		}
	}
	return i
}

func isNameByte(c byte) bool {
	return c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
}

// variableAt returns the end of a template variable starting at i ($x,
// ${x}, ${x:fmt}, [[x]]) and its name, or -1.
func variableAt(text string, i int) (int, string) {
	switch {
	case text[i] == '$' && i+1 < len(text) && text[i+1] == '{':
		j := strings.IndexByte(text[i:], '}')
		if j < 0 {
			return -1, ""
		}
		name := text[i+2 : i+j]
		if k := strings.IndexAny(name, ":."); k >= 0 {
			name = name[:k]
		}
		return i + j + 1, name
	case text[i] == '$':
		j := i + 1
		for j < len(text) && isNameByte(text[j]) {
			j++
		}
		if j == i+1 {
			return -1, ""
		}
		return j, text[i+1 : j]
	case strings.HasPrefix(text[i:], "[["):
		j := strings.Index(text[i:], "]]")
		if j < 0 {
			return -1, ""
		}
		name := text[i+2 : i+j]
		for k := 0; k < len(name); k++ {
			if !isNameByte(name[k]) && name[k] != ':' {
				return -1, ""
			}
		}
		if k := strings.IndexByte(name, ':'); k >= 0 {
			name = name[:k]
		}
		return i + j + 2, name
	}
	return -1, ""
}

// durationContext: the variable follows "[", ":" or the offset keyword.
func durationContext(text string, i int) bool {
	j := i - 1
	for j >= 0 && (text[j] == ' ' || text[j] == '\t' || text[j] == '\n' || text[j] == '\r') {
		j--
	}
	if j < 0 {
		return false
	}
	if text[j] == '[' || text[j] == ':' {
		return true
	}
	return j >= 5 && strings.EqualFold(text[j-5:j+1], "offset") && (j < 6 || !isNameByte(text[j-6]))
}

// token is one lexed token of the stand-in text (positions are byte
// offsets, valid in the original text too).
type token struct {
	typ        parser.ItemType
	start, end int
	val        string
}

// promQuery is a parsed query: the original text, its stand-in, the
// variables' spans, the tree and the tokens (comments dropped).
type promQuery struct {
	text   string
	ast    parser.Expr
	vars   []span
	tokens []token
	// hasComment: the query has a # comment, which runs to the end of its line.
	hasComment bool
}

// parsePromQL parses text as firebird does in its Grafana-variables mode.
// The error is the parser's message without its position prefix.
func parsePromQL(text string) (*promQuery, error) {
	ast, sub, vars, err := parseStandIns(text)
	if err != nil {
		return nil, parseMessage(err)
	}
	q := &promQuery{text: text, ast: ast}
	for _, v := range vars {
		q.vars = append(q.vars, v.span)
	}
	l := parser.Lex(sub)
	for {
		var it parser.Item
		l.NextItem(&it)
		if it.Typ == parser.EOF || it.Typ == parser.ERROR {
			break
		}
		if it.Typ == parser.COMMENT {
			q.hasComment = true
			continue
		}
		if it.Typ == parser.SPACE {
			continue
		}
		start := int(it.Pos)
		q.tokens = append(q.tokens, token{typ: it.Typ, start: start, end: start + len(it.Val), val: text[start : start+len(it.Val)]})
	}
	return q, nil
}

func parseMessage(err error) error {
	var errs parser.ParseErrors
	if errors.As(err, &errs) && len(errs) > 0 {
		return errors.New(errs[0].Err.Error())
	}
	var pe *parser.ParseErr
	if errors.As(err, &pe) {
		return errors.New(pe.Err.Error())
	}
	return err
}

// CheckPromQL reports why a metrics query can't be stored, or nil.
func CheckPromQL(text string) error {
	if strings.TrimSpace(text) == "" {
		return errors.New("the query is empty")
	}
	_, err := parsePromQL(text)
	return err
}

func (q *promQuery) overlapsVariable(start, end int) bool {
	for _, v := range q.vars {
		if v.start < end && start < v.end {
			return true
		}
	}
	return false
}

func nodeStart(n parser.Node) int { return int(n.PositionRange().Start) }
func nodeEnd(n parser.Node) int   { return int(n.PositionRange().End) }

// collect returns the nodes pick accepts, in pre-order over source order
// (an outer node before the nodes inside it).
func collect(root parser.Node, pick func(parser.Node) bool) []parser.Node {
	var out []parser.Node
	var walk func(n parser.Node)
	walk = func(n parser.Node) {
		if n == nil {
			return
		}
		if pick(n) {
			out = append(out, n)
		}
		kids := parser.Children(n)
		sort.SliceStable(kids, func(i, j int) bool { return nodeStart(kids[i]) < nodeStart(kids[j]) })
		for _, k := range kids {
			walk(k)
		}
	}
	walk(root)
	return out
}

func takesOffset(n parser.Node) bool {
	switch n.(type) {
	case *parser.VectorSelector, *parser.MatrixSelector, *parser.SubqueryExpr:
		return true
	}
	return false
}

// tokenAt returns the index of the first token starting at or after pos.
func (q *promQuery) tokenAt(pos int) int {
	return sort.Search(len(q.tokens), func(i int) bool { return q.tokens[i].start >= pos })
}

// selectorEnd is where a vector selector's own text ends: after its name or
// its braces, before any offset or @ modifier.
func (q *promQuery) selectorEnd(vs *parser.VectorSelector) int {
	i := q.tokenAt(nodeStart(vs))
	if i >= len(q.tokens) {
		return nodeEnd(vs)
	}
	end := q.tokens[i].end
	if q.tokens[i].typ != parser.LEFT_BRACE {
		i++
		if i >= len(q.tokens) || q.tokens[i].typ != parser.LEFT_BRACE {
			return end
		}
	}
	for ; i < len(q.tokens); i++ {
		if q.tokens[i].typ == parser.RIGHT_BRACE {
			return q.tokens[i].end
		}
	}
	return end
}

// operandEnd is where a node's own modifiers start: after a selector's name
// or braces, a range's or subquery's "]". -1 when it can't be found.
func (q *promQuery) operandEnd(n parser.Node) int {
	switch n := n.(type) {
	case *parser.VectorSelector:
		return q.selectorEnd(n)
	case *parser.MatrixSelector:
		vs, ok := n.VectorSelector.(*parser.VectorSelector)
		if !ok {
			return -1
		}
		for i := q.tokenAt(q.selectorEnd(vs)); i < len(q.tokens) && q.tokens[i].end <= nodeEnd(n); i++ {
			if q.tokens[i].typ == parser.RIGHT_BRACKET {
				return q.tokens[i].end
			}
		}
	case *parser.SubqueryExpr:
		at := -1
		for i := q.tokenAt(nodeStart(n)); i < len(q.tokens) && q.tokens[i].end <= nodeEnd(n); i++ {
			if q.tokens[i].typ == parser.RIGHT_BRACKET {
				at = q.tokens[i].end
			}
		}
		return at
	}
	return -1
}

// offsetPoints are where "offset P" goes: after each range, and after each
// selector that has none. A subquery over an expression offsets only the
// selectors inside it.
func (q *promQuery) offsetPoints() []int {
	var points []int
	covered := -1
	for _, n := range collect(q.ast, takesOffset) {
		if sq, ok := n.(*parser.SubqueryExpr); nodeStart(n) < covered || ok && !isVectorSelector(sq.Expr) {
			continue
		}
		at := q.operandEnd(n)
		if at < 0 {
			continue
		}
		points = append(points, at)
		covered = nodeEnd(n)
	}
	return points
}

func isVectorSelector(n parser.Node) bool {
	_, ok := n.(*parser.VectorSelector)
	return ok
}

// offsetClause is one "offset D" in the query.
type offsetClause struct {
	from, to   int // the offset keyword through its duration
	periodFrom int // just after the keyword
	operandEnd int
	period     string // as written, sign included
	whole      bool   // a whole number of seconds, readable
	secs       int64
}

func (q *promQuery) offsetClauses() []offsetClause {
	var out []offsetClause
	for _, n := range collect(q.ast, takesOffset) {
		at := q.operandEnd(n)
		if at < 0 {
			continue
		}
		i := q.tokenAt(at)
		for ; i < len(q.tokens) && q.tokens[i].end <= nodeEnd(n); i++ {
			if q.tokens[i].typ == parser.OFFSET {
				break
			}
		}
		if i >= len(q.tokens) || q.tokens[i].end > nodeEnd(n) || q.tokens[i].typ != parser.OFFSET {
			continue
		}
		j := i + 1
		sign := ""
		if j < len(q.tokens) && (q.tokens[j].typ == parser.ADD || q.tokens[j].typ == parser.SUB) {
			sign = q.tokens[j].val
			j++
		}
		if j >= len(q.tokens) || q.tokens[j].end > nodeEnd(n) {
			continue
		}
		d := q.tokens[j]
		c := offsetClause{from: q.tokens[i].start, to: d.end, periodFrom: q.tokens[i].end, operandEnd: at, period: sign + d.val}
		if sign == "" && d.typ == parser.DURATION && !q.overlapsVariable(d.start, d.end) {
			if secs, ok := wholeSeconds(d.val); ok {
				c.whole, c.secs = true, secs
			}
		}
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].from < out[j].from })
	return out
}

// wholeSeconds reads one PromQL duration ("5m", "1h30m") as whole seconds.
func wholeSeconds(d string) (int64, bool) {
	dur, err := model.ParseDuration(d)
	if err != nil || dur <= 0 {
		return 0, false
	}
	ms := int64(dur) / 1e6
	if ms%1000 != 0 {
		return 0, false
	}
	return ms / 1000, true
}

var durationUnits = []struct {
	unit string
	secs int64
}{{"w", 604800}, {"d", 86400}, {"h", 3600}, {"m", 60}, {"s", 1}}

// compoundDuration spells secs with every unit it needs ("1h5m").
func compoundDuration(secs int64) string {
	var b strings.Builder
	for _, u := range durationUnits {
		if n := secs / u.secs; n > 0 {
			b.WriteString(itoa(n) + u.unit)
			secs -= n * u.secs
		}
	}
	if b.Len() == 0 {
		return "0s"
	}
	return b.String()
}

func itoa(n int64) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

// injectOffset returns expr shifted back by period, or why it can't be.
func injectOffset(expr, period string) (string, error) {
	q, err := parsePromQL(expr)
	if err != nil {
		return "", err
	}
	points := q.offsetPoints()
	if len(points) == 0 {
		// Nothing to shift, so the parser judges the plain append.
		appended := expr + " offset " + period
		if _, err := parsePromQL(appended); err != nil {
			return "", err
		}
		return appended, nil
	}
	periodSecs, periodOK := wholeSeconds(period)
	injected := map[int]bool{}
	for _, p := range points {
		injected[p] = true
	}
	type existing struct {
		clause offsetClause
		total  string
	}
	found := map[int]existing{}
	for _, c := range q.offsetClauses() {
		if !injected[c.operandEnd] {
			continue // a subquery over an expression keeps its own offset
		}
		if !c.whole || !periodOK {
			return "", errors.New("can't add " + period + " to the offset " + c.period)
		}
		found[c.operandEnd] = existing{c, compoundDuration(c.secs + periodSecs)}
	}
	out := expr
	for i := len(points) - 1; i >= 0; i-- {
		at := points[i]
		if f, ok := found[at]; ok {
			out = out[:f.clause.periodFrom] + " " + f.total + out[f.clause.to:]
			continue
		}
		out = out[:at] + " offset " + period + out[at:]
	}
	return out, nil
}

// isBinaryExpr: the whole query is a binary expression (not a parenthesized one).
func isBinaryExpr(expr string) bool {
	q, err := parsePromQL(expr)
	if err != nil {
		return false
	}
	_, ok := q.ast.(*parser.BinaryExpr)
	return ok
}
