resource "kloudfuse_folder" "logs" {
  title = "Logs"
}

# regions.csv:
#   code,region,zone_count
#   us,United States,3
#   eu,Europe,2
resource "kloudfuse_lookup_table" "regions" {
  table_name          = "regions"
  file                = "${path.module}/regions.csv"
  primary_key_columns = ["code"]
  dimensions = [
    { name = "code", type = "STRING" },
    { name = "region", type = "STRING" },
    { name = "zone_count", type = "INT" },
  ]
  folder = kloudfuse_folder.logs.uid
}
