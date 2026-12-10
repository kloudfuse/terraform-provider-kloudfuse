variable "slack_webhook" {
  type      = string
  sensitive = true
}

# Alert rules notify this contact point by carrying the label oncall="true";
# its route in the notification policy tree is maintained with it.
resource "kloudfuse_contact_point" "oncall" {
  name = "oncall"

  integration {
    type     = "slack"
    settings = jsonencode({ recipient = "#oncall", title = "{{ template \"slack.title\" . }}" })
    secure_settings = {
      url = var.slack_webhook
    }
  }

  integration {
    type     = "email"
    settings = jsonencode({ addresses = "sre@example.com" })
  }

  mute_timings = [kloudfuse_mute_timing.weekends.name]
}
