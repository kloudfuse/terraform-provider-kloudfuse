# Declare once per install: it owns every archive. Creating it is refused
# while the install has archives that aren't configured exactly like this
# (import the resource first to adopt them), and destroying it deletes the
# archives in its state; archived objects stay in the bucket. The bucket and
# its credentials are Helm values.
#
# Order is routing priority: each log goes to the first archive whose
# filters all match.
resource "kloudfuse_archives" "this" {
  # Production errors, archived only (not indexed), kept under audit/.
  archive {
    name       = "prod-errors"
    prefix     = "audit"
    index_logs = false
    filter {
      field = "kube_namespace"
      op    = "=~"
      value = "^prod-"
    }
    filter {
      field = "level"
      op    = "in"
      value = "error,fatal"
    }
  }

  # Payments logs, as gzip.
  archive {
    name               = "payments"
    compression_format = "gzip"
    filter {
      field = "source"
      op    = "startswith"
      value = "payments"
    }
  }

  # Everything else: no filters match every log. Stopped for now.
  archive {
    name    = "catch-all"
    enabled = false
  }
}
