# Declare once per install: it holds every log pipeline, in run order.
# Creating it is refused while pipelines already exist (import them instead:
# terraform import kloudfuse_log_pipelines.this default), and destroying it
# deletes every pipeline. In HCL strings, write %%{ for grok's %{ and $${ for
# a template's ${.
resource "kloudfuse_log_pipelines" "this" {
  pipelines = [
    {
      name        = "nginx"
      description = "nginx access logs"
      conditions  = [{ matcher = "#source", op = "==", value = "nginx" }]
      rules = [
        { grok = { patterns = ["%%{IP:client} %%{WORD:method} %%{NOTSPACE:path} %%{INT:status}"] } },
        {
          description = "First path segment, as @area"
          transform   = { op = "SET", target = "@area", from = "@path", regex = "^/(\\w+).*", value = "$1" }
        },
        { add_tag = { tag = "web" } },
      ]
    },
    {
      # Reads the tag the pipeline above adds, so it must stay below it.
      name       = "web-errors"
      conditions = [{ matcher = "__kf_tags", op = "in", value = "web" }]
      rules = [
        { set_log_level = { chain = [{ kind = "FACET", value = "level" }, { kind = "LITERAL", value = "ERROR" }] } },
      ]
    },
    {
      name       = "drop-health-checks"
      conditions = [{ matcher = "@path", op = "==", value = "/healthz" }]
      rules      = [{ drop_log_line = {} }]
    },
  ]
}
