## Unreleased

FEATURES:

* Provider configuration: `url`, `token`, `insecure_skip_verify` (or `KLOUDFUSE_URL`, `KLOUDFUSE_TOKEN`, `KLOUDFUSE_INSECURE_SKIP_VERIFY`).
* **New data source:** `kloudfuse_folder`.
* **New resource:** `kloudfuse_policy`.
* Writes send `X-Kloudfuse-Managed-By: terraform` so user-mgmt-service can mark objects as Terraform-managed.
