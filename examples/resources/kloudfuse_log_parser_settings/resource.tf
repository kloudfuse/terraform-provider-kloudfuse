# Declare once per install. Each kind is an ordered list of rows: its first
# row with no conditions is its Default row, and of a kind's rows that match a
# log, the last one wins. TRUNCATE and AUTO_EXTRACT apply before every log
# pipeline; LIMIT_FACETS, LOG_LEVEL, TIMESTAMP and SOURCE after them.
resource "kloudfuse_log_parser_settings" "this" {
  settings = [
    { truncate = { max_bytes = 65536 } },
    {
      conditions   = [{ matcher = "#source", op = "==", value = "nginx" }]
      limit_facets = { max = 40 }
    },
    # Detect the level of a log no pipeline step set: these words count too.
    { log_level = { words = [{ token = "oops", level = "ERROR" }] } },
    { timestamp = { formats = ["yyyy-MM-dd HH:mm:ss.SSS"] } },
    { source = { default_source = "unknown-app" } },
  ]
}
