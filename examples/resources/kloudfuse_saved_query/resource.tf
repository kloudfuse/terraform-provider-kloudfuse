resource "kloudfuse_folder" "sre" {
  title = "SRE"
}

# Opens the log list on the checkout service's errors.
resource "kloudfuse_saved_query" "checkout_errors" {
  name   = "Checkout errors"
  folder = kloudfuse_folder.sre.uid
  query  = "level=\"error\" service=\"checkout\""
}

# Opens a timeseries of errors per service, top 10.
resource "kloudfuse_saved_query" "errors_by_service" {
  name            = "Errors by service"
  folder          = kloudfuse_folder.sre.uid
  query           = "level=\"error\" | timeslice 1m | count by (_timeslice, service)"
  view            = "timeseries"
  analytics_limit = 10
}
