resource "kloudfuse_folder" "metrics" {
  title = "Derived metrics"
}

# Per-service request rate, precomputed every 5 minutes.
resource "kloudfuse_derived_metric" "request_rate" {
  output_metric_name = "service:http_requests:rate5m"
  expression         = "sum by (service) (rate(http_requests_total[5m]))"
  interval           = "5m"
  folder             = kloudfuse_folder.metrics.uid
}

# In the root (General) folder, and paused.
resource "kloudfuse_derived_metric" "error_ratio" {
  output_metric_name = "service:http_errors:ratio5m"
  expression         = "sum by (service) (rate(http_requests_total{code=~\"5..\"}[5m])) / sum by (service) (rate(http_requests_total[5m]))"
  folder             = ""
  enabled            = false
}
