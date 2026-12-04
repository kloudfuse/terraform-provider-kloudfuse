resource "kloudfuse_folder" "logs" {
  title = "Log reports"
}

# Every morning at 08:00, e-mail yesterday's error counts per service.
resource "kloudfuse_scheduled_search" "daily_errors" {
  name              = "daily_errors"
  query             = "level=\"error\" | count by (service)"
  schedule          = "0 0 8 * * *"
  time_range_offset = "24h"
  folder            = kloudfuse_folder.logs.uid

  contact_point = {
    email = {
      recipients = ["oncall@example.com"]
    }
  }
}

# Every 6 hours, but only when there were more than 100 failed logins: write
# the offending users to a lookup table, replacing its rows. Paused.
resource "kloudfuse_scheduled_search" "failed_logins" {
  name              = "failed_logins"
  query             = "event=\"login_failed\" | count by (user)"
  schedule          = "0 0 */6 * * *"
  time_range_offset = "6h"
  folder            = ""
  enabled           = false

  threshold = {
    operator = "GT"
    value    = 100
  }

  contact_point = {
    lookup_table = {
      table_name = "suspicious_users"
      mode       = "REPLACE"
    }
  }
}
