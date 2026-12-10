resource "kloudfuse_policy" "ci_read" {
  name    = "ci-read"
  streams = ["logs", "metrics"]
}

resource "kloudfuse_service_account" "ci" {
  name     = "ci-pipeline"
  role     = "Viewer"
  policies = [kloudfuse_policy.ci_read.name]
}
