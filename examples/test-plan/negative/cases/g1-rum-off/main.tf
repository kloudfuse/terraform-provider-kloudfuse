terraform {
  required_providers {
    kloudfuse = { source = "kloudfuse/kloudfuse" }
  }
}

provider "kloudfuse" {}

resource "kloudfuse_rum_application" "gated" {
  name = "tp-gated"
  type = "web"
}
