resource "kloudfuse_policy" "payments_read" {
  name    = "payments-read"
  streams = ["logs", "metrics"]
  filters = [{ key = "service", op = "=", value = "payments" }]
}

# A new hire who hasn't signed in yet: the policy is assigned now and takes
# effect at their first sign-in; name and role are applied by the first
# apply after that.
resource "kloudfuse_user" "alice" {
  email    = "alice@example.com"
  name     = "Alice Smith"
  role     = "Editor"
  policies = [kloudfuse_policy.payments_read.name]
}

# Role comes from the identity provider: leave role out, manage only policies.
resource "kloudfuse_user" "bob" {
  email    = "bob@example.com"
  policies = [kloudfuse_policy.payments_read.name]
}

# A local (htpasswd) user has no email: use their username, as shown in the
# Email column of Admin > Users.
resource "kloudfuse_user" "testuser" {
  email    = "testuser"
  policies = [kloudfuse_policy.payments_read.name]
}
