terraform {
  required_providers {
    kloudfuse = { source = "kloudfuse/kloudfuse" }
  }
}

provider "kloudfuse" {}

# The second create is refused ("already exists"): names are unique.
resource "kloudfuse_folder" "neg" {
  title = "tp-neg scheduled searches"
}

resource "kloudfuse_scheduled_search" "first" {
  name              = "tp_neg_dup"
  query             = "level=\"error\" | count by (service)"
  schedule          = "0 0 */6 * * *"
  time_range_offset = "6h"
  folder            = kloudfuse_folder.neg.uid
  enabled           = false
  contact_point = {
    email = { recipients = ["tp@example.com"] }
  }
}

resource "kloudfuse_scheduled_search" "second" {
  name              = "tp_neg_dup"
  query             = "level=\"warn\" | count by (service)"
  schedule          = "0 0 */6 * * *"
  time_range_offset = "6h"
  folder            = kloudfuse_folder.neg.uid
  enabled           = false
  contact_point = {
    email = { recipients = ["tp@example.com"] }
  }
  depends_on = [kloudfuse_scheduled_search.first]
}
