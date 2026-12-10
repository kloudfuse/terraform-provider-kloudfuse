# F4: one alert per stream and per detection method. Each owns its rule group
# tf_<uid>. The update stage changes a threshold and a title in place.

locals {
  alert_folder = kloudfuse_folder.area["alerts"].uid
  notify       = [kloudfuse_contact_point.oncall.name]
}

# Metrics, threshold, with a warning tier.
resource "kloudfuse_alert" "metrics_threshold" {
  title  = "${local.p} metrics threshold"
  folder = local.alert_folder
  metrics { query = "sum(rate(kf_ingester_requests_total[5m]))" }
  condition {
    operator  = "gt"
    threshold = local.update ? 200000 : 100000
  }
  warning { threshold = 50000 }
  window         = "10m"
  evaluate_every = "1m"
  contact_points = local.notify
  labels         = { team = local.p }
  summary        = "Ingest rate is high"
}

resource "kloudfuse_alert" "metrics_change" {
  title  = "${local.p} metrics change"
  folder = local.alert_folder
  metrics { query = "sum(rate(kf_ingester_requests_total[5m]))" }
  change {
    type       = "change_percent"
    compare_to = "1h"
  }
  condition {
    operator  = "gt"
    threshold = 0.5
  }
  window         = "10m"
  evaluate_every = "5m"
  contact_points = local.notify
}

resource "kloudfuse_alert" "metrics_anomaly" {
  title  = "${local.p} metrics anomaly"
  folder = local.alert_folder
  metrics { query = "sum(rate(kf_ingester_requests_total[$__rate_interval]))" }
  anomaly {
    algorithm   = "robust"
    seasonality = "daily"
    band        = "upper"
    bound       = "2"
  }
  condition { threshold = 20 }
  window         = "1h"
  evaluate_every = "5m"
  contact_points = local.notify
}

resource "kloudfuse_alert" "metrics_forecast" {
  title  = "${local.p} metrics forecast"
  folder = local.alert_folder
  metrics { query = "min by (persistentvolumeclaim) (kubelet_volume_stats_available_bytes)" }
  forecast {
    algorithm = "linear"
    duration  = "1d"
  }
  condition {
    operator  = "lt"
    threshold = 0
  }
  evaluate_every = "15m"
  contact_points = local.notify
}

resource "kloudfuse_alert" "logs_threshold" {
  title  = local.update ? "${local.p} logs threshold (renamed)" : "${local.p} logs threshold"
  folder = local.alert_folder
  logs { query = "level=\"error\" | timeslice auto | count by (_timeslice)" }
  condition {
    operator  = "gt"
    threshold = 1000
  }
  window         = "30m"
  evaluate_every = "5m"
  contact_points = local.notify
}

resource "kloudfuse_alert" "logs_outliers" {
  title  = "${local.p} logs outliers"
  folder = local.alert_folder
  logs { query = "level=\"error\" | timeslice auto | count by (_timeslice, service)" }
  outliers { tolerance = "1.5" }
  condition {
    reducer  = "max"
    operator = "gt"
  }
  window         = "10m"
  evaluate_every = "5m"
  contact_points = local.notify
}

data "kloudfuse_apm_service" "svc" {
  count = var.apm_service == "" ? 0 : 1
  name  = var.apm_service
}

resource "kloudfuse_alert" "apm" {
  count  = var.apm_service == "" ? 0 : 1
  title  = "${local.p} apm latency"
  folder = local.alert_folder
  apm {
    service = data.kloudfuse_apm_service.svc[0]
    kpi     = "latency-p99"
  }
  condition {
    operator  = "gt"
    threshold = 1500
  }
  warning { threshold = 1000 }
  window         = "10m"
  evaluate_every = "5m"
  contact_points = local.notify
}

resource "kloudfuse_alert" "events" {
  title  = "${local.p} events"
  folder = local.alert_folder
  events {
    filter {
      attribute = "source"
      operator  = "="
      values    = ["kubernetes"]
    }
    filter {
      operator = "search"
      values   = ["BackOff"]
    }
    group_by = ["host"]
  }
  condition {
    operator  = "gt"
    threshold = 20
  }
  window         = "15m"
  evaluate_every = "5m"
  contact_points = local.notify
}

resource "kloudfuse_alert" "traces" {
  title  = "${local.p} traces"
  folder = local.alert_folder
  traces {
    span_filter = "service_entry_span"
    filter {
      attribute = "span_name"
      operator  = "!~"
      values    = [".*health.*"]
    }
    aggregate = "p99"
    measure   = "duration_ns"
    group_by  = ["service_name"]
  }
  # Nanoseconds: 2 seconds.
  condition {
    operator  = "gt"
    threshold = 2000000000
  }
  window         = "10m"
  evaluate_every = "5m"
  contact_points = local.notify
}

resource "kloudfuse_alert" "rum" {
  count  = var.rum ? 1 : 0
  title  = "${local.p} rum"
  folder = local.alert_folder
  rum {
    application = kloudfuse_rum_application.web[0].id
    event_type  = "VIEW"
    aggregate   = "p75"
    measure     = "view.largest_contentful_paint"
    group_by    = ["view.url_path"]
  }
  # Nanoseconds: 2.5 seconds.
  condition {
    operator  = "gt"
    threshold = 2500000000
  }
  window         = "10m"
  evaluate_every = "5m"
  contact_points = local.notify
}
