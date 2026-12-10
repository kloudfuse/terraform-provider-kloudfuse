# Import a metrics alert by its rule uid. Its warning rule is found by its
# parentRuleUid annotation. An alert made in the alert editor imports with
# in_sync = false (Terraform warns that it will be rewritten): the next apply
# rewrites both rules as the provider writes them, in the rule group
# tf_<uid>, so the first apply after an import is never a no-op.
terraform import kloudfuse_alert.cpu 6f1c2b9e-0d7a-4c1e-9b8f-2a3d4e5f6a7b
