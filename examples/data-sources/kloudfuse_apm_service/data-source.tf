# One APM service: its name, plus labels to tell same-named services apart.
# Covers services that reported within lookback (default 1h); the lookup
# fails the plan when the service isn't found, so for a long-lived alert
# copy its name, labels and hash into the alert's apm.service instead.
data "kloudfuse_apm_service" "checkout" {
  name         = "checkout"
  match_labels = { namespace = "prod" }
  lookback     = "24h"
}
