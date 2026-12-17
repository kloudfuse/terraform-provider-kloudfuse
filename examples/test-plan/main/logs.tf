# F5 and F6: saved queries and logs objects. The update stage makes, for each
# logs type, one change in place and one replacement:
#
#   scheduled search  errors: schedule and query, in place; weekly: renamed,
#                     replaced
#   scheduled view    errors_by_minute: new query, replaced; errors_by_level:
#                     moved to the root folder, in place
#   favorite facet    source: new display name, replaced; level: moved to
#                     another folder, in place
#   lookup table      regions: same file path, new content (re-uploaded in
#                     place); zones: renamed, replaced
#
# regions.csv is a working copy (not committed): copy regions-create.csv over
# it before the create apply and regions-update.csv before the update apply
# (../README.md), so the update is a content change at an unchanged path.
#
# The favorite facets and lookup tables are filed in folders, which only
# round-trips with folder mapping on (see the README's prerequisites).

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
  query             = local.update ? "level=\"error\" | count by (service, source)" : "level=\"error\" | count by (service)"
  schedule          = local.update ? "0 0 */12 * * *" : "0 0 */6 * * *"
  time_range_offset = "6h"
  folder            = local.logs_folder
  enabled           = false
  contact_point = {
    email = { recipients = ["${local.p}@example.com"] }
  }
}

# The name is the scheduled search's identity: renaming it replaces it.
resource "kloudfuse_scheduled_search" "weekly" {
  name              = local.update ? "${local.p}_weekly_warnings_2" : "${local.p}_weekly_warnings"
  query             = "level=\"warn\" | count by (service)"
  schedule          = "0 0 6 * * 1"
  time_range_offset = "168h"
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

# Moving a scheduled view to another folder is done in place.
resource "kloudfuse_scheduled_view" "errors_by_level" {
  view_name = "${local.p}_errors_by_level"
  query     = "level=\"error\" | timeslice 1m | count by (_timeslice, level)"
  folder    = local.update ? "" : local.logs_folder
  enabled   = false
}

resource "kloudfuse_favorite_facet" "source" {
  display_name = local.update ? "Source (${local.p}, renamed)" : "Source (${local.p})"
  group        = "${local.p} group"
  facet        = "source"
  datatype     = "string"
  folder       = local.logs_folder
}

# Moving a favorite facet between folders (not to the root) is done in place.
resource "kloudfuse_favorite_facet" "level" {
  display_name = "Level (${local.p})"
  group        = "${local.p} group"
  facet        = "level"
  datatype     = "string"
  folder       = local.update ? kloudfuse_folder.area["metrics"].uid : local.logs_folder
}

# Same path in both stages; the update stage changes the file's content
# (file_sha256 changes and the rows are uploaded again, in place).
resource "kloudfuse_lookup_table" "regions" {
  table_name          = "${local.p}_regions"
  file                = "${path.module}/regions.csv"
  primary_key_columns = ["code"]
  dimensions = [
    { name = "code", type = "STRING" },
    { name = "region", type = "STRING" },
    { name = "zone_count", type = "INT" },
  ]
  folder = local.logs_folder
}

# Renaming a lookup table replaces it.
resource "kloudfuse_lookup_table" "zones" {
  table_name          = local.update ? "${local.p}_zones_2" : "${local.p}_zones"
  file                = "${path.module}/zones.csv"
  primary_key_columns = ["zone"]
  dimensions = [
    { name = "zone", type = "STRING" },
    { name = "region", type = "STRING" },
  ]
  folder = local.logs_folder
}

# Log parser pipelines and the admin parser settings: each is one resource that
# owns the whole install's list, so both are gated (variables.tf). Every
# pipeline's conditions match a source that doesn't exist, so live logs are
# untouched. The update stage renames the tag writer (deleted and created
# again, its reader parked meanwhile), changes the reader's rule in place, and
# adds a pipeline; the settings get a new level word and a SOURCE row.
resource "kloudfuse_log_pipelines" "this" {
  count = var.manage_log_pipelines ? 1 : 0
  pipelines = concat(
    [
      {
        name       = local.update ? "${local.p} tagger 2" : "${local.p} tagger"
        conditions = [{ matcher = "#source", op = "==", value = "${local.p}-nowhere" }]
        rules      = [{ add_tag = { tag = local.p } }]
      },
      {
        name       = "${local.p} tag reader"
        conditions = [{ matcher = "__kf_tags", op = "in", value = local.p }]
        rules = [
          { set_log_level = { chain = local.update ? [{ kind = "FACET", value = "severity" }, { kind = "LITERAL", value = "INFO" }] : [{ kind = "FACET", value = "severity" }] } },
        ]
      },
    ],
    local.update ? [{
      name       = "${local.p} added"
      conditions = [{ matcher = "#source", op = "==", value = "${local.p}-nowhere" }]
      rules      = [{ grok = { patterns = ["%%{WORD:${local.p}_word}"] } }]
    }] : [],
  )
}

resource "kloudfuse_log_parser_settings" "this" {
  count = var.manage_log_parser_settings ? 1 : 0
  settings = concat(
    [
      {
        conditions = [{ matcher = "#source", op = "==", value = "${local.p}-nowhere" }]
        log_level  = { words = local.update ? [{ token = "${local.p}oops", level = "ERROR" }, { token = "${local.p}meh", level = "WARN" }] : [{ token = "${local.p}oops", level = "ERROR" }] }
      },
    ],
    local.update ? [{
      conditions = [{ matcher = "#source", op = "==", value = "${local.p}-nowhere" }]
      source     = { default_source = "${local.p}-fallback" }
    }] : [],
  )
}
