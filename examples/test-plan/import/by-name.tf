# D1 and D2: objects created in the UI, imported by name. Create each one in
# the UI with exactly the name below (Before You Start in ../README.md), then:
#
#   terraform plan -generate-config-out=generated.tf
#
# Remove a block here for anything your install doesn't have (RUM off, say).

terraform {
  required_version = ">= 1.6"
  required_providers {
    kloudfuse = { source = "kloudfuse/kloudfuse" }
  }
}

provider "kloudfuse" {}

import {
  to = kloudfuse_policy.ui
  id = "tp-ui-policy"
}

import {
  to = kloudfuse_team.ui
  id = "tp-ui-team"
}

import {
  to = kloudfuse_service_account.ui
  id = "tp-ui-sa"
}

import {
  to = kloudfuse_service_account_token.ui
  id = "tp-ui-sa/tp-ui-token"
}

import {
  to = kloudfuse_query_priority.ui
  id = "team/tp-ui-team"
}

# A contact point with two integrations (email and webhook): the next plan
# shows no changes, whatever order the UI saved them in.
import {
  to = kloudfuse_contact_point.ui
  id = "tp-ui-oncall"
}

import {
  to = kloudfuse_mute_timing.ui
  id = "tp-ui-weekends"
}

import {
  to = kloudfuse_message_template.ui
  id = "tp-ui-template"
}

import {
  to = kloudfuse_scheduled_search.ui
  id = "tp_ui_errors"
}

import {
  to = kloudfuse_scheduled_view.ui
  id = "tp_ui_errors_by_minute"
}

import {
  to = kloudfuse_favorite_facet.ui
  id = "Source (tp-ui)::tp-ui group"
}

import {
  to = kloudfuse_lookup_table.ui
  id = "tp_ui_regions"
}

import {
  to = kloudfuse_derived_metric.ui
  id = "tp_ui:requests:rate5m"
}

import {
  to = kloudfuse_metric_shaping_rule.ui
  id = "tp_ui_requests"
}

import {
  to = kloudfuse_rum_application.ui
  id = "tp-ui-web"
}

import {
  to = kloudfuse_rum_custom_facet.ui
  id = "tp-ui-web:context.tp_ui.plan"
}

import {
  to = kloudfuse_llm_model_price.ui
  id = "tp-ui-model"
}

# Folders and their permissions by uid, found by title.
data "kloudfuse_folder" "ui" {
  title = "tp-ui folder"
}

import {
  to = kloudfuse_folder.ui
  id = data.kloudfuse_folder.ui.uid
}

import {
  to = kloudfuse_folder_permission.ui
  id = data.kloudfuse_folder.ui.uid
}
