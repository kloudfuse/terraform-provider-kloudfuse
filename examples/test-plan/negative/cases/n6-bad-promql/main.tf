terraform {
  required_providers {
    kloudfuse = { source = "kloudfuse/kloudfuse" }
  }
}

provider "kloudfuse" {}

# Unbalanced parenthesis: refused ("unclosed left parenthesis") and no alert is
# left behind.
resource "kloudfuse_folder" "neg" {
  title = "tp-neg promql"
}

resource "kloudfuse_alert" "bad" {
  title  = "tp-neg bad promql"
  folder = kloudfuse_folder.neg.uid
  metrics { query = "sum(rate(kf_ingester_requests_total[5m])" }
  condition {
    operator  = "gt"
    threshold = 1
  }
}
