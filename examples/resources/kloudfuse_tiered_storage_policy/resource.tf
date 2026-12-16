# Logs older than a day live only in the object store.
resource "kloudfuse_tiered_storage_policy" "logs" {
  stream      = "LOGS"
  target_mode = "OBJECTSTORE"
  min_age     = "1d"
}

# Metrics between 7 and 90 days old get a copy in the object store and keep
# the one on server disk, which their queries go on reading.
resource "kloudfuse_tiered_storage_policy" "metrics" {
  stream                 = "METRICS"
  target_mode            = "BOTH"
  min_age                = "7d"
  max_age                = "90d"
  max_tasks              = 2
  query_use_object_store = false
}
