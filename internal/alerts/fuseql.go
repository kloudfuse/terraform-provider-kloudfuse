package alerts

import (
	"strings"
	"text/scanner"
	"unicode"
)

// FuseQL (logs) handling. The provider doesn't parse FuseQL: syntax errors
// surface from Grafana or the logs query service when the rule is written or
// evaluated. It only reads what writing a rule needs, with a lexer that
// tokenizes as logs-query-service's does (pkg/models/logs/query_engine/
// language/lexer.go: text/scanner with Go strings and comments, '#' line
// comments, single-quoted terms, keywords compared in lower case):
//
//   - where `timeslice auto` is (firebird's AUTO_DURATION: `auto` right after
//     `timeslice`, or after `timeslice(field)`), to bake it to a bucket;
//   - the column the aggregation emits (firebird's readFuseQLShape), which
//     the detection stage names;
//   - whether the query already ends in a detection stage, which firebird
//     refuses to wrap in a second one.

type fuseTokenKind int

const (
	fuseOther fuseTokenKind = iota
	fusePipe
	fuseOpen
	fuseClose
	fuseComma
	fuseColon
	fuseIdent
	fuseString
	fuseNumber
	fuseBackslash
)

type fuseToken struct {
	kind       fuseTokenKind
	text       string // lower-cased for identifiers
	start, end int
}

// aggregateOperators are the backend lexer's AGGR_OPERATOR words.
var aggregateOperators = map[string]bool{
	"count": true, "count_unique": true, "first": true, "last": true, "min": true, "max": true, "sum": true,
	"avg": true, "stddev": true, "stdvar": true, "p50": true, "p75": true, "p90": true, "p95": true, "p99": true,
	"p84": true, "p16": true,
}

// detectionFunctions are the backend lexer's ADV_FUNCTIONS words.
var detectionFunctions = map[string]bool{"predict": true, "anomaly": true, "outlier": true}

func isDurationRune(r rune) bool { return strings.ContainsRune("nuµmshdwy", r) }

// lexFuseQL tokenizes text. Positions are byte offsets.
func lexFuseQL(text string) []fuseToken {
	var s scanner.Scanner
	s.Init(strings.NewReader(text))
	s.Mode = scanner.ScanIdents | scanner.ScanFloats | scanner.ScanStrings | scanner.ScanRawStrings | scanner.ScanComments | scanner.SkipComments
	s.Error = func(*scanner.Scanner, string) {}
	var out []fuseToken
	for {
		r := s.Scan()
		start := s.Offset
		switch r {
		case scanner.EOF:
			return out
		case '#':
			for next := s.Peek(); next != '\n' && next != scanner.EOF; next = s.Peek() {
				s.Next()
			}
			continue
		case '\'':
			for s.Peek() != scanner.EOF && s.Peek() != '\'' {
				if ch := s.Next(); ch == '\\' && s.Peek() == '\'' {
					s.Next()
				}
			}
			s.Next()
			out = append(out, fuseToken{kind: fuseString, start: start, end: offset(&s, text)})
			continue
		case scanner.String, scanner.RawString:
			out = append(out, fuseToken{kind: fuseString, start: start, end: start + len(s.TokenText())})
			continue
		case scanner.Int, scanner.Float:
			// A number followed by duration units is one duration token.
			for p := s.Peek(); p != scanner.EOF && !unicode.IsSpace(p) && (unicode.IsNumber(p) || isDurationRune(p) || p == '.'); p = s.Peek() {
				s.Next()
			}
			end := offset(&s, text)
			out = append(out, fuseToken{kind: fuseNumber, text: text[start:end], start: start, end: end})
			continue
		case scanner.Ident:
			out = append(out, fuseToken{kind: fuseIdent, text: strings.ToLower(s.TokenText()), start: start, end: start + len(s.TokenText())})
			continue
		}
		kind := fuseOther
		switch r {
		case '|':
			kind = fusePipe
		case '(':
			kind = fuseOpen
		case ')':
			kind = fuseClose
		case ',':
			kind = fuseComma
		case ':':
			kind = fuseColon
		case '\\':
			kind = fuseBackslash
		}
		out = append(out, fuseToken{kind: kind, text: string(r), start: start, end: start + len(string(r))})
	}
}

// offset is the scanner's position after the last rune it consumed.
func offset(s *scanner.Scanner, text string) int {
	p := s.Pos().Offset
	if p > len(text) {
		return len(text)
	}
	return p
}

// HasAutoRollup reports whether a FuseQL query has a `timeslice auto`
// bucket (or `timeslice(field) auto`), read with the lexer, so the words in a
// quoted string or a comment don't count.
func HasAutoRollup(text string) bool { return len(autoRollupSpans(text)) > 0 }

// autoRollupSpans returns where `auto` stands as a timeslice bucket.
func autoRollupSpans(text string) [][2]int {
	toks := lexFuseQL(text)
	var out [][2]int
	for i, t := range toks {
		if t.kind != fuseIdent || t.text != "timeslice" {
			continue
		}
		j := i + 1
		if j < len(toks) && toks[j].kind == fuseOpen {
			// timeslice(field) auto: the field is an identifier or @facet.
			k := j + 1
			for k < len(toks) && toks[k].kind != fuseClose && toks[k].kind != fuseOpen && toks[k].kind != fusePipe {
				k++
			}
			if k < len(toks) && toks[k].kind == fuseClose {
				j = k + 1
			}
		}
		if j < len(toks) && toks[j].kind == fuseIdent && toks[j].text == "auto" {
			out = append(out, [2]int{toks[j].start, toks[j].end})
		}
	}
	return out
}

// stages splits the token stream at its pipes: the search, then each stage.
func stages(toks []fuseToken) [][]fuseToken {
	out := [][]fuseToken{{}}
	for _, t := range toks {
		if t.kind == fusePipe {
			out = append(out, []fuseToken{})
			continue
		}
		out[len(out)-1] = append(out[len(out)-1], t)
	}
	return out
}

// aggregationColumn is the column the query's aggregation emits, as
// firebird's readFuseQLShape reads it: in each aggregation stage with one
// aggregate, its alias, else _<operator>; the last such stage wins. "" when
// none.
func aggregationColumn(text string) string {
	column := ""
	for _, st := range stages(lexFuseQL(text))[1:] {
		if len(st) == 0 || st[0].kind != fuseIdent || !aggregateOperators[st[0].text] {
			continue
		}
		// Aggregates: OP [ "(" field [":" type] ")" ] [as ALIAS], comma separated, then an optional "by ...".
		var aggs []string
		i := 0
		for i < len(st) {
			if st[i].kind != fuseIdent || !aggregateOperators[st[i].text] {
				break
			}
			op := st[i].text
			alias := ""
			i++
			if i < len(st) && st[i].kind == fuseOpen {
				for i < len(st) && st[i].kind != fuseClose {
					i++
				}
				i++
			}
			if i+1 < len(st) && st[i].kind == fuseIdent && st[i].text == "as" {
				alias = text[st[i+1].start:st[i+1].end]
				i += 2
			}
			if alias != "" {
				aggs = append(aggs, alias)
			} else {
				aggs = append(aggs, "_"+op)
			}
			if i < len(st) && st[i].kind == fuseComma {
				i++
				continue
			}
			break
		}
		if len(aggs) == 1 {
			column = aggs[0]
		}
	}
	return column
}

// holdsDetectionStage reports whether a stage of the query is a detection
// (predict, anomaly or outlier).
func holdsDetectionStage(text string) bool {
	for _, st := range stages(lexFuseQL(text))[1:] {
		if len(st) > 0 && st[0].kind == fuseIdent && detectionFunctions[st[0].text] {
			return true
		}
	}
	return false
}

// stageSurvives reports whether a stage appended to text (" | stage", as the
// detection builders append it) is still read as a stage: not when text ends
// inside a line comment (# or //), an unclosed /* comment or an unclosed
// quote, which would swallow it.
func stageSurvives(text string) bool {
	toks := lexFuseQL(text + " | x")
	n := len(toks)
	return n >= 2 && toks[n-1].kind == fuseIdent && toks[n-1].text == "x" && toks[n-1].start == len(text)+3 &&
		toks[n-2].kind == fusePipe && toks[n-2].start == len(text)+1
}

// hasLegacyEscape reports a backslash outside quoted text: the escaped form
// older Kloudfuse UIs stored (a=\"x\"), which firebird rewrites before
// sending and the provider doesn't.
func hasLegacyEscape(text string) bool {
	for _, t := range lexFuseQL(text) {
		if t.kind == fuseBackslash {
			return true
		}
	}
	return false
}

// timesliceFor is firebird's getTimeslice: the bucket for a lookback.
func timesliceFor(lookbackSecs int64) string {
	mins := float64(lookbackSecs) / 60
	switch {
	case mins <= 25:
		return "20s"
	case mins <= 50:
		return "30s"
	case mins <= 100:
		return "1m"
	case mins <= 250:
		return "2m"
	case mins <= 500:
		return "5m"
	case mins <= 1000:
		return "10m"
	}
	hours := mins / 60
	switch {
	case hours <= 25:
		return "20m"
	case hours <= 50:
		return "30m"
	case hours <= 100:
		return "1h"
	case hours <= 200:
		return "2h"
	case hours <= 400:
		return "4h"
	}
	days := hours / 24
	switch {
	case days <= 25:
		return "8h"
	case days <= 50:
		return "12h"
	case days <= 365:
		return "24h"
	case days <= 730:
		return "3d"
	}
	return "7d"
}

// bakeAutoRollup replaces each `timeslice auto` bucket with the one sized
// for the rule's window (firebird's bakeAlertAutoRollup).
func bakeAutoRollup(text, window string) string {
	spans := autoRollupSpans(text)
	bucket := timesliceFor(queryLookbackSeconds(window))
	for i := len(spans) - 1; i >= 0; i-- {
		text = text[:spans[i][0]] + bucket + text[spans[i][1]:]
	}
	return text
}
