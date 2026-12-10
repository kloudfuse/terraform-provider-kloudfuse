## Unreleased

FEATURES:

* Provider configuration: `url`, `token`, `insecure_skip_verify` (or `KLOUDFUSE_URL`, `KLOUDFUSE_TOKEN`, `KLOUDFUSE_INSECURE_SKIP_VERIFY`).
* **New data source:** `kloudfuse_folder`.
* **New resource:** `kloudfuse_policy`.
* **New resource:** `kloudfuse_team`, with optional `members` and `policies`. Renames move the team's policy assignments to the new name, and deletes remove them, working around user-mgmt-service leaving them under the old name.
* **New resource:** `kloudfuse_service_account`, with optional `policies`. Every by-name call is checked to resolve to exactly that account, because user-mgmt-service matches names by substring (kloudfuse/bugzilla#1831).
* **New resource:** `kloudfuse_service_account_token`. The key is kept in state (sensitive); any change creates a new token.
* **New resource:** `kloudfuse_query_priority`: priority and timeout rows on a user, team or service account.
* **New resource:** `kloudfuse_query_class_defaults`: the cluster-wide defaults.
* **"Managed by Terraform" lock:** policies, teams, service accounts, users, folders, folder permissions and dashboards are locked after every create and update, and report it in a computed `managed` attribute. An imported object, or one an admin detached in the UI, plans as `managed = false -> true`, and the apply locks it again. Destroying a `kloudfuse_user` (which keeps the user) removes the lock.
* **New resource:** `kloudfuse_user`: name, role and policies. Can be declared before the user's first sign-in (policies apply at sign-in; name and role on the next apply). Local (htpasswd) users are named by their username.
* **New guide:** "Users, teams, roles and policies".
* **New data source:** `kloudfuse_capabilities`.
* **New resource:** `kloudfuse_folder` (nested folders, move, rename).
* **New resource:** `kloudfuse_dashboard`: any Grafana dashboard JSON as is, including Kloudfuse panels; Grafana's own changes on save never show as drift.
* **New resource:** `kloudfuse_folder_permission`: grants by team name, user email or role.
* Every run checks that the install supports the provider (capabilities query and edit lock) and stops otherwise; each resource is checked for availability before it's planned (destroy always allowed).
* Writes send `X-Kloudfuse-Managed-By: terraform` so user-mgmt-service can mark objects as Terraform-managed.
* **New resource:** `kloudfuse_alert` (metrics stream): threshold, change, outliers, forecast and anomaly detection, and the warning tier, written exactly as the Kloudfuse alert editor writes them so the alerts open in the editor. Each alert lives in its own rule group, `tf_<uid>`; edits made in the editor show as drift (`in_sync`). Imports metrics alerts the editor wrote.
* `kloudfuse_alert`: the logs stream (`logs { query = "<FuseQL>" }`) with threshold, outliers, forecast and anomaly detection, written as the alert editor writes them: the detection appended as a FuseQL stage, `timeslice auto` baked to the bucket the window calls for, and the `extraData` the editors reopen. Imports FuseQL logs alerts; LogQL alerts are refused.
* `kloudfuse_alert`: the APM stream (`apm { service = ..., kpi = "...", filters = {...} }`) with threshold and anomaly detection, composed into PromQL as the alert editor composes it from its service and metric pickers, with the `extraData` the editors reopen. **New data source:** `kloudfuse_apm_service`, which finds one APM service (name, labels, hash) among those that reported in the last hour.
* `kloudfuse_alert`: the events stream (`events { filter { ... } group_by = [...] count_unique = "..." limit = {...} }`) with threshold detection, written as the events query builder writes it: the GraphQL query the alerts datasource runs, and the `extraData` the editors reopen.
* `kloudfuse_alert`: the traces stream (`traces { span_filter = "..." filter { ... } aggregate = "p99" measure = "duration_ns" group_by = [...] }`, or `errors_only = true` for the APM Errors chart's query) with threshold detection, written as the traces query builder writes it: the GraphQL query KfuseTraceAlertsDatasource runs, and the legacy filter state the editors reopen. Filters take `=`, `!=`, `=~`, `!~`, `exists`, `not_exists`, duration bounds (`>=`, `<=` on `duration_ns`/`duration_ms`) and `$.` JSON paths. Imports traces alerts the builder wrote; formulas and trace-id searches are refused.
* `kloudfuse_alert`: the RUM stream (`rum { application = "..." event_type = "VIEW" filter { ... } aggregate = "p75" measure = "view.largest_contentful_paint" group_by = [...] limit = {...} }`) with threshold detection, written as the RUM query builder writes it: the GraphQL timeSeries query KfuseRumAlertsDatasource runs, and the extraData (scope under `rumSpecificData`) the editors reopen. Filters take `=`, `!=`, `=~`, `!~`, and `>=`/`<=` on numeric measures. Imports RUM alerts the builder wrote; alerts started from a RUM performance chart (error, crash, slow-render or frozen-frame rate) are refused. **New data source:** `kloudfuse_rum_application`, which finds one RUM application (id, type) by name.
