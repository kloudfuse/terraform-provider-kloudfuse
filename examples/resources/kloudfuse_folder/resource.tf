resource "kloudfuse_folder" "platform" {
  title = "Platform"
}

# A nested folder with a fixed uid (stable links).
resource "kloudfuse_folder" "sre" {
  uid               = "sre"
  title             = "SRE"
  parent_folder_uid = kloudfuse_folder.platform.uid
}
