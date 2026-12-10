# F10 to F12: SLOs, metrics and ingest. The update stage changes each in
# place, and replaces the custom SLO (time_window) and the derived metric
# (output name).

locals {
  slo_folder     = kloudfuse_folder.area["slos"].uid
  metrics_folder = kloudfuse_folder.area["metrics"].uid
  # SLO names allow only letters, digits and underscores.
  slo_service = replace(var.apm_service, "/[^A-Za-z0-9_]/", "_")
}

resource "kloudfuse_slo" "availability" {
  count          = var.apm_service == "" ? 0 : 1
  name           = "${local.p}_${local.slo_service}_availability"
  type           = "Availability"
  service        = data.kloudfuse_apm_service.svc[0]
  objective      = local.update ? 99.5 : 99.9
  time_window    = 30
  folder         = local.slo_folder
  contact_points = local.notify
  labels         = { team = local.p }
}

resource "kloudfuse_slo" "latency" {
  count             = var.apm_service == "" ? 0 : 1
  name              = "${local.p}_${local.slo_service}_latency"
  type              = "Latency"
  service           = data.kloudfuse_apm_service.svc[0]
  latency_threshold = 500
  objective         = 99
  folder            = local.slo_folder
}

# Write each range as [{{.time_window}}]; Kloudfuse fills in the window.
resource "kloudfuse_slo" "custom" {
  name               = "${local.p}_ingest_success"
  type               = "Custom"
  good_events_query  = "sum(rate(kf_ingester_requests_total{code=\"200\"}[{{.time_window}}]))"
  total_events_query = "sum(rate(kf_ingester_requests_total[{{.time_window}}]))"
  objective          = 99.5
  time_window        = local.update ? 30 : 7
  folder             = local.slo_folder
}

resource "kloudfuse_derived_metric" "rate" {
  output_metric_name = local.update ? "${local.p}:kf_ingester_requests:rate10m" : "${local.p}:kf_ingester_requests:rate5m"
  expression         = local.update ? "sum(rate(kf_ingester_requests_total[10m]))" : "sum(rate(kf_ingester_requests_total[5m]))"
  interval           = "5m"
  folder             = local.metrics_folder
}

# The source metric doesn't exist and keep_original is on: shapes nothing.
resource "kloudfuse_metric_shaping_rule" "noop" {
  destination_metric_name = "${local.p}_requests"
  source_metric_name      = "${local.p}_requests_total"
  source_metric_type      = "COUNTER"
  aggregations            = ["SUM"]
  label_operation         = "BY"
  labels                  = local.update ? ["service", "namespace"] : ["service"]
  keep_original           = true
  folder                  = local.metrics_folder
}

# Disabled, so its token can't send data.
resource "kloudfuse_ingest_key" "k" {
  display_name = "${local.p}-key"
  enabled      = false
  labels       = { team = local.update ? "${local.p}-2" : local.p }
}

# Limits far above anything a test cluster sends.
resource "kloudfuse_rate_control_policy" "events" {
  count          = var.manage_rate_control ? 1 : 0
  stream_type    = "EVENTS"
  ingestion_rate = 100000000
  burst          = 10000000
  default_class  = { rate = local.update ? 80000000 : 90000000 }
  custom_class = [
    {
      name       = local.p
      rate       = 10000000
      label_rule = [{ labels = { team = local.p } }]
    },
  ]
}

# Matches an agent that doesn't exist.
resource "kloudfuse_remap_config" "this" {
  count = var.manage_remap ? 1 : 0
  rules = concat(
    [{
      args       = jsonencode({ kf_msg = ["$.${local.p}_message"] })
      conditions = [{ matcher = "__kf_agent", op = "==", value = "${local.p}-agent" }]
    }],
    local.update ? [{
      args       = jsonencode({ kf_msg = ["$.${local.p}_message_2"] })
      conditions = [{ matcher = "__kf_agent", op = "==", value = "${local.p}-agent-2" }]
    }] : [],
  )
}
