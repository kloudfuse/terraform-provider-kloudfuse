# Declare once per install. Every class needs a "*" row.
resource "kloudfuse_query_class_defaults" "this" {
  slots = [
    { class = "interactive", stream = "*", priority = "medium", timeout_ms = 60000 },
    { class = "interactive", stream = "metrics", priority = "high", timeout_ms = 120000 },
    { class = "machine", stream = "*", priority = "low", timeout_ms = 120000 },
    { class = "scheduled", stream = "*", priority = "low", timeout_ms = 300000 },
  ]
}
