import {
  ApiError,
  adoptWorkspaceOwner,
  clearSession,
  request,
  setToken,
  setWorkspace,
  storedToken,
  storedWorkspace,
  type RequestOptions,
} from './client'
import { shortId } from './shortId'
import type {
  OAuthConnection,
  OAuthRequestInfo,
  Capabilities,
  ChangeRequest,
  GeneratedPipeline,
  ChangeTest,
  WorkspaceChange,
  AuthClaims,
  AuthMethods,
  AuthUser,
  AlertList,
  BackfillPlan,
  CalendarDay,
  DashboardStats,
  DeadLetter,
  DependencyGraph,
  DependencyStatus,
  LineageGraph,
  NodeStats,
  Connection,
  DriverCatalog,
  InstalledDriver,
  InstalledDrivers,
  ConnectionTestResult,
  ConnectionTypeMeta,
  ConnectionUsage,
  SecretStore,
  SecretStoreProvider,
  SecretStoreTestResult,
  DryRunResponse,
  LogEntry,
  NodeIssue,
  NodePreview,
  NodeProfile,
  PhysicalInstance,
  PhysicalPlan,
  Pipeline,
  PipelineCreate,
  PipelineGrid,
  PipelineSummary,
  PipelineSummaryPage,
  PipelineSummaryQuery,
  PipelineTemplate,
  PipelineVersion,
  Plugin,
  PluginIndex,
  Run,
  RunEvent,
  RunProvenance,
  RunPage,
  RunTriggerResult,
  SchedulePreview,
  NotificationSettings,
  SchedulerEntry,
  SystemInfo,
  User,
  Variable,
  Workspace,
} from './types'

const enc = encodeURIComponent

/** Accepts both the bare-array and the {items} envelope shapes some list endpoints return. */
function items<T>(data: T[] | { items?: T[] | null } | null | undefined): T[] {
  if (Array.isArray(data)) return data
  if (data && Array.isArray(data.items)) return data.items
  if (data === null || data === undefined) return []
  throw new ApiError('Unexpected response shape from the server', 200, data)
}

export function claimsToUser(c: AuthClaims): AuthUser {
  return {
    id: c.sub,
    username: c.username,
    display_name: c.display_name,
    email: c.email,
    role: c.role,
    org_id: c.org_id,
  }
}

/*
 * Workspace selection. Core has no /api/workspaces route, so a 404 there is
 * the normal OSS answer and simply means "no header". Any other failure is
 * reported rather than treated as OSS, because in an enterprise deployment
 * it means requests will land in the wrong workspace.
 */
export async function resolveWorkspace(userId: string, hintIsFresh = false): Promise<Workspace[]> {
  adoptWorkspaceOwner(userId, hintIsFresh)
  let list: Workspace[]
  try {
    list = await request<Workspace[]>('/workspaces', { retries: 0 })
  } catch (e) {
    if (e instanceof ApiError && (e.status === 404 || e.status === 405)) return []
    throw e
  }
  if (!Array.isArray(list) || !list.length) return []
  const stored = storedWorkspace()
  const selected =
    list.find((w) => w.id === stored) ?? list.find((w) => w.id === 'default') ?? list[0]
  setWorkspace(selected.id)
  return list
}

/** OAuth for MCP clients (ADR-046 phase 5): the approval page's two calls. */
export const oauthApi = {
  /** What is asking: the client's name, where it sends the browser back, and the identities it may be given. */
  request: (query: string) =>
    request<OAuthRequestInfo>(`/oauth/authorize?${query.replace(/^\?/, '')}`, { retries: 0 }),
  /** Approve (as the person, or as one of their agents) or deny; answers where to send the browser. */
  decide: (query: string, approve: boolean, agentId = '') =>
    request<{ redirect: string }>('/oauth/authorize', {
      json: { query: query.replace(/^\?/, ''), approve, agent_id: agentId },
      retries: 0,
    }),
  /** The signed-in person's connected apps. */
  connections: () =>
    request<{ connections: OAuthConnection[] }>('/oauth/connections').then(
      (r) => r.connections ?? [],
    ),
  /** End a connection: its tokens stop working at once. */
  disconnect: (id: string) => request<void>(`/oauth/connections/${enc(id)}`, { method: 'DELETE' }),
}

export const authApi = {
  setup: () =>
    request<{ needs_setup: boolean }>('/auth/setup', { retries: 1, allowUnauthorized: true }),
  methods: () => request<AuthMethods>('/auth/methods', { retries: 1, allowUnauthorized: true }),
  /** Identify the current session. Cookie-only unless a bearer is explicitly in play. */
  me: (opts: Pick<RequestOptions, 'cookieOnly' | 'headers'> = {}) =>
    request<AuthClaims>('/auth/me', { retries: 0, allowUnauthorized: true, ...opts }).then(
      claimsToUser,
    ),
  /** Copies the bearer into the httpOnly session cookie (the websocket needs the cookie). */
  session: () => request<void>('/auth/session', { method: 'POST', allowUnauthorized: true }),
  login: async (username: string, password: string) => {
    const data = await request<{ token: string }>('/auth/login', {
      json: { username, password },
      allowUnauthorized: true,
    })
    setToken(data.token)
    return authApi.me()
  },
  createFirstUser: async (username: string, password: string) => {
    await request('/auth/users', {
      json: { username, password, role: 'admin' },
      allowUnauthorized: true,
    })
    return authApi.login(username, password)
  },
  logout: async () => {
    clearSession()
    await request('/auth/logout', { method: 'POST', allowUnauthorized: true }).catch(() => {
      /* The cookie is httpOnly; if the server is unreachable it expires on its own. */
    })
  },
  permissions: async () => {
    const data = await request<string[] | { permissions?: string[] }>('/auth/me/permissions')
    if (Array.isArray(data)) return data
    if (data && Array.isArray(data.permissions)) return data.permissions
    throw new ApiError('Unexpected permissions response', 200, data)
  },
}

export type DeleteResolve = 'abort' | 'cascade' | 'decouple'

/** The days that the run counts of a pipeline summary are over. */
export const summaryDays = 30

export const pipelineApi = {
  summary: () =>
    request<PipelineSummary[] | null>(`/pipelines/summary?days=${summaryDays}`).then(
      (d) => d ?? [],
    ),
  /** One page of the summary, searched and sorted by the server. */
  summaryPage: (query: PipelineSummaryQuery, signal?: AbortSignal) =>
    request<PipelineSummaryPage>('/pipelines/summary', {
      query: { days: summaryDays, ...query },
      signal,
    }),
  list: () => request<Pipeline[] | { items: Pipeline[] }>('/pipelines').then(items),
  get: (id: string) => request<Pipeline>(`/pipelines/${enc(id)}`),
  create: (body: PipelineCreate) => request<Pipeline>('/pipelines', { json: body }),
  /** The body must be the object the server returned, with edits applied. */
  update: (id: string, body: Pipeline) =>
    request<Pipeline>(`/pipelines/${enc(id)}`, { method: 'PUT', json: body }),
  remove: (id: string, resolve?: DeleteResolve) =>
    request<void>(`/pipelines/${enc(id)}`, { method: 'DELETE', query: { resolve } }),
  clone: (id: string) => request<Pipeline>(`/pipelines/${enc(id)}/clone`, { method: 'POST' }),
  exportYaml: async (id: string) => {
    const res = await request<Response>(`/pipelines/${enc(id)}/export`, { as: 'response' })
    const disposition = res.headers.get('Content-Disposition') ?? ''
    const filename = /filename="?([^";]+)"?/.exec(disposition)?.[1] ?? `${id}.yaml`
    return { filename, text: await res.text() }
  },
  importDocument: (text: string, filename: string) =>
    request<Pipeline>('/pipelines/import', {
      method: 'POST',
      body: text,
      contentType: filename.toLowerCase().endsWith('.json')
        ? 'application/json'
        : 'application/x-yaml',
    }),
  run: (id: string, params?: Record<string, string>) =>
    request<RunTriggerResult>(`/pipelines/${enc(id)}/run`, {
      json: params ? { params } : {},
      timeout: 0,
    }),
  versions: (id: string) =>
    request<PipelineVersion[] | null>(`/pipelines/${enc(id)}/versions`).then((d) => d ?? []),
  rollback: (id: string, version: number) =>
    request<Pipeline>(`/pipelines/${enc(id)}/rollback`, { json: { version } }),
  validateNodes: (id: string) =>
    request<{ issues: NodeIssue[] | null }>(`/pipelines/${enc(id)}/validate-nodes`, {
      method: 'POST',
    }).then((d) => d.issues ?? []),
  /** What is wrong with each node of a pipeline that is not saved. Cheap enough to ask while somebody edits. */
  checkNodes: (pipeline: Pipeline, signal?: AbortSignal) =>
    request<{ issues: NodeIssue[] | null }>('/pipelines/validate-nodes', {
      json: pipeline,
      signal,
    }).then((d) => d.issues ?? []),
  dryRun: (id: string) =>
    request<DryRunResponse>(`/pipelines/${enc(id)}/dry-run`, {
      method: 'POST',
      timeout: 0,
      exactIntegers: true,
    }),
  /** Change requests (ADR-046). */
  changes: (id: string, status?: ChangeRequest['status']) =>
    request<ChangeRequest[] | null>(`/pipelines/${enc(id)}/changes`, { query: { status } }).then(
      (d) => d ?? [],
    ),
  /** The workspace's change requests across its pipelines, newest first (at most 100). */
  workspaceChanges: (status?: ChangeRequest['status']) =>
    request<WorkspaceChange[] | null>('/changes', { query: { status } }).then((d) => d ?? []),
  change: (id: string, changeId: string) =>
    request<ChangeRequest>(`/pipelines/${enc(id)}/changes/${enc(changeId)}`),
  /** The pipelines a generator made, retired ones included. */
  generated: (id: string) =>
    request<GeneratedPipeline[] | null>(`/pipelines/${enc(id)}/generated`).then((d) => d ?? []),
  /** The generator that made a pipeline; 404 when none did. */
  generator: (id: string) =>
    request<{
      generator: { id: string; pipeline_id: string; name: string }
      generated: GeneratedPipeline
    }>(`/pipelines/${enc(id)}/generator`),
  propose: (id: string, pipeline: unknown, title: string, description?: string) =>
    request<ChangeRequest>(`/pipelines/${enc(id)}/changes`, {
      json: { pipeline, title, description },
    }),
  testChange: (id: string, changeId: string, rows = 10) =>
    request<ChangeTest>(`/pipelines/${enc(id)}/changes/${enc(changeId)}/test`, {
      json: { rows },
      timeout: 0,
      retries: 0,
    }),
  applyChange: (id: string, changeId: string) =>
    request<{ pipeline: Pipeline; version: number }>(
      `/pipelines/${enc(id)}/changes/${enc(changeId)}/apply`,
      { method: 'POST' },
    ),
  declineChange: (id: string, changeId: string, reason?: string) =>
    request<void>(`/pipelines/${enc(id)}/changes/${enc(changeId)}/decline`, {
      json: { reason: reason ?? '' },
    }),
  plan: (id: string) => request<PhysicalPlan>(`/pipelines/${enc(id)}/plan`),
  grid: (id: string, runs = 30) =>
    request<PipelineGrid>(`/pipelines/${enc(id)}/grid`, { query: { runs } }),
  runs: (id: string) => request<Run[] | null>(`/pipelines/${enc(id)}/runs`).then((d) => d ?? []),
  runsPage: (id: string, after?: string, limit = 50) =>
    request<RunPage>(`/pipelines/${enc(id)}/runs`, { query: { after, limit } }),
  backfill: (id: string, startDate: string, endDate: string, force = false) =>
    request<BackfillPlan>(`/pipelines/${enc(id)}/backfill`, {
      json: { start_date: startDate, end_date: endDate, force },
      timeout: 0,
    }),
}

export const templateApi = {
  list: () => request<PipelineTemplate[] | null>('/templates').then((d) => d ?? []),
}

export const schedulerApi = {
  /** The schedules that fire next, soonest first. */
  upcoming: (limit: number) => request<SchedulerEntry[]>('/scheduler/status', { query: { limit } }),
  preview: (input: string, timezone: string, signal?: AbortSignal) =>
    request<SchedulePreview>('/schedule/preview', { json: { input, timezone, count: 3 }, signal }),
}

export const runApi = {
  get: (id: string) => request<Run>(`/runs/${enc(id)}`),
  logs: (id: string) => request<LogEntry[] | null>(`/runs/${enc(id)}/logs`).then((d) => d ?? []),
  events: (id: string) =>
    request<RunEvent[] | null>(`/runs/${enc(id)}/events`).then((d) => d ?? []),
  instances: (id: string) =>
    request<PhysicalInstance[] | null>(`/runs/${enc(id)}/instances`).then((d) => d ?? []),
  provenance: (id: string) => request<RunProvenance>(`/runs/${enc(id)}/provenance`),
  cancel: (id: string) =>
    request<{ status: string }>(`/runs/${enc(id)}/cancel`, { method: 'POST' }),
  // With no fromNode this is the plain resume (a failed run, from its first
  // failed node). With one, that node and everything downstream of it re-run as
  // a new appended run; the rest of the earlier run's work is reused.
  resume: (id: string, fromNode?: string) =>
    request<Run>(
      `/runs/${enc(id)}/resume`,
      fromNode ? { method: 'POST', json: { from_node: fromNode } } : { method: 'POST' },
    ),
  preview: (runId: string, nodeId: string) =>
    request<NodePreview>(`/runs/${enc(runId)}/nodes/${enc(nodeId)}/preview`, {
      exactIntegers: true,
    }),
  profile: (runId: string, nodeId: string) =>
    request<NodeProfile>(`/runs/${enc(runId)}/nodes/${enc(nodeId)}/profile`),
  exportLogs: async (id: string) => {
    const res = await request<Response>(`/runs/${enc(id)}/logs/export`, { as: 'response' })
    const disposition = res.headers.get('Content-Disposition') ?? ''
    const filename = /filename="?([^";]+)"?/.exec(disposition)?.[1] ?? `run-${shortId(id)}-logs.txt`
    return { filename, text: await res.text() }
  },
}

export const connectionApi = {
  // The unpaged list masks credential refs; the paged form (?page=) does not, so it is deliberately not used.
  list: () => request<Connection[] | { items: Connection[] }>('/connections').then(items),
  get: (connId: string) => request<Connection>(`/connections/${enc(connId)}`),
  create: (body: Partial<Connection>) => request<Connection>('/connections', { json: body }),
  update: (connId: string, body: Partial<Connection>) =>
    request<Connection>(`/connections/${enc(connId)}`, { method: 'PUT', json: body }),
  remove: (connId: string) => request<void>(`/connections/${enc(connId)}`, { method: 'DELETE' }),
  types: () =>
    request<ConnectionTypeMeta[] | null>('/connection-types').then((d) =>
      Array.isArray(d) ? d : [],
    ),
  usedBy: (connId: string) =>
    request<ConnectionUsage[] | null>(`/connections/${enc(connId)}/used-by`).then((d) => d ?? []),
  test: (connId: string) =>
    request<ConnectionTestResult>(`/connections/${enc(connId)}/test`, {
      method: 'POST',
      timeout: 60_000,
    }),
  testUri: (uri: string) =>
    request<ConnectionTestResult>('/test-connection', { json: { uri }, timeout: 60_000 }),
}

export const secretStoreApi = {
  providers: () =>
    request<SecretStoreProvider[] | null>('/secret-stores/providers').then((d) => d ?? []),
  /** Rejects with status 501 when the server's metadata store has no secret stores. */
  list: () => request<SecretStore[] | null>('/secret-stores').then((d) => d ?? []),
  get: (id: string) => request<SecretStore>(`/secret-stores/${enc(id)}`),
  create: (body: Partial<SecretStore>) => request<SecretStore>('/secret-stores', { json: body }),
  update: (id: string, body: Partial<SecretStore>) =>
    request<SecretStore>(`/secret-stores/${enc(id)}`, { method: 'PUT', json: body }),
  remove: (id: string) => request<void>(`/secret-stores/${enc(id)}`, { method: 'DELETE' }),
  test: (id: string, body: { path: string; version?: string; field?: string }) =>
    request<SecretStoreTestResult>(`/secret-stores/${enc(id)}/test`, {
      json: body,
      timeout: 60_000,
    }),
}

export const variableApi = {
  list: () => request<Variable[] | { items: Variable[] }>('/variables').then(items),
  /** POST is an upsert on the server: it overwrites an existing key. Callers check for a clash first. */
  create: (body: Pick<Variable, 'key' | 'type' | 'value' | 'description'>) =>
    request<Variable>('/variables', { json: body }),
  update: (body: Pick<Variable, 'key' | 'type' | 'value' | 'description'>) =>
    request<Variable>(`/variables/${enc(body.key)}`, { method: 'PUT', json: body }),
  remove: (key: string) => request<void>(`/variables/${enc(key)}`, { method: 'DELETE' }),
  usedBy: (key: string) =>
    request<ConnectionUsage[] | null>(`/variables/${enc(key)}/used-by`).then((d) => d ?? []),
}

export const pluginApi = {
  list: () => request<Plugin[] | null>('/plugins').then((d) => d ?? []),
  /** Fetched by the server from the configured index; 502 when it cannot reach or parse it. */
  index: () => request<PluginIndex>('/plugins/index', { retries: 0, timeout: 25_000 }),
  /** Installs the package, or upgrades the plugin of that name. */
  install: (file: File) => request<Plugin>('/plugins', { method: 'POST', body: file, timeout: 0 }),
  /** The server allows 90 seconds for download and verification; no client timeout, and POSTs are never retried. */
  installByName: (name: string) =>
    request<Plugin>(`/plugins/index/${enc(name)}`, { method: 'POST', timeout: 0 }),
  /** Returns the plugin to its previous_version. */
  rollback: (name: string) =>
    request<Plugin>(`/plugins/${enc(name)}/rollback`, { method: 'POST', timeout: 0 }),
  remove: (name: string) => request<void>(`/plugins/${enc(name)}`, { method: 'DELETE' }),
}

export const systemApi = {
  info: () => request<SystemInfo>('/system/info'),
  capabilities: () => request<Capabilities>('/capabilities', { retries: 0 }),
  /** Deletes runs older than `days`; on a single-organisation server that is every run on the server. */
  purge: (days: number) =>
    request<{ deleted: number; days: number; org_id?: string }>('/system/purge', {
      json: { days },
      timeout: 0,
    }),
}

export const driverApi = {
  installed: () => request<InstalledDrivers>('/drivers'),
  catalog: () => request<DriverCatalog>('/drivers/catalog', { retries: 0, timeout: 25_000 }),
  install: (name: string, version?: string) =>
    request<InstalledDriver>(
      `/drivers/catalog/${enc(name)}/install${version ? `?version=${encodeURIComponent(version)}` : ''}`,
      { method: 'POST', timeout: 0 },
    ),
  remove: (name: string, version?: string) =>
    request<void>(
      `/drivers/${enc(name)}${version ? `?version=${encodeURIComponent(version)}` : ''}`,
      { method: 'DELETE' },
    ),
  documentation: (name: string, version: string) =>
    request<{ markdown: string }>(`/drivers/catalog/${enc(name)}/${enc(version)}/docs`, {
      retries: 0,
    }).then((response) => response.markdown),
}

/** Ending all of your own sessions ends this one too; the answer carries its replacement. */
function adoptRenewedSession({ token }: { token?: string }) {
  if (token) setToken(token, storedToken() !== null)
}

export const userApi = {
  list: () => request<User[] | null>('/auth/users').then((d) => d ?? []),
  create: (username: string, password: string, role: string) =>
    request<User>('/auth/users', { json: { username, password, role } }),
  resetPassword: (userId: string, newPassword: string) =>
    request<{ status: string }>('/auth/admin-reset-password', {
      json: { user_id: userId, new_password: newPassword },
    }),
  /** Also signs you out everywhere else. */
  changePassword: async (currentPassword: string, newPassword: string) => {
    adoptRenewedSession(
      await request('/auth/change-password', {
        json: { current_password: currentPassword, new_password: newPassword },
      }),
    )
  },
  /** Sign someone out everywhere. On your own account, everywhere but here. */
  endSessions: async (userId: string) => {
    adoptRenewedSession(
      await request(`/auth/users/${enc(userId)}/end-sessions`, { method: 'POST' }),
    )
  },
  /** Edit your own display name and email (core #605). Fields omitted are left unchanged. `refreshUser` of the session shows the change everywhere. */
  updateProfile: (body: { display_name?: string; email?: string }) =>
    request<User>('/auth/me/profile', { method: 'PUT', json: body }),
}

/*
 * Notification settings. The server's PUT always writes `channel` and
 * `username` (blank when absent) and writes the two webhooks only when
 * non-empty, so every save must send the current channel and username.
 * DELETE clears Slack and Teams together; the API cannot clear only one.
 */
export const notificationApi = {
  get: () => request<NotificationSettings>('/settings/notifications'),
  update: (body: { webhook?: string; channel: string; username: string; teams_webhook?: string }) =>
    request<{ status: string }>('/settings/notifications', { method: 'PUT', json: body }),
  test: () =>
    request<{ status: string }>('/settings/notifications/test', {
      method: 'POST',
      timeout: 20_000,
    }),
  clearAll: () => request<{ status: string }>('/settings/notifications', { method: 'DELETE' }),
}

export const observeApi = {
  /** Without the list of pipelines, which the pipeline summary has in pages. */
  dashboard: () => request<DashboardStats>('/dashboard', { query: { pipelines: false } }),
  /** The server accepts 1 to 365 days and silently answers with 90 for anything else, so the value is clamped here. */
  calendar: (days: number) =>
    request<CalendarDay[] | null>('/runs/calendar', {
      query: { days: Math.min(365, Math.max(1, Math.round(days))) },
    }).then((d) => d ?? []),
  deadLetters: (limit: number) =>
    request<DeadLetter[] | null>('/dlq', { query: { limit } }).then((d) => d ?? []),
  resolveDeadLetter: (pipelineId: string, id: string) =>
    request<{ status: string }>(`/pipelines/${enc(pipelineId)}/dlq/${enc(id)}/resolve`, {
      method: 'POST',
    }),
  alerts: (limit: number) =>
    request<AlertList>('/alerts', { query: { limit } }).then((d) => ({
      alerts: d?.alerts ?? [],
      unread: d?.unread_count ?? 0,
    })),
  readAlert: (id: string) => request<void>(`/alerts/${enc(id)}/read`, { method: 'POST' }),
  readAllAlerts: () => request<void>('/alerts/read-all', { method: 'POST' }),
  dismissAlert: (id: string) => request<void>(`/alerts/${enc(id)}`, { method: 'DELETE' }),
  /* Incident ownership on an alert (brokoli-ee#242). Assigning null clears the owner. */
  assignAlert: (id: string, userId: string | null) =>
    request<void>(`/alerts/${enc(id)}/assign`, { json: { user_id: userId } }),
  acknowledgeAlert: (id: string) =>
    request<void>(`/alerts/${enc(id)}/acknowledge`, { method: 'POST' }),
  resolveAlert: (id: string) => request<void>(`/alerts/${enc(id)}/resolve`, { method: 'POST' }),
  lineage: () => request<LineageGraph>('/lineage'),
  dependencyGraph: () => request<DependencyGraph>('/pipelines/dependency-graph'),
  dependencyStatus: (pipelineId: string) =>
    request<DependencyStatus>(`/pipelines/${enc(pipelineId)}/deps`),
  nodeStats: (pipelineId: string, runs = 10) =>
    request<NodeStats>(`/pipelines/${enc(pipelineId)}/node-stats`, { query: { runs } }),
}

/** Save a text payload as a file (exports). */
export function downloadText(filename: string, text: string, type = 'text/plain') {
  const url = URL.createObjectURL(new Blob([text], { type }))
  const a = document.createElement('a')
  a.href = url
  a.download = filename.replace(/[/\\?%*:|"<>]/g, '-')
  document.body.appendChild(a)
  a.click()
  a.remove()
  setTimeout(() => URL.revokeObjectURL(url), 1000)
}
