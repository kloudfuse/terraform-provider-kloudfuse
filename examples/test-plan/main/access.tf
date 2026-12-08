# F1: access. The update stage renames the team (its policy assignments
# move with it), changes the policy's filter, the service account's role and
# the team's query priority in place, and replaces the token (new name).

resource "kloudfuse_policy" "read" {
  name    = "${local.p}-read"
  streams = ["logs", "metrics"]
  filters = [
    { key = "service", op = "=", value = local.update ? "${local.p}-service-2" : "${local.p}-service" },
  ]
}

resource "kloudfuse_team" "t" {
  name     = local.update ? "${local.p}-team-renamed" : "${local.p}-team"
  members  = var.member_email == "" ? null : [var.member_email]
  policies = [kloudfuse_policy.read.name]
}

resource "kloudfuse_user" "member" {
  count    = var.member_email == "" ? 0 : 1
  email    = var.member_email
  role     = local.update ? "Editor" : "Viewer"
  policies = [kloudfuse_policy.read.name]
}

resource "kloudfuse_service_account" "ci" {
  name     = "${local.p}-sa"
  role     = local.update ? "Editor" : "Viewer"
  policies = [kloudfuse_policy.read.name]
}

# The key is shown once, stored as sensitive in state.
resource "kloudfuse_service_account_token" "ci" {
  service_account = kloudfuse_service_account.ci.name
  name            = local.update ? "${local.p}-token-2" : "${local.p}-token"
  seconds_to_live = 7 * 24 * 3600
}

resource "kloudfuse_query_priority" "team" {
  entity_type = "team"
  entity_name = kloudfuse_team.t.name
  slots = [
    { class = "interactive", stream = "*", priority = local.update ? "medium" : "high", timeout_ms = 60000 },
    { class = "interactive", stream = "logs", timeout_ms = 120000 },
  ]
}

# L11: query priority on a team Terraform doesn't manage.
resource "kloudfuse_query_priority" "ui_team" {
  count       = var.ui_team == "" ? 0 : 1
  entity_type = "team"
  entity_name = var.ui_team
  slots = [
    { class = "machine", stream = "*", priority = "low" },
  ]
}

# L10: the install-wide defaults, locked with their current values.
resource "kloudfuse_query_class_defaults" "this" {
  count = var.class_defaults == null ? 0 : 1
  slots = var.class_defaults
}
