data "kloudfuse_capabilities" "this" {}

output "kloudfuse_version" {
  value = data.kloudfuse_capabilities.this.kfuse_version
}

# Types this install doesn't offer, with the reason.
output "unavailable" {
  value = {
    for r in data.kloudfuse_capabilities.this.resources : r.type => r.reason if !r.available
  }
}
