# Import a stream's retention by the stream. The import reads every class of
# the stream that isn't retired.
terraform import kloudfuse_retention_policy.logs LOGS
