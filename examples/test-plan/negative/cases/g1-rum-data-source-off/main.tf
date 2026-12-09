terraform {
  required_providers {
    kloudfuse = { source = "kloudfuse/kloudfuse" }
  }
}

provider "kloudfuse" {}

# A gated data source fails at plan time too, before looking the name up.
data "kloudfuse_rum_application" "gated" {
  name = "tp-gated"
}
