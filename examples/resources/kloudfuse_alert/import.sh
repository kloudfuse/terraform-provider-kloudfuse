# Import a metrics alert by its rule uid. Its warning rule is found by its
# parentRuleUid annotation; the next apply moves both into the rule group
# tf_<uid>.
terraform import kloudfuse_alert.cpu 6f1c2b9e-0d7a-4c1e-9b8f-2a3d4e5f6a7b
