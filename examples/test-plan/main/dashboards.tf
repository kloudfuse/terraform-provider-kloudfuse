# F2: folders, permissions and dashboards. Every other area puts its objects
# in a folder nested under this one.

resource "kloudfuse_folder" "root" {
  title = local.update ? "${local.p} test plan (renamed)" : "${local.p} test plan"
}

resource "kloudfuse_folder" "area" {
  for_each          = toset(["dashboards", "alerts", "logs", "metrics", "slos"])
  title             = "${local.p} ${each.key}"
  parent_folder_uid = kloudfuse_folder.root.uid
}

# Replaces the folder's default permissions; destroy restores them.
resource "kloudfuse_folder_permission" "dashboards" {
  folder_uid = kloudfuse_folder.area["dashboards"].uid
  permissions = concat(
    [
      { team = kloudfuse_team.t.name, permission = "Admin", user = null, role = null },
      { role = "Viewer", permission = local.update ? "Edit" : "View", team = null, user = null },
    ],
    var.member_email == "" ? [] : [
      { user = var.member_email, permission = "Edit", team = null, role = null },
    ],
  )
}

resource "kloudfuse_dashboard" "panels" {
  folder = kloudfuse_folder.area["dashboards"].uid
  config_json = jsonencode({
    title = local.update ? "${local.p} panels (updated)" : "${local.p} panels"
    panels = [
      {
        id      = 1
        type    = "timeseries"
        title   = "PromQL"
        gridPos = { h = 8, w = 12, x = 0, y = 0 }
        targets = [{ refId = "A", expr = "sum(rate(kf_ingester_requests_total[5m]))", datasource = { type = "prometheus" } }]
      },
      {
        id      = 2
        type    = "timeseries"
        title   = "Error logs"
        gridPos = { h = 8, w = 12, x = 12, y = 0 }
        targets = [{ refId = "A", expr = "level=\"error\" | timeslice auto | count by (_timeslice)", datasource = { type = "kfuseql" } }]
      },
    ]
  })
}

# In General (no folder).
resource "kloudfuse_dashboard" "general" {
  config_json = jsonencode({
    title  = "${local.p} general"
    panels = []
  })
}
