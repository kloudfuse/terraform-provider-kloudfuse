# An ingest key for the production OpenTelemetry collectors. Every data point
# sent with its token is labelled env="prod", team="observability".
resource "kloudfuse_ingest_key" "otel_prod" {
  display_name = "otel-collector-prod"
  labels = {
    env  = "prod"
    team = "observability"
  }
}

# Created disabled, with a token that expires: enable it when the senders
# are ready.
resource "kloudfuse_ingest_key" "staging" {
  display_name     = "staging"
  enabled          = false
  token_name       = "staging-2027"
  token_expires_at = "2027-06-30T00:00:00Z"
}

# Data an Okta application sends to /ingester/oauth2 gets this key's labels and
# rate limits. No token is created, so only the application can use the key.
resource "kloudfuse_ingest_key" "partner" {
  display_name = "partner"
  labels       = { org_id = "partner" }
  create_token = false
  oauth_clients = [{
    issuer    = "https://example.okta.com/oauth2/default"
    client_id = "0oa1example"
  }]
}

# The token is sensitive and lives in state: use an encrypted backend. To
# rotate it, change token_name or token_expires_at: a new token is added to the
# key, then the old one is deleted in the same apply, so senders still on the
# old token are refused until they switch. To rotate without that gap, add a
# second key with the same labels and a new display_name, move the senders to
# its token, then remove the old key.
output "otel_prod_token" {
  value     = kloudfuse_ingest_key.otel_prod.token
  sensitive = true
}
