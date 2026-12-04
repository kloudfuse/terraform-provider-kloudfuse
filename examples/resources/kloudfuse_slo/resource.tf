data "kloudfuse_apm_service" "checkout" {
  name = "checkout"
}

# 99.9% of checkout requests succeed, over 30 days.
resource "kloudfuse_slo" "checkout_availability" {
  name           = "Checkout availability"
  type           = "Availability"
  service        = data.kloudfuse_apm_service.checkout
  objective      = 99.9
  time_window    = 30
  folder         = kloudfuse_folder.sre.uid
  contact_points = [kloudfuse_contact_point.oncall.name]
}

# 99% of checkout POSTs complete within 250 ms.
resource "kloudfuse_slo" "checkout_latency" {
  name              = "Checkout latency"
  type              = "Latency"
  service           = data.kloudfuse_apm_service.checkout
  matchers          = "span_name=\"POST /api/checkout\""
  latency_threshold = 250
  objective         = 99
  folder            = kloudfuse_folder.sre.uid
}

# A custom SLO from two PromQL queries.
resource "kloudfuse_slo" "ingest_success" {
  name               = "Ingest success"
  type               = "Custom"
  good_events_query  = "sum(rate(kf_ingester_requests_total{code=\"200\"}[{{ .slo_window }}]))"
  total_events_query = "sum(rate(kf_ingester_requests_total[{{ .slo_window }}]))"
  objective          = 99.95
  labels             = { team = "sre" }
}
