terraform {
  required_providers {
    kloudfuse = { source = "kloudfuse/kloudfuse" }
  }
}

provider "kloudfuse" {}

resource "kloudfuse_team" "bad" {
  name    = "tp-neg-team"
  members = ["tp-nobody@example.invalid"]
}
