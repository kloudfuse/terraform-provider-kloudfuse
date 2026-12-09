resource "kloudfuse_folder" "sre" {
  title = "SRE"
}

# A threshold alert with a warning tier: "High CPU" pages oncall above 90%
# (and resolves below 80%); "High CPU [Warning]" notifies Slack above 75%.
resource "kloudfuse_alert" "cpu" {
  title  = "High CPU"
  folder = kloudfuse_folder.sre.uid

  metrics {
    query = "avg by (host) (rate(node_cpu_seconds_total{mode!=\"idle\"}[$__rate_interval])) * 100"
  }

  condition {
    reducer            = "mean"
    operator           = "gt"
    threshold          = 90
    recovery_threshold = 80
  }

  warning {
    threshold      = 75
    contact_points = [kloudfuse_contact_point.slack.name]
  }

  window         = "10m"
  evaluate_every = "1m"

  contact_points = [kloudfuse_contact_point.oncall.name]
  labels         = { team = "sre" }
  summary        = "CPU above 90% on {{ $labels.host }}"
  runbook_url    = "https://runbooks.example.com/high-cpu"
}

# Anomaly detection: fire when more than 20% of the last hour's points fall
# above the band a daily-seasonal model expects.
resource "kloudfuse_alert" "traffic" {
  title  = "Unusual request rate"
  folder = kloudfuse_folder.sre.uid

  metrics {
    query = "sum(rate(http_requests_total[$__rate_interval]))"
  }

  anomaly {
    algorithm   = "robust"
    seasonality = "daily"
    band        = "upper"
    bound       = "2"
  }

  condition {
    threshold = 20
  }

  window         = "1h"
  evaluate_every = "5m"
  contact_points = [kloudfuse_contact_point.oncall.name]
}

# Forecast: warn a day before a disk fills up.
resource "kloudfuse_alert" "disk" {
  title  = "Disk filling up"
  folder = kloudfuse_folder.sre.uid

  metrics {
    query = "max by (instance) (node_filesystem_avail_bytes{mountpoint=\"/\"})"
  }

  forecast {
    algorithm = "linear"
    duration  = "1d"
  }

  condition {
    operator  = "lt"
    threshold = 0
  }

  evaluate_every = "15m"
  contact_points = [kloudfuse_contact_point.oncall.name]
}

# A logs (FuseQL) alert: outlier detection over error counts per service.
# `timeslice auto` is replaced with the bucket the window calls for (20s for
# 10m), as the alert editor does.
resource "kloudfuse_alert" "errors" {
  title  = "Service throwing unusual errors"
  folder = kloudfuse_folder.sre.uid

  logs {
    query = "level=\"error\" | timeslice auto | count by (_timeslice, service)"
  }

  outliers {
    tolerance = "1.5"
  }

  condition {
    reducer  = "max"
    operator = "gt"
  }

  window         = "10m"
  evaluate_every = "5m"
  contact_points = [kloudfuse_contact_point.oncall.name]
}

# An APM alert: p99 latency of one service. The service is written out
# (the name, labels and hash the alert editor's service picker shows, or
# that a kloudfuse_apm_service data source reads), so the configuration
# doesn't depend on the service having reported recently.
resource "kloudfuse_alert" "checkout_latency" {
  title  = "Checkout p99 latency"
  folder = kloudfuse_folder.sre.uid

  apm {
    service = {
      name   = "checkout"
      labels = { cluster = "east", namespace = "prod" }
      hash   = "5f2b7c1e9a3d4b6f"
    }
    kpi     = "latency-p99"
    filters = { span_name = "POST /api/checkout" }
  }

  # The reducer defaults to min for gt: the whole window has to be slow.
  condition {
    operator  = "gt"
    threshold = 1500
  }

  window         = "10m"
  evaluate_every = "5m"
  contact_points = [kloudfuse_contact_point.oncall.name]
}

# An events alert: Kubernetes back-offs per host, from the events stream.
resource "kloudfuse_alert" "backoffs" {
  title  = "Pods backing off"
  folder = kloudfuse_folder.sre.uid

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

  # Events are counted per step-sized bucket (20s for a 15m window): sum
  # adds the window's buckets up, so this fires on more than 20 back-offs
  # on a host in 15 minutes.
  condition {
    reducer   = "sum"
    operator  = "gt"
    threshold = 20
  }

  window         = "15m"
  evaluate_every = "5m"
  contact_points = [kloudfuse_contact_point.oncall.name]
}

# A traces alert: p99 duration of the checkout service's entry spans, per
# endpoint, ignoring health checks. (To pin one deployment when several
# services share a name, filter on attribute = "service_hash".)
resource "kloudfuse_alert" "checkout_p99" {
  title  = "Slow checkout endpoints"
  folder = kloudfuse_folder.sre.uid

  traces {
    span_filter = "service_entry_span"
    filter {
      attribute = "service_name"
      operator  = "="
      values    = ["checkout"]
    }
    filter {
      attribute = "span_name"
      operator  = "!~"
      values    = [".*health.*"]
    }
    aggregate = "p99"
    measure   = "duration_ns"
    group_by  = ["span_name"]
  }

  # The p99 is per step-sized bucket (20s for a 10m window); min fires
  # only when every bucket in the window is over 2 seconds (nanoseconds).
  condition {
    reducer   = "min"
    operator  = "gt"
    threshold = 2000000000
  }

  window         = "10m"
  evaluate_every = "5m"
  contact_points = [kloudfuse_contact_point.oncall.name]
}

# A RUM alert: p75 largest contentful paint of the storefront's page views,
# per page, for the 10 slowest pages. The application id comes from the
# kloudfuse_rum_application data source.
data "kloudfuse_rum_application" "web" {
  name = "web-storefront"
}

resource "kloudfuse_alert" "slow_pages" {
  title  = "Slow storefront pages"
  folder = kloudfuse_folder.sre.uid

  rum {
    application = data.kloudfuse_rum_application.web.id
    event_type  = "VIEW"
    filter {
      attribute = "geo.country"
      operator  = "="
      values    = ["US", "CA"]
    }
    filter {
      attribute = "view.loading_time"
      operator  = ">="
      values    = ["100000000"] # 100 ms, in nanoseconds
    }
    aggregate = "p75"
    measure   = "view.largest_contentful_paint"
    group_by  = ["view.url_path"]
    limit     = { direction = "top", count = 10 }
  }

  # The p75 is per step-sized bucket (20s for a 15m window); min fires only
  # when every bucket in the window is over 2.5 seconds (nanoseconds).
  condition {
    reducer   = "min"
    operator  = "gt"
    threshold = 2500000000
  }

  window         = "15m"
  evaluate_every = "5m"
  contact_points = [kloudfuse_contact_point.oncall.name]
}
