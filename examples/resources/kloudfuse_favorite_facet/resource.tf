resource "kloudfuse_folder" "logs" {
  title = "Logs"
}

# Pin the pod name facet to a "Kubernetes" group in the logs explorer's side bar.
resource "kloudfuse_favorite_facet" "pod" {
  display_name = "Pod"
  group        = "Kubernetes"
  facet        = "@kube.pod_name"
  datatype     = "string"
  folder       = kloudfuse_folder.logs.uid
}

# In the root folder, for one log source.
resource "kloudfuse_favorite_facet" "status" {
  display_name = "HTTP status"
  group        = "Web"
  facet        = "@http.status_code"
  datatype     = "string"
  source       = "nginx"
}
