terraform {
  required_providers {
    kloudfuse = { source = "kloudfuse/kloudfuse" }
  }
}

provider "kloudfuse" {}

resource "kloudfuse_policy" "bad" {
  name    = "tp/bad"
  streams = ["logs"]
}
