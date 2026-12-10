terraform {
  required_providers {
    kloudfuse = { source = "kloudfuse/kloudfuse" }
  }
}

provider "kloudfuse" {}

resource "kloudfuse_archives" "gated" {
  archive {
    name   = "tp-gated"
    prefix = "tp/gated"
    filter {
      field = "source"
      op    = "=="
      value = "tp-no-such-source"
    }
  }
}
