terraform {
  required_providers {
    kloudfuse = { source = "kloudfuse/kloudfuse" }
  }
}

provider "kloudfuse" {}

resource "kloudfuse_slo" "bad" {
  name               = "tp-bad-name"
  type               = "Custom"
  good_events_query  = "sum(rate(kf_ingester_requests_total{code=\"200\"}[{{.time_window}}]))"
  total_events_query = "sum(rate(kf_ingester_requests_total[{{.time_window}}]))"
  objective          = 99
}
