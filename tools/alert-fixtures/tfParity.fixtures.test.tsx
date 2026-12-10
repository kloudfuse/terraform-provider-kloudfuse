// @vitest-environment jsdom
//
// Generates the kloudfuse_alert parity fixtures
// (internal/alerts/testdata/firebird) from firebird's own code. run.sh copies
// this file into a firebird checkout at
// src/screens/AlertCreate/tfParity.fixtures.test.tsx, runs it with vitest,
// and removes it again; it is never committed to firebird.
//
// Each case goes through the alert editor's real submit (AlertCreateForm):
// only Form is stubbed, and it submits just the fields the real layout shows,
// as the real Form does. The payload saveAlert receives is then given the
// group and uids the provider assigns, and the warning rule is built with
// firebird's buildWarningPayload, as saveAlert builds it.
import { mkdirSync, writeFileSync } from 'node:fs'
import { act, cleanup, fireEvent, render, screen } from '@testing-library/react'
import { MemoryRouter } from 'react-router'
import { afterEach, beforeAll, describe, expect, it, vi } from 'vitest'
import * as mocks from './alertCreateTestMocks'
import { activateQueryParsers } from '@/test/activateQueryParsers'
import type { FormValues } from '@/components/Form/types'
import { layoutFieldNames } from '@/components/Form/useFormState'
import { buildChangeExpr, changeExprRejection } from '@/domains/metrics/detectionExpr'
import { eventsAdapter } from '@/components/QueryBuilder/adapters/eventsAdapter'
import { tracesAdapter } from '@/components/QueryBuilder/adapters/tracesAdapter'
import { rumAdapter } from '@/components/QueryBuilder/adapters/rumAdapter'

const OUT = process.env.TF_ALERT_FIXTURES_OUT ?? ''

const state = vi.hoisted(() => ({ overrides: {} as Record<string, unknown>, minStep: 15, native: false }))
// The APM service list the picker loads (queryServices), labels in key order as trace-query-service returns them.
const SERVICES = vi.hoisted(() => [
  { distinctLabels: { namespace: 'prod' }, hash: 'h-checkout-prod', kfType: 'service', labels: { cluster: 'east', namespace: 'prod' }, name: 'checkout' },
  { distinctLabels: { namespace: 'dev' }, hash: 'h-checkout-dev', kfType: 'service', labels: { cluster: 'east', namespace: 'dev' }, name: 'checkout' },
  { distinctLabels: {}, hash: 'h-payments', kfType: 'service', labels: {}, name: 'payments' },
  { distinctLabels: {}, hash: 'h-quoted', kfType: 'service', labels: { team: 'a"b\\c' }, name: 'quoted' },
])
vi.mock('@/domains/apm', async (importOriginal) => ({
  ...(await importOriginal<typeof import('@/domains/apm')>()),
  queryServices: async () => SERVICES,
}))
const saveAlert = vi.hoisted(() => vi.fn(async (_args: unknown) => ({ uid: '' })))
vi.mock('@/domains/alerts', async (importOriginal) => ({
  ...(await importOriginal<typeof import('@/domains/alerts')>()),
  fetchDatasourceStepSecs: async () => state.minStep,
  // As a cluster names them; KfuseQLDatasource is a loki-type datasource.
  resolveAlertDatasource: async (type: string) => (type === 'rum'
    ? { name: 'KfuseRumAlertsDatasource', type: 'prometheus', uid: 'kfuse-rum-ds' }
    : type === 'tempo' || type === 'traces'
    ? { name: 'KfuseTraceAlertsDatasource', type: 'prometheus', uid: 'kfuse-trace-ds' }
    : type === 'event' || type === 'events'
    ? { name: 'KfuseEventsAlertsDatasource', type: 'prometheus', uid: 'kfuse-events-ds' }
    : type === 'kfuseql'
    ? { name: 'KfuseQLDatasource', type: 'loki', uid: 'kfuseql-ds' }
    : { name: 'KfuseDatasource', type: 'prometheus', uid: 'kfuse-ds' }),
  saveAlert,
}))
vi.mock('@/domains/folders/api', () => mocks.folderApi)
vi.mock('@/domains/folders/useFolderCanEdit', () => mocks.folderCanEdit)
// The cluster's platform config: apm.useNativeHistogram per case.
vi.mock('@/contexts/ConfigContext', async (importOriginal) => ({
  ...(await importOriginal<typeof import('@/contexts/ConfigContext')>()),
  usePlatformConfig: () => ({ config: { apm: { useNativeHistogram: state.native } }, loaded: true }),
}))
vi.mock('@/contexts/SettingsContext', (importOriginal) => mocks.settingsContext(importOriginal))
vi.mock('@/contexts/ToastContext', () => mocks.toastContext)
vi.mock('./AlertCreatePreview', () => mocks.alertCreatePreview)
vi.mock('@/components/TimeRangePicker/TimeRangePicker', () => mocks.timeRangePicker)
type Field = { visible?: (v: FormValues) => boolean }
vi.mock('@/components/Form/Form', () => ({
  // The real form submits only the fields its layout shows (getVisibleValues).
  Form: ({ fields, layout, onChange, onSubmit, values }: { fields: Record<string, Field>; layout: never; onChange: (v: FormValues) => void; onSubmit: (v: FormValues) => void; values: FormValues }) => {
    const visible = () => {
      const out: FormValues = {}
      for (const name of layoutFieldNames(layout)) {
        const f = fields[name]
        if (f && (f.visible ? f.visible(values) : true)) out[name] = values[name]
      }
      return out
    }
    return (
      <>
        <button onClick={() => onChange({ ...values, ...state.overrides })} type="button">Apply</button>
        <button onClick={() => onSubmit(visible())} type="button">Create</button>
      </>
    )
  },
}))

mocks.stubResizeObserver()

const { AlertCreate } = await import('./AlertCreate')
const alerts = await import('@/domains/alerts')

beforeAll(activateQueryParsers)
afterEach(cleanup)

// A case in the provider's vocabulary (what the HCL says). parity_test.go
// reads `tf` back into a spec.
type TfCase = {
  name: string
  minStepSecs?: number
  tf: {
    title: string
    folder: string
    // The stream block: metrics unless said.
    stream?: 'apm' | 'events' | 'logs' | 'metrics' | 'rum' | 'traces'
    // The rum block. series_operation is not in the provider's schema: it
    // stands for an alert started from a RUM performance chart, which import refuses.
    rum?: {
      application?: string
      event_type?: string
      filters?: Array<{ attribute?: string; operator: string; values?: string[] }>
      aggregate?: string
      measure?: string
      group_by?: string[]
      limit?: { direction: string; count: number }
      roll_up?: string
      series_operation?: string
    }
    // The traces block, as the provider's schema has it.
    traces?: {
      span_filter?: string
      filters?: Array<{ attribute?: string; operator: string; values?: string[] }>
      aggregate?: string
      measure?: string
      group_by?: string[]
      errors_only?: boolean
      limit?: { direction: string; count: number }
      roll_up?: string
    }
    // The events block: filter blocks as the provider's schema has them.
    events?: {
      filters?: Array<{ attribute?: string; operator: string; values?: string[] }>
      group_by?: string[]
      count_unique?: string
      limit?: { direction: string; count: number }
      roll_up?: string
    }
    // The apm block: the service object (as kloudfuse_apm_service returns it), KPI and filters.
    apm?: { service: { name: string; labels: Record<string, string>; hash: string }; kpi: string; filters?: Record<string, string>; native_histogram?: boolean }
    query: string
    detection?: { type: string; [k: string]: unknown }
    condition: { reducer?: string; operator?: string; threshold?: number; recovery_threshold?: number }
    window?: string
    evaluate_every?: string
    no_data_state?: string
    exec_err_state?: string
    warning?: { threshold: number; recovery_threshold?: number; contact_points?: string[] }
    contact_points?: string[]
    labels?: Record<string, string>
    summary?: string
    description?: string
    runbook_url?: string
    is_paused?: boolean
  }
}

const SEASON_ORDINAL: Record<string, string> = { hourly: '0', daily: '1', weekly: '2' }
const SEASON_SECS: Record<string, string> = { hourly: '3600', daily: '86400', weekly: '604800' }
const FORECAST_INTERVAL_DEFAULT: Record<string, number> = { hourly: 600, daily: 1200, weekly: 3600 }
const durSecs = (d: string): number => {
  const m = /^(\d+)([smh])$/.exec(d)
  if (!m) throw new Error(d)
  return Number(m[1]) * ({ s: 1, m: 60, h: 3600 } as Record<string, number>)[m[2]]
}

// The form values a user would pick for the same alert.
const formValues = (c: TfCase): Record<string, unknown> => {
  const t = c.tf
  const d = t.detection ?? { type: 'threshold' }
  const v: Record<string, unknown> = {
    alertType: d.type,
    contactPoints: t.contact_points ?? [],
    description: t.description ?? '',
    every: t.evaluate_every ?? '1m',
    execErrState: t.exec_err_state ?? 'Error',
    folderUid: t.folder,
    for: t.window ?? '5m',
    isPaused: t.is_paused ?? false,
    labels: Object.entries(t.labels ?? {}).map(([key, value]) => ({ key, value })),
    name: t.title,
    noDataState: t.no_data_state ?? 'NoData',
    operator: t.condition.operator ?? 'gt',
    query: { formulas: [], targets: [{ expr: t.query, refId: 'A' }] },
    recoveryValue: t.condition.recovery_threshold != null ? String(t.condition.recovery_threshold) : '',
    reducer: t.condition.reducer ?? 'last',
    runbookUrl: t.runbook_url ?? '',
    summary: t.summary ?? '',
    value: t.condition.threshold != null ? String(t.condition.threshold) : '',
    warningContactPoints: t.warning?.contact_points ?? [],
    warningRecoveryValue: t.warning?.recovery_threshold != null ? String(t.warning.recovery_threshold) : '',
    warningValue: t.warning ? String(t.warning.threshold) : '',
  }
  if (d.type === 'change') {
    v.changeType = d.change_type ?? 'change'
    v.changeComparisonPeriod = d.compare_to ?? '1h'
  }
  if (d.type === 'outliers') v.outlierTolerance = d.tolerance ?? '0.6'
  if (d.type === 'forecast') {
    v.forecastAlgorithm = d.algorithm
    v.forecastDuration = d.duration ?? '1d'
    const season = (d.seasonality as string) ?? 'daily'
    v.forecastSeasonality = SEASON_ORDINAL[season]
    v.forecastInterval = String(d.interval ? durSecs(d.interval as string) : FORECAST_INTERVAL_DEFAULT[season])
  }
  if (t.stream === 'logs') v.queryLangType = 'kfuseql'
  if (t.events) v.query = { formulas: [], targets: [{ expr: eventsQuery(t.events), refId: 'A' }] }
  if (t.traces) v.query = { formulas: [], targets: [{ expr: tracesQuery(t.traces), refId: 'A' }] }
  if (t.rum) v.query = { formulas: [], targets: [{ expr: rumQuery(t.rum), refId: 'A' }] }
  if (t.apm) {
    v.apmService = t.apm.service.hash
    v.apmKpi = t.apm.kpi
    v.apmFilters = Object.keys(t.apm.filters ?? {}).sort().map((key) => ({ key, value: (t.apm?.filters ?? {})[key] }))
    delete v.query
  }
  if (d.type === 'anomaly') {
    v.anomalyAlgorithm = d.algorithm
    v.anomalyBound = d.bound ?? '1'
    v.anomalyBand = d.band ?? 'both'
    v.anomalyWindow = d.window ?? '5m'
    const season = (d.seasonality as string) ?? 'hourly'
    v.anomalySeasonality = SEASON_SECS[season]
    v.anomalyProphetSeasonality = SEASON_ORDINAL[season]
  }
  return v
}

const base = { title: 'High CPU', folder: 'folder-1', contact_points: ['oncall'], labels: { team: 'sre' } }
const Q = 'avg(cpu_usage{env="prod"})'
const APM_KPIS = ['requests-per-second', 'errors-per-second', 'error-percent', 'latency-p50', 'latency-p75', 'latency-p90', 'latency-p95', 'latency-p99', 'latency-avg', 'latency-min', 'latency-max', 'apdex']
// The provider's filter operators → the query builder's chips.
const CHIP_OP: Record<string, string> = { exists: 'exists', not_exists: 'nexists', search: 'termsExist', not_search: 'ntermsExist' }
const chipsOf = (filters: Array<{ attribute?: string; operator: string; values?: string[] }>) => filters.flatMap((f) => {
  const op = CHIP_OP[f.operator] ?? f.operator
  const key = f.operator === 'search' || f.operator === 'not_search' ? '_search' : (f.attribute ?? '')
  const values = f.values?.length ? f.values : ['']
  return values.map((value) => ({ key, op, value }))
})
// The provider joins the values of one =~ filter into one chip for traces
// and RUM, whose queries AND separate regex chips: an alternation, (a)|(b),
// for traces; "a OR b" for RUM, whose query builder ORs a regex chip's
// " OR " parts.
const alternation = (values: string[]) => values.map((v) => `(${v})`).join('|')
const joinRegex = <F extends { operator: string; values?: string[] }>(filters: F[], join: (values: string[]) => string = alternation): F[] => filters.map((f) =>
  f.operator === '=~' && (f.values?.length ?? 0) > 1 ? { ...f, values: [join(f.values!)] } : f)
// The events builder's own serializer, from what its controls would hold.
const eventsQuery = (e: NonNullable<TfCase['tf']['events']>): string => eventsAdapter.buildQuery({
  filters: chipsOf(e.filters ?? []),
  functions: {
    Aggregate: 'count',
    ...(e.count_unique ? { 'Aggregate.applyOn': `@${e.count_unique}` } : {}),
    Limit: `${e.limit?.direction ?? 'top'}:${e.limit?.count ?? 5}`,
    Rollup: e.roll_up ?? 'auto',
  },
  groupBy: e.group_by ?? [],
  mode: 'builder',
  operations: [],
  text: '',
} as never)
// The traces builder's own serializer, from what its controls would hold.
const TRACE_OPERATION: Record<string, string> = { count: 'distinctcount', p50: 'median' }
const tracesQuery = (tr: NonNullable<TfCase['tf']['traces']>): string => {
  // The APM Errors chart's panel (ApmErrors.tsx buildErrorVolumeExpr), which "create alert" hands over as is.
  if (tr.errors_only) {
    return JSON.stringify({
      _errorsOnly: true,
      queries: [{
        groupBys: [],
        isActive: true,
        measure: null,
        operation: 'distinctcount',
        queryKey: 'a',
        searchBarState: {
          filters: chipsOf(joinRegex(tr.filters ?? [])).map((f) => ({
            isExclude: f.op === '!=' || f.op === '!~',
            name: f.key,
            operator: f.op === '=~' || f.op === '!~' ? 'regex' : undefined,
            value: f.value,
          })),
          traceIdSearch: '',
        },
        visualizeAs: 'timeseries',
      }],
      spanFilter: 'all_spans',
    })
  }
  return tracesAdapter.buildQuery({
    filters: chipsOf(joinRegex(tr.filters ?? [])),
    functions: {
      Aggregate: TRACE_OPERATION[tr.aggregate ?? 'count'] ?? tr.aggregate,
      ...(tr.measure ? { 'Aggregate.applyOn': `@${tr.measure}` } : {}),
      ...(tr.limit ? { Limit: `${tr.limit.direction}:${tr.limit.count}` } : {}),
      Rollup: tr.roll_up ?? 'auto',
      'Span Filter': tr.span_filter ?? 'all_spans',
    },
    groupBy: tr.group_by ?? [],
    mode: 'builder',
    operations: [],
    text: '',
  } as never)
}
// The RUM builder's own serializer, from what its toolbar and controls would hold.
const RUM_OPERATION: Record<string, string> = { p50: 'percentile50', p75: 'percentile75', p90: 'percentile90', p95: 'percentile95', p99: 'percentile99' }
const rumQuery = (r: NonNullable<TfCase['tf']['rum']>): string => rumAdapter.buildQuery({
  context: { applicationFilter: r.application ?? '', eventType: r.event_type ?? 'VIEW', ...(r.series_operation ? { seriesOperation: r.series_operation } : {}) },
  filters: chipsOf(joinRegex(r.filters ?? [], (values) => values.join(' OR '))),
  functions: {
    Aggregate: RUM_OPERATION[r.aggregate ?? 'count'] ?? r.aggregate,
    ...(r.measure ? { 'Aggregate.applyOn': r.measure } : {}),
    ...(r.limit ? { Limit: `${r.limit.direction}:${r.limit.count}` } : {}),
    Rollup: r.roll_up ?? 'auto',
  },
  groupBy: r.group_by ?? [],
  mode: 'builder',
  operations: [],
  text: '',
} as never)
const PROD = { name: 'checkout', labels: { cluster: 'east', namespace: 'prod' }, hash: 'h-checkout-prod' }
const DEV = { name: 'checkout', labels: { cluster: 'east', namespace: 'dev' }, hash: 'h-checkout-dev' }
const LQ = 'level="error" | timeslice 1m | count by (_timeslice)'
const CASES: TfCase[] = [
  { name: 'threshold_basic', tf: { ...base, query: Q, condition: { threshold: 90 } } },
  {
    name: 'threshold_recovery_annotations',
    tf: {
      ...base, query: Q, condition: { reducer: 'max', operator: 'gt', threshold: 90.5, recovery_threshold: 80 },
      window: '10m', evaluate_every: '5m', no_data_state: 'Alerting', exec_err_state: 'OK',
      contact_points: ['oncall', 'slack-sre'], labels: { team: 'sre', severity: 'critical' },
      summary: 'CPU high on {{ $labels.host }}', description: 'More than 90% for a while', runbook_url: 'https://runbooks.example.com/cpu',
      is_paused: true,
    },
  },
  { name: 'threshold_no_contacts_no_labels', tf: { title: 'Bare', folder: 'folder-1', query: 'up', condition: { operator: 'lt', threshold: 1 } } },
  { name: 'threshold_evaluate_as_zero', tf: { ...base, query: 'sum(rate(errors_total[5m]))', condition: { operator: 'lt', threshold: 5, recovery_threshold: 10 }, no_data_state: 'EvaluateAsZero' } },
  { name: 'threshold_lte_recovery', tf: { ...base, query: Q, condition: { operator: 'lte', threshold: 3, recovery_threshold: 4 } } },
  { name: 'threshold_gte_mean_1h', tf: { ...base, query: Q, condition: { reducer: 'mean', operator: 'gte', threshold: 0.25 }, window: '1h', evaluate_every: '30m' } },
  { name: 'threshold_median_15m_keeplast', tf: { ...base, query: Q, condition: { reducer: 'median', threshold: 7 }, window: '15m', evaluate_every: '15m', no_data_state: 'KeepLast', exec_err_state: 'KeepLast' } },
  { name: 'threshold_min_count_sum', tf: { ...base, query: Q, condition: { reducer: 'count', threshold: 3 }, window: '30m', evaluate_every: '10m' } },
  { name: 'threshold_window_1m', tf: { ...base, query: Q, condition: { reducer: 'min', threshold: -5 }, window: '1m', evaluate_every: '1h' } },
  { name: 'threshold_minstep_60', minStepSecs: 60, tf: { ...base, query: Q, condition: { reducer: 'sum', threshold: 100 } } },
  { name: 'threshold_macro', tf: { ...base, query: 'sum(rate(http_requests_total{code=~"5.."}[$__rate_interval])) by (service)', condition: { threshold: 1 } } },
  { name: 'threshold_binary', tf: { ...base, query: 'sum(rate(a[5m])) / sum(rate(b[5m])) * 100', condition: { threshold: 50 } } },
  { name: 'threshold_warning', tf: { ...base, query: Q, condition: { threshold: 90, recovery_threshold: 80 }, warning: { threshold: 75, recovery_threshold: 70, contact_points: ['warn-cp'] } } },
  { name: 'threshold_warning_plain', tf: { ...base, query: Q, condition: { operator: 'lt', threshold: 10 }, warning: { threshold: 20 } } },
  { name: 'threshold_warning_recovery_only_on_main', tf: { ...base, query: Q, condition: { threshold: 90, recovery_threshold: 85 }, warning: { threshold: 80, contact_points: ['oncall', 'warn-cp'] } } },
  { name: 'threshold_warning_true_label', tf: { ...base, labels: { team: 'sre', paging: 'true' }, query: Q, condition: { threshold: 90 }, warning: { threshold: 75, contact_points: ['warn-cp'] } } },
  { name: 'threshold_warning_eval_zero_paused', tf: { ...base, query: Q, condition: { threshold: 90 }, no_data_state: 'EvaluateAsZero', is_paused: true, warning: { threshold: 75.5, recovery_threshold: 60 } } },
  { name: 'change_abs', tf: { ...base, query: 'avg(m)', detection: { type: 'change' }, condition: { threshold: 10 } } },
  { name: 'change_percent_binary', tf: { ...base, query: 'sum(rate(a[5m])) / sum(rate(b[5m]))', detection: { type: 'change', change_type: 'change_percent', compare_to: '1d' }, condition: { reducer: 'mean', operator: 'lt', threshold: -0.2 } } },
  { name: 'change_existing_offset', tf: { ...base, query: 'rate(m[5m] offset 1d)', detection: { type: 'change', compare_to: '1h' }, condition: { threshold: 1 } } },
  { name: 'change_macro', tf: { ...base, query: 'avg(rate(edge_latency_count[$__rate_interval]))', detection: { type: 'change', change_type: 'change_percent', compare_to: '30m' }, condition: { threshold: 0.5 }, window: '15m' } },
  { name: 'change_subquery', tf: { ...base, query: 'max_over_time(rate(m[5m])[1h:1m])', detection: { type: 'change', compare_to: '7d' }, condition: { operator: 'gte', threshold: 2 } } },
  { name: 'outliers_default', tf: { ...base, query: 'avg by (pod) (rate(cpu[5m]))', detection: { type: 'outliers' }, condition: { reducer: 'max' } } },
  { name: 'outliers_eval_zero', tf: { ...base, query: 'avg by (pod) (rate(cpu[5m]))', detection: { type: 'outliers', tolerance: '1.5' }, condition: { operator: 'gte' }, no_data_state: 'EvaluateAsZero', window: '10m' } },
  { name: 'forecast_linear', tf: { ...base, query: 'disk_used_bytes', detection: { type: 'forecast', algorithm: 'linear', duration: '4h' }, condition: { threshold: 100 } } },
  { name: 'forecast_linear_binary_3d', tf: { ...base, query: 'disk_used / disk_total', detection: { type: 'forecast', algorithm: 'linear', duration: '3d' }, condition: { threshold: 0.9 }, window: '1h' } },
  { name: 'forecast_linear_7d', tf: { ...base, query: 'queue_depth', detection: { type: 'forecast', algorithm: 'linear', duration: '7d' }, condition: { operator: 'lt', threshold: 5 } } },
  { name: 'forecast_seasonal_daily', tf: { ...base, query: 'sum(rate(requests_total[5m]))', detection: { type: 'forecast', algorithm: 'seasonal', duration: '2d', seasonality: 'daily' }, condition: { threshold: 1000 } } },
  { name: 'forecast_seasonal_weekly_lt', tf: { ...base, query: 'sum(rate(requests_total[5m]))', detection: { type: 'forecast', algorithm: 'seasonal', duration: '1w', seasonality: 'weekly' }, condition: { operator: 'lt', threshold: 10 } } },
  { name: 'forecast_seasonal_hourly_interval', tf: { ...base, query: 'sum(rate(requests_total[5m]))', detection: { type: 'forecast', algorithm: 'seasonal', duration: '12h', seasonality: 'hourly', interval: '5m' }, condition: { operator: 'gte', threshold: 10 } } },
  { name: 'forecast_seasonal_minstep', minStepSecs: 2000, tf: { ...base, query: 'sum(rate(requests_total[5m]))', detection: { type: 'forecast', algorithm: 'seasonal', duration: '3w', seasonality: 'daily', interval: '30m' }, condition: { threshold: 10 } } },
  { name: 'anomaly_basic', tf: { ...base, query: 'sum(rate(requests_total[5m]))', detection: { type: 'anomaly', algorithm: 'basic', bound: '2', band: 'upper', window: '1h' }, condition: { threshold: 20 } } },
  { name: 'anomaly_agile', tf: { ...base, query: 'sum(rate(requests_total[5m]))', detection: { type: 'anomaly', algorithm: 'agile', bound: '3', band: 'lower' }, condition: { threshold: 5.5 }, window: '30m' } },
  { name: 'anomaly_robust_daily', tf: { ...base, query: 'sum(rate(requests_total[5m]))', detection: { type: 'anomaly', algorithm: 'robust', seasonality: 'daily', window: '30m' }, condition: { threshold: 10 } } },
  { name: 'anomaly_robust_minstep', minStepSecs: 120, tf: { ...base, query: 'sum(rate(requests_total[5m]))', detection: { type: 'anomaly', algorithm: 'robust', band: 'upper' }, condition: { threshold: 10 } } },
  { name: 'anomaly_agile_robust_weekly', tf: { ...base, query: 'sum(rate(requests_total[$__rate_interval]))', detection: { type: 'anomaly', algorithm: 'agile-robust', seasonality: 'weekly', bound: '2' }, condition: { threshold: 15 }, window: '1h', evaluate_every: '5m' } },
  // Logs (FuseQL) cases.
  // APM cases: every KPI, both histogram families, filters, service identities, anomaly models, warning tier.
  ...APM_KPIS.map((kpi, i): TfCase => ({
    name: `apm_${kpi.replace(/-/g, '_')}`,
    tf: { ...base, stream: 'apm', query: '', apm: { service: PROD, kpi }, condition: { reducer: i % 2 ? 'min' : 'max', operator: i % 3 ? 'gt' : 'lt', threshold: kpi === 'apdex' ? 0.7 : 5 + i }, evaluate_every: ['1m', '5m', '10m'][i % 3] },
  })),
  { name: 'apm_latency_p99_native', tf: { ...base, stream: 'apm', query: '', apm: { service: PROD, kpi: 'latency-p99', native_histogram: true }, condition: { reducer: 'min', threshold: 500 } } },
  { name: 'apm_apdex_native', tf: { ...base, stream: 'apm', query: '', apm: { service: PROD, kpi: 'apdex', native_histogram: true }, condition: { reducer: 'max', operator: 'lt', threshold: 0.8, recovery_threshold: 0.9 } } },
  { name: 'apm_filters', tf: { ...base, stream: 'apm', query: '', apm: { service: PROD, kpi: 'requests-per-second', filters: { span_name: 'GET /api/orders', http_status: '', span_type: 'http' } }, condition: { reducer: 'min', threshold: 100 } } },
  { name: 'apm_errors_filters', tf: { ...base, stream: 'apm', query: '', apm: { service: DEV, kpi: 'error-percent', filters: { span_name: 'a\\b "q"' } }, condition: { reducer: 'min', threshold: 5 } } },
  { name: 'apm_service_no_labels', tf: { ...base, stream: 'apm', query: '', apm: { service: { name: 'payments', labels: {}, hash: 'h-payments' }, kpi: 'latency-avg' }, condition: { reducer: 'min', threshold: 300 } } },
  { name: 'apm_service_label_quote', tf: { ...base, stream: 'apm', query: '', apm: { service: { name: 'quoted', labels: { team: 'a"b\\c' }, hash: 'h-quoted' }, kpi: 'requests-per-second' }, condition: { reducer: 'max', operator: 'lt', threshold: 1 } } },
  { name: 'apm_warning', tf: { ...base, stream: 'apm', query: '', apm: { service: PROD, kpi: 'latency-p95' }, condition: { reducer: 'min', threshold: 800, recovery_threshold: 700 }, warning: { threshold: 600, recovery_threshold: 500, contact_points: ['warn-cp'] }, window: '15m' } },
  { name: 'apm_apdex_warning_lt', tf: { ...base, stream: 'apm', query: '', apm: { service: PROD, kpi: 'apdex' }, condition: { reducer: 'max', operator: 'lt', threshold: 0.5 }, warning: { threshold: 0.7 } } },
  { name: 'apm_anomaly_basic', tf: { ...base, stream: 'apm', query: '', apm: { service: PROD, kpi: 'requests-per-second' }, detection: { type: 'anomaly', algorithm: 'basic', bound: '2', band: 'upper', window: '1h' }, condition: { threshold: 20 } } },
  { name: 'apm_anomaly_agile', tf: { ...base, stream: 'apm', query: '', apm: { service: DEV, kpi: 'error-percent' }, detection: { type: 'anomaly', algorithm: 'agile', bound: '3' }, condition: { threshold: 10 }, evaluate_every: '5m' } },
  { name: 'apm_anomaly_robust', tf: { ...base, stream: 'apm', query: '', apm: { service: PROD, kpi: 'latency-p99', native_histogram: true }, detection: { type: 'anomaly', algorithm: 'robust', seasonality: 'daily', window: '30m' }, condition: { threshold: 10 } } },
  { name: 'apm_anomaly_agile_robust', tf: { ...base, stream: 'apm', query: '', apm: { service: PROD, kpi: 'latency-avg' }, detection: { type: 'anomaly', algorithm: 'agile-robust', seasonality: 'weekly' }, condition: { threshold: 15 }, window: '1h' } },
  // Events cases: every filter operator, merging, facets vs labels, escaping, count-unique, group-bys, limits, roll-up.
  { name: 'events_count', tf: { ...base, stream: 'events', query: '', events: {}, condition: { threshold: 10 } } },
  { name: 'events_filters_all_ops', tf: { ...base, stream: 'events', query: '', events: { filters: [
    { attribute: 'source', operator: '=', values: ['kubernetes'] },
    { attribute: 'reason', operator: '!=', values: ['Pulled', 'Created'] },
    { attribute: 'host', operator: '=~', values: ['web-.*'] },
    { attribute: 'namespace', operator: '!~', values: ['kube-.*'] },
    { attribute: 'title', operator: '*~', values: ['Back-off'] },
    { attribute: 'text', operator: '**', values: ['OOMKilled'] },
    { attribute: 'kind', operator: '~*', values: ['Set'] },
    { attribute: 'priority', operator: 'exists' },
    { attribute: 'aggregation_key', operator: 'not_exists' },
    { operator: 'search', values: ['timeout'] },
    { operator: 'not_search', values: ['healthcheck', 'probe'] },
  ] }, condition: { threshold: 1 } } },
  { name: 'events_filters_merge_order', tf: { ...base, stream: 'events', query: '', events: { filters: [
    { attribute: 'severity', operator: '=', values: ['error'] },
    { attribute: 'source', operator: '=', values: ['kubernetes'] },
    { attribute: 'severity', operator: '=', values: ['warning', '500', '42'] },
  ] }, condition: { operator: 'gte', threshold: 3 } } },
  { name: 'events_escaping', tf: { ...base, stream: 'events', query: '', events: { filters: [
    { attribute: 'message', operator: '=', values: ['<b>&amp; html</b>', 'a "quoted" \\ value\nnext\ttab'] },
    { operator: 'search', values: ['say "hi"'] },
  ], group_by: ['team "x"'] }, condition: { threshold: 1 } } },
  { name: 'events_group_count_unique', tf: { ...base, stream: 'events', query: '', events: { filters: [{ attribute: 'event_type', operator: '=', values: ['change'] }], group_by: ['source', 'involvedObject'], count_unique: 'host', limit: { direction: 'bottom', count: 25 }, roll_up: '5m' }, condition: { reducer: 'max', operator: 'lt', threshold: 2, recovery_threshold: 3 }, window: '1h', evaluate_every: '5m' } },
  { name: 'events_count_unique_label', tf: { ...base, stream: 'events', query: '', events: { count_unique: 'pod', group_by: ['severity'], limit: { direction: 'top', count: 50 } }, condition: { reducer: 'sum', threshold: 100 }, window: '15m' } },
  { name: 'events_warning', tf: { ...base, stream: 'events', query: '', events: { filters: [{ attribute: 'severity', operator: '=', values: ['error'] }], group_by: ['host'] }, condition: { threshold: 20, recovery_threshold: 10 }, warning: { threshold: 10, contact_points: ['warn-cp'] }, summary: 'Errors on {{ $labels.host }}', no_data_state: 'OK' } },
  { name: 'events_minstep', minStepSecs: 60, tf: { ...base, stream: 'events', query: '', events: { roll_up: '30s' }, condition: { operator: 'lt', threshold: 1 }, window: '1m', is_paused: true } },
  // Traces cases: every aggregate, span filter, operator (incl. duration bounds, $. paths, trace_id), merging, errors-only, limits, roll-ups.
  ...['count', 'avg', 'sum', 'min', 'max', 'p50', 'p75', 'p90', 'p95', 'p99'].map((aggregate, i): TfCase => ({
    name: `traces_${aggregate}`,
    tf: { ...base, stream: 'traces', query: '', traces: { aggregate, ...(aggregate === 'count' ? {} : { measure: 'duration_ns' }), filters: [{ attribute: 'service_name', operator: '=', values: ['checkout'] }] }, condition: { threshold: 100 + i }, window: ['5m', '30m', '1h'][i % 3] },
  })),
  { name: 'traces_count_distinct', tf: { ...base, stream: 'traces', query: '', traces: { aggregate: 'count', measure: 'trace_id', group_by: ['service_name'] }, condition: { threshold: 10 } } },
  { name: 'traces_span_root', tf: { ...base, stream: 'traces', query: '', traces: { span_filter: 'root_span' }, condition: { threshold: 1 } } },
  { name: 'traces_span_entry', tf: { ...base, stream: 'traces', query: '', traces: { span_filter: 'service_entry_span', group_by: ['service_name', 'span_name'], limit: { direction: 'top', count: 10 } }, condition: { operator: 'lt', threshold: 5 } } },
  { name: 'traces_filters_all_ops', tf: { ...base, stream: 'traces', query: '', traces: { filters: [
    { attribute: 'service_name', operator: '=', values: ['checkout', 'payments'] },
    { attribute: 'span_name', operator: '!=', values: ['GET /health'] },
    { attribute: 'http.route', operator: '=~', values: ['/api/.*'] },
    { attribute: 'k8s.namespace', operator: '!~', values: ['kube-.*', 'test-.*'] },
    { attribute: 'error', operator: 'exists' },
    { attribute: 'db.statement', operator: 'not_exists' },
    { attribute: 'duration_ns', operator: '>=', values: ['500ms'] },
    { attribute: 'duration_ms', operator: '<=', values: ['2500'] },
    { attribute: '$.http.status_code', operator: '=', values: ['500'] },
    { attribute: 'trace_id', operator: '=', values: ['4bf92f3577b34da6a3ce929d0e0e4736'] },
    { attribute: 'parentSpanId', operator: '=', values: [''] },
  ] }, condition: { threshold: 1 } } },
  { name: 'traces_filters_merge_regex', tf: { ...base, stream: 'traces', query: '', traces: { filters: [
    { attribute: 'service_name', operator: '=', values: ['b'] },
    { attribute: 'service_name', operator: '!=', values: ['a'] },
    { attribute: 'span_name', operator: '=~', values: ['GET .*', 'POST .*'] },
    { attribute: 'service_name', operator: '=', values: ['10', '2'] },
    { attribute: 'env', operator: '!=', values: ['dev'] },
    { attribute: 'env', operator: '!=', values: ['test'] },
  ] }, condition: { threshold: 1 } } },
  // Two =~ filters stay two chips, which trace-query-service ANDs.
  { name: 'traces_filters_two_regex', tf: { ...base, stream: 'traces', query: '', traces: { filters: [
    { attribute: 'span_name', operator: '=~', values: ['GET .*'] },
    { attribute: 'service_name', operator: '=~', values: ['check.*'] },
  ] }, condition: { threshold: 1 } } },
  { name: 'traces_include_minus_exclude', tf: { ...base, stream: 'traces', query: '', traces: { filters: [
    { attribute: 'env', operator: '=', values: ['prod', 'staging'] },
    { attribute: 'env', operator: '!=', values: ['staging'] },
  ] }, condition: { threshold: 1 } } },
  { name: 'traces_escaping', tf: { ...base, stream: 'traces', query: '', traces: { filters: [{ attribute: 'span_name', operator: '=', values: ['say "hi" \\ <b>&\u001b[0m\ttab'] }] }, condition: { threshold: 1 } } },
  { name: 'traces_limit_rollup', tf: { ...base, stream: 'traces', query: '', traces: { aggregate: 'p95', measure: 'duration_ns', group_by: ['span_name'], limit: { direction: 'bottom', count: 50 }, roll_up: '5m' }, condition: { reducer: 'max', threshold: 2e9, recovery_threshold: 1e9 }, window: '1h', evaluate_every: '5m' } },
  { name: 'traces_rollup_30s', tf: { ...base, stream: 'traces', query: '', traces: { roll_up: '30s', limit: { direction: 'top', count: 5 } }, condition: { threshold: 1 }, window: '15m' } },
  { name: 'traces_errors_only', tf: { ...base, stream: 'traces', query: '', traces: { errors_only: true, filters: [{ attribute: 'service_name', operator: '=', values: ['checkout'] }, { attribute: 'error.type', operator: '!~', values: ['Timeout.*'] }] }, condition: { threshold: 5 } } },
  { name: 'traces_warning', tf: { ...base, stream: 'traces', query: '', traces: { filters: [{ attribute: 'service_name', operator: '=', values: ['checkout'] }], group_by: ['span_name'] }, condition: { threshold: 20, recovery_threshold: 10 }, warning: { threshold: 10, contact_points: ['warn-cp'] }, summary: 'Spans on {{ $labels.span_name }}' } },
  // RUM cases: every event type, aggregate, operator, group-by with limit, roll-up, escaping, warning tier.
  ...['SESSION', 'VIEW', 'ACTION', 'ERROR', 'RESOURCE', 'LONGTASK', 'VITAL'].map((eventType, i): TfCase => ({
    name: `rum_event_${eventType.toLowerCase()}`,
    tf: { ...base, stream: 'rum', query: '', rum: { application: 'app-web-1', event_type: eventType }, condition: { threshold: 10 + i }, window: ['5m', '15m', '1h'][i % 3] },
  })),
  ...['count', 'distinctcount', 'avg', 'sum', 'min', 'max', 'p50', 'p75', 'p90', 'p95', 'p99'].map((aggregate, i): TfCase => ({
    name: `rum_${aggregate}`,
    tf: { ...base, stream: 'rum', query: '', rum: { application: 'app-web-1', aggregate, ...(aggregate === 'count' ? {} : { measure: aggregate === 'distinctcount' ? 'session.id' : 'view.loading_time' }) }, condition: { threshold: 1000 + i } },
  })),
  { name: 'rum_distinctcount_no_measure', tf: { ...base, stream: 'rum', query: '', rum: { aggregate: 'distinctcount' }, condition: { threshold: 1 } } },
  { name: 'rum_filters_all_ops', tf: { ...base, stream: 'rum', query: '', rum: { application: 'app-web-1', event_type: 'VIEW', filters: [
    { attribute: 'browser.name', operator: '=', values: ['Chrome', 'Firefox'] },
    { attribute: 'geo.country', operator: '!=', values: ['US', 'CA'] },
    { attribute: 'view.url_path', operator: '=~', values: ['/checkout.*'] },
    { attribute: 'view.name', operator: '=~', values: ['a OR b'] },
    { attribute: 'os.name', operator: '!~', values: ['iOS.*'] },
    { attribute: 'view.loading_time', operator: '>=', values: ['1500.50'] },
    { attribute: 'view.loading_time', operator: '<=', values: ['1e4'] },
    { attribute: 'view.error.count', operator: '>=', values: ['1'] },
  ] }, condition: { threshold: 3 } } },
  { name: 'rum_filters_regex_or', tf: { ...base, stream: 'rum', query: '', rum: { application: 'app-web-1', filters: [
    { attribute: 'view.url_path', operator: '=~', values: ['/checkout.*', '/cart.*'] },
    { attribute: 'view.name', operator: '=~', values: ['home'] },
    { attribute: 'view.name', operator: '=~', values: ['.*page'] },
  ] }, condition: { threshold: 1 } } },
  { name: 'rum_eq_neq_same_facet', tf: { ...base, stream: 'rum', query: '', rum: { filters: [
    { attribute: 'browser.name', operator: '=', values: ['Chrome'] },
    { attribute: 'browser.name', operator: '!=', values: ['Safari'] },
  ] }, condition: { threshold: 3 } } },
  { name: 'rum_escaping', tf: { ...base, stream: 'rum', query: '', rum: { filters: [
    { attribute: 'view.name', operator: '=', values: ['say "hi" \\ <b>&\n\ttab', 'b', '10', '2'] },
  ] }, condition: { threshold: 1 } } },
  { name: 'rum_group_limit', tf: { ...base, stream: 'rum', query: '', rum: { application: 'app-web-1', aggregate: 'p75', measure: 'view.largest_contentful_paint', group_by: ['view.url_path', 'browser.name'], limit: { direction: 'bottom', count: 25 }, roll_up: '5m' }, condition: { reducer: 'max', threshold: 2500, recovery_threshold: 2000 }, window: '1h', evaluate_every: '5m' } },
  { name: 'rum_group_count', tf: { ...base, stream: 'rum', query: '', rum: { event_type: 'ERROR', group_by: ['error.source'], limit: { direction: 'top', count: 5 }, roll_up: '30s' }, condition: { threshold: 50 }, window: '15m' } },
  { name: 'rum_warning', tf: { ...base, stream: 'rum', query: '', rum: { application: 'app-web-1', event_type: 'ERROR', group_by: ['service'] }, condition: { threshold: 20, recovery_threshold: 10 }, warning: { threshold: 10, contact_points: ['warn-cp'] }, summary: 'Errors on {{ $labels.service }}' } },
  { name: 'rum_minstep', minStepSecs: 60, tf: { ...base, stream: 'rum', query: '', rum: {}, condition: { operator: 'lt', threshold: 1 }, window: '1m', is_paused: true } },
  { name: 'rum_series_operation', tf: { ...base, stream: 'rum', query: '', rum: { application: 'app-web-1', event_type: 'ERROR', series_operation: 'errorSeries' }, condition: { threshold: 5 } } },
  { name: 'traces_minstep', minStepSecs: 60, tf: { ...base, stream: 'traces', query: '', traces: {}, condition: { operator: 'lt', threshold: 1 }, window: '1m', is_paused: true } },
  { name: 'logs_threshold', tf: { ...base, stream: 'logs', query: LQ, condition: { threshold: 10 } } },
  { name: 'logs_threshold_auto_1h', tf: { ...base, stream: 'logs', query: 'level="error" | timeslice auto | count by (_timeslice)', condition: { threshold: 10 }, window: '1h', evaluate_every: '5m' } },
  { name: 'logs_threshold_auto_30m', tf: { ...base, stream: 'logs', query: 'level="error" | timeslice auto | count by (_timeslice)', condition: { operator: 'lt', threshold: 1 }, window: '30m' } },
  { name: 'logs_threshold_quoted_auto', tf: { ...base, stream: 'logs', query: '"| timeslice auto" | timeslice auto | count by (_timeslice)', condition: { threshold: 3 } } },
  { name: 'logs_threshold_comment_auto', tf: { ...base, stream: 'logs', query: 'level="error" # | timeslice auto\n| timeslice 1m | count by (_timeslice)', condition: { threshold: 3 } } },
  { name: 'logs_threshold_field_auto', tf: { ...base, stream: 'logs', query: 'level="error" | timeslice(@ts) auto | count by (_timeslice)', condition: { threshold: 3 }, window: '15m' } },
  { name: 'logs_threshold_recovery_warning', tf: { ...base, stream: 'logs', query: LQ, condition: { reducer: 'max', operator: 'gt', threshold: 100, recovery_threshold: 80 }, warning: { threshold: 50, recovery_threshold: 40, contact_points: ['warn-cp'] }, summary: 'Errors in {{ $labels.service }}', no_data_state: 'OK', exec_err_state: 'Alerting' } },
  { name: 'logs_threshold_warning_lt', tf: { ...base, stream: 'logs', query: LQ, condition: { operator: 'lt', threshold: 1 }, warning: { threshold: 5 }, is_paused: true } },
  { name: 'logs_outliers', tf: { ...base, stream: 'logs', query: 'level="error" | timeslice 1m | count by (_timeslice, service)', detection: { type: 'outliers', tolerance: '1.5' }, condition: { reducer: 'max' }, evaluate_every: '5m' } },
  { name: 'logs_outliers_alias', tf: { ...base, stream: 'logs', query: 'service="api" | timeslice 1m | avg(duration) as latency by (_timeslice, host)', detection: { type: 'outliers' }, condition: { operator: 'gte' }, window: '10m' } },
  { name: 'logs_outliers_multi_aggregate', tf: { ...base, stream: 'logs', query: 'service="api" | timeslice 1m | count as c, avg(duration) by (_timeslice, host)', detection: { type: 'outliers', tolerance: '0.33' }, condition: { reducer: 'mean' } } },
  { name: 'logs_outliers_uppercase', tf: { ...base, stream: 'logs', query: 'level="error" | timeslice 1m | COUNT by (_timeslice, pod)', detection: { type: 'outliers' }, condition: {}, evaluate_every: '1h' } },
  { name: 'logs_anomaly_basic', tf: { ...base, stream: 'logs', query: LQ, detection: { type: 'anomaly', algorithm: 'basic', bound: '2', window: '1h' }, condition: { threshold: 20 } } },
  { name: 'logs_anomaly_agile_auto', tf: { ...base, stream: 'logs', query: 'level="error" | timeslice auto | count by (_timeslice)', detection: { type: 'anomaly', algorithm: 'agile', bound: '3' }, condition: { threshold: 5 }, window: '10m', evaluate_every: '10m' } },
  { name: 'logs_forecast_linear', tf: { ...base, stream: 'logs', query: 'service="api" | timeslice 5m | p99(duration) by (_timeslice)', detection: { type: 'forecast', algorithm: 'linear', duration: '4h' }, condition: { threshold: 2000 } } },
  { name: 'logs_forecast_linear_7d_lt', tf: { ...base, stream: 'logs', query: LQ, detection: { type: 'forecast', algorithm: 'linear', duration: '7d' }, condition: { operator: 'lt', threshold: 1 } } },
  { name: 'logs_forecast_seasonal_daily', tf: { ...base, stream: 'logs', query: LQ, detection: { type: 'forecast', algorithm: 'seasonal', duration: '2d', seasonality: 'daily' }, condition: { threshold: 1000 } } },
  { name: 'logs_forecast_seasonal_hourly_interval', tf: { ...base, stream: 'logs', query: LQ, detection: { type: 'forecast', algorithm: 'seasonal', duration: '12h', seasonality: 'hourly', interval: '5m' }, condition: { operator: 'lte', threshold: 3 } } },
  { name: 'logs_forecast_seasonal_minstep', minStepSecs: 2000, tf: { ...base, stream: 'logs', query: LQ, detection: { type: 'forecast', algorithm: 'seasonal', duration: '1w', seasonality: 'weekly', interval: '30m' }, condition: { threshold: 10 } } },
  { name: 'logs_threshold_minstep', minStepSecs: 60, tf: { ...base, stream: 'logs', query: LQ, condition: { threshold: 10 } } },
]

// change_exprs.json: buildChangeExpr and changeExprRejection over firebird's
// own test bases and a few more.
const CHANGE_BASES: Array<[string, 'change' | 'change_percent', string]> = [
  ['default_zero(avg(container_cpu_usage))', 'change', '1h'],
  ['avg(m)', 'change', '1h'],
  ['sum(rate(m[5m]))', 'change', '1h'],
  ['avg(rate(edge_latency_count[$__rate_interval]))', 'change', '1h'],
  ['rate(m{a="b"}[$__interval])', 'change', '1h'],
  ['rate(a[5m]) / rate(b[$__rate_interval])', 'change', '1h'],
  ['sum(a) - sum(b)', 'change', '1h'],
  ['rate(a[5m]) / b', 'change', '1h'],
  ['a + b offset 5m', 'change', '1h'],
  ['rate(m[5m] offset 1d)', 'change', '1h'],
  ['m offset 30m', 'change_percent', '30m'],
  ['m offset $o', 'change', '1h'],
  ['m offset -5m', 'change', '1h'],
  ['m offset 500ms', 'change', '1h'],
  ['m offset $__interval', 'change', '1h'],
  ['rate(m[5m])[1h:] offset $o', 'change', '1h'],
  ['sum(a) + sum(b)', 'change', '1h'],
  ['sum(a) > 5', 'change', '1h'],
  ['sum(a) or sum(b)', 'change', '1h'],
  ['sum(a) / sum(b)', 'change_percent', '1h'],
  ['max_over_time(m[1h:1m])', 'change', '1h'],
  ['max_over_time(rate(m[5m])[1h:1m])', 'change', '1h'],
  ['max_over_time(avg(m)[1h:1m])', 'change', '1h'],
  ['max_over_time(m[$__range:$__interval])', 'change', '1h'],
  ['max_over_time(rate(m[${win}])[$__range:])', 'change', '1h'],
  ['default_zero(sum(rate(m[$__rate_interval])))', 'change', '1h'],
  ['avg(m{pod=~"[a-z]+"})', 'change', '1h'],
  ['avg(\n  rate(m[5m]) # window[1h]\n)', 'change', '1h'],
  ['m', 'change', '1h'],
  ['vector(1)', 'change', '1d'],
  ['1 + 1', 'change', '1d'],
  ['m{', 'change_percent', '1d'],
  ['vector(1)[1h:]', 'change', '1d'],
  ['avg(m{pod="x"})', 'change', '1h'],
  ['default_zero(avg(m))', 'change_percent', '1h'],
  ['avg by (host)(m)', 'change', '1h'],
  ['sum without (pod, zone) (m{a="b"})', 'change', '1h'],
  ['avg(m) by (host)', 'change', '1h'],
  ['avg(rate(m[$__rate_interval]))', 'change_percent', '1d'],
  ['(m)', 'change', '1h'],
  ['-m', 'change', '1h'],
  ['m @ 1609746000', 'change', '1h'],
  ['histogram_quantile(0.99, sum by (le) (rate(h_bucket[5m])))', 'change_percent', '7d'],
  ['m offset 1h30m', 'change', '30m'],
  ['m offset 1w', 'change', '1d'],
  ['{__name__="m", job="x"}', 'change', '1h'],
  ['m{job="x"} offset 5m + n', 'change', '2h'],
  ['sum(rate(m[5m])) * $__interval_ms', 'change', '1h'],
  ['dbscan(m, 0.6, 1, 1)', 'change', '1h'],
  ['m and on(job) n', 'change', '1h'],
]

const open = async (c: TfCase) => {
  saveAlert.mockClear()
  state.minStep = c.minStepSecs ?? 15
  state.overrides = formValues(c)
  const streamType = c.tf.stream ?? 'metrics'
  state.native = c.tf.apm?.native_histogram ?? false
  const expr = c.tf.events ? eventsQuery(c.tf.events) : c.tf.traces ? tracesQuery(c.tf.traces) : c.tf.rum ? rumQuery(c.tf.rum) : c.tf.query
  const draft = { alertDraft: { alertType: 'threshold', streamType, ...(streamType === 'logs' ? { queryLangType: 'kfuseql' } : {}), targets: [{ expr, refId: 'A' }] } }
  await act(async () => {
    // An APM alert opens from the URL, as the landing page's APM card does.
    const entry = streamType === 'apm'
      ? `/alerts/create?streamType=apm&alertType=${c.tf.detection?.type ?? 'threshold'}`
      : { pathname: '/alerts/create', state: draft }
    render(<MemoryRouter initialEntries={[entry]}><AlertCreate /></MemoryRouter>)
  })
  // Twice: a seasonality change resets the forecast interval, as a user would then pick it again.
  await act(async () => fireEvent.click(screen.getByRole('button', { name: 'Apply' })))
  await act(async () => fireEvent.click(screen.getByRole('button', { name: 'Apply' })))
  await act(async () => fireEvent.click(screen.getByRole('button', { name: 'Create' })))
}

const MAIN_UID = 'main-uid'
const WARN_UID = 'main-uid-w'

describe('terraform parity fixtures', () => {
  it('has somewhere to write', () => {
    expect(OUT, 'set TF_ALERT_FIXTURES_OUT (run.sh does)').not.toBe('')
    mkdirSync(OUT, { recursive: true })
  })

  it('writes every case', async () => {
    for (const c of CASES) {
      await open(c)
      expect(saveAlert, c.name).toHaveBeenCalledTimes(1)
      const args = saveAlert.mock.calls[0][0] as {
        evalInterval: string
        payload: Record<string, unknown> & { annotations: Record<string, string>; labels: Record<string, string> }
        warning?: { contactPoints: string[]; recoveryValue?: number; value: number }
      }
      // What saveAlert does before writing, with the group and uids the provider assigns.
      const payload = { ...args.payload } as typeof args.payload
      payload.labels = alerts.withoutPolicyRoutingLabels(payload.labels)
      payload.annotations = alerts.withoutPolicyGroupAnnotation(payload.annotations)
      payload.ruleGroup = `tf_${MAIN_UID}`
      payload.uid = MAIN_UID
      const baseLabels = { ...payload.labels }
      let warning: Record<string, unknown> | null = null
      if (args.warning) {
        const w = alerts.buildWarningPayload(payload as never, MAIN_UID, args.warning.value, args.warning.contactPoints, baseLabels, args.warning.recoveryValue) as unknown as Record<string, unknown>
        w.uid = WARN_UID
        warning = w
      }
      writeFileSync(`${OUT}/${c.name}.json`, `${JSON.stringify({
        name: c.name,
        minStepSecs: c.minStepSecs ?? 15,
        tf: c.tf,
        expected: { evalInterval: args.evalInterval, main: payload, warning },
      }, null, 2)}\n`)
      cleanup()
    }
  }, 120_000)

  it('writes change-expression cases', () => {
    const out = CHANGE_BASES.map(([expr, type, period]) => ({
      expr, type, period,
      built: buildChangeExpr(expr, type, period),
      rejection: changeExprRejection(expr, period),
    }))
    writeFileSync(`${OUT}/change_exprs.json`, `${JSON.stringify(out, null, 2)}\n`)
  })
})
