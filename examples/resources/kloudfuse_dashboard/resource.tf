# From a JSON file exported from the Kloudfuse UI (or Grafana).
resource "kloudfuse_dashboard" "service_overview" {
  folder      = kloudfuse_folder.sre.uid
  config_json = file("${path.module}/dashboards/service-overview.json")
}

# Inline, including a Kloudfuse FuseQL panel.
resource "kloudfuse_dashboard" "errors" {
  folder = kloudfuse_folder.sre.uid
  config_json = jsonencode({
    uid   = "sre-errors"
    title = "Errors"
    panels = [
      {
        id      = 1
        type    = "timeseries"
        title   = "5xx rate"
        targets = [{ expr = "sum(rate(http_requests_total{code=~\"5..\"}[5m]))", datasource = { type = "prometheus" } }]
      },
      {
        id      = 2
        type    = "logs"
        title   = "Error logs"
        targets = [{ expr = "level=\"error\"", datasource = { type = "kfuseql" } }]
      },
    ]
  })
}
