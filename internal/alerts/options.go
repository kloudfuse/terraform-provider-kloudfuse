package alerts

// The values the Kloudfuse alert editor offers (firebird's
// src/screens/AlertCreate/schema.tsx and src/domains/alerts/ruleGroups.ts).
// A rule written with a value outside these lists still evaluates, but the
// editor can't show it, so the provider only writes these.

// Detection types (the alertType annotation).
const (
	TypeThreshold = "threshold"
	TypeChange    = "change"
	TypeOutliers  = "outliers"
	TypeForecast  = "forecast"
	TypeAnomaly   = "anomaly"
)

// Condition operators the editor offers.
const (
	OpGT  = "gt"
	OpLT  = "lt"
	OpGTE = "gte"
	OpLTE = "lte"
)

// Operators lists the operators in the editor's order.
var Operators = []string{OpGT, OpLT, OpGTE, OpLTE}

// Reducers the editor offers.
var Reducers = []string{"last", "mean", "median", "min", "max", "sum", "count"}

// Windows are the lookback windows ("Over the last").
var Windows = []string{"1m", "5m", "10m", "15m", "30m", "1h"}

// EvalIntervals are the rule-group intervals ("Evaluate every").
var EvalIntervals = []string{"1m", "5m", "10m", "15m", "30m", "1h"}

// No-data and error states. EvaluateAsZero is the editor's pseudo-state,
// stored as noDataState OK plus a default_zero() wrapper.
const (
	EvaluateAsZero = "EvaluateAsZero"
)

// NoDataStates and ExecErrStates list the states the editor offers.
var (
	NoDataStates  = []string{"NoData", "Alerting", "OK", "KeepLast", EvaluateAsZero}
	ExecErrStates = []string{"Error", "Alerting", "OK", "KeepLast"}
)

// Change detection.
const (
	ChangeAbsolute = "change"
	ChangePercent  = "change_percent"
)

// ChangePeriods are the "Compared to" periods.
var ChangePeriods = []string{"5m", "10m", "15m", "30m", "1h", "2h", "4h", "1d", "2d", "7d", "30d"}

// OutlierTolerances are DBSCAN's tolerance options.
var OutlierTolerances = []string{"0.33", "0.4", "0.5", "0.6", "0.7", "0.8", "0.9", "1.0", "1.5", "2.0", "2.5", "3.0"}

// Forecast detection.
const (
	ForecastLinear   = "linear"
	ForecastSeasonal = "seasonal"
)

// Forecast horizons: linear offers 7d where seasonal offers 1w.
var (
	LinearForecastDurations   = []string{"4h", "6h", "12h", "1d", "2d", "3d", "7d"}
	SeasonalForecastDurations = []string{"12h", "1d", "2d", "3d", "1w", "2w", "3w"}
)

// Seasonalities, as the editor names them.
const (
	Hourly = "hourly"
	Daily  = "daily"
	Weekly = "weekly"
)

// Seasonalities lists them.
var Seasonalities = []string{Hourly, Daily, Weekly}

// seasonalityOrdinal is the wire ordinal (forecast, prophet).
var seasonalityOrdinal = map[string]string{Hourly: "0", Daily: "1", Weekly: "2"}

// seasonalitySecs is a robust anomaly's season in seconds.
var seasonalitySecs = map[string]int64{Hourly: 3600, Daily: 86400, Weekly: 604800}

// seasonalForecastIntervals are legacy's seasonal forecast intervals by
// seasonality: the default first, then every option (seconds).
var seasonalForecastIntervals = map[string]struct {
	def     int64
	options []int64
}{
	Hourly: {600, []int64{300, 600}},
	Daily:  {1200, []int64{600, 1200, 1800}},
	Weekly: {3600, []int64{1800, 3600, 5400}},
}

// SeasonalForecastIntervals returns the interval options for a seasonality,
// as durations, and the default.
func SeasonalForecastIntervals(seasonality string) (options []string, def string) {
	iv, ok := seasonalForecastIntervals[seasonality]
	if !ok {
		return nil, ""
	}
	for _, s := range iv.options {
		options = append(options, secondsLabel(s))
	}
	return options, secondsLabel(iv.def)
}

func secondsLabel(s int64) string {
	switch {
	case s%3600 == 0:
		return itoa(s/3600) + "h"
	case s%60 == 0:
		return itoa(s/60) + "m"
	}
	return itoa(s) + "s"
}

// Anomaly detection.
const (
	AnomalyBasic       = "basic"
	AnomalyAgile       = "agile"
	AnomalyRobust      = "robust"
	AnomalyAgileRobust = "agile-robust"
)

// AnomalyAlgorithms lists them.
var AnomalyAlgorithms = []string{AnomalyBasic, AnomalyAgile, AnomalyRobust, AnomalyAgileRobust}

// Anomaly bands.
const (
	BandBoth  = "both"
	BandUpper = "upper"
	BandLower = "lower"
)

// AnomalyBands lists them; AnomalyBounds are the bound options.
var (
	AnomalyBands  = []string{BandBoth, BandUpper, BandLower}
	AnomalyBounds = []string{"1", "2", "3"}
)

// AnomalyWindows are the "Learn from" windows (basic and robust).
var AnomalyWindows = []string{"1m", "2m", "5m", "10m", "15m", "30m", "1h", "2h", "3h", "6h", "12h", "1d"}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}
