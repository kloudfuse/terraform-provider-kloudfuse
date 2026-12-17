# Test plan configs

Terraform configs for the provider's end-to-end test plan. One pass is three
applies and a few plans, rather than one apply per test:

| Stage | Where | Command | Tests |
|---|---|---|---|
| 1. Create | `main/` | `terraform apply`, then `terraform plan` (expect no changes) | F1 to F12 create; then L1 to L12 and C1 to C3 in the UI against the same objects |
| 2. Update | `main/` | `terraform apply -var stage=update`, then `terraform plan -var stage=update` (no changes) | F1 to F12 update and replace |
| Drift | `main/` | change things in the UI, then `terraform plan -var stage=update` | D5 to D8, D10 |
| 3. Import | `import/` | `terraform plan -generate-config-out=generated.tf`, `terraform apply`, `terraform plan` (no changes) | D1 to D4 |
| 4. Negative | `negative/` | `./run.sh` | N1, N2, N4, N6 (N3 and N5 aren't automated here); G1 to G4 with `KLOUDFUSE_GATED_URL` |
| 5. Destroy | `main/`, `import/` | `terraform destroy -var stage=update` | D9 |

Every object's name starts with `tp` (`-var prefix=...` to change it), so
anything a failed run leaves behind is easy to find.

## Setup

The install needs folder mapping on: `main/` files the favorite facets and
lookup tables in folders, and without folder mapping Kloudfuse doesn't keep
their folder, so every plan after the create shows them moving back. (On an
install without it, expect that diff and nothing else.)

```sh
export KLOUDFUSE_URL=https://<your install>
export KLOUDFUSE_TOKEN=<an admin service account's token>
```

Install the provider in one of two ways.

**From the release zip** (what users do, and test P4). Download
`terraform-provider-kloudfuse_<version>_<os>_<arch>.zip` from a release (or
the GoReleaser snapshot artifact of the Release workflow) and put it, still
zipped and not renamed, in a filesystem mirror:

```sh
mkdir -p ~/kf-mirror/registry.terraform.io/kloudfuse/kloudfuse
cp terraform-provider-kloudfuse_*.zip ~/kf-mirror/registry.terraform.io/kloudfuse/kloudfuse/
cat > ~/kf-mirror.tfrc <<EOF
provider_installation {
  filesystem_mirror {
    path    = "$HOME/kf-mirror"
    include = ["kloudfuse/kloudfuse"]
  }
  direct {
    exclude = ["kloudfuse/kloudfuse"]
  }
}
EOF
export TF_CLI_CONFIG_FILE=~/kf-mirror.tfrc
```

Then `terraform init` as below. To test a new zip, replace it in the mirror and
run `terraform init -upgrade` (delete `.terraform.lock.hcl` first if the
version number didn't change: the lock file holds the old zip's checksum).

**From a local build** (for testing a branch). Build the binary into a
directory of its own, and point `dev_overrides` at it:

```sh
(cd <provider repo> && go build -o ~/kf-provider/terraform-provider-kloudfuse .)
cat > ~/kf-dev.tfrc <<EOF
provider_installation {
  dev_overrides {
    "kloudfuse/kloudfuse" = "$HOME/kf-provider"
  }
  direct {}
}
EOF
export TF_CLI_CONFIG_FILE=~/kf-dev.tfrc
```

With `dev_overrides`, skip `terraform init` (it fails, since the provider isn't
published) and run `plan` and `apply` directly; Terraform warns that the
override is in use. Run the `go build` line again after each change.
`negative/run.sh` notices the override and skips init by itself.

## 1. Create

The variables, all optional, turn on the parts that need something from the
install. On the test cluster, set them all:

```sh
cd main
cp regions-create.csv regions.csv
terraform init   # skip with dev_overrides
terraform apply \
  -var member_email=<a non-admin user who has signed in> \
  -var ui_team=<a team created in the UI> \
  -var apm_service=<a service with traces in the last hour> \
  -var builtin_model=<a model with a built-in price> \
  -var manage_archives=true -var manage_remap=true -var manage_rate_control=true \
  -var manage_log_pipelines=true -var manage_log_parser_settings=true \
  -var 'class_defaults=[{class="interactive",stream="*",priority="medium",timeout_ms=180000}, ...]'
terraform plan   # same -var flags: expect "No changes"
```

`manage_archives`, `manage_remap`, `manage_rate_control`,
`manage_log_pipelines`, `manage_log_parser_settings` and `class_defaults`
take over objects the whole install shares, and destroying them clears it.
Use them only on a test cluster. `manage_archives` and `manage_remap` refuse
to create over what's already there: start them on an install with no
archives and no remap rules, or import the existing ones first
(`terraform import 'kloudfuse_archives.this[0]' default`, and the same for
`kloudfuse_remap_config.this[0]`), after which the apply replaces them with
the configuration's. `manage_log_pipelines` and `manage_log_parser_settings`
do the same for every log parser pipeline and the admin parser settings
(`terraform import 'kloudfuse_log_pipelines.this[0]' default`, and the same
for `kloudfuse_log_parser_settings.this[0]`); their pipelines and settings
match a source that doesn't exist, so live parsing is unchanged.
`class_defaults` must be the install's current values (Admin > Query
Priority), so the apply locks them without changing them. `rum=false` and
`llm_model_price=false` skip those areas on an install without them.

Check the outputs: every value in `checks` is true (`every_type_available` only with every feature on), and `find_in_ui` says
where to look for the lock checks. Everything is in the `tp test plan` folder
and its subfolders, apart from the access objects, the RUM application,
archives, prices and the install-wide objects.

## 2. Update

```sh
cp regions-update.csv regions.csv
terraform apply -var stage=update <same -var flags>
```

The plan shows, for each resource type, one change made in place and, where
the type has one, one replacement: the team is renamed (its query priority is
replaced), the token, custom SLO, derived metric and global RUM facet are
replaced, and two archives swap places while a third gets a new prefix (only
that one is re-created). For the logs objects: one scheduled search changes
its schedule and query in place and the other is renamed (replaced); one
scheduled view gets a new query (replaced) and the other moves to the root
folder (in place); one favorite facet is renamed (replaced) and the other
moves folder (in place); the `regions` lookup table keeps its file path but
the content changed, so `file_sha256` changes and its rows are uploaded again
in place, while the `zones` table is renamed (replaced). With the log pipelines
on, the single `kloudfuse_log_pipelines` resource changes in place: the tag
writer is renamed (deleted and created again, with its reader disabled while it
is), the reader's rule changes, and a pipeline is added; the parser settings
get a second level word and a SOURCE row. Check the results in
the UI, then plan again: no changes.

## Drift

With the update stage applied, as an admin:

* D5: detach an alert in the UI, change its threshold, plan. The plan shows
  the change; apply puts it back and locks it again.
* D6: change a managed object through the API with the
  `X-Kloudfuse-Managed-By: terraform` header. Refresh warns that it changed
  outside Terraform; apply restores it.
* D7: detach and delete the saved query in the UI. The plan re-creates it.
* D8: remove the contact point's route in Grafana. `routed` reads false; apply
  restores it.
* D10: delete the team's query priority rows in the UI (after a detach), or
  delete the team created for `ui_team`. The refresh drops the query priority
  and clears its lock; the plan creates it again.

## 3. Import

Create these in the UI first (a separate session, not the `tp-` objects
above). The names must match `import/by-name.tf`:

| Object | Name |
|---|---|
| Policy | `tp-ui-policy` |
| Team, with a query priority | `tp-ui-team` |
| Service account, with a token | `tp-ui-sa`, token `tp-ui-token` |
| Contact point, with an email and a webhook integration | `tp-ui-oncall` |
| Suppress schedule | `tp-ui-weekends` |
| Message template | `tp-ui-template` |
| Scheduled search | `tp_ui_errors` |
| Scheduled view | `tp_ui_errors_by_minute` |
| Favorite facet | `Source (tp-ui)` in group `tp-ui group` |
| Lookup table | `tp_ui_regions` (upload any CSV) |
| Derived metric | `tp_ui:requests:rate5m` |
| Shaping rule | destination `tp_ui_requests` |
| RUM application, with a custom facet | `tp-ui-web`, facet path `context.tp_ui.plan` |
| LLM model price | `tp-ui-model` |
| Folder, with permissions | `tp-ui folder` |

Kloudfuse doesn't report a lookup table's rows, so the generated
`kloudfuse_lookup_table.ui` has no `file`: write one in (a CSV whose header
matches its `dimensions`). Its `file_sha256` is empty after the import, so the
first apply uploads that file in place of the table's rows.

Archives (D2, the safe-adoption path): only when `main/` doesn't manage them
(`manage_archives=false`, or after its destroy), create an archive
`tp-ui-archive` in the UI and copy `archives.tf.example` to `archives.tf`.
The import keeps every archive already on the install; see the file for
details.

For the objects imported by id, copy `by-id.tf.example` to `by-id.tf` and fill
in the ids:

* Alert (D3): create two alerts in the same folder and group; use one rule's
  uid, from its edit link.
* Dashboard: the uid in its link. Saved query: the `savedQuery` parameter of
  its Logs link. SLO and ingest key: their id, from the API or the edit link.

Then:

```sh
cd import
terraform init   # skip with dev_overrides
terraform plan -generate-config-out=generated.tf
```

Make the cleanups the docs list in `generated.tf` (references, secrets,
members), then `terraform apply` and `terraform plan`: no changes. The
contact point plans no changes whatever order the UI saved its integrations
in. The alert's first plan shows an update; the apply moves it into
`tf_<uid>` and the other alert stays in the old group, unlocked.

D4 (objects that can't be imported) needs no file: try `terraform import`
on an SLO-generated alert or a Helm-defined ingest key; each fails saying why.

## 4. Negative and gating

```sh
cd negative
./run.sh            # N1, N2, N4, N6
KLOUDFUSE_GATED_URL=https://<install with RUM, archiving, remap DB and agentic off> \
KLOUDFUSE_GATED_TOKEN=<its token> ./run.sh g
```

Each case under `cases/` must fail with the message in its `expect` file. The
apply cases (an unknown team member, bad PromQL, a duplicate scheduled search
name) then destroy what they made. The gating cases cover a RUM application,
a RUM custom facet and the RUM application data source (G1), archives (G2),
remap (G3) and LLM model prices (G4). A case whose destroy fails or leaves
something behind fails too, and the script keeps its state so you can clean
up.

## 5. Destroy

```sh
cd main && terraform destroy -var stage=update <same -var flags>
cd ../import && terraform destroy
```

With `archives.tf` in `import/`, its destroy deletes every archive on the
install; run `terraform state rm kloudfuse_archives.ui` first to keep them.

Each resource behaves as the docs' destroy table says. Afterwards no object
shows the TF badge, the folder permissions and query priority are back to
their defaults, and the archives, remap rules and rate control policy are
gone (when they were managed).
