terraform {
  required_providers {
    kloudfuse = { source = "kloudfuse/kloudfuse" }
  }
}

provider "kloudfuse" {}

# A global facet ("*"), so no RUM application is needed.
resource "kloudfuse_rum_custom_facet" "gated" {
  application   = "*"
  path          = "usr.tp_gated"
  friendly_name = "Gated (tp)"
}
