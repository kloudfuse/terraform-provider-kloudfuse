# Look up a folder by its exact title.
data "kloudfuse_folder" "sre" {
  title = "SRE"
}

# When the same title exists under several parents, narrow by parent.
data "kloudfuse_folder" "team_a_ops" {
  title      = "Ops"
  parent_uid = "team-a"
}

output "sre_folder_uid" {
  value = data.kloudfuse_folder.sre.uid
}
