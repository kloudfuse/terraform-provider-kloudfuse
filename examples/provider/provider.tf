terraform {
  required_providers {
    kloudfuse = {
      source = "kloudfuse/kloudfuse"
    }
  }
}

# Configure with arguments, or leave them out and set
# KLOUDFUSE_URL and KLOUDFUSE_TOKEN in the environment.
provider "kloudfuse" {
  url   = "https://kfuse.example.com"
  token = var.kloudfuse_token
}

variable "kloudfuse_token" {
  type      = string
  sensitive = true
  default   = null # unset: the provider falls back to KLOUDFUSE_TOKEN
}
