# Read access to the payments service's logs and metrics only.
resource "kloudfuse_policy" "payments_read" {
  name    = "payments-read"
  streams = ["logs", "metrics"]
  filters = [
    { key = "service", op = "=", value = "payments" },
    { key = "env", op = "=~", value = "prod|staging" },
  ]
}

# All data in every stream.
resource "kloudfuse_policy" "everything" {
  name    = "everything"
  type    = "all"
  streams = ["logs", "metrics", "apm", "events", "rum"]
}
