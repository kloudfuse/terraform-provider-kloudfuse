# Terraform Provider for Kloudfuse

Manages configuration inside a running Kloudfuse install through Kloudfuse APIs. Installing and upgrading Kloudfuse itself stays with Helm.

Status: early development. What it manages so far:

- **Access:** `kloudfuse_policy`, `kloudfuse_team`, `kloudfuse_user`, `kloudfuse_service_account`, `kloudfuse_service_account_token`, `kloudfuse_query_priority`, `kloudfuse_query_class_defaults`.
- **Dashboards:** `kloudfuse_folder`, `kloudfuse_folder_permission`, `kloudfuse_dashboard`.
- **Notifications:** `kloudfuse_contact_point` (with its route in the notification policy tree), `kloudfuse_mute_timing`, `kloudfuse_message_template`.
- **Alerts:** `kloudfuse_alert`, written exactly as the Kloudfuse alert editor writes it, for the metrics, logs, APM, events, traces and RUM streams.
- **Data sources:** `kloudfuse_folder`, `kloudfuse_contact_point`, `kloudfuse_apm_service`, `kloudfuse_rum_application`, `kloudfuse_capabilities`.

Objects the provider manages carry a "Managed by Terraform" lock that blocks edits from the UI and other API clients.

## Using the provider

```hcl
terraform {
  required_providers {
    kloudfuse = {
      source = "kloudfuse/kloudfuse"
    }
  }
}

provider "kloudfuse" {
  url   = var.kloudfuse_url   # unset: falls back to KLOUDFUSE_URL
  token = var.kloudfuse_token # unset: falls back to KLOUDFUSE_TOKEN
}

variable "kloudfuse_url" {
  type        = string
  default     = null
  description = "Kloudfuse URL, e.g. https://kfuse.example.com"
}

variable "kloudfuse_token" {
  type      = string
  sensitive = true
  default   = null
}

data "kloudfuse_folder" "sre" {
  title = "SRE"
}
```

Both variables default to null, and a null argument falls back to the environment. So this example works as is with only `KLOUDFUSE_URL` and `KLOUDFUSE_TOKEN` exported, or you can set the variables (for example in a `.tfvars` file).

The provider sends the token as `Authorization: Bearer <token>` to the install's URL. Requests for dashboards, folders, notifications and alerts go to `/grafana/api/...`, which user-mgmt-service proxies.

## Moving existing objects under Terraform

`kloudfuse-tf-export`, in each release next to the provider, writes the
configuration for the objects an install already has: an `import` block for
each, the resource blocks, and `REPORT.md` with what needs a look before
applying. It reads the same `KLOUDFUSE_URL` and `KLOUDFUSE_TOKEN` as the
provider and needs Terraform 1.5 or later.

```sh
kloudfuse-tf-export --output-dir ./kloudfuse --include 'kloudfuse_dashboard.*,kloudfuse_folder.*'
cd kloudfuse && terraform plan   # only the imports
```

`kloudfuse-tf-export --help` lists the options. See the Kloudfuse documentation,
"Migrate existing objects to Terraform".

It pins `provider.tf` to its own version and runs `terraform init`, which
installs that version from the Terraform Registry; a local (`go build`) or
snapshot build pins no version. Where the Registry isn't
reachable, or to try a local build, install the provider from a filesystem
mirror (a `filesystem_mirror` block in the CLI configuration, with the provider
under `registry.terraform.io/kloudfuse/kloudfuse/<version>/<os>_<arch>/`). The
dev override below doesn't work here: `terraform init` refuses it for a
provider the Registry doesn't have.

## Requirements

- [Go](https://go.dev/doc/install) (version in `go.mod`)
- [Terraform](https://developer.hashicorp.com/terraform/downloads) 1.5 or later (tested in CI on 1.5, 1.13 and 1.14; the unit tests drive the real CLI)
- A Kloudfuse release with Terraform provider support (the `capabilities` query in config-mgmt-service and the managed-objects lock in user-mgmt-service). The provider checks both at the start of every run.

## Development

```shell
make build       # go build
make test        # unit tests: no Kloudfuse install needed, uses a fake HTTP server
make testacc     # acceptance tests against a real install (see below)
make lint        # golangci-lint
make generate    # format examples and regenerate docs/
```

### Running a local build with Terraform

Point Terraform at your local binary with a dev override in `~/.terraformrc`:

```hcl
provider_installation {
  dev_overrides {
    "kloudfuse/kloudfuse" = "/Users/<you>/go/bin"
  }
  direct {}
}
```

Then `make install` and run `terraform plan` in any directory that uses the provider (skip `terraform init`).

### Acceptance tests

Acceptance tests create and read real objects, so point them at a test install:

```shell
export KLOUDFUSE_URL=https://<test-install>
export KLOUDFUSE_TOKEN=<token>
export KLOUDFUSE_TEST_FOLDER_TITLE=<a folder with a unique title>
make testacc
```

### Layout

- `internal/client`: HTTP client (bearer auth, retries on 429/502/503/504, API error mapping) and one file of calls per API area.
- `internal/provider`: provider, resources and data sources, one file each, with tests next to them.
- `internal/export`, `cmd/kloudfuse-tf-export`: the exporter, `kloudfuse-tf-export`.
- `examples/`: used for docs; `docs/` is generated by `make generate`.

## Releases

Releases are built by GoReleaser from `v*` tags by `.github/workflows/release.yml`, which creates a draft GitHub release. The files are signed with the `release` environment's secrets `GPG_PRIVATE_KEY` and `PASSPHRASE`; without them a tag release fails, unless the repository variable `ALLOW_UNSIGNED_RELEASE` is `true`, in which case the draft is marked UNSIGNED. The signing key's fingerprint is `F1DBBB8D16E312C7BFE572E76307D7FA97371106`; verify `terraform-provider-kloudfuse_<version>_SHA256SUMS` against its `.sig` with that key ([`signing-keys/F1DBBB8D16E312C7BFE572E76307D7FA97371106.asc`](signing-keys/F1DBBB8D16E312C7BFE572E76307D7FA97371106.asc)). The release job runs in the `release` environment, which holds the signing secrets and requires a reviewer to approve each run. How the provider is distributed (public Terraform Registry or private) is still being decided. The step-by-step process, verification and key handling are in [RELEASING.md](RELEASING.md).
