# Logs are kept 15 days. The stream's other classes from the chart keep
# their values.
resource "kloudfuse_retention_policy" "logs" {
  stream = "LOGS"
  rules = [
    { class = "__kf_default", value = 15, unit = "DAYS" },
  ]
}

# Metrics: raw data 30 days, rollups a year, except the 30-minute rollup
# (1800 seconds), kept two years. Each resolution is one the chart defines.
resource "kloudfuse_retention_policy" "metrics" {
  stream = "METRICS"
  rules = [
    { class = "__kf_default", value = 30, unit = "DAYS" },
    { class = "__kf_default", resolution = "rollup", value = 1, unit = "YEARS" },
    { class = "__kf_default", resolution = "1800", value = 2, unit = "YEARS" },
  ]
}

# A retention below the floor (1 day by default), or one that deletes a large
# part of a table at once, needs a confirmation: the apply without it fails
# and shows what it would delete. Set confirm = true to save it, then set it
# back to false.
resource "kloudfuse_retention_policy" "traces" {
  stream  = "TRACES"
  confirm = true
  rules = [
    { class = "__kf_default", value = 12, unit = "HOURS" },
  ]
}
