resource "kloudfuse_policy" "payments_read" {
  name    = "payments-read"
  streams = ["logs", "metrics"]
  filters = [{ key = "service", op = "=", value = "payments" }]
}

# Terraform manages both members and policy assignments.
resource "kloudfuse_team" "payments" {
  name     = "payments"
  email    = "payments-oncall@example.com"
  members  = ["alice@example.com", "bob@example.com"]
  policies = [kloudfuse_policy.payments_read.name]
}

# Members come from SSO group sync: leave members out so Terraform
# only manages the team's policies.
resource "kloudfuse_team" "sre" {
  name     = "sre"
  policies = [kloudfuse_policy.payments_read.name]
}
