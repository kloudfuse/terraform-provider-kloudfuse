terraform {
  required_providers {
    kloudfuse = {
      source = "kloudfuse/kloudfuse"
    }
  }
}

# Set the variables, or leave them unset and export
# KLOUDFUSE_URL and KLOUDFUSE_TOKEN.
provider "kloudfuse" {
  url   = var.kloudfuse_url   # unset: falls back to KLOUDFUSE_URL
  token = var.kloudfuse_token # unset: falls back to KLOUDFUSE_TOKEN
}

variable "kloudfuse_url" {
  type        = string
  default     = null
  description = "Kloudfuse URL, e.g. https://kfuse.example.com"
}

variable "kloudfuse_token" {
  type      = string
  sensitive = true
  default   = null
}
