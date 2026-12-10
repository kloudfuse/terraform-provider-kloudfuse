terraform {
  required_providers {
    kloudfuse = { source = "kloudfuse/kloudfuse" }
  }
}

provider "kloudfuse" {}

resource "kloudfuse_service_account" "bad" {
  name = "tp/bad"
  role = "Viewer"
}
