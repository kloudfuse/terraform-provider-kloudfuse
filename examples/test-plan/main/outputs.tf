# Data sources, each reading an object this config manages (depends_on defers
# the read until it exists), and the values to check after each apply.

data "kloudfuse_capabilities" "this" {}

data "kloudfuse_folder" "logs" {
  title      = kloudfuse_folder.area["logs"].title
  depends_on = [kloudfuse_folder.area]
}

data "kloudfuse_contact_point" "oncall" {
  name       = kloudfuse_contact_point.oncall.name
  depends_on = [kloudfuse_contact_point.oncall]
}

data "kloudfuse_rum_application" "web" {
  count      = var.rum ? 1 : 0
  name       = kloudfuse_rum_application.web[0].name
  depends_on = [kloudfuse_rum_application.web]
}

output "checks" {
  description = "Each value here should be true."
  value = {
    folder_data_source_matches = data.kloudfuse_folder.logs.uid == kloudfuse_folder.area["logs"].uid
    contact_point_routed       = data.kloudfuse_contact_point.oncall.routed
    rum_data_source_matches    = var.rum ? data.kloudfuse_rum_application.web[0].id == kloudfuse_rum_application.web[0].id : true
    every_type_available       = alltrue([for r in data.kloudfuse_capabilities.this.resources : r.available])
  }
}

output "kfuse_version" {
  value = data.kloudfuse_capabilities.this.kfuse_version
}

output "llm_builtin_overridden" {
  value = one(kloudfuse_llm_model_price.builtin[*].overrides_builtin)
}

output "archives" {
  value = var.manage_archives ? [for a in kloudfuse_archives.this[0].archive : a.full_path] : []
}

output "find_in_ui" {
  description = "Where the objects are, for the lock checks (L1 to L12)."
  value = {
    root_folder    = kloudfuse_folder.root.title
    dashboard_url  = kloudfuse_dashboard.panels.url
    team           = kloudfuse_team.t.name
    contact_point  = kloudfuse_contact_point.oncall.name
    alert_folder   = kloudfuse_folder.area["alerts"].title
    rum_app        = one(kloudfuse_rum_application.web[*].name)
    rum_token      = one(kloudfuse_rum_application.web[*].client_token)
    ingest_key     = kloudfuse_ingest_key.k.id
    scheduled_view = kloudfuse_scheduled_view.errors_by_minute.view_name
  }
}
