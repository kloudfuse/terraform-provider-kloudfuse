terraform {
  required_providers {
    kloudfuse = { source = "kloudfuse/kloudfuse" }
  }
}

provider "kloudfuse" {}

resource "kloudfuse_metric_shaping_rule" "bad" {
  destination_metric_name = "tp_bad"
  source_metric_name      = "tp_bad_total"
  source_metric_type      = "COUNTER"
  aggregations            = ["SUM"]
  label_operation         = "BY"
  labels                  = ["service"]
  interval                = "5s"
  folder                  = "tp-neg-no-such-folder"
}
