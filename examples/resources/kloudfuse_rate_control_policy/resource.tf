# Metrics capped at 1M samples/sec. Batch jobs and one chatty service get
# their own budgets; everything else shares the default class.
resource "kloudfuse_rate_control_policy" "metrics" {
  stream_type    = "METRICS"
  ingestion_rate = 1000000
  burst          = 200000
  default_class  = { rate = 800000 }

  # Rules are evaluated class by class, in this order.
  custom_class = [
    {
      name = "batch"
      rate = 150000
      label_rule = [
        { labels = { namespace = "batch-.*" } },
        { labels = { job = "backfill", team = "data" } },
      ]
    },
    {
      name       = "chatty"
      rate       = 50000
      label_rule = [{ labels = { service = "chatty" } }]
    },
  ]
}

# Logs, with a budget for one ingest key (the rule the ingest-key screen
# would add, on the api_key label).
resource "kloudfuse_rate_control_policy" "logs" {
  stream_type    = "LOGS"
  ingestion_rate = 500000
  burst          = 50000
  default_class  = { rate = 450000 }

  custom_class = [
    {
      name       = "key-ci"
      rate       = 50000
      label_rule = [{ labels = { api_key = "ci" } }]
    },
  ]
}
