// Package extensions defines interfaces for enterprise feature plugins.
// The open source binary uses default (no-op) implementations.
// The enterprise binary provides real implementations via a private repo.
package extensions

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// NodeTypeGateFunc checks if an org's plan allows a specific node type.
// Set by enterprise. Returns error message if blocked, "" if allowed.
var NodeTypeGateFunc func(orgID, nodeType string) string

// AuthProvider handles external authentication (SSO/OIDC).
// Open source: uses built-in JWT auth.
// Enterprise: implements OIDC with Okta, Azure AD, Google Workspace, etc.
type AuthProvider interface {
	// Name returns the provider name (e.g., "oidc", "saml").
	Name() string

	// Enabled returns true if external auth is configured.
	Enabled() bool

	// Middleware returns an HTTP middleware that handles the auth flow.
	// It should redirect unauthenticated users to the provider's login page.
	Middleware() func(http.Handler) http.Handler

	// CallbackHandler returns the HTTP handler for the auth callback URL.
	CallbackHandler() http.HandlerFunc
}

// AuditLogger records user actions for compliance.
// Open source: no-op.
// Enterprise: logs to audit_log table with before/after state.
type AuditLogger interface {
	// Log records an action.
	Log(entry AuditEntry) error

	// Query returns audit entries matching the filter.
	Query(filter AuditFilter) ([]AuditEntry, error)
}

// AuditEntry represents a single auditable action.
type AuditEntry struct {
	ID         string         `json:"id"`
	Timestamp  time.Time      `json:"timestamp"`
	UserID     string         `json:"user_id"`
	Username   string         `json:"username"`
	Action     string         `json:"action"`   // create, update, delete, run, cancel, login
	Resource   string         `json:"resource"` // pipeline, connection, variable, user
	ResourceID string         `json:"resource_id"`
	Before     map[string]any `json:"before,omitempty"` // state before change
	After      map[string]any `json:"after,omitempty"`  // state after change
	IP         string         `json:"ip"`

	// Metadata carries contextual fields that do not warrant their own
	// column — today, the tenant the action happened in.
	//
	// This matters because the enterprise audit query filters by org:
	// an entry recorded without one is stored and then unreachable
	// through the API. Everything core records (pipelines, connections,
	// variables, runs) had nowhere to put a tenant, so it all
	// disappeared from the audit view — on a live instance, 66 of 67
	// stored entries could not be read back.
	Metadata map[string]any `json:"metadata,omitempty"`
}

// AuditFilter for querying audit logs.
type AuditFilter struct {
	UserID     string    `json:"user_id,omitempty"`
	Action     string    `json:"action,omitempty"`
	Resource   string    `json:"resource,omitempty"`
	ResourceID string    `json:"resource_id,omitempty"`
	Since      time.Time `json:"since,omitzero"`
	Limit      int       `json:"limit,omitempty"`
}

// NodeExecutor runs a pipeline node.
// Open source: runs in-process on the same machine.
// Enterprise: dispatches to Kubernetes Jobs, Docker containers, or remote workers.
type NodeExecutor interface {
	// Name returns the executor type (e.g., "local", "kubernetes", "docker").
	Name() string

	// Execute runs a node and returns the output dataset.
	// The context carries cancellation and timeout.
	Execute(ctx ExecutionContext) (*ExecutionResult, error)

	// CanHandle returns true if this executor handles the given node type.
	CanHandle(nodeType string) bool
}

// NodeKindDeclarer is an optional interface a NodeExecutor may also
// implement to declare a dynamically-registered node type's structural
// role — the same tags a pipeline's own Node.Capabilities carries (see
// models.CapabilitySource etc.) — so validation-time structural checks
// (e.g. "pipeline must have a source") recognize executor-provided node
// types without requiring the pipeline author to hand-set Capabilities.
//
// Only pkg/plugins.Manager implements this today, mapping a plugin
// manifest's declared Kind ("source"/"sink"/"transform"/"action") to capability
// tags. A NodeExecutor that doesn't implement this interface is simply
// skipped by callers that consult it — e.g. the enterprise Kubernetes
// executor, which dispatches existing built-in node types rather than
// registering new ones, has no need to implement it.
type NodeKindDeclarer interface {
	// DeclaredCapabilities returns the capability tags for nodeType, and
	// whether this declarer recognizes the type at all (ok=false means
	// "not mine," not "no capabilities").
	DeclaredCapabilities(nodeType string) (caps []string, ok bool)
}

// NodeValidator is an optional interface of a NodeExecutor that can tell,
// without running a node, whether its config would work.
type NodeValidator interface {
	// ValidatesNodes reports whether nodes of nodeType can be asked about.
	ValidatesNodes(nodeType string) bool
	// ValidateNodes returns what is wrong with nodes, which all have such a
	// type. Problems that come with an error are not all there are.
	ValidateNodes(ctx context.Context, nodes []NodeConfig) ([]NodeProblem, error)
}

// NodeConfig is a node to validate. References in its config, such as
// ${param.day}, are as the pipeline has them.
type NodeConfig struct {
	ID     string         `json:"id"`
	Name   string         `json:"name"`
	Type   string         `json:"type"`
	Config map[string]any `json:"config"`
}

// NodeProblem is what is wrong with a node.
type NodeProblem struct {
	NodeID  string
	Message string
	// Warning is a problem that the node may run with.
	Warning bool
}

// UnitReader is an optional interface of a NodeExecutor that can read a
// source in units instead of in one call. The engine plans the units, reads
// each as an instance of the node, and on a retry reads only those that have
// not succeeded.
type UnitReader interface {
	// PlansUnits reports whether nodeType is read this way.
	PlansUnits(nodeType string) bool
	// PlanUnits divides the read. No units means there is nothing to read.
	// A plan returned with an error carries only its Logs.
	PlanUnits(ctx ExecutionContext) (*UnitPlan, error)
	// ReadUnit reads one unit of plan. Calls may overlap.
	ReadUnit(ctx ExecutionContext, plan *UnitPlan, unit Unit) (*ExecutionResult, error)
	// CompleteUnits is called when every unit of plan has been read. It
	// returns log lines.
	CompleteUnits(ctx ExecutionContext, plan *UnitPlan) ([]string, error)
}

// UnitDispatcher is an optional interface of a UnitReader whose units another
// worker can read.
type UnitDispatcher interface {
	// UnitCapability is what a worker must advertise to read units of
	// nodeType.
	UnitCapability(nodeType string) string
	// Capabilities is what a worker that has this executor advertises.
	Capabilities() []string
}

// UnitPlan is how a source's read is divided. It is plain data, so a unit
// can be handed to another process.
type UnitPlan struct {
	Units []Unit
	// State is the cursor the units start from, NextState the one that
	// holds once all of them have been read.
	State     map[string]any
	NextState map[string]any
	Logs      []string
}

// Unit is one part of a source's read.
type Unit struct {
	// ID names the unit within its plan.
	ID string `json:"id"`
	// Label describes it to a person, and may be empty.
	Label string `json:"label,omitempty"`
	// Params is what the source needs to read this unit.
	Params map[string]any `json:"params"`
}

// ExecutionContext passed to a NodeExecutor.
//
// Attempt/IdempotencyKey/FencingGeneration mirror the identical fields on
// RunJob and models.ExecutionAttempt (Tnsor-Labs/brokoli#7) — see RunJob's
// doc comment for the shared (run, node, attempt) identity these describe.
// They were added, along with Context, to close a gap found while building
// support for external Kubernetes-based execution: an external
// executor (a K8s Job, a Docker container, a remote worker) had no attempt
// number to name its dispatch deterministically, no idempotency key to
// recognize a redispatch of the same attempt, and — despite this struct's
// Execute doc comment claiming otherwise — no actual context.Context to
// observe cancellation or a deadline through.
type ExecutionContext struct {
	RunID      string
	NodeID     string
	NodeType   string
	NodeName   string
	Config     map[string]any
	InputData  any // *common.DataSet
	PipelineID string

	// CursorConfig is the part of Config that says what a source reads, to
	// tell whether a stored cursor still applies. Secrets, and values that
	// change with every run, are in it as the references they came from.
	// Nil: all of Config.
	CursorConfig map[string]any

	// Log writes a line to the run's log at once, so that a person sees what
	// a long call is doing. It is safe to call from several goroutines. A line
	// given to it must not be in ExecutionResult.Logs too. Nil: there is only
	// ExecutionResult.Logs.
	Log func(line string)

	// Connection returns a saved connection of the pipeline's workspace with
	// its credentials, which are hidden from what the run records. Nil: this
	// host has no saved connections.
	Connection func(connID string) (*models.Connection, error)

	// Attempt mirrors models.NodeRun.Attempt / models.ExecutionAttempt.Attempt:
	// 0 for the first try, 1+ for retries of this node within the run.
	Attempt int

	// IdempotencyKey lets an external executor (e.g. a Kubernetes Job name,
	// which must be deterministic and stable across redispatch to avoid
	// creating a duplicate Job) recognize a redispatch of the same logical
	// (run, node, attempt) as the same unit of work rather than starting a
	// new one. See engine/runner.go's nodeAttemptIdempotencyKey.
	IdempotencyKey string

	// CanWait says that the node may ask to be called again later, with
	// ExecutionResult.Wait. Waited is what it left when it did, for the call
	// that goes on; such a call has no InputData.
	CanWait bool
	Waited  *Waited

	// FencingGeneration is the generation this attempt's claim was issued
	// under (models.ExecutionAttempt.FencingGeneration), used to detect a
	// stale dispatch after a lease was reassigned to another worker. It is
	// zero until engine/runner.go's per-node execution loop is wired
	// through claim/lease (Tnsor-Labs/brokoli#7 follow-up work, same as
	// RunJob.FencingGeneration, which is zero for the same reason today).
	FencingGeneration int64

	// Context carries cancellation and a deadline for this attempt. It is
	// derived from the pipeline run's own cancellable context combined
	// with the node's configured (or default) timeout, so Done() closes
	// when the run is cancelled OR the attempt's timeout elapses,
	// whichever happens first. Always non-nil when populated by
	// engine/runner.go; a NodeExecutor should still guard against a nil
	// Context defensively (e.g. via context.Background() fallback) since
	// nothing in this package enforces it at construction time.
	Context context.Context
}

// ExecutionResult from a NodeExecutor.
type ExecutionResult struct {
	OutputData any // *common.DataSet
	RowCount   int
	DurationMs int64
	Logs       []string

	// Wait is set by a node that is not done and wants to be called again
	// (ExecutionContext.CanWait). It has no output then.
	Wait *Wait
}

// Wait is a node's request to be called again, so that it holds neither a
// process nor a place while something outside is not ready.
type Wait struct {
	For time.Duration
	// State is what the next call needs to go on, as JSON. It is kept as it
	// is, outside the run's log, and is not hidden like a credential.
	State json.RawMessage
	// Message says what the node waits for.
	Message string
}

// Waited is what a node left when it asked to wait.
type Waited struct {
	State json.RawMessage
	Since time.Time // when the attempt began
}

// StopReason is why a node that waits is not called again.
type StopReason string

const (
	StopCancelled StopReason = "cancelled" // the run was cancelled
	StopTimeout   StopReason = "timeout"   // the node took longer than it may
	StopFailed    StopReason = "failed"    // the run failed elsewhere
)

// WaitStopper is a NodeExecutor whose nodes can wait. Only one that also can
// be told to stop what a waiting node started may have such nodes.
type WaitStopper interface {
	// StopWaiting ends the wait of the node of ctx, which has what it left
	// in Waited.
	StopWaiting(ctx ExecutionContext, reason StopReason) error
}

// GitSyncProvider manages pipeline-as-code with git.
// Open source: no-op.
// Enterprise: syncs pipelines to/from a git repo.
type GitSyncProvider interface {
	// Enabled returns true if git sync is configured.
	Enabled() bool

	// Push exports a pipeline to the git repo.
	Push(pipelineID string) error

	// Pull imports pipelines from the git repo.
	Pull() (int, error) // returns number of pipelines imported/updated

	// WebhookHandler handles git push webhooks (auto-deploy).
	WebhookHandler() http.HandlerFunc

	// Config returns the current configuration (safe for API — no secrets).
	Config() GitSyncConfig

	// Status returns the current sync status.
	Status() GitSyncStatus
}

// GitSyncConfig is the safe-for-API git sync configuration.
type GitSyncConfig struct {
	RepoURL  string `json:"repo_url"`
	Branch   string `json:"branch"`
	Path     string `json:"path"`
	AutoSync bool   `json:"auto_sync"`
	HasToken bool   `json:"has_token"`
}

// GitSyncStatus reports the current state of git sync.
type GitSyncStatus struct {
	Enabled       bool   `json:"enabled"`
	Cloned        bool   `json:"cloned"`
	LastSync      string `json:"last_sync,omitempty"`
	LastError     string `json:"last_error,omitempty"`
	PipelineCount int    `json:"pipeline_count"`
}

// SecretProvider integrates with external secret managers.
// Open source: uses built-in AES-256-GCM encryption.
// Enterprise: delegates to HashiCorp Vault, AWS Secrets Manager, etc.
type SecretProvider interface {
	// Name returns the provider name.
	Name() string

	// GetSecret retrieves a secret by key.
	GetSecret(key string) (string, error)

	// SetSecret stores a secret.
	SetSecret(key, value string) error
}

// NotificationProvider sends alerts to external services (Slack, PagerDuty, email).
type NotificationProvider interface {
	// Name returns the provider name (e.g., "slack", "pagerduty").
	Name() string

	// Enabled returns true if notifications are configured.
	Enabled() bool

	// Send delivers a notification.
	Send(notification Notification) error
}

// Notification represents an alert to send.
type Notification struct {
	Event      string            `json:"event"`    // run.completed, run.failed, sla.breach
	Severity   string            `json:"severity"` // info, warning, critical
	Title      string            `json:"title"`
	Message    string            `json:"message"`
	PipelineID string            `json:"pipeline_id"`
	Pipeline   string            `json:"pipeline"`
	RunID      string            `json:"run_id,omitempty"`
	Extra      map[string]string `json:"extra,omitempty"`
}

// LicenseInfo describes the active license.
type LicenseInfo struct {
	Edition   string    `json:"edition"` // community, team, enterprise
	Company   string    `json:"company"`
	Users     int       `json:"users"` // max users (0 = unlimited)
	ExpiresAt time.Time `json:"expires_at"`
	Features  []string  `json:"features"` // enabled feature flags
}

// LicenseProvider validates and returns license info.
type LicenseProvider interface {
	// Validate checks the license key and returns info.
	Validate() (*LicenseInfo, error)

	// HasFeature returns true if the license includes the given feature.
	HasFeature(feature string) bool

	// Edition returns the current edition.
	Edition() string
}

// PlatformProvider handles multi-tenant SaaS platform features.
// Open source: no-op (single-tenant, no admin panel).
// Enterprise: full platform with orgs, admin, tickets, analytics.
type PlatformProvider interface {
	// Enabled returns true if platform features are available.
	Enabled() bool

	// RegisterRoutes adds platform-specific API routes (admin, signup, tickets, orgs).
	//
	// The variadic tail carries, in order: *engine.Engine for fallback
	// pipeline execution, then *crypto.Config. A provider must treat both
	// as optional and tolerate a shorter tail -- an older core passes
	// only the engine.
	//
	// The crypto config is there so a provider that stores a secret of
	// its own encrypts it with the same key core uses, rather than
	// re-deriving one from the environment and silently disagreeing.
	RegisterRoutes(r any, s any, userStore any, engine ...any)

	// StartServices starts background services (trial checker, etc).
	//
	// The variadic tail carries *engine.Engine: the engine whose recovery
	// sweep this process will run. A provider must treat it as optional
	// and tolerate an empty tail -- an older core passes only the store.
	//
	// This is the only hook every mode that runs recovery passes through,
	// and that is why the engine is here. RegisterRoutes also carries an
	// engine, but it is reached only from api.NewServer, so `--mode
	// scheduler` -- which builds a minimal health/metrics server and runs
	// the sweep -- never calls it. An extension that hangs anything
	// recovery-related off the engine and installs it only in
	// RegisterRoutes is therefore absent from the exact process doing the
	// recovering, and absent silently.
	StartServices(s any, engine ...any)

	// StopServices stops background services.
	StopServices()

	// MigrateDB runs platform-specific database migrations.
	MigrateDB(db any)
}

// TeamProvider handles team-tier features.
// Open source: no-op.
// Enterprise: RBAC, alerts config, SLA, profiling, workspaces.
type TeamProvider interface {
	// Enabled returns true if team features are available.
	Enabled() bool

	// RegisterRoutes adds team-specific API routes (workspaces, roles, alerts config, etc).
	RegisterRoutes(r any, s any)

	// PermissionMiddleware returns middleware that checks permissions (no-op in free tier).
	PermissionMiddleware(permission string) any

	// MigrateDB runs team-specific database migrations.
	MigrateDB(db any)
}

// ── Distributed Infrastructure ──

// EventBus distributes real-time events across service instances.
// Open source: in-memory channel (single process).
// Enterprise: Redis pub/sub (multi-process, multi-pod).
type EventBus interface {
	// Publish sends an event to all subscribers.
	Publish(channel string, data []byte) error

	// Subscribe listens for events on a channel pattern.
	// Returns a channel that receives messages and a close function.
	Subscribe(pattern string) (<-chan EventMessage, func(), error)

	// Close shuts down the event bus.
	Close() error
}

// EventMessage is a message received from the event bus.
type EventMessage struct {
	Channel string
	Data    []byte
}

// JobQueue manages pipeline execution jobs. The tenants whose jobs wait take
// turns, and those of one tenant are claimed in their order (ADR-052).
// The tests in extensions/queuetest say what each of them has to do.
// Open source: in-memory (runs in goroutines in the same process).
// Enterprise: Redis queue (distributed workers).
type JobQueue interface {
	// Enqueue adds a pipeline run job to the queue. It is idempotent by job ID;
	// re-enqueuing an identical job must not create another pending delivery.
	//
	// A queue that knows its workers may refuse a job that none of them can
	// run (taskruntime.Missing). What the job was for then fails at once with
	// that error, which should name what is missing. Without a refusal the job
	// waits for such a worker until its time is up.
	Enqueue(job RunJob) error

	// Dequeue atomically claims a job and blocks until one is available.
	// Returns ErrQueueClosed when the queue is shut down.
	Dequeue() (RunJob, error)

	// Ack settles exactly the claimed job ID. It must never settle another job.
	Ack(jobID string) error

	// Fail atomically releases exactly the claimed job back to the pending queue.
	// Callers must Ack jobs whose execution reached a durably terminal run state.
	Fail(jobID string, err error) error

	// Len returns the current queue length.
	Len() int

	// Close shuts down the queue.
	Close() error
}

// ProcessLocalJobQueue marks a JobQueue that lives in a single process -- the
// in-memory default. A deployment running a split role (api, scheduler or
// worker) needs a queue shared across processes so the roles reach one
// another's runs; a role whose only queue is process-local accepts runs that
// never execute. serve checks this marker (via a type assertion) to refuse that
// configuration (#1028). A shared queue -- the enterprise Redis one, say --
// does not implement it, so it is treated as shared.
type ProcessLocalJobQueue interface {
	JobQueue
	// ProcessLocal is a marker; it is present only on a process-local queue.
	ProcessLocal()
}

// CapabilityJobQueue is an optional JobQueue capability: claim only a job
// whose RequiredCapabilities the worker's satisfy, which taskruntime.Missing
// decides. advertised is called each time a job is considered, not once, so a
// worker that gains a capability while waiting (a driver installed) is offered
// matching jobs without reconnecting. Workers fall back to Dequeue on a queue without it,
// and return a job they cannot run with Fail.
type CapabilityJobQueue interface {
	DequeueForCapabilities(advertised func() []string) (RunJob, error)
}

// JobQueueRenewer is an optional JobQueue capability (check via type
// assertion, same pattern as store's optional capability interfaces):
// keeping a claimed job's transport-level claim from being treated as
// abandoned while it is genuinely still being processed.
//
// Found live: a transport whose claim has its own idle/visibility
// timeout (RedisJobQueue's default is 30s) will hand a still-in-flight
// job's claim to a different, idle consumer the instant that timeout
// elapses — Redis Streams' XAUTOCLAIM has no way to know the original
// consumer is still legitimately working, only that it has gone quiet
// for that long. The stolen-from consumer's own eventual Ack or Fail
// then fails ("job is not claimed"), since ownership already moved.
// RunPipeline and a single dynamic-expansion instance can both
// legitimately run past 30s, so this isn't a corner case.
//
// RenewClaim is a heartbeat, not a new delivery: implementations must
// not increment whatever delivery-count/attempt bookkeeping they use for
// max-deliveries enforcement, only reset the claim's own idle timer. A
// JobQueue with no such timeout concept (e.g. an in-memory one) simply
// doesn't need to implement this — nothing requires it, and a caller
// must type-assert before calling.
type JobQueueRenewer interface {
	// RenewClaim resets the currently-claimed job's idle/visibility timer.
	// A no-op, not an error, if jobID is not currently claimed by anyone
	// (it may have already been settled).
	RenewClaim(jobID string) error
}

// RunCancelBroadcaster broadcasts run-cancellation requests across engine
// instances. Engine.CancelRun can only cancel a run whose Runner lives in
// its own process; in a distributed deployment (API pods and worker pods
// sharing one store and JobQueue) the instance that receives
// POST /runs/{id}/cancel is almost never the instance executing the run.
// Without a broadcaster such cancels fail with "not found or already
// completed" while the run keeps executing on its worker.
//
// The transport is enterprise-provided, mirroring JobQueue. Wiring: every
// engine instance sets Engine.CancelBroadcaster and subscribes its transport
// to deliver received run IDs to Engine.CancelRelayedRun, which cancels
// locally-executing runs and quietly ignores the rest. Delivery is
// best-effort fan-out — publishing to every instance and letting the owner
// react avoids tracking run ownership in the transport, and a lost message
// degrades to today's behavior (the run completes), never to a wrong
// terminal status.
type RunCancelBroadcaster interface {
	// BroadcastCancel publishes a cancellation request for runID to all
	// engine instances, including the caller's own.
	BroadcastCancel(runID string) error

	// SubscribeCancels registers the handler invoked for every broadcast
	// this instance receives (typically Engine.CancelRelayedRun). Called
	// once at engine wiring time, before any broadcasts are expected;
	// implementations deliver each received run ID on a background
	// goroutine until Close.
	SubscribeCancels(handler func(runID string)) error

	// Close shuts down the broadcaster and its subscription.
	Close() error
}

// RunJob represents a pipeline execution request in the job queue.
//
// NodeID/Attempt/IdempotencyKey/FencingGeneration (Tnsor-Labs/brokoli#7)
// address the node/attempt-level durable claim record — a
// models.ExecutionAttempt, store.ExecutionAttemptStore — that a JobQueue
// delivery should be claimed against once dispatch moves from
// pipeline-level (today's RunPipelineAsync, one job per run) to node-level.
// Today's only producer, Engine.RunPipelineAsync, populates IdempotencyKey
// (set to RunID: a queued run's own ID is already a globally unique,
// stable dispatch identity) and leaves NodeID/Attempt/FencingGeneration at
// their zero values, since the outbox record it writes atomically
// alongside this job is itself pipeline-level — see
// models.ExecutionAttempt's doc comment. A future node-level dispatch path
// populates all four from the models.ExecutionAttempt it claims.
type RunJob struct {
	ID string `json:"id"`
	// Kind names a job that is not a pipeline run. Empty is a pipeline
	// run, which every job was before kinds existed. A worker hands any
	// other kind to the handler registered for it in Registry.JobHandlers;
	// the run fields (PipelineID, RunID, WorkOrder) do not apply to it, and
	// it carries its own input in Params.
	Kind       string `json:"kind,omitempty"`
	PipelineID string `json:"pipeline_id"`
	RunID      string `json:"run_id"`
	OrgID      string `json:"org_id"`
	// Tenant is for whom the job takes turns with those of others (ADR-052).
	// The engine sets it on the jobs of runs. OrgID stands for it in a job
	// without one.
	Tenant string            `json:"tenant,omitempty"`
	Params map[string]string `json:"params,omitempty"`
	// RequiredCapabilities restricts delivery to workers that satisfy every
	// listed capability (see taskruntime.Missing). Empty means any worker.
	RequiredCapabilities []string  `json:"required_capabilities,omitempty"`
	Priority             int       `json:"priority"`
	EnqueuedAt           time.Time `json:"enqueued_at"`

	// NodeID is empty for pipeline-level jobs (today's only kind).
	NodeID string `json:"node_id,omitempty"`
	// InstanceKey identifies which physical instance of NodeID this job is
	// for (ADR-017) — a dynamic-expansion item or, in the future, a
	// pagination page — mirroring models.ExecutionAttempt.InstanceKey.
	// Empty for a whole-node or whole-pipeline job.
	InstanceKey string `json:"instance_key,omitempty"`
	// Attempt mirrors models.NodeRun.Attempt / models.ExecutionAttempt.Attempt
	// — which node/instance-level execution attempt generation this job
	// belongs to. This is a durable identity used to look up and settle a
	// specific store.ExecutionAttemptStore row (ADR-017); it has nothing to
	// do with how many times the queue transport itself has (re)delivered
	// this job message — see DeliveryCount for that. A JobQueue
	// implementation must never overwrite this field on dequeue: doing so
	// once silently broke ADR-017 remote instance dispatch, since
	// WorkOrder-bearing jobs rely on Attempt surviving redelivery unchanged
	// to keep settling the correct execution_attempts row.
	Attempt int `json:"attempt,omitempty"`
	// DeliveryCount is a transport-level concept a JobQueue implementation
	// may set on Dequeue: how many times this job message has been
	// delivered (1 on first delivery, 2 on first redelivery, etc.), used
	// for poison-pill/max-deliveries bookkeeping. Deliberately a separate
	// field from Attempt (see its doc comment) — a queue is free to leave
	// this at zero if it doesn't track deliveries.
	DeliveryCount int `json:"delivery_count,omitempty"`
	// IdempotencyKey lets a redelivered job recognize it is re-processing
	// the same logical attempt rather than starting a new one.
	IdempotencyKey string `json:"idempotency_key,omitempty"`
	// FencingGeneration is the generation this job's claim was issued
	// under (models.ExecutionAttempt.FencingGeneration), used to detect a
	// stale claim after a lease was reassigned.
	FencingGeneration int64 `json:"fencing_generation,omitempty"`

	// WorkOrder (ADR-017) is the work-description envelope a remote
	// claimant needs to actually execute this instance, when NodeID/
	// InstanceKey identify one — nil for every job today, including
	// whole-pipeline jobs, which carry their work implicitly (the claiming
	// process already has the full pipeline definition via PipelineID).
	// See InstanceWorkOrder's own doc comment for scope.
	WorkOrder *InstanceWorkOrder `json:"work_order,omitempty"`
}

// WorkOrderInput is what one input port of a task gets: its rows, or a
// reference to them with a grant to read it. See the fields of the same meaning
// of InstanceWorkOrder.
type WorkOrderInput struct {
	Columns    []string         `json:"columns,omitempty"`
	Rows       []common.WireRow `json:"rows,omitempty"`
	Ref        string           `json:"ref,omitempty"`
	Capability string           `json:"capability,omitempty"`
	Format     string           `json:"format,omitempty"`
}

// InstanceWorkOrder (ADR-017, worker protocol v2 — proposed) is the
// work-description envelope a remote claimant needs to execute one
// physical instance without already having the full pipeline definition
// in hand — RFC §18.5's "worker lease" sketch (connector/runtime, input
// references, config, checkpoint, resource policy, progress endpoint,
// cancellation token), scoped to the physical work units currently dispatched
// by the engine: dynamic-expansion items and eligible source_api pagination
// pages.
//
// The rows it carries are common.WireRow, because an order goes through JSON on
// its way to the worker, and a plain map would change large whole numbers and
// bytes there.
type InstanceWorkOrder struct {
	// NodeType is the work unit's node type (e.g. "code") — a remote
	// claimant needs this to know how to interpret Script/Config, mirroring
	// models.Node.Type.
	NodeType string `json:"node_type"`
	RunID    string `json:"run_id,omitempty"`
	// Migrate describes one explicit key-range partition of a migrate node.
	// It carries connection references rather than resolved credentials; the
	// worker resolves them in the owning workspace before executing.
	Migrate *MigrateWorkOrder `json:"migrate,omitempty"`
	// Unit is one unit of a source that the worker's executor for NodeType
	// reads (UnitReader).
	Unit *UnitWorkOrder `json:"unit,omitempty"`
	// OrgID is the owning pipeline's tenant (mirrors RunJob.OrgID). Added
	// for ADR-033's task-node dispatch: a remote claimant fetching a
	// task-bundle/v2 archive needs the org to scope
	// store.TaskBundleV2Store.GetTaskBundleV2 (or the equivalent
	// fetch-by-digest HTTP call) the same way every other org-scoped
	// lookup is scoped. Every other node type dispatched so far carries
	// its work inline (Script/Config) and never needed this.
	OrgID string `json:"org_id,omitempty"`
	// Script is the node's executable script body, mirroring
	// models.Node.Config["script"].
	Script string `json:"script,omitempty"`
	// Config is the node-specific execution config. Code expansion dispatch
	// strips script/expansion metadata before populating it; source_api page
	// dispatch carries the request/response config needed to parse one page.
	Config map[string]any `json:"config,omitempty"`
	// InputColumns/InputRows carry a task node's whole input dataset
	// (ADR-033 phase 5b), as opposed to ItemColumns/ItemRow above, which
	// carry ONE expansion item. Inline like every other WorkOrder field
	// so a claimant needs no second fetch, and bounded for exactly that
	// reason: ADR-033's own follow-up list has "move large
	// InstanceWorkOrder inputs to ADR-012 references", which is what a
	// dataset too big to inline needs. Until then a task whose input
	// exceeds the cap is refused by name rather than silently producing
	// an enormous job payload.
	InputColumns []string         `json:"input_columns,omitempty"`
	InputRows    []common.WireRow `json:"input_rows,omitempty"`
	// HasInput tells a task whose input has no rows from one that no step
	// feeds. An order from an older server does not have it.
	HasInput bool `json:"has_input,omitempty"`
	// NodeInterface is the node's own ADR-032 Interface (models.Node.Interface),
	// carried alongside Config for ADR-033's task-node dispatch: a remote
	// claimant validates the task's returned value against its declared
	// output port type (ADR-032 section 10) the same way local execution
	// does, rather than trusting a remote harness's claim uncritically.
	// nil when the node carries no explicit interface -- absence is honest
	// (ADR-032 section 6), and validation is skipped rather than guessed.
	NodeInterface map[string]any `json:"node_interface,omitempty"`
	// ItemColumns/ItemRow is this instance's one-row input dataset (a
	// dynamic-expansion item).
	ItemColumns []string       `json:"item_columns,omitempty"`
	ItemRow     common.WireRow `json:"item_row,omitempty"`
	// RunParams carries the run's own params (${param.x} interpolation),
	// mirroring RunJob.Params.
	RunParams map[string]string `json:"run_params,omitempty"`
	// InputRef names the task's input dataset by content digest when it
	// was too large to inline, with InputCapability the read grant for
	// it (ADR-033 section 6). Empty means the input rides in
	// InputColumns/InputRows as before.
	//
	// A digest and a grant, never a URL: the reference is opaque and the
	// claimant can do nothing with it except present the capability to
	// the control plane, which is what "references are capabilities, not
	// locations" means in practice.
	InputRef        string `json:"input_ref,omitempty"`
	InputCapability string `json:"input_capability,omitempty"`
	// InputFormat is the artifact.DatasetRef format of what InputRef names.
	// Empty is a task's NDJSON, the only form before workers had
	// models.FeatureTaskTables: only a job that requires it may name another.
	InputFormat string `json:"input_format,omitempty"`
	// InputPorts is the input of each port of a task whose edges name them.
	// The fields for a single input are then empty. A worker from before it
	// would run the task without input, so the job requires
	// models.FeatureTaskPortsV1.
	InputPorts map[string]WorkOrderInput `json:"input_ports,omitempty"`
	// ControlPlaneURL is where the claimant presents its capabilities.
	// Set only when a capability accompanies this order.
	ControlPlaneURL string `json:"control_plane_url,omitempty"`
	// CapabilityAttempt is the attempt the accompanying capabilities are
	// bound to, and so the attempt the fetch URL must name.
	//
	// Carried here rather than added to this function's parameters
	// because a capability without the attempt it was minted for cannot
	// be presented at all -- the two travel together or neither is
	// usable. It is also why an older claimant, which sends no
	// capability, needs none of this.
	CapabilityAttempt int `json:"capability_attempt,omitempty"`
	// CapabilityInstance is the item the capabilities are bound to, for
	// the same reason. Empty when they belong to the node's own attempt.
	CapabilityInstance string `json:"capability_instance,omitempty"`
	// OutputCapability is an attempt-scoped WRITE grant, present only
	// when the node declares an output kind whose bytes go to the blob
	// store (artifact, or a collection containing one).
	//
	// It names no object, and cannot: an object's id here is its content
	// digest, so it is unknowable until the task has produced the bytes,
	// and a collection port becomes one stored object per item -- a count
	// the task itself decides at runtime. So the grant is bound to this
	// attempt and this direction instead, and the server assigns each id.
	//
	// Absent for a task whose outputs are all scalars or datasets: those
	// travel in the result document and need no store at all. Handing out
	// a write grant that nothing will use would widen the blast radius of
	// a compromised worker for no gain.
	OutputCapability string `json:"output_capability,omitempty"`
	// TypedParams carries the run's resolved ADR-032 section 7 declared
	// parameters. RunParams cannot carry them: its values are strings, so
	// a declared float would arrive as "0.9" -- a wrong type rather than a
	// missing one. Additive and omitempty, so an older claimant ignores it
	// and reads RunParams exactly as before.
	TypedParams map[string]any `json:"typed_params,omitempty"`
	// TimeoutSeconds bounds this instance's execution — mirrors
	// executeExpansionInstance's timeoutSec parameter, and is what a
	// remote claimant's own lease duration should be derived from (see
	// that function's claim-duration comment).
	TimeoutSeconds int `json:"timeout_seconds,omitempty"`
	// Secrets are the credentials that the run put into this order, such as
	// one that the script names as ${secret.token}. The worker masks them in
	// what it reports. A value that is nowhere else in the order is not here.
	Secrets []string `json:"secrets,omitempty"`
	// LogAs begins each line of the script's output in the run's log. Without
	// it the worker logs none: the order is from a server that does not name
	// the secrets in it.
	LogAs string `json:"log_as,omitempty"`

	// SourceURL/SourceType/PageURL/PageParams describe one source_api page.
	// They are populated only when NodeType is "source_api"; code expansion
	// WorkOrders continue to use ItemColumns/ItemRow above. PageParams are
	// merged with the source node's configured params by the worker.
	//
	// When the node's Config names a conn_id, the page carries the
	// connection by reference, never its credentials (#753): Config is the
	// node's config before connection resolution, SourceURL is empty, and
	// the worker resolves the connection itself within WorkspaceID. A
	// worker that predates this finds no SourceURL and fails the page,
	// rather than fetching without the credentials.
	SourceURL  string            `json:"source_url,omitempty"`
	SourceType string            `json:"source_type,omitempty"`
	PageURL    string            `json:"page_url,omitempty"`
	PageParams map[string]string `json:"page_params,omitempty"`
	// PageNumber is the page's place in the order they are read, from 1.
	PageNumber int `json:"page_number,omitempty"`
	// WorkspaceID is the owning pipeline's workspace: the scope a worker
	// resolves a conn_id in, the one the dispatcher would have used.
	WorkspaceID string `json:"workspace_id,omitempty"`
}

// UnitWorkOrder is a unit, and what its worker needs of the plan and of the
// run it is from. The work order's Config is the node's as it was written:
// the worker resolves its ${...} references and its connection, so no secret
// is on the queue.
type UnitWorkOrder struct {
	Unit      Unit           `json:"unit"`
	State     map[string]any `json:"state"`
	NextState map[string]any `json:"next_state"`
	NodeName  string         `json:"node_name,omitempty"`

	// What the references resolve to, besides stored variables and the work
	// order's RunParams.
	RunStartedAt  time.Time  `json:"run_started_at"`
	IntervalStart *time.Time `json:"interval_start,omitempty"`
	IntervalEnd   *time.Time `json:"interval_end,omitempty"`
}

// UnmarshalJSON keeps every number of the unit's params and of the cursors as
// its text, a json.Number. They go back to the plugin as they came: as a
// float64, one past 2^53 would name another page or position.
func (o *UnitWorkOrder) UnmarshalJSON(data []byte) error {
	type plain UnitWorkOrder
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	return dec.Decode((*plain)(o))
}

// MigrateWorkOrder is the credential-free payload for one migrate partition.
type MigrateWorkOrder struct {
	SourceConnID string `json:"source_conn_id,omitempty"`
	DestConnID   string `json:"dest_conn_id,omitempty"`
	// Query is the source query with its ${param.x} references, and
	// QueryValues what they stand for: the worker binds them. A worker that
	// predates this looks for source_query, finds none, and fails the
	// partition rather than reading it without the parameters.
	Query       string            `json:"query"`
	QueryValues map[string]string `json:"query_values,omitempty"`
	DestTable   string            `json:"dest_table"`
	// Dialect overrides the one of the destination's connection.
	Dialect        string         `json:"dialect,omitempty"`
	DedupPolicy    string         `json:"dedup_policy,omitempty"`
	RouteRejects   bool           `json:"route_rejects,omitempty"`
	Mode           string         `json:"mode,omitempty"`
	KeyColumns     []string       `json:"key_columns,omitempty"`
	ChunkSize      int            `json:"chunk_size,omitempty"`
	Partition      map[string]any `json:"partition"`
	PartitionIndex int            `json:"partition_index"`
}

// ErrQueueClosed is returned by Dequeue when the queue is shut down.
var ErrQueueClosed = fmt.Errorf("queue closed")

// ErrJobNotClaimed is returned when settling a job that this queue has not claimed.
var ErrJobNotClaimed = fmt.Errorf("job not claimed")

// ErrJobConflict is returned when a job ID is reused with different content.
var ErrJobConflict = fmt.Errorf("job ID already exists with different content")

// ── Column Lineage, Data Contracts, PII Detection, OpenLineage ──

// ColumnLineage tracks column-level data flow through pipelines.
type ColumnLineage struct {
	SourcePipeline string `json:"source_pipeline"`
	SourceNode     string `json:"source_node"`
	SourceColumn   string `json:"source_column"`
	TargetPipeline string `json:"target_pipeline"`
	TargetNode     string `json:"target_node"`
	TargetColumn   string `json:"target_column"`
	Transform      string `json:"transform,omitempty"` // "passthrough", "derived", "aggregated"
}

// DataContract defines expected schema and constraints for a pipeline output.
type DataContract struct {
	PipelineID  string           `json:"pipeline_id"`
	NodeID      string           `json:"node_id,omitempty"` // empty = final output
	Columns     []ContractColumn `json:"columns"`
	MinRows     int              `json:"min_rows,omitempty"`
	MaxRows     int              `json:"max_rows,omitempty"`
	Owner       string           `json:"owner,omitempty"`
	Description string           `json:"description,omitempty"`
}

// ContractColumn defines a column constraint within a data contract.
type ContractColumn struct {
	Name       string  `json:"name"`
	Type       string  `json:"type"`                   // string, number, boolean
	Required   bool    `json:"required"`               // must exist in output
	NotNull    bool    `json:"not_null"`               // no null values allowed
	Unique     bool    `json:"unique,omitempty"`       // all values unique
	MaxNullPct float64 `json:"max_null_pct,omitempty"` // max null percentage (0-100)
}

// ContractViolation records a contract breach.
type ContractViolation struct {
	Column   string `json:"column"`
	Rule     string `json:"rule"` // required, not_null, unique, type, null_pct
	Expected string `json:"expected"`
	Actual   string `json:"actual"`
	Severity string `json:"severity"` // warning, error
}

// PIIDetection represents a detected PII field.
type PIIDetection struct {
	Column      string  `json:"column"`
	PIIType     string  `json:"pii_type"`     // email, phone, ssn, ip_address, credit_card, name
	Confidence  float64 `json:"confidence"`   // 0.0-1.0
	SampleCount int     `json:"sample_count"` // how many samples matched
}

// DataContractProvider validates data contracts.
type DataContractProvider interface {
	Validate(contract DataContract, columns []string, rows []map[string]any) []ContractViolation
}

// PIIDetector scans data for PII.
type PIIDetector interface {
	Scan(columns []string, rows []map[string]any, sampleSize int) []PIIDetection
}

// LineageDataset is one external dataset a run read or wrote.
//
// Namespace is left to the emitter, which knows the deployment's
// catalogue naming; this carries only what the engine can know.
type LineageDataset struct {
	// ID is the stable asset identifier, "file:/path" or "table:db.table".
	ID string
	// Type is "file", "table" or "api".
	Type string
	// Name is the display name: a filename, a table name, a URL.
	Name string
}

// OpenLineageEmitter sends lineage events to an OpenLineage-compatible endpoint.
//
// Every method takes the datasets the run reads and writes. They used to
// take only identifiers, so an implementation had nothing to put in
// OpenLineage's inputs and outputs -- the two fields the format exists
// for. An event without them tells a catalogue that a job ran and
// nothing about lineage.
type OpenLineageEmitter interface {
	EmitRunStart(pipelineID, pipelineName, runID string, inputs, outputs []LineageDataset) error
	EmitRunComplete(pipelineID, pipelineName, runID string, durationMs int64, inputs, outputs []LineageDataset) error
	EmitRunFail(pipelineID, pipelineName, runID string, err string, inputs, outputs []LineageDataset) error
}

// JobHandler runs one job of a kind a distribution registers in
// Registry.JobHandlers.
//
// A nil error acknowledges the job, which settles it for good: a handler
// reports its own outcome, failure included, wherever its kind keeps it.
// An error means the job could not be handled at all (its input could not
// be fetched, say) and returns it to the queue for another delivery,
// bounded by the queue's delivery limit.
type JobHandler func(ctx context.Context, job RunJob) error
