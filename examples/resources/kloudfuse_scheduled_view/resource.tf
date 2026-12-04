resource "kloudfuse_folder" "logs" {
  title = "Log views"
}

# Per-minute error counts by service, queried with
# view="errors_by_service".
resource "kloudfuse_scheduled_view" "errors_by_service" {
  view_name = "errors_by_service"
  query     = "level=\"error\" | timeslice 1m | count by (_timeslice, service)"
  folder    = kloudfuse_folder.logs.uid
}

# Starting from a fixed time (catching up on older logs first), in the root
# folder, and paused.
resource "kloudfuse_scheduled_view" "status_by_host" {
  view_name  = "status_by_host"
  query      = "source=\"nginx\" | timeslice 5m | count by (_timeslice, host, status)"
  folder     = ""
  start_time = "2026-01-01T00:00:00Z"
  enabled    = false
}
