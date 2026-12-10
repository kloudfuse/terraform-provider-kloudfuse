# Declare once per install. Creating it is refused while rules already exist
# (import them instead: terraform import kloudfuse_remap_config.this default),
# and destroying it clears them. Needs the remap config database
# (Helm value global.logs.remap.configDb.enabled = true); without it the
# ingester uses the chart's YAML rules and Kloudfuse reports this resource
# as unavailable.
resource "kloudfuse_remap_config" "this" {
  rules = [
    {
      # Fluent Bit: take the message from $.log, and the source from
      # $.service, else $.app.
      args = jsonencode({
        kf_msg    = ["$.log"]
        kf_source = ["$.service", "$.app"]
      })
      conditions = [{ matcher = "__kf_agent", op = "==", value = "fluent-bit" }]
    },
    {
      # Datadog: extra labels and the Kubernetes namespace.
      args = jsonencode({
        kf_additional_tags = ["$.team"]
        kf_k8s_namespace   = ["$.kube_namespace"]
      })
      conditions = [{ matcher = "__kf_agent", op = "==", value = "datadog" }]
    },
    {
      enabled    = false
      args       = jsonencode({ kf_timestamp = ["$.time"], agentTsFormats = ["2006-01-02 15:04:05"] })
      conditions = [{ matcher = "__kf_agent", op = "==", value = "fluentd" }]
    },
  ]
}
