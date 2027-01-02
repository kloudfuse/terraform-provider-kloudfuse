# Logs move to the object store once they're a day old.
resource "kloudfuse_tiered_storage_policy" "logs" {
  stream = "LOGS"
  rules = [
    { class = "__kf_default", object_store_after = "1d" },
  ]
}

# Metrics: raw data after 7 days, rollups after 30, except the 30-minute
# rollup (1800 seconds), which stays on Server disk. Two moves at a time.
resource "kloudfuse_tiered_storage_policy" "metrics" {
  stream    = "METRICS"
  max_tasks = 2
  rules = [
    { class = "__kf_default", object_store_after = "7d" },
    { class = "__kf_default", resolution = "rollup", object_store_after = "30d" },
    { class = "__kf_default", resolution = "1800", object_store_after = "never" },
  ]
}

# Agent spans and their evaluations each have their own policy; the Tiered
# Storage page shows both under Agent (Spans and Evaluations).
resource "kloudfuse_tiered_storage_policy" "agent" {
  stream = "AGENT"
  rules = [
    { class = "__kf_default", object_store_after = "7d" },
  ]
}

resource "kloudfuse_tiered_storage_policy" "agent_evaluations" {
  stream = "AGENT_EVALUATIONS"
  rules = [
    { class = "__kf_default", object_store_after = "30d" },
  ]
}
