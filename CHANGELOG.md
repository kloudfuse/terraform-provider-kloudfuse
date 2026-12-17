## 0.2.0 (Unreleased)

Tiered Storage needs a Kloudfuse release with its Terraform lock (user-mgmt-service migration 000024 and config-mgmt-service's lock on object store writes); on an older one the two resources report that the release can't lock them.

FEATURES:

* **New resource:** `kloudfuse_tiered_storage_policy`: a stream's Tiered Storage policy (target tier, age window, concurrent moves, pause, whether queries read the object store copy). One per stream. Ages compare by length (`168h` is `7d`). Create sends `expectNew` and update the last-read `updatedAt`, so a policy saved elsewhere is never overwritten unseen; a stream whose object store is off is checked at plan time. Destroy removes the lock and leaves the policy in place.
* **New resource:** `kloudfuse_tiered_storage_cache`: the Pinot servers' object-store read cache size. One per install. The controller's bounds are checked at plan time, and lowering the size warns. Destroy removes the lock and leaves the size in place.

BUG FIXES:

* `kloudfuse_folder`: renaming a folder no longer fails with "Provider produced inconsistent result after apply" on `url`. The url ends in a slug of the title, so a rename now plans it as known after apply.

## 0.1.0 (December 10, 2026)

First release. Requires a Kloudfuse release that includes the "Managed by Terraform" support in user-mgmt-service and the owning services; every run checks this and stops on an install without it.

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
* **New resource:** `kloudfuse_contact_point`: one or more integrations sharing a name, with the root notification route the Kloudfuse UI gives a contact point. Integration blocks are matched by `uid`, or by type when that's unambiguous, never by position; when it's ambiguous the plan asks for `uid`, so a secret never moves to another integration. **New data source:** `kloudfuse_contact_point`, to reference a contact point created in the UI.
* **New resource:** `kloudfuse_mute_timing` (a suppress schedule in the UI) and `kloudfuse_message_template` (notification templates).
* **New resource:** `kloudfuse_slo`: availability, latency or custom objectives over a 7 or 30 day window (or 1 day where short windows are enabled on the install), as the SLO editor creates them.
* **New resource:** `kloudfuse_saved_query`: a saved FuseQL log query.
* **New resources** for metrics and ingest: `kloudfuse_derived_metric`, `kloudfuse_metric_shaping_rule`, `kloudfuse_rate_control_policy` (a stream's policy and class label rules, written so traffic never routes to a missing class), `kloudfuse_remap_config` and `kloudfuse_ingest_key` (changing the token rotates it in one apply, cutting off senders of the old token; to rotate without a gap, add a second key and move senders to it).
* **New resources** for logs: `kloudfuse_scheduled_search`, `kloudfuse_scheduled_view`, `kloudfuse_favorite_facet` and `kloudfuse_lookup_table` (rows uploaded from a CSV file).
* **New resources** for RUM: `kloudfuse_rum_application` and `kloudfuse_rum_custom_facet`.
* **New resource:** `kloudfuse_archives`: the install's ordered list of log archives. Creating it never changes or deletes an existing archive, and destroying it deletes only the archives in state.
* **New resource:** `kloudfuse_llm_model_price`: prices for LLM Observability cost, adding a model or overriding a built-in price. Model names containing `/` aren't supported yet.
* Team and policy names follow the Kloudfuse UI's rules.
* `kloudfuse_scheduled_search`, `kloudfuse_scheduled_view`, `kloudfuse_favorite_facet` and `kloudfuse_lookup_table`, whose lists logs-query-service filters by folder access: one missing from the list while still marked as managed is kept in state and fails the refresh with both ways out (`terraform state rm`, or detaching the marker), instead of being dropped and recreated over an object the token only can't see. Other resources drop an object Kloudfuse reports as gone.
* Releases are signed: `terraform-provider-kloudfuse_<version>_SHA256SUMS` comes with a detached GPG signature (`.sig`), key fingerprint `F1DBBB8D16E312C7BFE572E76307D7FA97371106`.
* **New resource:** `kloudfuse_log_pipelines`: every log parser pipeline, in run order, with typed rule arguments (GROK, DISSECT, LOGFMT, AUTO_EXTRACT, TRANSFORM, ADD_TAG, DROP_LOG_LINE, SET_SOURCE, SET_LOG_LEVEL, SET_TIMESTAMP) checked at plan time. Writes go in an order the live set accepts: create new pipelines (disabled), disable from the bottom up, delete, update, move into order, then enable from the top down; a failed apply enables again the pipelines it parked. Needs user-mgmt-service's `log_pipelines` marker type and config-mgmt-service's lock on pipeline writes.
* **New resource:** `kloudfuse_log_parser_settings`: the admin parser settings, as ordered rows of TRUNCATE, LIMIT_FACETS, AUTO_EXTRACT, LOG_LEVEL, TIMESTAMP and SOURCE. SET_SOURCE, SET_LOG_LEVEL and SET_TIMESTAMP rules take only a `chain`: detection and its tuning are these settings' (logs-parser-go ADR-0014). Needs a config-mgmt-service with the core-field settings (config-mgmt-service#183).
