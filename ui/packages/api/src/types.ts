/*
 * Wire types for the Brokoli OSS API, checked against the Go models on
 * origin/main (models/pipeline.go, models/run.go, api/handlers_*.go).
 *
 * The pipeline document is decoded strictly by the server
 * (DisallowUnknownFields at every nesting level), so these interfaces must
 * never gain UI-only fields, and code that edits a pipeline must start from
 * the object the server returned rather than rebuilding it from these types.
 */

export type UserRole = 'superadmin' | 'admin' | 'editor' | 'operator' | 'viewer'

export interface AuthUser {
  id: string
  username: string
  display_name?: string
  email?: string
  /** Server roles plus anything an enterprise role table adds. */
  role: UserRole | (string & {})
  org_id?: string
}

/** Raw claims returned by GET /api/auth/me. */
export interface AuthClaims {
  sub: string
  username: string
  role: string
  exp?: number
  display_name?: string
  email?: string
  org_id?: string
}

export interface AuthMethods {
  password: boolean
  oauth: string[]
  /** The version the server runs; older servers do not send it. */
  version?: string
}

export interface Workspace {
  id: string
  name: string
  slug?: string
  description?: string
}

export const KNOWN_NODE_TYPES = [
  'source_file',
  'source_api',
  'source_db',
  'transform',
  'quality_check',
  'contract_gate',
  'sql_generate',
  'code',
  'join',
  'sink_file',
  'sink_db',
  'sink_api',
  'migrate',
  'condition',
  'wait',
  'dbt',
  'notify',
  'bash',
  'union',
  'dataset_map',
  'dataset_filter',
  'task',
  'group',
  'apply_pipelines',
] as const

export type KnownNodeType = (typeof KNOWN_NODE_TYPES)[number]
/** Plugins and enterprise executors can add types the UI has never heard of. */
export type NodeType = KnownNodeType | (string & {})

export interface Position {
  x: number
  y: number
}

export interface PipelineNode {
  id: string
  type: NodeType
  name: string
  config: Record<string, unknown>
  position: Position
  capabilities?: string[]
  /** ADR-032 task interface. Opaque to the UI, but it must round-trip. */
  interface?: Record<string, unknown>
  /**
   * ADR-050 phase 2: a `group` node's inner subgraph. Present only on a
   * group node; it runs this subgraph once per mapped item (the map block
   * is in `config.map`, like any mapped node). Absent on every other type.
   */
  nodes?: PipelineNode[]
  edges?: PipelineEdge[]
  /**
   * How a mapped group's per-item outputs become its one output: 'union'
   * (one dataset), 'none' (discard) or 'list' (one row per item). Present
   * only on a group node.
   */
  collect?: 'union' | 'none' | 'list'
}

export interface PipelineEdge {
  from: string
  to: string
  condition?: boolean
  from_port?: string
  to_port?: string
}

export type DependencyState = 'succeeded' | 'completed' | 'failed'
export type DependencyMode = 'gate' | 'trigger'

export interface DependencyRule {
  pipeline_id: string
  state?: DependencyState
  within_seconds?: number
  mode?: DependencyMode
  /** For a trigger: start the pipeline while it is paused as well. */
  when_paused?: boolean
}

export interface Pipeline {
  id: string
  ir_version?: string
  name: string
  description: string
  nodes: PipelineNode[]
  edges: PipelineEdge[]
  schedule: string
  catchup?: boolean
  /** What a run does while another one has not ended; absent is 'allow'. */
  overlap?: 'allow' | 'skip' | 'wait'
  draft?: boolean
  webhook_url?: string
  params?: Record<string, string>
  parameters?: Record<string, unknown>
  tags?: string[] | null
  hooks?: Record<string, unknown>
  schedule_timezone?: string
  sla_deadline?: string
  sla_timezone?: string
  depends_on?: string[] | null
  dependency_rules?: DependencyRule[] | null
  /** On a save: absent keeps the token, "" makes one, null revokes it. */
  webhook_token?: string | null
  extensions?: Record<string, unknown>
  enabled: boolean
  pipeline_id?: string
  source?: 'ui' | 'git' | 'generated' | (string & {})
  workspace_id?: string
  org_id?: string
  created_at?: string
  updated_at?: string
}

/** One pipeline a generator made (ADR-050). */
export interface GeneratedPipeline {
  id: string
  pipeline_id: string
  name: string
  enabled: boolean
  /** What names it among the generator's pipelines, from one run to the next. */
  key: string
  run_id: string
  input_fingerprint?: string
  /** The change waiting for a person, when the generator's was not applied. */
  change_request_id?: string
  updated_at: string
  retired_at?: string
}

/** Fields accepted by POST /api/pipelines. */
export type PipelineCreate = Pick<Pipeline, 'name'> &
  Partial<
    Pick<
      Pipeline,
      | 'description'
      | 'enabled'
      | 'nodes'
      | 'edges'
      | 'draft'
      | 'schedule'
      | 'schedule_timezone'
      | 'tags'
    >
  >

/** One row of GET /api/pipelines/summary. */
export interface PipelineSummary {
  id: string
  name: string
  description: string
  schedule: string
  enabled: boolean
  draft?: boolean
  tags: string[] | null
  node_count: number
  edge_count: number
  sla_deadline?: string
  sla_timezone?: string
  depends_on: string[] | null
  webhook_token?: string
  pipeline_id?: string
  source?: string
  created_at: string
  updated_at: string
  last_run_status: string
  last_run_at?: string
  last_run_error?: string
  /** The runs that started in the last `summaryDays`, counted by the database. */
  runs_total: number
  runs_success: number
  runs_failed: number
  runs_running: number
  /** Newest first, at most 5; success is normalised to "succeeded". */
  run_history: string[] | null
}

/** How the newest run of a pipeline went. */
export type LastRunGroup = 'healthy' | 'failing' | 'active' | 'never'

export interface PipelineSummaryQuery {
  /** These pipelines, at most 100. */
  id?: string[]
  /** Counted from 1. */
  page: number
  page_size?: number
  /** In the name, the description or a tag. */
  q?: string
  tag?: string
  /** `draft` is not published and `paused` another that is not enabled, however the newest run went. */
  health?: LastRunGroup | 'paused' | 'draft'
  /** The newest run, also that of a paused pipeline. */
  last_run?: LastRunGroup
  /** `attention` has failing pipelines first, then running, then enabled ones. */
  sort?: 'name' | 'last_run' | 'updated' | 'nodes' | 'attention'
}

export interface PipelineSummaryItem extends PipelineSummary {
  /** The runs that started in the last 24 hours. */
  last_day: { total: number; success: number; failed: number; running: number }
  next_run?: string
}

export interface PipelineSummaryPage {
  items: PipelineSummaryItem[]
  /** Of the query, on all pages. */
  total: number
  page: number
  page_size: number
  pages: number
  /** All pipelines of the workspace, whatever the query. Those whose newest run was cancelled are under ''. */
  health: Record<string, number>
  /** The enabled pipelines, without drafts. */
  enabled: number
  drafts: number
  /** Every tag in the workspace. */
  tags: string[]
}

export interface SchedulerEntry {
  pipeline_id: string
  pipeline_name: string
  schedule: string
  next_run: string
  last_run?: string
}

export interface PipelineTemplate {
  id: string
  name: string
  description: string
  icon: string
  nodes: PipelineNode[]
  edges: PipelineEdge[]
  created_at?: string
  updated_at?: string
}

export interface PipelineVersion {
  version: number
  message: string
  created_at: string
}

export interface NodeIssue {
  node_id: string
  node_name: string
  errors: string[] | null
  warnings: string[] | null
}

export interface DryRunNodeResult {
  node_id: string
  name: string
  status: 'success' | 'skipped' | (string & {})
  columns: string[] | null
  rows: Record<string, unknown>[] | null
  error?: string
  /** Why a preview did not run the node (status "held" or "not_run"). */
  reason?: string
}

export interface DryRunResponse {
  results?: Record<string, DryRunNodeResult>
  /** Present (with HTTP 200) when the dry run failed part-way. */
  error?: string
}

export type SchedulePreview =
  | { valid: true; cron: string; description: string; timezone: string; next: string[] }
  | { valid: false; error: string; suggestion?: string }

export interface DeleteConflict {
  error: string
  dependents: { id: string; name: string }[]
  hint?: string
}

export type RunStatus =
  | 'pending'
  | 'running'
  | 'success'
  | 'failed'
  | 'cancelled'
  | 'blocked'
  | 'waiting'
  | 'skipped'
  | (string & {})

export interface NodeRun {
  id: string
  run_id: string
  node_id: string
  status: RunStatus
  row_count: number
  started_at: string | null
  duration_ms: number
  error?: string
  /** 0 is the first try. */
  attempt?: number
  ready_at?: string | null
  queue_ms?: number
  rows_per_sec?: number
  trace_id?: string
  span_id?: string
}

/** The closed set of things that start a run (core brokoli#617). */
export type RunTriggerKind =
  | 'user'
  | 'schedule'
  | 'webhook'
  | 'dependency'
  | 'backfill'
  | 'api_token'
  | 'retry'
  | 'agent'
  | (string & {})

/** Who or what started a run, recorded when the run is triggered. */
export interface RunAttribution {
  kind: RunTriggerKind
  user_id?: string
  user_name?: string
  /** Names an API token or work-pool credential, never the secret itself. */
  token_name?: string
  /** For an agent (ADR-046): the person it acted for, when its token says. */
  on_behalf_of?: string
}

/** What a waiting run waits for: a node, or its turn. */
export interface RunWait {
  /** Empty for a run that waits for its turn. */
  node_id: string
  /**
   * A wait node's condition, 'child_run', 'time' for a step that asked to be called again, 'any', or
   * 'turn' for a run that starts when the runs before it have ended.
   */
  condition: string
  /** The run that has to end first, for 'turn'. */
  run_id?: string
  message?: string
  /** How many items of a group wait. */
  items?: number
  next_look_at?: string
  /** Absent for a wait without an end. */
  gives_up_at?: string
}

export interface Run {
  id: string
  pipeline_id: string
  status: RunStatus
  error?: string
  params?: Record<string, string>
  parameters?: Record<string, unknown>
  started_at: string | null
  finished_at: string | null
  trace_id?: string
  /** Null in list responses; only GET /runs/{id} fills it. */
  node_runs: NodeRun[] | null
  pipeline_version?: number
  trigger?: string
  /** Who started the run (core brokoli#617); absent on older runs and deployments. */
  triggered_by?: RunAttribution
  data_interval_start?: string
  data_interval_end?: string
  resumed_from_run_id?: string
  cancel_requested?: boolean
  org_id?: string
  /** The run it stood behind when it was to start, if it was skipped or waits because of it. */
  blocked_by_run_id?: string
  /** What the run waits for, while its status is waiting; only GET /runs/{id} fills it. */
  waits?: RunWait[]
}

export interface RunTriggerResult {
  id: string
  pipeline_id: string
  status: RunStatus
}

export interface RunPage {
  items: Run[]
  has_next: boolean
  cursor?: string
  limit: number
}

export interface LogEntry {
  run_id: string
  node_id: string
  level: 'debug' | 'info' | 'warning' | 'error' | (string & {})
  message: string
  timestamp: string
  trace_id?: string
  span_id?: string
  attempt?: number
  metadata?: Record<string, string>
}

export interface RunEvent {
  id: number | string
  run_id: string
  node_id?: string
  attempt?: number
  event_type: string
  payload: Record<string, unknown> | null
  created_at: string
  schema_version?: number
}

/** One dataset as a step saw it in a run. */
export interface DatasetFact {
  /** The step it came from, when it was read. */
  node?: string
  /** Which output of a step that names its outputs. */
  port?: string
  /** Of the stored bytes. Absent when the data went from step to step in memory: nobody can say then that it is the same. */
  digest?: string
  format?: string
  row_count: number
  columns?: string[]
}

/** What one step read and made in a run. */
export interface NodeProvenance {
  run_id: string
  node_id: string
  inputs?: DatasetFact[]
  output?: DatasetFact
  outputs?: DatasetFact[]
  /** The tables and views that a dbt step built. */
  relations?: { name: string; model: string }[]
  recorded_at: string
}

export interface RunProvenance {
  run_id: string
  nodes: NodeProvenance[]
  /** False for a run from before this was recorded. */
  recorded: boolean
}

export interface PhysicalInstance {
  logical_node_id: string
  kind: string
  instance_key: string
  index: number
  status: RunStatus
  row_count: number
  started_at?: string | null
  duration_ms: number
  error?: string
  attempt: number
}

export interface PhysicalWorkUnit {
  logical_node_id: string
  node_type: string
  kind: string
  instance_key_template: string
  static_instance_count: number
  runtime_resolved: boolean
  retry_scope: string
  concurrency_group?: string
  max_concurrency?: number
  explain: string
}

export interface PhysicalPlan {
  pipeline_id: string
  ir_version?: string
  stages: { index: number; work_units: PhysicalWorkUnit[] }[]
  static_instance_count: number
  dynamic_nodes: number
}

export interface BackfillPlan {
  pipeline_id: string
  intervals: number
  first_interval_start: string
  last_interval_end: string
  concurrency: number
  note: string
}

export interface NodePreview {
  columns: string[] | null
  rows: Record<string, unknown>[] | null
  /** True when the stored sample is not the full output. */
  truncated?: boolean
  /** Full output size when known; omitted/null when only the cap was hit. */
  total_rows?: number | null
  /** The output that the rows are of, when the node names its outputs. */
  output?: string
  /** The other outputs of such a node. */
  more?: NodePreview[]
}

export interface ColumnProfile {
  name: string
  type: string
  null_count: number
  null_pct: number
  unique_count: number
  unique_pct: number
  min_val?: string
  max_val?: string
  mean_val?: number
  is_numeric: boolean
  sample_values?: string[]
}

export interface DriftAlert {
  column: string
  type: 'column_added' | 'column_removed' | 'type_changed' | 'null_spike' | (string & {})
  previous: string
  current: string
  severity: string
}

export interface NodeProfile {
  profile: {
    row_count: number
    column_count: number
    columns: ColumnProfile[] | null
    profiling_ms: number
  } | null
  schema?: { columns: { name: string; type: string; null_pct?: number }[] } | null
  drift: DriftAlert[] | null
}

export interface PipelineGrid {
  nodes: { id: string; name: string; type: string }[]
  runs: {
    id: string
    status: string
    started_at: string | null
    trigger?: string
    data_interval_start?: string
    data_interval_end?: string
    pipeline_version: number
  }[]
  cells: Record<
    string,
    Record<
      string,
      { status: string; attempt: number; duration_ms: number; row_count: number; error?: string }
    >
  >
}

export interface Connection {
  id?: string
  conn_id: string
  type: string
  description?: string
  host?: string
  /** Omitted by the server when 0 (use the type's default). */
  port?: number
  schema?: string
  login?: string
  /** Never returned by the server; write-only. */
  password?: string
  /** Never returned by the server; write-only JSON string. */
  extra?: string
  /** "encrypted://********" when stored by Brokoli; env://, vault:// or k8s:// refs come back verbatim. */
  password_ref?: string
  extra_ref?: string
  /** The native ADBC driver build this connection is pinned to. Send null to unpin; leave it out to keep the current pin. */
  driver_identity?: DriverIdentity | null
  /** SFTP: the key the server must present. Public, so it is returned. */
  host_key?: string
  /** SFTP: accept any host key. */
  insecure_skip_host_key_check?: boolean
  /** 0 means unlimited. */
  max_concurrent?: number
  created_at?: string
  updated_at?: string
}

export interface DriverIdentity {
  name: string
  version: string
  library_sha256: string
}

export interface ConnectionTypeMeta {
  type: string
  label: string
  category: 'database' | 'storage' | 'api' | 'other' | (string & {})
  icon?: string
  description?: string
  fields: string[]
  hints?: Record<string, string>
}

export interface User {
  id: string
  username: string
  display_name?: string
  email?: string
  role: string
  created_at: string
}

/** GET /api/capabilities: what this server can run. Public; only the fields the UI reads are typed. */
export interface Capabilities {
  /** Node types the server refuses (BROKOLI_DISABLED_NODE_TYPES). Always present on servers that support the setting. */
  disabled_node_types?: string[]
  /** What this server's runs can do, by name. */
  supported_execution_features?: string[]
  /** Whether this server can run native ADBC drivers. Installed builds are listed by driverApi.installed, behind sign-in. */
  native_adbc_drivers?: {
    status: 'native_worker_enabled' | 'native_worker_unavailable'
    reason: string
  }
  [key: string]: unknown
}

export interface DriverCatalogEntry {
  name: string
  display_name?: string
  description?: string
  icon?: string
  icon_url?: string
  license?: string
  homepage?: string
  docs_url?: string
  lifecycle?: 'supported' | 'experimental' | 'deprecated' | 'revoked'
  adbc_version?: string
  min_brokoli?: string
  advisories?: DriverAdvisory[]
  version: string
  os: string
  arch: string
  sha256: string
  installed: boolean
  available: boolean
  /** Connection types that can read through this driver; empty when none can yet. */
  usable_by: string[]
}

export interface DriverAdvisory {
  id: string
  severity: string
  summary: string
  fixed_in?: string
  published_at?: string
}

export interface DriverCatalog {
  configured: boolean
  /** The platform manages the drivers: these are the ones it provides, and none is installed or removed here. */
  managed?: boolean
  /** False when this server's build cannot load native drivers at all. */
  native_worker_enabled: boolean
  version: number
  platform: { os: string; arch: string }
  drivers: DriverCatalogEntry[]
}

export interface InstalledDrivers {
  native_worker_enabled: boolean
  /** The platform manages the drivers: these are the ones its workers provide. */
  managed?: boolean
  drivers: InstalledDriver[]
}

export interface InstalledDriver {
  name: string
  version: string
  os: string
  arch: string
  entrypoint: string
  library_sha256: string
  /** Connection types that can read through this driver; empty when none can yet. */
  usable_by: string[]
}

export interface SystemInfo {
  version: string
  active_runs: number
  max_concurrent_runs: number
}

export interface NotificationSettings {
  webhook_configured: boolean
  webhook_masked: string
  channel: string
  username: string
  teams_configured: boolean
  teams_webhook_masked: string
}

export type VariableType = 'string' | 'number' | 'json' | 'secret'

export interface Variable {
  key: string
  /** "********" for secrets; the server never returns a secret's value. */
  value: string
  type: VariableType | (string & {})
  description?: string
  workspace_id?: string
  created_at?: string
  updated_at?: string
}

export interface PluginNodeType {
  type: string
  kind: 'source' | 'sink' | 'transform' | 'action' | (string & {})
  display_name?: string
}

export interface Plugin {
  name: string
  version: string
  description?: string
  node_types: PluginNodeType[] | null
  packaged: boolean
  archive_sha256?: string
  /** What a rollback returns to; absent when the plugin was not upgraded. */
  previous_version?: string
  payloads?: {
    runtime: string
    os?: string
    arch?: string
    path: string
    entrypoint: string
    sha256: string
  }[]
}

export interface PluginIndex {
  version: number
  plugins:
    | { name: string; version: string; description?: string; archive_url: string; sha256: string }[]
    | null
}

/** Install responses: the plugin, or the plugin plus a warning when the server could not finish the install. */
export interface ConnectionUsage {
  pipeline_id: string
  pipeline_name: string
  node_id: string
  node_name: string
}

export interface ConnectionTestResult {
  success: boolean
  message?: string
  driver?: string
  error?: string
  /** SFTP: the key the server presented. */
  host_key?: string
  /** Set when credential references were resolved on the server rather than where runs resolve them. */
  note?: string
}

/*
 * GET /api/dashboard. Every counter is a database count over every run in
 * its window. Days in `trends` and `runs_today` use the server's local
 * clock.
 */
export interface DashboardRun {
  pipeline_id: string
  pipeline_name: string
  run_id: string
  status: RunStatus
  error?: string
  started_at?: string
  finished_at?: string
  /** Of a run that has finished. Absent below a millisecond. */
  duration_ms?: number
}

export interface DashboardStats {
  runs_today: number
  runs_yesterday: number
  runs_24h_total: number
  runs_24h_success: number
  runs_24h_failed: number
  /** Runs that finished (succeeded or failed) in the window; the denominator of success_rate_24h. */
  runs_24h_finished: number
  /** Truncated percentage of finished runs that succeeded; null when nothing finished (core brokoli#606). */
  success_rate_24h: number | null
  runs_running: number
  running_run_ids: string[] | null
  /** Newest runs across the organisation, any age; recent_runs_sample_size says how many. */
  recent_runs: DashboardRun[] | null
  recent_runs_sample_size: number
  trends: { date: string; success: number; failed: number; total: number }[] | null
  /** Failed runs per pipeline in the last top_failing_window_hours hours (core brokoli#610). */
  top_failing: { pipeline_id: string; name: string; fail_count: number }[] | null
  top_failing_window_hours: number
  /** The last 24 hours of the pipelines in recent_runs. */
  pipeline_rollups:
    | {
        pipeline_id: string
        name: string
        total: number
        success: number
        failed: number
        running: number
        last_status?: string
        last_started_at?: string
      }[]
    | null
}

/** One day of GET /api/runs/calendar. Every day in the window is returned, oldest first; `date` is a UTC day (core brokoli#613). */
export interface CalendarDay {
  date: string
  total: number
  success: number
  failed: number
  running: number
}

export interface DeadLetter {
  id: string
  pipeline_id: string
  pipeline_name?: string
  run_id: string
  error: string
  node_id: string
  node_name: string
  payload: string
  created_at: string
  resolved: boolean
  resolved_at?: string
}

export interface Alert {
  id: string
  org_id: string
  kind: string
  severity: 'info' | 'warning' | 'critical' | (string & {})
  title: string
  body?: string
  pipeline_id?: string
  pipeline_name?: string
  run_id?: string
  created_at: string
  read_at?: string | null
  dismissed_at?: string | null
  /* Incident ownership (brokoli-ee#242): who owns the failure, and whether it is being handled. Ids, not names. */
  assignee_user_id?: string
  /** Why it was theirs from the start, as in "on call for Warehouse". Absent when somebody assigned it. */
  assignee_reason?: string
  acknowledged_at?: string | null
  acknowledged_by?: string
  resolved_at?: string | null
  resolved_by?: string
}

export interface AlertList {
  alerts: Alert[] | null
  /** Unread across the whole organisation, which can exceed the rows returned. */
  unread_count: number
}

export type LineageNodeType = 'file' | 'table' | 'api' | 'processing' | (string & {})

export interface LineageColumn {
  name: string
  type: string
  null_pct: number
  unique_pct: number
  min_val?: string
  max_val?: string
}

/** A dbt model that built a table, and the last run that it did so in. */
export interface LineageBuild {
  /** dbt's unique id, as "model.shop.orders". */
  model: string
  pipeline_id: string
  pipeline: string
  run_id: string
  built_at: string
}

export interface LineageNode {
  /** file:<path>, api:<url>, table:<name> or proc:<pipeline>:<node>. */
  id: string
  type: LineageNodeType
  name: string
  /** Processing nodes only: the pipeline node type. */
  sub_type?: string
  pipeline_id?: string
  pipeline?: string
  metadata?: {
    namespace?: string
    dataset?: string
    row_count?: number
    column_count?: number
    columns?: LineageColumn[] | null
    observed_at?: string
  }
  /** What built this table, the newest first. Only for tables that a dbt step built. */
  builds?: LineageBuild[] | null
  /** This step cannot say which output column came from which input, so no column edges are drawn through it (core ADR-039). */
  columns_opaque?: boolean
  /** Why the step is opaque, in terms a reader can act on. */
  opaque_reason?: string
}

export interface LineageEdge {
  from: string
  to: string
  pipeline_id: string
  pipeline: string
}

/** How a column edge was established (core ADR-039). "declared" and "attested" are facts; "inferred" is a name-match guess. */
export type EvidenceLevel = 'declared' | 'attested' | 'parsed' | 'inferred' | (string & {})

export interface ColumnEdge {
  from: string
  from_column: string
  to: string
  to_column: string
  /** Replaced the constant 0.7 confidence (core ADR-039). */
  evidence: EvidenceLevel
  /** The derivation in the pipeline's terms: "renamed from qty", "price * qty", "join key: id". */
  mapping_reason: string
}

export interface LineageGraph {
  nodes: LineageNode[] | null
  edges: LineageEdge[] | null
  /** Absent when there are no column mappings. */
  column_edges?: ColumnEdge[] | null
}

export interface DependencyGraph {
  nodes: { id: string; name: string }[] | null
  /** from is the upstream pipeline, to the one that depends on it. */
  edges: { from: string; to: string; state: DependencyState; mode: DependencyMode }[] | null
  /** True when the server stopped at its 2000-pipeline cap. */
  truncated?: boolean
}

/** GET /api/pipelines/{id}/deps: whether each upstream rule is satisfied right now. */
export interface DependencyStatus {
  satisfied: boolean
  reason: string
  deps:
    | {
        pipeline_id: string
        state: DependencyState
        mode: DependencyMode
        satisfied: boolean
        reason: string
        missing: boolean
        name?: string
        last_status?: string
        last_run_at?: string
      }[]
    | null
}

/** How a secret store authenticates to its secret manager (ADR-041). */
export type SecretStoreAuthMethod = 'ambient' | 'oidc' | 'token'

/** The shape of a provider's secrets: one value, a map of fields, or either, per secret. */
export type SecretShape = 'string' | 'map' | 'either'

/** GET /api/secret-stores/providers: what this server can talk to. */
export interface SecretStoreProvider {
  name: string
  shape: SecretShape
  auth_methods: SecretStoreAuthMethod[]
}

/** A workspace's connection to its secret manager. Never carries the credential back. */
export interface SecretStore {
  id: string
  name: string
  description?: string
  provider: string
  settings: Record<string, string>
  auth_method: SecretStoreAuthMethod
  auth_settings: Record<string, string>
  /** True when a token is stored for auth_method "token". */
  has_credential?: boolean
  /** Write-only: sent to set or change the token; omitted to keep the stored one. */
  credential?: string
  created_at?: string
  updated_at?: string
}

/** POST /api/secret-stores/{id}/test: what was read, never the value. */
export interface SecretStoreTestResult {
  success: boolean
  version?: string
  shape?: 'string' | 'map'
  fields?: string[]
  error?: string
  /** Where the test ran: with the server's identity, which a worker may not share. */
  note?: string
}

/** GET /api/pipelines/{id}/node-stats: durations of successful node runs over recent runs. */
export interface NodeStats {
  nodes: Record<string, { durations: number[] | null; avg: number; p95: number }> | null
}

/* Change requests (ADR-046): a proposed version of a pipeline a person applies. */
export interface FieldChange {
  field: string
  before?: unknown
  after?: unknown
}

export interface ChangeNodeRef {
  id: string
  name: string
  type: string
}

export interface PipelineDiff {
  pipeline?: FieldChange[]
  nodes_added?: ChangeNodeRef[]
  nodes_removed?: ChangeNodeRef[]
  nodes_changed?: (ChangeNodeRef & { changes: FieldChange[] })[]
  edges_added?: PipelineEdge[]
  edges_removed?: PipelineEdge[]
}

export interface ChangeRequest {
  id: string
  pipeline_id: string
  title: string
  description?: string
  status: 'open' | 'applied' | 'declined'
  /** Open, but the pipeline changed since: it cannot be applied. */
  stale: boolean
  base_version: number
  validation: { valid: boolean; errors: string[] | null }
  proposed?: Pipeline
  diff?: PipelineDiff
  delivery?: { kind: string; url?: string; ref?: string }
  created_by: string
  created_by_name: string
  created_by_kind: 'person' | 'agent'
  on_behalf_of?: string
  created_at: string
  decided_by_name?: string
  decided_at?: string
  reason?: string
  applied_version?: number
}

/** GET /api/changes: a change request listed across pipelines, with its pipeline's name. */
export interface WorkspaceChange extends ChangeRequest {
  pipeline_name: string
}

/**
 * A preview of a pipeline: every node, what it produced on a few rows, and
 * the nodes it held back (they may write outside Brokoli) or did not run.
 */
export interface PipelinePreview {
  nodes: {
    node_id: string
    name: string
    type: string
    status: 'success' | 'failed' | 'skipped' | 'held' | 'not_run' | (string & {})
    columns?: string[] | null
    rows?: Record<string, unknown>[] | null
    error?: string
    reason?: string
  }[]
  error?: string
}

/** POST /api/pipelines/{id}/changes/{changeId}/test: the current and proposed pipelines, previewed. */
export interface ChangeTest {
  rows: number
  current: PipelinePreview
  proposed: PipelinePreview
}

/** An OAuth authorization request, as the approval page shows it. */
export interface OAuthRequestInfo {
  client_name: string
  redirect_host: string
  scope: string
  /** The person's enabled agents the connection may act as instead of them. */
  agents: { id: string; name: string; role: string; description: string }[]
}

/** A connected app: a live OAuth grant of the signed-in person's. */
export interface OAuthConnection {
  id: string
  client_id: string
  client_name: string
  agent_id?: string
  agent_name?: string
  created_at: string
  last_used_at?: string
}
