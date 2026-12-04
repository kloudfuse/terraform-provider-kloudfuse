# Import a metric shaping rule by id.
terraform import kloudfuse_metric_shaping_rule.http_requests 3f2b9c1e-7a4d-4e8b-9c0f-5d6e7a8b9c0d

# Or by destination metric name.
terraform import kloudfuse_metric_shaping_rule.http_requests http_requests
