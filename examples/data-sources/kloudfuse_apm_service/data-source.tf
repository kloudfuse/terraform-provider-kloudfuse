# One APM service: its name, plus labels to tell same-named services apart.
# Covers services that reported in the last hour.
data "kloudfuse_apm_service" "checkout" {
  name         = "checkout"
  match_labels = { namespace = "prod" }
}
