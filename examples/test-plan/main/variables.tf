terraform {
  required_version = ">= 1.6"
  required_providers {
    kloudfuse = { source = "kloudfuse/kloudfuse" }
  }
}

# KLOUDFUSE_URL and KLOUDFUSE_TOKEN (an admin service account's token).
provider "kloudfuse" {}

variable "stage" {
  description = "create: the first apply. update: one in-place change and one replacement per resource."
  type        = string
  default     = "create"
  validation {
    condition     = contains(["create", "update"], var.stage)
    error_message = "stage must be \"create\" or \"update\"."
  }
}

variable "prefix" {
  description = "Put in front of every object's name, so the objects are easy to find and clean up."
  type        = string
  default     = "tp"
  validation {
    # It goes into names that allow only letters, digits and underscores.
    condition     = can(regex("^[a-z][a-z0-9]*$", var.prefix))
    error_message = "prefix must be lowercase letters and digits, starting with a letter."
  }
}

variable "member_email" {
  description = "A non-admin user who has signed in once (a local user's username works). Empty skips kloudfuse_user and team members."
  type        = string
  default     = ""
}

variable "ui_team" {
  description = "A team created in the UI. Terraform sets only its query priority (test L11). Empty skips it."
  type        = string
  default     = ""
}

variable "apm_service" {
  description = "An APM service with traces in the last hour. Empty skips the APM alert and the service SLOs."
  type        = string
  default     = ""
}

variable "rum" {
  description = "RUM is on: create the RUM application, custom facets and RUM alert."
  type        = bool
  default     = true
}

variable "llm_model_price" {
  description = "Agentic is on (not FIPS): create the LLM model price."
  type        = bool
  default     = true
}

# Install-wide objects. Each one replaces what's on the install when created
# and clears it on destroy, so they're off unless you turn them on.

variable "manage_archives" {
  description = "Terraform owns EVERY archive: create is refused while the install has archives not in the configuration or configured differently (import them first); destroy deletes only the archives in state."
  type        = bool
  default     = false
}

variable "manage_remap" {
  description = "Terraform owns the remap rules: create is refused while the install has rules (import them first), destroy clears them."
  type        = bool
  default     = false
}

variable "manage_log_pipelines" {
  description = "Terraform owns EVERY log parser pipeline: create is refused while the install has pipelines (import them first), destroy deletes them all."
  type        = bool
  default     = false
}

variable "manage_log_parser_settings" {
  description = "Terraform owns the admin log parser settings: create is refused while the install has settings (import them first), destroy removes them all."
  type        = bool
  default     = false
}

variable "manage_rate_control" {
  description = "Terraform owns the EVENTS stream's rate control policy (create fails if it has one)."
  type        = bool
  default     = false
}

variable "class_defaults" {
  description = "The install's current query class defaults (Admin > Query Priority), to lock them unchanged. Null skips them."
  type = list(object({
    class      = string
    stream     = string
    priority   = optional(string)
    timeout_ms = optional(number)
  }))
  default = null
}

locals {
  p      = var.prefix
  update = var.stage == "update"
}

variable "builtin_model" {
  description = "A model with a built-in price (Admin > AI Integrations > Prices), to override. Empty skips it."
  type        = string
  default     = ""
}
