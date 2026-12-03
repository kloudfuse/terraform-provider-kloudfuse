# kloudfuse_alert parity fixtures

`internal/alerts/testdata/firebird/*.json` are the source of truth for
`kloudfuse_alert`: firebird (the Kloudfuse UI) wrote them, and
`internal/alerts/parity_test.go` checks that the provider builds the same
rules. When the Go output differs from a fixture, the Go code is wrong.

`tfParity.fixtures.test.tsx` is the generator. It is a vitest file that only
runs inside a firebird checkout: for each case it drives the alert editor's
real submit (`AlertCreateForm`, with only the form component stubbed) and
firebird's `buildWarningPayload`, and writes what firebird would send. It
also writes `change_exprs.json` from `buildChangeExpr` and
`changeExprRejection`.

Neither `go test` nor CI runs it. Regenerate the fixtures when firebird
changes how it writes alerts, or to add a case:

```sh
make alert-fixtures FIREBIRD=../firebird
# or
tools/alert-fixtures/run.sh ../firebird
```

Requirements: a firebird checkout with its dependencies installed
(`pnpm install`) and Node 22 (`/opt/homebrew/opt/node@22/bin` is put on the
`PATH` when present). `run.sh` copies the generator to
`src/screens/AlertCreate/tfParity.fixtures.test.tsx` in the checkout, runs
`npx vitest run` on it into a temporary directory, and removes it again, so
nothing is left in firebird. The fixture set is replaced only after vitest
succeeds, so a removed or renamed case leaves no stale file behind.
It records the firebird commit in
`internal/alerts/testdata/firebird/FIREBIRD_COMMIT`.

The current fixtures were generated from firebird
`8db76947f2e82e4a2383999045767f9856437ced` (branch
`terraform-managed-lock-notifications`). Each run stamps a new `created`
annotation; parity_test.go takes it from the fixture, so that churn is
harmless.

Cases cover six streams: metrics (PromQL), logs (FuseQL, with
`stream: 'logs'`), whose datasource the stub resolves as a loki-type
KfuseQLDatasource, and APM (`stream: 'apm'`), opened from the APM card's URL
with a stubbed service list (`SERVICES`) and the cluster's
`apm.useNativeHistogram` per case, and events (`stream: 'events'`), whose
builder JSON the events query builder's own serializer (`eventsAdapter.buildQuery`)
writes from the case's filter blocks, and traces (`stream: 'traces'`), whose
query the traces builder's serializer (`tracesAdapter.buildQuery`) writes, or,
for `errors_only`, the APM Errors chart's `aggregateTraceErrors` query that
its "create alert" hands over. The stub resolves traces to
KfuseTraceAlertsDatasource. RUM cases (`stream: 'rum'`) go through the RUM
builder's serializer (`rumAdapter.buildQuery`) with the toolbar's application
and event type as its context; the stub resolves them to
KfuseRumAlertsDatasource. `rum.series_operation`, not in the provider's schema,
stands for an alert started from a RUM performance chart, which import refuses.

A case is described in the provider's vocabulary (the `tf` object, which
`parity_test.go` turns into a spec) and mapped to the form values a user
would pick in `formValues`. After adding a case, run `go test ./internal/alerts/`.
