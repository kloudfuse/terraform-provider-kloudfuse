# Declare once per install: each Pinot server keeps up to 20% of its data
# volume as object store read cache.
resource "kloudfuse_tiered_storage_cache" "this" {
  percent = 20
}
