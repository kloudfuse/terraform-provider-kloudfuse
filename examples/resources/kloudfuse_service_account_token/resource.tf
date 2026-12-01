resource "kloudfuse_service_account" "ci" {
  name = "ci-pipeline"
  role = "Viewer"
}

# Expires after 90 days. To rotate, change name (or taint the resource).
resource "kloudfuse_service_account_token" "ci" {
  service_account = kloudfuse_service_account.ci.name
  name            = "ci-2026-q4"
  seconds_to_live = 90 * 24 * 3600
}

# The key is sensitive and lives in state: use an encrypted backend.
output "ci_token" {
  value     = kloudfuse_service_account_token.ci.key
  sensitive = true
}
