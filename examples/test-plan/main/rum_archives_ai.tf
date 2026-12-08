# F7 to F9: RUM, archives and LLM model prices.

resource "kloudfuse_rum_application" "web" {
  count             = var.rum ? 1 : 0
  name              = "${local.p}-web"
  type              = "web"
  collect_client_ip = local.update
}

resource "kloudfuse_rum_custom_facet" "plan" {
  count         = var.rum ? 1 : 0
  application   = kloudfuse_rum_application.web[0].name
  path          = "context.${local.p}.plan"
  friendly_name = local.update ? "Plan (${local.p}, renamed)" : "Plan (${local.p})"
}

# Global facet ("*"). The update stage moves it to a new path: a replacement.
resource "kloudfuse_rum_custom_facet" "tier" {
  count         = var.rum ? 1 : 0
  application   = "*"
  path          = local.update ? "usr.${local.p}_tier_2" : "usr.${local.p}_tier"
  friendly_name = "Tier (${local.p})"
}

# Order is routing priority. The update stage swaps the first two (only they
# move), changes the third's prefix (only it is re-created), and starts the
# stopped one. Filters match a source that doesn't exist.
locals {
  archives = {
    audit = {
      prefix  = "${local.p}/audit"
      format  = "zstd"
      enabled = true
    }
    debug = {
      prefix  = "${local.p}/debug"
      format  = "gzip"
      enabled = local.update
    }
    cold = {
      prefix  = local.update ? "${local.p}/cold-2" : "${local.p}/cold"
      format  = "zstd"
      enabled = true
    }
  }
  archive_order = local.update ? ["debug", "audit", "cold"] : ["audit", "debug", "cold"]
}

resource "kloudfuse_archives" "this" {
  count = var.manage_archives ? 1 : 0
  dynamic "archive" {
    for_each = local.archive_order
    content {
      name               = "${local.p}-${archive.value}"
      prefix             = local.archives[archive.value].prefix
      compression_format = local.archives[archive.value].format
      enabled            = local.archives[archive.value].enabled
      filter {
        field = "source"
        op    = "=="
        value = "${local.p}-no-such-source-${archive.value}"
      }
    }
  }
}

# $1 / $4 per million tokens; the update stage changes the input price.
resource "kloudfuse_llm_model_price" "custom" {
  count            = var.llm_model_price ? 1 : 0
  model_name       = "${local.p}-model"
  input_per_token  = local.update ? 150 : 100
  output_per_token = 400
}

# Overrides a built-in price (overrides_builtin = true); destroy brings the
# built-in price back.
resource "kloudfuse_llm_model_price" "builtin" {
  count            = var.llm_model_price && var.builtin_model != "" ? 1 : 0
  model_name       = var.builtin_model
  input_per_token  = 1
  output_per_token = 2
}
