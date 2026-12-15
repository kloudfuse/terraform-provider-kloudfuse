# Declare once per install. TRUNCATE applies before every log pipeline and
# LIMIT_FACETS after them; of the settings of a kind that match a log, the
# last one wins.
resource "kloudfuse_log_parser_settings" "this" {
  settings = [
    { truncate = { max_bytes = 65536 } },
    {
      conditions   = [{ matcher = "#source", op = "==", value = "nginx" }]
      limit_facets = { max = 40 }
    },
  ]
}
