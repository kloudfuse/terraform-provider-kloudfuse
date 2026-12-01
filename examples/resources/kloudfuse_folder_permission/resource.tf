resource "kloudfuse_folder_permission" "sre" {
  folder_uid = kloudfuse_folder.sre.uid
  permissions = [
    { team = kloudfuse_team.sre.name, permission = "Admin" },
    { user = "alice@example.com", permission = "Edit" },
    { role = "Viewer", permission = "View" },
  ]
}
