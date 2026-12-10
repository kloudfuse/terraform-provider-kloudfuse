resource "kloudfuse_message_template" "slack" {
  name     = "slack"
  template = <<-EOT
    {{ define "slack.title" }}[{{ .Status | toUpper }}] {{ .CommonLabels.alertname }}{{ end }}
  EOT
}
