# F5 and F6: saved queries and logs objects. The update stage changes the
# saved query and the schedule in place, swaps the lookup table's file
# (re-upload, in place), and replaces the scheduled view (new query) and the
# favorite facet (new display name).

locals {
  logs_folder = kloudfuse_folder.area["logs"].uid
}

resource "kloudfuse_saved_query" "errors" {
  name   = "${local.p} error logs"
  folder = local.logs_folder
  query  = local.update ? "level=\"error\" OR level=\"fatal\"" : "level=\"error\""
}

resource "kloudfuse_saved_query" "errors_by_service" {
  name            = "${local.p} errors by service"
  query           = "level=\"error\" | timeslice 1m | count by (_timeslice, service)"
  view            = "timeseries"
  analytics_limit = 10
}

# Paused, mailing an address that doesn't exist: never sends.
resource "kloudfuse_scheduled_search" "errors" {
  name              = "${local.p}_errors"
  query             = "level=\"error\" | count by (service)"
  schedule          = local.update ? "0 0 */12 * * *" : "0 0 */6 * * *"
  time_range_offset = "6h"
  folder            = local.logs_folder
  enabled           = false
  contact_point = {
    email = { recipients = ["${local.p}@example.com"] }
  }
}

resource "kloudfuse_scheduled_view" "errors_by_minute" {
  view_name = "${local.p}_errors_by_minute"
  query     = local.update ? "level=\"error\" | timeslice 5m | count by (_timeslice)" : "level=\"error\" | timeslice 1m | count by (_timeslice)"
  folder    = local.logs_folder
  enabled   = false
}

resource "kloudfuse_favorite_facet" "source" {
  display_name = local.update ? "Source (${local.p}, renamed)" : "Source (${local.p})"
  group        = "${local.p} group"
  facet        = "source"
  datatype     = "string"
  folder       = local.logs_folder
}

resource "kloudfuse_lookup_table" "regions" {
  table_name          = "${local.p}_regions"
  file                = "${path.module}/regions-${var.stage}.csv"
  primary_key_columns = ["code"]
  dimensions = [
    { name = "code", type = "STRING" },
    { name = "region", type = "STRING" },
    { name = "zone_count", type = "INT" },
  ]
  folder = local.logs_folder
}
