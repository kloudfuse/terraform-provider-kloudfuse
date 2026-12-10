terraform {
  required_providers {
    kloudfuse = { source = "kloudfuse/kloudfuse" }
  }
}

provider "kloudfuse" {}

# Ends with a non-breaking space.
resource "kloudfuse_policy" "bad" {
  name    = "tp-policy "
  streams = ["logs"]
}
