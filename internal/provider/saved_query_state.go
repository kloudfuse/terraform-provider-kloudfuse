package provider

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
)

// A saved query's logsState: the explorer state the Kloudfuse UI stores with
// it, as a JSON string. The provider writes it exactly as firebird's
// buildSerializedLogsV2State does (src/domains/logs/savedQueryState.ts), and
// reads it as firebird's savedQueryOpenState does (src/screens/LogsSavedQueries/utils.ts):
// baseFilter is the query, mode says which editor it opens in, tab the view.
// Firebird recomputes filters, columns, sort and aggregation from baseFilter,
// so it writes them empty, and so does this.

const (
	savedQueryModeEditor  = "editor"
	savedQueryModeBuilder = "builder"
	savedQueryViewLogs    = "logs"
)

// savedQueryAnalyticsViews are firebird's ANALYTICS_TABS: views that run the
// query as an aggregation, saved from its code editor.
var savedQueryAnalyticsViews = map[string]bool{
	"piechart": true, "stat": true, "table": true, "timeseries": true, "toplist": true,
}

// savedQueryViews are the views a saved query reopens on: the logs list,
// fingerprints, and the analytics views.
var savedQueryViews = []string{savedQueryViewLogs, "fingerprints", "piechart", "stat", "table", "timeseries", "toplist"}

// timesliceAutoRE matches firebird's `timeslice auto`, which it replaces with
// a bucket for the time range before saving: the logs query service can't run it.
var timesliceAutoRE = regexp.MustCompile(`(?i)\btimeslice\s+auto\b`)

// serializedLogsState is firebird's SerializedLogsV2State, fields in the
// order firebird writes them.
type serializedLogsState struct {
	Aggregation    string   `json:"aggregation"`
	BaseFilter     string   `json:"baseFilter"`
	Columns        []string `json:"columns"`
	Filters        []any    `json:"filters"`
	Mode           string   `json:"mode"`
	Sort           *string  `json:"sort"`
	Version        string   `json:"version"`
	AnalyticsLimit int64    `json:"analyticsLimit,omitempty"`
	Tab            string   `json:"tab,omitempty"`
}

// savedQuerySpec is what the provider manages of a saved query's logsState.
type savedQuerySpec struct {
	Query          string
	Mode           string // editor or builder
	View           string // logs, fingerprints or an analytics view
	AnalyticsLimit int64  // 0: none
}

// encodeLogsState is the logsState firebird saves for spec.
func encodeLogsState(spec savedQuerySpec) (string, error) {
	s := serializedLogsState{
		BaseFilter: strings.TrimSpace(spec.Query),
		Columns:    []string{},
		Filters:    []any{},
		Mode:       spec.Mode,
		Version:    "v2",
	}
	if s.BaseFilter == "" {
		s.BaseFilter = "*"
	}
	if savedQueryAnalyticsViews[spec.View] {
		s.AnalyticsLimit = spec.AnalyticsLimit
	}
	if spec.View != savedQueryViewLogs {
		s.Tab = spec.View
	}
	b, err := json.Marshal(s)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// storedLogsState is the part of a stored logsState the reader looks at,
// including the older UI's fields, which only matter for telling those rows
// apart.
type storedLogsState struct {
	BaseFilter     string          `json:"baseFilter"`
	Mode           string          `json:"mode"`
	Tab            json.RawMessage `json:"tab"`
	AnalyticsLimit json.RawMessage `json:"analyticsLimit"`
	// The older UI's query, read only when baseFilter is empty or "*".
	FreeText       string          `json:"freeText"`
	Filters        json.RawMessage `json:"filters"`
	FiltersState   json.RawMessage `json:"filtersState"`
	CustomerFilter json.RawMessage `json:"customerFilter"`
}

// legacyQuery reports whether the older UI's fields hold a query, which the
// reader uses in place of a match-all baseFilter.
func (s storedLogsState) legacyQuery() bool {
	return strings.TrimSpace(s.FreeText) != "" || nonEmptyJSON(s.Filters) || nonEmptyJSON(s.FiltersState) || nonEmptyJSON(s.CustomerFilter)
}

// nonEmptyJSON: present and not null, "", [] or {}.
func nonEmptyJSON(raw json.RawMessage) bool {
	switch strings.Join(strings.Fields(string(raw)), "") {
	case "", "null", `""`, "[]", "{}":
		return false
	}
	return true
}

// decodeLogsState reads a stored logsState as firebird opens it. isFreeText
// is the workbook's flag, which decides the mode of a row without one. It
// refuses rows saved by the older UI (no baseFilter: the query is in its
// filter and search fields, which only the UI translates).
func decodeLogsState(logsState string, isFreeText *bool) (savedQuerySpec, error) {
	raw := strings.TrimSpace(logsState)
	// Some rows store a one-element array around the state.
	if strings.HasPrefix(raw, "[") {
		var arr []json.RawMessage
		if err := json.Unmarshal([]byte(raw), &arr); err != nil || len(arr) == 0 {
			return savedQuerySpec{}, fmt.Errorf("its saved state isn't valid JSON")
		}
		raw = string(arr[0])
	}
	var s storedLogsState
	if err := json.Unmarshal([]byte(raw), &s); err != nil {
		return savedQuerySpec{}, fmt.Errorf("its saved state isn't valid JSON")
	}
	query := strings.TrimSpace(s.BaseFilter)
	if query == "" || query == "*" && s.legacyQuery() {
		return savedQuerySpec{}, fmt.Errorf("it was saved by an older Kloudfuse UI, which stored the query in a form " +
			"only the UI reads. Open it in the Kloudfuse UI and save it again, then import it")
	}
	spec := savedQuerySpec{Query: query, View: savedQueryViewLogs}
	switch s.Mode {
	case savedQueryModeEditor, savedQueryModeBuilder:
		spec.Mode = s.Mode
	default:
		spec.Mode = savedQueryModeBuilder
		if isFreeText != nil && *isFreeText {
			spec.Mode = savedQueryModeEditor
		}
	}
	var tab string
	if len(s.Tab) > 0 && json.Unmarshal(s.Tab, &tab) == nil && (tab == "fingerprints" || savedQueryAnalyticsViews[tab]) {
		spec.View = tab
	}
	var limit float64
	if savedQueryAnalyticsViews[spec.View] && len(s.AnalyticsLimit) > 0 && json.Unmarshal(s.AnalyticsLimit, &limit) == nil &&
		limit >= 1 && limit == float64(int64(limit)) {
		spec.AnalyticsLimit = int64(limit)
	}
	return spec, nil
}
