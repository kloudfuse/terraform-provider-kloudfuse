# F3: notifications. The contact point has two integrations, so importing it
# also checks their order (D1).

resource "kloudfuse_mute_timing" "weekends" {
  name = "${local.p}-weekends"
  interval {
    weekdays = local.update ? ["saturday"] : ["saturday", "sunday"]
    location = "America/Los_Angeles"
  }
}

resource "kloudfuse_message_template" "title" {
  name     = "${local.p}-template"
  template = "{{ define \"${local.p}.title\" }}[{{ .Status | toUpper }}] {{ .CommonLabels.alertname }}${local.update ? " (updated)" : ""}{{ end }}"
}

# Owns a route (routed = true). Alerts below notify it; the addresses don't exist.
resource "kloudfuse_contact_point" "oncall" {
  name         = "${local.p}-oncall"
  mute_timings = [kloudfuse_mute_timing.weekends.name]
  integration {
    type     = "email"
    settings = jsonencode({ addresses = local.update ? "${local.p}-2@example.invalid" : "${local.p}@example.invalid" })
  }
  integration {
    type            = "webhook"
    settings        = jsonencode({ httpMethod = "POST" })
    secure_settings = { url = "https://example.invalid/${local.p}" }
  }
}
