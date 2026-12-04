# Roll http_requests_total up to one series per service and status code, for
# production only. Records http_requests:sum and drops the original series.
resource "kloudfuse_metric_shaping_rule" "http_requests" {
  destination_metric_name = "http_requests"
  source_metric_name      = "http_requests_total"
  source_metric_type      = "COUNTER"
  aggregations            = ["SUM"]
  label_operation         = "BY"
  labels                  = ["service", "code"]
  folder                  = kloudfuse_folder.metrics.uid

  filters = [
    { label = "env", op = "EQUALS", value = "prod" },
  ]
}

# p95 and p99 latency without the per-pod labels, every 30 seconds, keeping
# the original histogram too. Paused for now.
resource "kloudfuse_metric_shaping_rule" "latency" {
  destination_metric_name = "http_request_duration"
  source_metric_name      = "http_request_duration_seconds_bucket"
  source_metric_type      = "CLASSIC_HISTOGRAM"
  aggregations            = ["P95", "P99"]
  label_operation         = "WITHOUT"
  labels                  = ["pod", "instance"]
  folder                  = kloudfuse_folder.metrics.uid
  interval                = "30s"
  keep_original           = true
  enabled                 = false
}
