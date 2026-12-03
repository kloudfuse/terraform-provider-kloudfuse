package alerts

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/prometheus/prometheus/promql/parser"
)

// Detection wrappers for metrics (PromQL) queries, ported from firebird's
// src/domains/metrics/detectionExpr.ts. Each wraps the base query in a
// Kloudfuse function; the parsers further down are their inverses, used by
// import.

// WrapDefaultZero is firebird's wrapDefaultZero ("Evaluate as zero").
func WrapDefaultZero(expr string, defaultZero bool) string {
	if defaultZero && expr != "" {
		return "default_zero(" + expr + ")"
	}
	return expr
}

// BuildOutlierExpr is firebird's buildOutlierExpr in its alert (mask) mode.
func BuildOutlierExpr(expr, tolerance string, defaultZero bool) string {
	if expr == "" {
		return ""
	}
	return "dbscan(" + WrapDefaultZero(expr, defaultZero) + ", " + tolerance + ", 1, 1)"
}

// ChangeExprRejection is the reason BuildChangeExpr can't shift expr back by
// period, or "".
func ChangeExprRejection(expr, period string) string {
	if expr == "" {
		return ""
	}
	if _, err := injectOffset(expr, period); err != nil {
		return "Can't build the change query: " + err.Error()
	}
	return ""
}

// BuildChangeExpr is firebird's buildChangeExpr: the base minus the base
// shifted back by period (change), or that over the shifted base
// (change_percent). Empty when the base can't be shifted.
func BuildChangeExpr(expr, changeType, period string) string {
	if expr == "" {
		return ""
	}
	shifted, err := injectOffset(expr, period)
	if err != nil {
		return ""
	}
	base, offset := expr, shifted
	if isBinaryExpr(expr) {
		base, offset = "("+expr+")", "("+shifted+")"
	}
	if changeType == ChangePercent {
		return "(" + base + " - " + offset + ") / " + offset
	}
	return base + " - " + offset
}

// forecastLookback is predict_linear's [range:step], as legacy's
// getForecastLookbackWindow builds it.
func forecastLookback(durationSecs int64) string {
	const day = 86400
	var rangeSecs int64
	switch {
	case durationSecs <= day:
		rangeSecs = day
	case durationSecs <= 3*day:
		rangeSecs = 2 * day
	case durationSecs <= 7*day:
		rangeSecs = 3 * day
	default:
		rangeSecs = 7 * day
	}
	step := "1h"
	if rangeSecs >= 7*day {
		step = "1d"
	}
	return itoa(rangeSecs/day) + "d:" + step
}

// BuildForecastExpr is firebird's buildForecastExpr for alerts: the band of a
// seasonal forecast follows the operator (gt: 2, else 1).
func BuildForecastExpr(expr, algorithm, duration, seasonalityOrdinal, operator string) string {
	if expr == "" {
		return ""
	}
	durSecs := durationToSeconds(duration)
	if algorithm == ForecastLinear {
		base := expr
		if isBinaryExpr(expr) {
			base = "(" + expr + ")"
		}
		return fmt.Sprintf("predict_linear(%s[%s], %d)", base, forecastLookback(durSecs), durSecs)
	}
	band := "1"
	if operator == OpGT {
		band = "2"
	}
	return fmt.Sprintf("seasonal_forecast(%s, %s, %s, %d)", expr, seasonalityOrdinal, band, durSecs)
}

// Wire codes of an anomaly rule's band (firebird's ANOMALY_BAND_TO_WIRE).
var anomalyBandToWire = map[string]string{BandBoth: "6", BandLower: "4", BandUpper: "5"}

// sarimaParams are legacy's AGILE_DEFAULT_VALUES.
const sarimaParams = "2, 1, 2, 0, 0, 0, 0"

// BuildMetricsAnomalyExpr is firebird's buildMetricsAnomalyExpr.
// seasonalitySecs is used by robust, prophetOrdinal by agile-robust; step is
// the query step, which robust's period counts points at.
func BuildMetricsAnomalyExpr(expr, algorithm, band, bound, window string, seasonalitySecs int64, prophetOrdinal string, step int64) string {
	if expr == "" {
		return ""
	}
	wire, ok := anomalyBandToWire[band]
	if !ok {
		wire = "6"
	}
	switch algorithm {
	case AnomalyBasic:
		return fmt.Sprintf("kf_rolling_quantile(%s, %d, %s, %s)", expr, durationToSeconds(window)*1000, bound, wire)
	case AnomalyAgile:
		return fmt.Sprintf("sarima(%s, %s, %s, %s)", expr, sarimaParams, bound, wire)
	case AnomalyRobust:
		if seasonalitySecs == 0 {
			seasonalitySecs = 3600
		}
		period := seasonalitySecs / step
		if period < 1 {
			period = 1
		}
		return fmt.Sprintf("seasonal_decompose(%s, %d, 0, %d, %s, %s)", expr, period, durationToSeconds(window)*1000, bound, wire)
	case AnomalyAgileRobust:
		return fmt.Sprintf("prophet(%s, %s, %s, %s)", expr, prophetOrdinal, bound, wire)
	}
	return expr
}

// durationToSeconds is firebird's durationToSeconds: one number and one unit.
func durationToSeconds(d string) int64 {
	if len(d) < 2 {
		return 0
	}
	n, err := strconv.ParseInt(d[:len(d)-1], 10, 64)
	if err != nil || n < 0 || strings.ContainsAny(d[:len(d)-1], "+-") {
		return 0
	}
	switch d[len(d)-1] {
	case 's':
		return n
	case 'm':
		return n * 60
	case 'h':
		return n * 3600
	case 'd':
		return n * 86400
	case 'w':
		return n * 604800
	}
	return 0
}

// --- parsers (import) ---

// outerCall is a call that is the whole expression.
type outerCall struct {
	name  string
	args  []string      // each argument's text
	nodes []parser.Expr // the argument nodes
	inner string        // the text between the parentheses
	q     *promQuery
}

func readOuterCall(expr string) *outerCall {
	text := strings.TrimSpace(expr)
	q, err := parsePromQL(text)
	if err != nil {
		return nil
	}
	call, ok := q.ast.(*parser.Call)
	if !ok || nodeStart(call) != 0 || nodeEnd(call) != len(text) {
		return nil
	}
	open := strings.IndexByte(text[len(call.Func.Name):], '(')
	if open < 0 {
		return nil
	}
	oc := &outerCall{name: call.Func.Name, q: q, inner: text[len(call.Func.Name)+open+1 : len(text)-1]}
	for _, a := range call.Args {
		oc.nodes = append(oc.nodes, a)
		oc.args = append(oc.args, text[nodeStart(a):nodeEnd(a)])
	}
	return oc
}

// StripDefaultZero peels one default_zero() that spans the whole query.
func StripDefaultZero(expr string) (string, bool) {
	c := readOuterCall(expr)
	if c != nil && c.name == "default_zero" && len(c.args) == 1 {
		return c.inner, true
	}
	return strings.TrimSpace(expr), false
}

// wholeNumberArg reads an argument written as a plain non-negative integer.
func (c *outerCall) wholeNumberArg(i int) (int64, bool) {
	if i >= len(c.nodes) {
		return 0, false
	}
	if _, ok := c.nodes[i].(*parser.NumberLiteral); !ok {
		return 0, false
	}
	n, err := strconv.ParseInt(c.args[i], 10, 64)
	return n, err == nil && n >= 0
}

// parsedOutlier is ParseOutlierExpr's result.
type parsedOutlier struct {
	expr, tolerance string
	defaultZero     bool
}

func parseOutlierExpr(expr string) *parsedOutlier {
	c := readOuterCall(expr)
	if c == nil || c.name != "dbscan" || len(c.args) != 4 || c.args[2] != "1" || c.args[3] != "1" {
		return nil
	}
	p := &parsedOutlier{expr: c.args[0], tolerance: c.args[1]}
	if inner, ok := c.nodes[0].(*parser.Call); ok && inner.Func.Name == "default_zero" && len(inner.Args) == 1 {
		p.defaultZero = true
		p.expr = c.q.text[nodeStart(inner.Args[0]):nodeEnd(inner.Args[0])]
	}
	return p
}

type parsedChange struct {
	expr, changeType, period string
}

// parseChangeExpr recovers a change query's base, type and period by
// reading the base off the top-level operator and rebuilding: only a query
// BuildChangeExpr would write for some option is read.
func parseChangeExpr(expr string) *parsedChange {
	text := strings.TrimSpace(expr)
	q, err := parsePromQL(text)
	if err != nil {
		return nil
	}
	top, ok := q.ast.(*parser.BinaryExpr)
	if !ok {
		return nil
	}
	var base parser.Expr
	changeType := ChangeAbsolute
	switch top.Op {
	case parser.SUB:
		base = top.LHS
	case parser.DIV:
		paren, ok := top.LHS.(*parser.ParenExpr)
		if !ok {
			return nil
		}
		inner, ok := paren.Expr.(*parser.BinaryExpr)
		if !ok || inner.Op != parser.SUB {
			return nil
		}
		base, changeType = inner.LHS, ChangePercent
	default:
		return nil
	}
	if paren, ok := base.(*parser.ParenExpr); ok {
		if _, bin := paren.Expr.(*parser.BinaryExpr); bin {
			base = paren.Expr
		}
	}
	baseText := text[nodeStart(base):nodeEnd(base)]
	for _, period := range ChangePeriods {
		if BuildChangeExpr(baseText, changeType, period) == text {
			return &parsedChange{expr: baseText, changeType: changeType, period: period}
		}
	}
	return nil
}

type parsedForecast struct {
	expr, algorithm, duration, seasonalityOrdinal, band string
}

var linearForecastLabels = map[int64]string{14400: "4h", 21600: "6h", 43200: "12h", 86400: "1d", 172800: "2d", 259200: "3d", 604800: "7d"}
var seasonalForecastLabels = map[int64]string{43200: "12h", 86400: "1d", 172800: "2d", 259200: "3d", 604800: "1w", 1209600: "2w", 1814400: "3w"}

func parseForecastExpr(expr string) *parsedForecast {
	c := readOuterCall(expr)
	if c == nil {
		return nil
	}
	switch {
	case c.name == "predict_linear" && len(c.args) == 2:
		secs, ok := c.wholeNumberArg(1)
		label, known := linearForecastLabels[secs]
		sq, isSub := c.nodes[0].(*parser.SubqueryExpr)
		if !ok || !known || !isSub {
			return nil
		}
		base := sq.Expr
		if paren, ok := base.(*parser.ParenExpr); ok {
			if _, bin := paren.Expr.(*parser.BinaryExpr); bin {
				base = paren.Expr
			}
		}
		p := &parsedForecast{expr: c.q.text[nodeStart(base):nodeEnd(base)], algorithm: ForecastLinear, duration: label}
		if BuildForecastExpr(p.expr, p.algorithm, p.duration, "", OpGT) != strings.TrimSpace(expr) {
			return nil
		}
		return p
	case c.name == "seasonal_forecast" && len(c.args) == 4:
		secs, ok := c.wholeNumberArg(3)
		label, known := seasonalForecastLabels[secs]
		if !ok || !known {
			return nil
		}
		return &parsedForecast{expr: c.args[0], algorithm: ForecastSeasonal, duration: label, seasonalityOrdinal: c.args[1], band: c.args[2]}
	}
	return nil
}

type parsedAnomaly struct {
	expr, algorithm, band, bound, window string
	period                               int64 // robust
	prophetOrdinal                       string
}

var anomalyBandFromWire = map[string]string{"6": BandBoth, "4": BandLower, "5": BandUpper}

func msToDuration(ms int64) string {
	secs := ms / 1000
	switch {
	case secs >= 86400 && secs%86400 == 0:
		return itoa(secs/86400) + "d"
	case secs >= 3600 && secs%3600 == 0:
		return itoa(secs/3600) + "h"
	case secs >= 60 && secs%60 == 0:
		return itoa(secs/60) + "m"
	}
	return itoa(secs) + "s"
}

func parseMetricsAnomalyExpr(expr string) *parsedAnomaly {
	c := readOuterCall(expr)
	if c == nil {
		return nil
	}
	for i := 1; i < len(c.args); i++ {
		if _, ok := c.wholeNumberArg(i); !ok {
			return nil
		}
	}
	band := func(i int) (string, bool) { b, ok := anomalyBandFromWire[c.args[i]]; return b, ok }
	switch {
	case c.name == "kf_rolling_quantile" && len(c.args) == 4:
		b, ok := band(3)
		ms, _ := c.wholeNumberArg(1)
		if !ok {
			return nil
		}
		return &parsedAnomaly{expr: c.args[0], algorithm: AnomalyBasic, band: b, bound: c.args[2], window: msToDuration(ms)}
	case c.name == "sarima" && len(c.args) == 10:
		b, ok := band(9)
		if !ok || strings.Join(c.args[1:8], ", ") != sarimaParams {
			return nil
		}
		return &parsedAnomaly{expr: c.args[0], algorithm: AnomalyAgile, band: b, bound: c.args[8]}
	case c.name == "seasonal_decompose" && len(c.args) == 6:
		b, ok := band(5)
		period, _ := c.wholeNumberArg(1)
		ms, _ := c.wholeNumberArg(3)
		if !ok || c.args[2] != "0" {
			return nil
		}
		return &parsedAnomaly{expr: c.args[0], algorithm: AnomalyRobust, band: b, bound: c.args[4], window: msToDuration(ms), period: period}
	case c.name == "prophet" && len(c.args) == 4:
		b, ok := band(3)
		if !ok {
			return nil
		}
		return &parsedAnomaly{expr: c.args[0], algorithm: AnomalyAgileRobust, band: b, bound: c.args[2], prophetOrdinal: c.args[1]}
	}
	return nil
}
