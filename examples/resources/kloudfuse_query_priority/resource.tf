resource "kloudfuse_team" "payments" {
  name = "payments"
}

# Interactive queries from the payments team run at high priority with a
# 60s timeout; their log searches get a longer timeout.
resource "kloudfuse_query_priority" "payments" {
  entity_type = "team"
  entity_name = kloudfuse_team.payments.name
  slots = [
    { class = "interactive", stream = "*", priority = "high", timeout_ms = 60000 },
    { class = "interactive", stream = "logs", timeout_ms = 120000 },
  ]
}
