package store

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"strings"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/pkg/taskruntime"
	"github.com/Tnsor-Labs/brokoli/pkg/tenancy"
)

// nonTerminalRunStatusFilter is the SQL fragment (valid in both the SQLite
// and PostgreSQL dialects this package targets) selecting only non-terminal
// runs, shared verbatim by SQLiteStore.ListNonTerminalRuns and
// PostgresStore.ListNonTerminalRuns so the terminal-status set only needs
// keeping in sync with engine's private isTerminalRunStatus (which store
// cannot import) in one place.
// 'waiting' is also excluded even though it is non-terminal: a parked
// run (#399) is the wait watcher's to wake or time out, and recovery or
// startup redispatch treating it as interrupted work would re-run a run
// that is deliberately, durably paused.
const nonTerminalRunStatusFilter = `status NOT IN ('success','failed','cancelled','blocked','waiting')`

// PageParams holds pagination parameters.
type PageParams struct {
	Page     int // 1-based
	PageSize int // items per page
}

// PageResult holds paginated results with metadata.
type PageResult struct {
	Total    int `json:"total"`
	Page     int `json:"page"`
	PageSize int `json:"page_size"`
	Pages    int `json:"pages"`
	Items    any `json:"items"`
}

// CursorResult holds cursor-based pagination results.
// No COUNT query needed — uses UUIDv7 for efficient keyset pagination.
type CursorResult struct {
	Items   any    `json:"items"`
	HasNext bool   `json:"has_next"`
	Cursor  string `json:"cursor,omitempty"` // ID of last item — pass as ?after= for next page
	Limit   int    `json:"limit"`
}

// PendingRunClaimer atomically transitions an accepted run into execution.
// Implementations must return claimed=false when the run is missing, belongs
// to another pipeline, or is no longer pending.
type PendingRunClaimer interface {
	ClaimPendingRun(runID, pipelineID string, startedAt time.Time, traceID string) (claimed bool, err error)
}

// PendingRunCanceller is an optional store capability (check via type
// assertion, same pattern as PendingRunClaimer): atomically cancel a run
// only while it is still pending — the compare-and-swap mirror image of
// ClaimPendingRun. The conditional write is what makes cancel-vs-claim
// race-free: both sides are UPDATE ... WHERE status='pending', so exactly
// one of "worker claims the run" and "cancel marks it cancelled" wins, and
// the loser observes it lost.
type PendingRunCanceller interface {
	// CancelPendingRun transitions runID from pending to cancelled.
	// Returns false with a nil error when the run was not pending —
	// already claimed, already terminal, or missing.
	CancelPendingRun(runID string, finishedAt time.Time) (cancelled bool, err error)
}

// ParkedWaitReader is an optional store capability (type-assert): what a
// parked run waits for, or nil if it does not wait.
type ParkedWaitReader interface {
	GetParkedWait(runID string) (*models.ParkedWait, error)
}

// WaitingRunCanceller is an optional store capability (type-assert): cancel
// a run parked at a wait node. A parked run has no Runner to deliver a
// cancel to, and the cancel-intent flag is only honoured by a Runner, so
// without this a waiting run could not be cancelled at all. Conditional on
// status waiting, the mirror of ClaimWaitingRun: exactly one of "the
// watcher wakes it" and "cancel marks it cancelled" wins.
type WaitingRunCanceller interface {
	// CancelWaitingRun transitions runID from waiting to cancelled. Returns
	// false with a nil error when the run was not waiting.
	CancelWaitingRun(runID string, finishedAt time.Time) (cancelled bool, err error)
}

// RunCancelRequester is an optional store capability (type-assert, same
// pattern as PendingRunClaimer): durably record that cancellation of a run
// was requested, before any of the acting halves of a cancel (local ctx
// cancel, pending compare-and-swap, relay broadcast) happen. The acting
// half can be lost — a broadcast is fire-and-forget, a process can die
// mid-cancel — but this row write cannot: the Runner re-checks the flag at
// every wave boundary and recovery honors it when closing out a run with
// no recoverable path, so the cancel still converges.
type RunCancelRequester interface {
	// RequestRunCancel sets the durable cancel flag on runID. Returns
	// false with a nil error when the run is already terminal or missing
	// (nothing left to cancel).
	RequestRunCancel(runID string) (requested bool, err error)
}

// ChildRunStore is an optional store capability (type-assert): look up the
// runs a `call` node started (ADR-050 phase 3), by the parent run and node.
// A `call` node's parent finds its child on resume with ChildRun, and the
// cancel cascade finds every child of a run with ChildRunIDs.
type ChildRunStore interface {
	// ChildRun returns the one run the parent's call node started, or nil
	// when none exists yet. Only id, status and finish time are loaded.
	ChildRun(parentRunID, parentNodeID string) (*models.Run, error)
	// ChildRunIDs returns the ids of every run the parent run started.
	ChildRunIDs(parentRunID string) ([]string, error)
}

// LogBatchAppender is an optional store capability (type-assert): store
// several log entries in one transaction. A running run's nodes log
// concurrently, and one transaction per line is most of what a log write
// costs. Callers fall back to AppendLog per entry without it.
type LogBatchAppender interface {
	// AppendLogs stores every entry or none of them, in order.
	AppendLogs(entries []*models.LogEntry) error
}

// RunCancelRequestReader is the read half of RunCancelRequester, separate so
// that a store implementing that interface keeps satisfying it. A running
// run polls the flag every wave and every few seconds; this reads one
// column where GetRun also loads every node run. Callers fall back to
// GetRun when a store does not implement it.
type RunCancelRequestReader interface {
	// RunCancelRequested reports the durable cancel flag on runID. A
	// missing run is an error, as GetRun's is.
	RunCancelRequested(runID string) (bool, error)
}

// ExecutionAttemptStore provides durable claim/lease operations over
// models.ExecutionAttempt rows — the outbox/intent record and
// compare-and-swap claim contract described by Tnsor-Labs/brokoli#7,
// extending PendingRunClaimer's run-level CAS pattern to
// (run_id, node_id, attempt) granularity. Implemented by both SQLiteStore
// and PostgresStore; callers type-assert against it the same way
// engine.Engine.ExecuteQueuedRun already does for PendingRunClaimer, since
// it is a capability of the concrete store rather than a requirement every
// Store implementation must satisfy.
// instanceKey (ADR-017) identifies which physical instance of nodeID a
// call targets — empty for a whole-node/whole-pipeline claim, matching
// models.ExecutionAttempt.InstanceKey. Every method below takes it as an
// explicit parameter (rather than overloading nodeID or attempt) so a
// caller that has never heard of instances — every caller before ADR-017 —
// keeps working unchanged by simply passing "".
// ErrUnsupported reports that a store implementation cannot perform an
// operation at all, as opposed to performing it and finding nothing.
//
// The distinction matters because the two are indistinguishable at a call
// site otherwise, and they call for opposite responses. A worker running
// against an HTTP-backed store implements the subset a worker needs and
// refuses the rest; when one of those refusals reached
// ConnectionResolver, the operator was told `conn_id "x" not found`, which
// is a sentence about their data describing a property of their
// deployment. Wrapping this lets a caller say which happened.
//
// An implementation that cannot perform an operation should return an
// error wrapping this. A caller that treats "absent" as recoverable must
// check for it before doing so.
var ErrUnsupported = errors.New("operation not supported by this store")

// ErrCredentialsUnresolved marks a connection lookup that found the
// connection but could not resolve its credentials: a store that resolves
// on another process's behalf (a control plane answering a worker) and
// whose reference or decryption failed there. The error's text carries the
// reason.
//
// It is neither "absent" nor ErrUnsupported. A caller that treats a missing
// connection as recoverable, because a node may carry inline fields, must
// not treat this one so: the node would run without the credentials it
// names and fail somewhere that no longer says why.
var ErrCredentialsUnresolved = errors.New("connection credentials could not be resolved")

// InstanceAttemptStore records a locally run mapped item's bookkeeping in
// two transactions instead of six separate writes: StartInstanceAttempt
// writes its instance row and starts its execution attempt;
// SettleInstanceAttempt records its outcome on both. The checks (the claim's
// compare-and-swap, the fencing generation on settle) are exactly the
// separate methods'; only the commits are fewer. Each item paid a commit per statement, and with a
// node mapped over many items those commits were most of the item's cost
// (#967 benchmark). Optional: a store without it gets the separate calls.
type InstanceAttemptStore interface {
	// StartInstanceAttempt inserts ei and starts a, like StartAttemptTx.
	// claimed is false when the claim found the attempt already claimed or terminal;
	// what was written before a refused claim is kept, as with the separate
	// calls.
	StartInstanceAttempt(ei *models.ExpansionInstance, a *models.ExecutionAttempt, claimedBy string, lease time.Duration) (generation int64, claimed bool, err error)
	// SettleInstanceAttempt updates ei and settles its attempt (ei.RunID,
	// ei.NodeID, instanceKey, ei.NodeAttempt) at generation: completed
	// when ei succeeded, failed with ei.Error otherwise. A settle refused
	// by its fencing check does not undo the instance update; each error is
	// returned on its own.
	SettleInstanceAttempt(ei *models.ExpansionInstance, instanceKey string, generation int64) (instanceErr, attemptErr error)
}

type ExecutionAttemptStore interface {
	// CreateExecutionAttemptTx inserts the durable outbox/intent record for
	// an attempt inside an existing transaction (via WithTx), so it commits
	// atomically alongside CreateRunTx/AppendEventTx. Must be idempotent:
	// re-creating a row that already exists at
	// (run_id, node_id, instance_key, attempt) is a no-op, not an error —
	// duplicate outbox writes from a redelivered dispatch must be safe.
	CreateExecutionAttemptTx(tx *sql.Tx, a *models.ExecutionAttempt) error

	// ClaimAttempt atomically transitions an attempt into claimed by
	// claimedBy, incrementing FencingGeneration, and returns the new
	// generation. It only succeeds (ok=true) if the attempt is currently
	// queued or its previous lease has expired; claiming an already
	// in-flight (live-leased) or already-terminal (completed/failed)
	// attempt returns ok=false with no error and no state change — the
	// documented no-op duplicate-delivery contract.
	ClaimAttempt(runID, nodeID, instanceKey string, attempt int, claimedBy string, leaseDuration time.Duration) (fencingGeneration int64, ok bool, err error)

	// RenewLease extends the lease of an attempt the caller currently holds,
	// verified by fencingGeneration. Returns ok=false (no error) if the
	// caller's fencing generation is stale, meaning another worker already
	// reclaimed the attempt after the lease lapsed.
	RenewLease(runID, nodeID, instanceKey string, attempt int, claimedBy string, fencingGeneration int64, leaseDuration time.Duration) (ok bool, err error)

	// StartAttemptTx creates an attempt that claimedBy holds and has started,
	// or takes one that is there already under the rules of ClaimAttempt.
	// It is part of the transaction that records what is started. claimed is
	// false, without an error, when the attempt has ended or is held.
	StartAttemptTx(tx *sql.Tx, a *models.ExecutionAttempt, claimedBy string, lease time.Duration) (generation int64, claimed bool, err error)

	// SettleAttemptTx is CompleteAttempt or FailAttempt, by the status to, in
	// the transaction that records the outcome. When the generation refuses it,
	// the error is no failure of the transaction, which can go on.
	SettleAttemptTx(tx *sql.Tx, runID, nodeID, instanceKey string, attempt int, generation int64, to models.AttemptStatus, errMsg string) error

	// CompleteAttempt marks an attempt completed, fencing-checked. Settling
	// an attempt that is already completed is a no-op success (safe
	// duplicate delivery); a fencing-generation mismatch against a
	// non-terminal attempt returns an error.
	CompleteAttempt(runID, nodeID, instanceKey string, attempt int, fencingGeneration int64) error

	// FailAttempt marks an attempt failed, fencing-checked, with the same
	// no-op-on-duplicate and error-on-fencing-mismatch semantics as
	// CompleteAttempt.
	FailAttempt(runID, nodeID, instanceKey string, attempt int, fencingGeneration int64, errMsg string) error

	// ReopenAttempts makes the attempts of a run's nodes and items claimable
	// again, for a run that begins again from the start. Whoever held one
	// before cannot change it any more. An attempt that is held now stays as
	// it is.
	ReopenAttempts(runID string) error

	// GetExecutionAttempt returns the current durable state of one attempt.
	GetExecutionAttempt(runID, nodeID, instanceKey string, attempt int) (*models.ExecutionAttempt, error)

	// ListExecutionAttemptsByRun returns every execution_attempts row for a
	// run — across every node_id (including the pipeline-level row, where
	// node_id is empty), every instance_key, and every status — ordered by
	// (node_id, instance_key, attempt). Unlike GetExecutionAttempt, which
	// requires already knowing the exact key to look up, this is the
	// enumeration startup recovery (Tnsor-Labs/brokoli#9) needs to find
	// every attempt belonging to a run so it can check each one's lease
	// state without guessing which node IDs, instance keys, and attempt
	// numbers exist.
	ListExecutionAttemptsByRun(runID string) ([]models.ExecutionAttempt, error)
}

// ExpansionInstanceStore provides durable per-item execution tracking for
// dynamic-expansion `code` nodes (Tnsor-Labs/brokoli#31 — the `expansion`
// config block compiled by brokoli-sdk's `_TaskWrapper.expand()`). See
// models.ExpansionInstance's doc comment for why this is a separate table
// rather than reusing NodeRun's or ExecutionAttempt's (node_id, attempt)
// keying: both already use "attempt" as the node-level retry counter, and
// overloading it with per-item identity would corrupt engine.ProjectRun's
// replay and engine/recovery.go's outcome determination for every OTHER
// node type. Implemented by both SQLiteStore and PostgresStore; callers
// type-assert against it (same pattern as ExecutionAttemptStore/
// PendingRunClaimer) since it's a capability of the concrete store, not a
// requirement every Store implementation must satisfy — a store that
// doesn't implement it simply doesn't get per-item durability, without
// blocking expansion execution itself.
type ExpansionInstanceStore interface {
	// CreateExpansionInstance inserts the row for one item's execution
	// attempt, before that item's script runs.
	CreateExpansionInstance(ei *models.ExpansionInstance) error

	// UpdateExpansionInstance persists the outcome (status/row count/
	// duration/error) of an item's execution attempt, keyed by ei.ID.
	UpdateExpansionInstance(ei *models.ExpansionInstance) error

	// ListExpansionInstancesByRun returns every expansion_instances row for
	// a run, across every expansion node and every item, ordered by
	// (node_id, node_attempt, instance_index).
	ListExpansionInstancesByRun(runID string) ([]models.ExpansionInstance, error)
}

const maxPageSize = 100

// NewPageParams creates validated pagination parameters.
// Defaults: page=1, page_size=25. Max page_size=100.
func NewPageParams(page, pageSize int) PageParams {
	if page < 1 {
		page = 1
	}
	if pageSize < 1 {
		pageSize = 25
	}
	pageSize = min(pageSize, maxPageSize)
	return PageParams{Page: page, PageSize: pageSize}
}

// Offset returns the zero-based offset for SQL queries.
func (p PageParams) Offset() int {
	return (p.Page - 1) * p.PageSize
}

// Limit returns the page size (alias for clarity in SQL queries).
func (p PageParams) Limit() int {
	return p.PageSize
}

// NewPageResult creates a PageResult from a total count and items slice.
func NewPageResult(items any, total int, params PageParams) PageResult {
	pages := int(math.Ceil(float64(total) / float64(params.PageSize)))
	return PageResult{
		Total:    total,
		Page:     params.Page,
		PageSize: params.PageSize,
		Pages:    pages,
		Items:    items,
	}
}

// DLQEntry represents a dead letter queue entry for a failed run.
//
// NodeID, NodeName and Payload are empty on every entry a run leaves. They
// stay for entries that something else put in the table.
type DLQEntry struct {
	ID           string `json:"id"`
	PipelineID   string `json:"pipeline_id"`
	PipelineName string `json:"pipeline_name,omitempty"` // resolved by ListDLQByOrg
	RunID        string `json:"run_id"`
	Error        string `json:"error"`
	NodeID       string `json:"node_id"`
	NodeName     string `json:"node_name"`
	Payload      string `json:"payload"`
	CreatedAt    string `json:"created_at"`
	Resolved     bool   `json:"resolved"`
	ResolvedAt   string `json:"resolved_at,omitempty"`
}

// PipelineVersion represents a saved version of a pipeline.
type PipelineVersion struct {
	Version   int    `json:"version"`
	Message   string `json:"message"`
	CreatedAt string `json:"created_at"`
}

// CalendarDay aggregates run statuses for a single day.
// CalendarDay is one day of run counts.
//
// The day is a UTC calendar day, and the two dialects used to disagree
// about that: SQLite grouped by the UTC date text while Postgres used
// date(started_at) on a TIMESTAMPTZ, which converts to the session's
// TimeZone. They also covered different windows -- SQLite from midnight
// N days ago, Postgres a rolling N*24 hours -- so the same request
// returned different answers depending on the backend. Both are now
// exactly `days` UTC calendar days ending today (#611).
type CalendarDay struct {
	Date    string `json:"date"` // YYYY-MM-DD, UTC
	Total   int    `json:"total"`
	Success int    `json:"success"`
	Failed  int    `json:"failed"`
	Running int    `json:"running"`
}

// Store defines the persistence interface for Brokoli.
// Implementations must be safe for concurrent use.
// Store is the full persistence contract. It is a composition of the
// focused capability interfaces below (ADR-015): a new capability — the
// physical execution plan next — is added as its own interface and
// embedded here, instead of appending to a single hundred-method
// declaration that force-breaks every hand-written implementation on
// each change. Callers that need only one capability should accept the
// narrow interface (e.g. take a store.AlertStore, not a store.Store).
//
// Every concrete implementation (SQLiteStore, PostgresStore, the EE
// APIStore) satisfies the whole set, so composing changes nothing for
// them; it only gives narrow consumers a smaller surface to depend on.
type Store interface {
	// Tenancy (ADR-049). TenancyOwner answers the organization and
	// workspace of one row of a registered resource; the scoped variants
	// keep a list to what a tenancy.Scope lists. Handlers reach these
	// through store.Scoped, not directly.
	TenancyOwner(resource, id string) (orgID, workspaceID string, err error)
	ListRunIDsStartedByIn(scope tenancy.Scope, userID string, limit int) ([]string, error)
	CountUnreadAlertsIn(scope tenancy.Scope, userID string) (int, error)
	MarkAllAlertsReadIn(scope tenancy.Scope, userID string) error
	PurgeRunsIn(scope tenancy.Scope, days int) ([]string, error)
	GetRunCalendarIn(scope tenancy.Scope, days int) ([]CalendarDay, error)
	ListDLQIn(scope tenancy.Scope, includeResolved bool, limit int) ([]DLQEntry, error)

	PipelineStore
	RunStore
	NodeRunStore
	RunEventStore
	LogStore
	PreviewStore
	VersionStore
	ConnectionStore
	VariableStore
	WorkspaceStore
	APITokenStore
	NodeProfileStore
	CalendarStore
	SettingsStore
	RoleStore
	LoginAttemptStore
	TxStore
	DLQStore
	CountStore
	MaintenanceStore
	AlertStore
	TemplateStore
	LifecycleStore
}

// PhysicalPlanStore persists the physical execution plan decided for a
// run (ADR-015, #90 M2): the planner's snapshot as-of-run-time, so
// recovery and audit read the plan that was actually used rather than
// recomputing one that could differ after code, connector, or policy
// changes.
//
// It is an OPTIONAL capability, deliberately not embedded in Store — the
// same shape as ExecutionAttemptStore. Core's SQLite/Postgres backends
// implement it; callers reach it by type-asserting the Store they hold
// (`if pp, ok := s.(store.PhysicalPlanStore); ok`). This lets a
// hand-written implementation that doesn't persist plans yet (the EE
// APIStore) keep satisfying Store, and opt into the capability when it's
// ready rather than being force-broken the moment the method lands.
// Rows cascade with their run, so retention is automatic via run-purge.
type PhysicalPlanStore interface {
	SaveRunPlan(runID, planJSON string) error
	GetRunPlan(runID string) (string, error)
}

// PhysicalInstanceStore persists the physical instances a run executed
// (ADR-015 point 3, #90 M3): the authoritative per-instance record, with
// its own durable identity keyed by (run_id, instance_key), rather than
// a projection recomputed from node_runs each read. This is the record
// dispatch will later lease and fence against.
//
// Optional capability, not embedded in Store (same shape as
// ExecutionAttemptStore / PhysicalPlanStore): core backends implement
// it, callers reach it by type assertion, and a hand-written store that
// hasn't adopted it keeps satisfying Store. Rows cascade with their run.
type PhysicalInstanceStore interface {
	// SavePhysicalInstances upserts a run's instances by (run_id,
	// instance_key), so re-saving a run (a resume) refreshes rather than
	// duplicates.
	SavePhysicalInstances(runID string, instances []models.PhysicalInstance) error
	ListPhysicalInstances(runID string) ([]models.PhysicalInstance, error)
}

// PipelineStore persists authored pipelines and answers dependency-graph
// queries over them.
type PipelineStore interface {
	CreatePipeline(p *models.Pipeline) error
	GetPipeline(id string) (*models.Pipeline, error)
	ListPipelines() ([]models.Pipeline, error)
	ListPipelinesByWorkspace(workspaceID string) ([]models.Pipeline, error)
	ListPipelinesByOrg(orgID string) ([]models.Pipeline, error)
	ListPipelinesByOrgPaged(orgID string, limit, offset int) ([]models.Pipeline, int, error)
	ListPipelinesByOrgCursor(orgID string, afterID string, limit int) ([]models.Pipeline, bool, error)
	// ListPipelinesByOrgAndWorkspace and its cursor form are what the UI
	// reads. The org-only forms above stay org-wide on purpose: a plan
	// limit counts an organization's pipelines wherever they sit, so
	// narrowing them would undercount a quota. What a person sees in a
	// workspace is a different question, and these answer it.
	ListPipelinesByOrgAndWorkspace(orgID, workspaceID string) ([]models.Pipeline, error)
	ListPipelinesByOrgAndWorkspaceCursor(orgID, workspaceID, afterID string, limit int) ([]models.Pipeline, bool, error)
	// ListPipelineOutlines and ListPipelineOutlinesIn list pipelines without
	// their graphs: every one on the server, for the scheduler, and those of
	// one workspace. Prefer them to the lists above, which read every node
	// of every pipeline, unless the nodes are what you need.
	ListPipelineOutlines() ([]PipelineOutline, error)
	ListPipelineOutlinesIn(orgID, workspaceID string) ([]PipelineOutline, error)
	// PipelinePage is one page of those, in the order and with the filters of the
	// query. The database does the work, so a list of any length costs a client
	// one page.
	PipelinePage(orgID, workspaceID string, q PipelineQuery) (PipelinePage, error)
	PipelineNames(orgID, workspaceID string) (map[string]string, error)
	UpdatePipeline(p *models.Pipeline) error
	// UpdatePipelineTx runs inside an existing transaction; for atomic cascades/decouples.
	UpdatePipelineTx(tx *sql.Tx, p *models.Pipeline) error
	// DeleteNodeWatermark forgets an incremental node's high-water mark, so
	// the next run reads its source from the start again (a backfill).
	DeleteNodeWatermark(pipelineID, nodeID string) error
	DeletePipeline(id string) error
	// DeletePipelineTx runs inside an existing transaction; for atomic cascade deletes.
	DeletePipelineTx(tx *sql.Tx, id string) error
	// GetPipelineByPipelineID matches pipeline_id on its own. pipeline_id
	// is unique only within a workspace, so it may match any of several;
	// scope it with GetPipelineByPipelineIDInWorkspace.
	GetPipelineByPipelineID(pipelineID string) (*models.Pipeline, error)
	// GetPipelineByPipelineIDInOrg finds the organization's pipeline with
	// this pipeline_id. Two workspaces may each have one, and then it
	// answers ErrAmbiguousPipelineID rather than picking either.
	GetPipelineByPipelineIDInOrg(orgID, pipelineID string) (*models.Pipeline, error)
	// GetPipelineByPipelineIDInWorkspace finds the pipeline with this
	// pipeline_id in one workspace, where it is unique.
	GetPipelineByPipelineIDInWorkspace(orgID, workspaceID, pipelineID string) (*models.Pipeline, error)
	// ListPipelineDepsByOrg returns a lightweight projection of every pipeline in the given org,
	// carrying only the fields needed for dependency-graph operations. Use this for cycle
	// detection, save-time validation, reverse-lookup, and the /dependency-graph endpoint —
	// it's a single query and skips loading multi-KB nodes/edges JSON blobs.
	ListPipelineDepsByOrg(orgID string) ([]models.PipelineDepSummary, error)
	// ListDependentsByOrg is ListPipelineDepsByOrg without the pipelines that depend on no
	// other. Every run that ends asks which pipelines it starts, and most start none.
	ListDependentsByOrg(orgID string) ([]models.PipelineDepSummary, error)
}

// RunStore persists pipeline runs and the queries recovery and the
// dependency gate need over them.
type RunStore interface {
	// GetLatestRunsByPipelineIDs returns the most recent run per pipeline ID in
	// a single query, without those that were skipped because of another run or
	// wait for their turn.
	// Used by the dependency gate check to fold an O(N) loop of ListRunsByPipeline calls into O(1).
	GetLatestRunsByPipelineIDs(ids []string) (map[string]*models.Run, error)
	// ListRecentRunsByPipelineIDs is ListRunsByPipeline for many pipelines
	// in one query: up to perPipeline runs of each, in the same order. A
	// pipeline without runs is not in the map.
	ListRecentRunsByPipelineIDs(ids []string, perPipeline int) (map[string][]models.Run, error)

	CreateRun(r *models.Run) error
	// CreateRunTx runs inside an existing transaction; used by
	// RunPipelineAsync's dispatch outbox (Tnsor-Labs/brokoli#7) to commit the
	// run row, its run.created event, and its execution-attempt outbox
	// record atomically. See store.ExecutionAttemptStore.
	CreateRunTx(tx *sql.Tx, r *models.Run) error
	GetRun(id string) (*models.Run, error)
	ListRunsByPipeline(pipelineID string, limit int) ([]models.Run, error)
	// ListRunsByPipelineCursor walks run history by keyset, newest first,
	// using the run ID as the cursor. Pass an empty afterID for the first
	// page and the last returned ID for each page after that. Returns
	// hasNext so callers can stop without a COUNT.
	//
	// Ordering is by ID alone, unlike ListRunsByPipeline, which orders by
	// started_at and cannot be walked by an ID cursor: a keyset is only
	// correct when the sort key and the cursor key are the same column.
	// Run IDs are UUIDv7, so ID order is creation order.
	ListRunsByPipelineCursor(pipelineID, afterID string, limit int) ([]models.Run, bool, error)
	// ListRunsByPipelinePaged returns one offset page plus the true total,
	// for callers that need page numbers rather than a cursor.
	ListRunsByPipelinePaged(pipelineID string, limit, offset int) ([]models.Run, int, error)
	UpdateRun(r *models.Run) error
	// UpdateRunTx updates a run inside an existing transaction.
	UpdateRunTx(tx *sql.Tx, r *models.Run) error

	// ListNonTerminalRuns returns a keyset-paginated page of runs whose
	// status is not yet terminal (i.e. not success/failed/cancelled/blocked
	// — the same set engine's private isTerminalRunStatus treats as never
	// transitioning further; kept in sync manually since store cannot
	// import engine). This is the startup-recovery entry point
	// (Tnsor-Labs/brokoli#9): a process that died mid-run leaves exactly
	// these rows behind, and nothing before #9 ever queried for them.
	//
	// Pagination is keyset (afterID), not offset-based, deliberately: a
	// caller processing a page typically reconciles some of those runs to a
	// terminal status before requesting the next page, which would shift
	// an offset-based page boundary and skip or repeat rows. afterID="" or
	// "" starts from the beginning; pass the ID of the last run from the
	// previous page (ascending by id, which — like
	// ListPipelinesByOrgCursor's cursor — is a sortable UUIDv7, so this is
	// a plain indexed range scan) to continue. hasNext reports whether
	// another page remains.
	ListNonTerminalRuns(afterID string, limit int) (runs []models.Run, hasNext bool, err error)
}

// NodeRunStore persists per-node outcomes within a run.
type NodeRunStore interface {
	CreateNodeRun(nr *models.NodeRun) error
	// CreateNodeRunTx inserts a node outcome inside an existing transaction.
	CreateNodeRunTx(tx *sql.Tx, nr *models.NodeRun) error
	UpdateNodeRun(nr *models.NodeRun) error
	// UpdateNodeRunTx updates a node outcome inside an existing transaction.
	UpdateNodeRunTx(tx *sql.Tx, nr *models.NodeRun) error
	ListNodeRunsByRun(runID string) ([]models.NodeRun, error)

	// GridNodeRuns batch-fetches, for the given runs, the LATEST
	// attempt's node-run per (run, node) in one query -- the grid view's
	// cells (#400), the same ROW_NUMBER-per-partition shape
	// GetLatestNodeProfilesForPipelines and GetLatestRunsByPipelineIDs
	// use for their own "latest per group" problems. Keyed by run ID.
	GridNodeRuns(runIDs []string) (map[string][]models.NodeRun, error)

	// Parked waits (#399, deferrable waits): a run parked at a wait node,
	// durable so it survives instance restarts. The leader's watcher owns
	// this table; recovery deliberately leaves status "waiting" runs to it.
	//
	// Only its row wakes a waiting run, so a run never waits without one: the
	// row is written before the run's status becomes waiting, and deleted after
	// the status has changed again. CreateParkedWait replaces an earlier row of
	// the run.
	CreateParkedWait(w *models.ParkedWait) error
	// DeleteParkedWait reports whether there was a row.
	DeleteParkedWait(runID string) (bool, error)
	// ListDueParkedWaits returns parks whose next poll or expiry is due.
	ListDueParkedWaits(now time.Time, limit int) ([]models.ParkedWait, error)
	BumpParkedWait(runID string, nextPollAt time.Time) error
	CountParkedWaits() (int, error)
	// ClaimWaitingRun flips waiting -> running, the atomic wake claim.
	ClaimWaitingRun(runID string) (bool, error)
	// FailWaitingRun flips waiting -> failed with the error, the timeout
	// path -- conditional, so it cannot clobber a run that already woke.
	FailWaitingRun(runID string, finishedAt time.Time, errMsg string) (bool, error)
}

// RunEventStore is the immutable, append-only log of run/node-attempt
// lifecycle transitions (Tnsor-Labs/brokoli#6). Dual-written today
// alongside the CreateRun/UpdateRun/CreateNodeRun/UpdateNodeRun calls;
// see engine/projection.go for how the event stream is folded back into
// the equivalent runs/node_runs row shape.
type RunEventStore interface {
	AppendEvent(e *models.RunEvent) error
	// AppendEventTx runs inside an existing transaction, so an event can be
	// appended atomically alongside other writes via WithTx.
	AppendEventTx(tx *sql.Tx, e *models.RunEvent) error
	ListEventsByRun(runID string) ([]models.RunEvent, error)
}

// LogStore persists per-run log lines.
type LogStore interface {
	AppendLog(entry *models.LogEntry) error
	GetLogs(runID string) ([]models.LogEntry, error)
}

// NodePreviewRowLimit is how many rows SaveNodePreview keeps for the
// editor sample. Callers that derive Truncated/TotalRows from a known
// full size use the same cap so the stored flag matches the truncated rows.
const NodePreviewRowLimit = 50

// NodePreview is the truncated sample persisted for the editor, plus
// whether that sample is the whole output. TotalRows is nil when the
// engine only knew it hit the preview cap and not the true size.
// TotalRows is int64 so a large DatasetRef.RowCount cannot wrap on a
// 32-bit build (and so the conversion is not a G115 candidate).
type NodePreview struct {
	Columns   []string
	Rows      []common.DataRow
	Truncated bool
	TotalRows *int64 // nil when unknown

	// Output is the output that the rows are of, and More are the previews of
	// the others. Both are empty for a step that does not name its outputs.
	Output string
	More   []NodePreview
}

// PreviewStore persists per-node data previews for the editor.
type PreviewStore interface {
	SaveNodePreview(runID, nodeID string, preview NodePreview) error
	SaveNodePreviewTx(tx *sql.Tx, runID, nodeID string, preview NodePreview) error
	GetNodePreview(runID, nodeID string) (NodePreview, error)
}

// VersionStore persists pipeline version snapshots.
type VersionStore interface {
	SavePipelineVersion(pipelineID string, snapshot string, message string) (int, error)
	ListPipelineVersions(pipelineID string) ([]PipelineVersion, error)
	GetPipelineVersion(pipelineID string, version int) (string, error) // returns snapshot JSON
}

// ConnectionStore persists saved connections.
type ConnectionStore interface {
	CreateConnection(c *models.Connection) error
	// GetConnection matches conn_id on its own. conn_id is unique only
	// within a workspace, so with several workspaces it may match any of
	// them; GetConnectionIn is the scoped lookup.
	GetConnection(connID string) (*models.Connection, error)
	GetConnectionIn(workspaceID, connID string) (*models.Connection, error)
	ListConnections() ([]models.Connection, error)
	ListConnectionsByWorkspace(workspaceID string) ([]models.Connection, error)
	ListConnectionsByWorkspacePaged(workspaceID string, limit, offset int) ([]models.Connection, int, error)
	UpdateConnection(c *models.Connection) error
	DeleteConnectionIn(workspaceID, connID string) error
}

// VariableStore persists pipeline variables.
type VariableStore interface {
	SetVariable(v *models.Variable) error
	// GetVariable and DeleteVariable take a workspace because a variable
	// name is scoped to one. They did not, and the table's key was
	// (key) alone, so one workspace's save overwrote another's and a read
	// returned whichever had written last -- for values that include
	// secrets. The workspace is a parameter rather than something a
	// caller may omit, so the compiler catches the omission.
	GetVariable(workspaceID, key string) (*models.Variable, error)
	ListVariablesByWorkspace(workspaceID string) ([]models.Variable, error)
	ListVariablesByWorkspacePaged(workspaceID string, limit, offset int) ([]models.Variable, int, error)
	DeleteVariable(workspaceID, key string) error
}

// WorkspaceStore persists workspaces and their memberships.
type WorkspaceStore interface {
	CreateWorkspace(w *models.Workspace) error
	GetWorkspace(id string) (*models.Workspace, error)
	ListWorkspaces() ([]models.Workspace, error)
	DeleteWorkspace(id string) error
	AddWorkspaceMember(m *models.WorkspaceMember) error
	RemoveWorkspaceMember(workspaceID, userID string) error
	ListWorkspaceMembers(workspaceID string) ([]models.WorkspaceMember, error)
	GetUserWorkspaces(userID string) ([]models.Workspace, error)
}

// APITokenStore persists API tokens.
type APITokenStore interface {
	CreateAPIToken(t *models.APIToken) error
	GetAPITokenByHash(hash string) (*models.APIToken, error)
	ListAPITokens(workspaceID string) ([]models.APIToken, error)
	DeleteAPIToken(id string) error
}

// NodeProfileStore persists per-node data profiles and schema/drift.
type NodeProfileStore interface {
	SaveNodeProfile(runID, nodeID, profileJSON, schemaJSON, driftJSON string) error
	GetNodeProfile(runID, nodeID string) (profileJSON, schemaJSON, driftJSON string, err error)
	GetLatestNodeProfile(pipelineID, nodeID string) (profileJSON, schemaJSON string, err error)

	// GetLatestNodeProfilesForPipelines batch-fetches the latest profile for
	// every node of every given pipeline in one round trip, keyed by
	// "pipelineID:nodeID" — the batched counterpart to calling
	// GetLatestNodeProfile once per node, which turns lineage graph
	// construction into an N+1 query. ObservedAt lets a caller merging
	// profiles for the same shared asset across pipelines pick the
	// genuinely most recent one rather than guessing from data shape.
	GetLatestNodeProfilesForPipelines(pipelineIDs []string) (map[string]NodeProfileRecord, error)
}

// NodeProfileRecord is one row of GetLatestNodeProfilesForPipelines: the
// latest profile for one (pipeline, node) pair, plus the identity of the
// run that produced it.
type NodeProfileRecord struct {
	ProfileJSON string
	SchemaJSON  string
	RunID       string
	ObservedAt  time.Time
}

// CalendarStore answers run-activity aggregation queries.
type CalendarStore interface {
	GetRunCalendarByOrg(days int, orgID string) ([]CalendarDay, error)
}

// SettingsStore is a key-value settings table.
type SettingsStore interface {
	GetSetting(key string) (string, error)
	SetSetting(key, value string) error
}

// RoleStore persists RBAC roles.
type RoleStore interface {
	CreateRole(r *models.Role) error
	GetRole(id string) (*models.Role, error)
	ListRoles() ([]models.Role, error)
	UpdateRole(r *models.Role) error
	DeleteRole(id string) error
}

// LoginAttemptStore tracks failed-login lockout state.
type LoginAttemptStore interface {
	RecordLoginAttempt(username, ip string, success bool) error
	GetRecentFailedAttempts(username string, since time.Time) (int, error)
	ClearLoginAttempts(username string) error
}

// TxStore runs a function inside a single database transaction.
type TxStore interface {
	WithTx(fn func(*sql.Tx) error) error
}

// DLQStore persists dead-letter entries, per pipeline and across an org.
type DLQStore interface {
	// AddToDLQ records that a run failed and why. The rows it failed on are
	// not part of it: they would be stored in the clear, for everyone who
	// may read the pipeline.
	AddToDLQ(pipelineID, runID, errMsg string) error
	ListDLQ(pipelineID string, includeResolved bool, limit int) ([]DLQEntry, error)
	ResolveDLQ(id string) error
	// ListDLQByOrg lists dead-letter entries across every pipeline in an
	// org rather than one at a time — the question you actually have while
	// triaging.
	ListDLQByOrg(orgID string, includeResolved bool, limit int) ([]DLQEntry, error)
}

// CountStore answers the COUNT queries the paginated list endpoints need.
type CountStore interface {
	CountPipelines(workspaceID string) (int, error)
	CountConnections(workspaceID string) (int, error)
	CountVariables(workspaceID string) (int, error)
	CountRunsByPipeline(pipelineID string) (int, error)

	// AggregateRunsByPipelineStatus and AggregateRunsByDayStatus count
	// runs in the database rather than loading them (#608). The dashboard
	// read up to 200 runs per pipeline and counted in Go, so a pipeline
	// that ran more often than that in the reported window silently
	// reported 200.
	//
	// Both cover runs started at or after `since`. The first groups by
	// pipeline and status, for a rolling window; the second groups by
	// calendar day and status, for a daily series, where offsetMinutes is
	// the day boundary's offset from UTC.
	AggregateRunsByPipelineStatus(since time.Time, scope RunScope) ([]RunAggregate, error)
	AggregateRunsByDayStatus(since time.Time, offsetMinutes int, scope RunScope) ([]RunAggregate, error)

	// ListRunIDsByStatus returns the ids of runs in one status, newest
	// first. The dashboard's running_run_ids must be the authoritative
	// set, because the UI clears any live entry missing from it.
	ListRunIDsByStatus(status string, scope RunScope, limit int) ([]string, error)

	// ListRecentRuns returns the newest runs of a scope across its
	// pipelines, newest start first and runs that have not started last.
	ListRecentRuns(scope RunScope, limit int) ([]models.Run, error)

	// Who started a run (#241). Kept in its own table rather than as
	// columns on runs: that row is read through seventeen positional
	// SELECT lists across two dialects, and one left un-widened scans the
	// next column into the wrong field.
	//
	// GetRunAttribution takes a batch, because the callers that want it
	// are showing a page of runs. A run with no record is absent from the
	// map: that means "not recorded", which is every run created before
	// this existed, and is not the same as "started by nobody".
	SetRunAttribution(runID string, a *models.RunAttribution) error
	GetRunAttribution(runIDs []string) (map[string]models.RunAttribution, error)
	ListRunIDsStartedBy(userID string, limit int) ([]string, error)
	DeleteRunAttribution(runIDs []string) error

	// Per-run provenance: what each node execution consumed and produced
	// (ADR-039). Written for every run and removed with the run by the
	// foreign key's cascade, so there is no delete method here -- one
	// would be a second path that has to be remembered, which is exactly
	// how run_attribution's rows came to outlive their runs.
	SaveNodeProvenance(p *models.NodeProvenance) error
	SaveNodeProvenanceTx(tx *sql.Tx, p *models.NodeProvenance) error
	GetRunProvenance(runID string) ([]models.NodeProvenance, error)

	// CountRunsByStatus totals runs per status across the whole
	// deployment, for the metrics endpoint. In-process counters cannot
	// answer this: runs execute on workers, so the API — the stable
	// scrape target — reports zero for every run metric while the fleet
	// is busy, and a worker's own counters vanish when autoscaling
	// removes the pod.
	CountRunsByStatus() (map[string]int, error)

	// CountWaitingRuns tells how the runs that have not begun are spread over
	// the tenants of ADR-052, for the metrics endpoint.
	CountWaitingRuns() (WaitingRuns, error)
}

// WaitingRuns is about the runs that have not begun. It names nobody, because
// whoever reaches the server can read its metrics.
type WaitingRuns struct {
	// Tenants is how many organizations have one, or workspaces on a server
	// without organizations, and Most how many one of them has.
	Tenants, Most int
	// Oldest is when the first of them was accepted, zero if none waits.
	Oldest time.Time
}

// MaintenanceStore owns retention and size introspection. ADR-015 makes
// this the home for instance retention when physical plans land, since
// instances multiply row counts by orders of magnitude.
type MaintenanceStore interface {
	PurgeRunsOlderThan(days int) (int64, error)
	PurgeRunsOlderThanByOrg(days int, orgID string) (int64, error)
	// ListRunIDsOlderThan/ListRunIDsOlderThanByOrg return exactly the run
	// IDs PurgeRunsOlderThan(By/Org) would delete, without deleting them —
	// call before the matching Purge call so a caller can clean up
	// per-run state the DB purge doesn't reach (local-disk artifacts and
	// pagination checkpoints — see api.systemPurge and
	// Tnsor-Labs/brokoli#49).
	ListRunIDsOlderThan(days int) ([]string, error)
	ListRunIDsOlderThanByOrg(days int, orgID string) ([]string, error)
	GetDBSize() (int64, error)
}

// AlertStore persists readable notifications. Every method is org-scoped;
// an alert must never be readable or mutable across tenants.
type AlertStore interface {
	CreateAlert(a *models.Alert) error
	CountUnreadAlerts(orgID string) (int, error)
	MarkAlertRead(orgID, id string) error
	MarkAllAlertsRead(orgID string) error
	DismissAlert(orgID, id string) error

	// Incident ownership and per-person read state (brokoli-ee#242).
	//
	// The five above stay: they are the org-wide shape, still used where
	// there is no caller identity, and they are what every alert written
	// before this feature carries. These take the person asking.
	QueryAlerts(q AlertQuery) ([]models.Alert, error)
	MarkAlertReadBy(orgID, alertID, userID string) error
	SetAlertAssignee(orgID, alertID, userID string) error
	AcknowledgeAlert(orgID, alertID, userID string) error
	ResolveAlert(orgID, alertID, userID string) error
}

// TemplateStore persists global, admin-curated starter pipelines offered
// at pipeline-creation time (GET /api/templates). Seeded from
// pkg/templates.Builtin on first migrate; editable afterward through
// these methods, not by redeploying.
type TemplateStore interface {
	ListPipelineTemplates() ([]models.PipelineTemplate, error)
	GetPipelineTemplate(id string) (*models.PipelineTemplate, error)
	CreatePipelineTemplate(t *models.PipelineTemplate) error
	UpdatePipelineTemplate(t *models.PipelineTemplate) error
	DeletePipelineTemplate(id string) error
}

// LifecycleStore is process-level store lifecycle.
type LifecycleStore interface {
	// Ping reports whether the store answers. It reads one row, so a probe
	// can call it every few seconds.
	Ping(ctx context.Context) error
	Close() error
	RawDB() any // returns *sql.DB for extensions
}

// TaskBundleStore persists task-bundle archives (ADR-031) content-
// addressed within a tenant. A task bundle is immutable once stored: its
// digest is its identity, so re-uploading identical bytes is a no-op and
// re-uploading different bytes under the same digest is an error, never
// an overwrite. Tenancy is by org_id — the same digest reference in two
// orgs plainly names two different archives, which is the whole point of
// tenant provenance.
//
// OPTIONAL capability, deliberately not embedded in Store (same shape as
// PhysicalPlanStore / ExecutionAttemptStore): the core SQLite/Postgres
// backends implement it; callers reach it by type-asserting the Store
// they hold (`if sb, ok := s.(store.TaskBundleStore); ok`) so a
// hand-written store that hasn't adopted it yet (the EE APIStore) keeps
// satisfying Store. Exactly one optional capability is enough for
// "pipelines refuse to deploy" — an engine whose store lacks the store
// rejects task_bundle nodes at validation time, and the API 503s on
// upload.
type TaskBundleStore interface {
	// PutTaskBundle content-addresses archive bytes for orgID, and
	// returns ErrTaskBundleInvalid for an archive that is too large, has
	// another digest, or is no bundle. Returns created=true when the
	// archive was newly stored, or created=false (nil error) when
	// byte-identical bytes are already present. Returns
	// ErrTaskBundleCollision when a different archive already occupies
	// the digest.
	PutTaskBundle(orgID, digest string, archive []byte) (bool, error)
	// GetTaskBundle returns the stored archive for orgID under digest, or
	// ErrTaskBundleNotFound when the org has no such bundle.
	GetTaskBundle(orgID, digest string) ([]byte, error)
}

// TaskBundles keeps the archives of both formats, named as a step names them. It
// is for a host that deploys a pipeline and its bundles itself, and does not
// need to know which of the two stores above has which.
type TaskBundles interface {
	// PutBundle is PutTaskBundle or PutTaskBundleV2, after the format.
	PutBundle(orgID string, ref models.TaskBundleRef, archive []byte) (bool, error)
	// MissingBundles are those that orgID does not have, in the order given.
	MissingBundles(orgID string, refs []models.TaskBundleRef) ([]models.TaskBundleRef, error)
}

// ErrTaskBundleInvalid reports that an archive cannot be stored as it is: a
// client error (400), of either format.
var ErrTaskBundleInvalid = errors.New("the task bundle is not valid")

// ErrTaskBundleCollision reports that a digest reference is already taken
// by a different archive — a content-identity violation that must surface
// as a client error (409), never as a silent overwrite.
var ErrTaskBundleCollision = errors.New("a different task bundle already occupies this digest")

// ErrTaskBundleNotFound reports that no archive is stored for the given
// org/digest pair. Sized like the other not-found sentinels
// (ErrArtifactNotFound, ErrCheckpointNotFound) so handlers can map it to
// a 404 without string-matching.
var ErrTaskBundleNotFound = errors.New("task bundle not found")

// TaskBundleV2Store persists task-bundle/v2 archives (ADR-033), the
// content-addressed artifact a 'task' IR node references. Same shape and
// same tenancy/immutability contract as TaskBundleStore above -- a
// distinct interface, not an overload, because task-bundle/v2 is a
// separate, additive format from task-bundle/1 (ADR-035 Decision 1): a
// store may implement one, both, or neither, and a digest in one
// namespace says nothing about the other.
type TaskBundleV2Store interface {
	// PutTaskBundleV2 content-addresses archive bytes for orgID, with the
	// checks and semantics of TaskBundleStore.PutTaskBundle:
	// ErrTaskBundleInvalid, created=true on a new archive,
	// created=false (nil error) on a byte-identical re-upload, and
	// ErrTaskBundleV2Collision when a different archive already occupies
	// the digest.
	PutTaskBundleV2(orgID, digest string, archive []byte) (bool, error)
	// GetTaskBundleV2 returns the stored archive for orgID under digest,
	// or ErrTaskBundleV2NotFound when the org has no such bundle.
	GetTaskBundleV2(orgID, digest string) ([]byte, error)
}

// ErrTaskBundleV2Collision is TaskBundleV2Store's counterpart to
// ErrTaskBundleCollision.
var ErrTaskBundleV2Collision = errors.New("a different task bundle already occupies this digest")

// ErrTaskBundleV2NotFound is TaskBundleV2Store's counterpart to
// ErrTaskBundleNotFound.
var ErrTaskBundleV2NotFound = errors.New("task bundle not found")

// ResolvedExecutionRecordStore persists the ADR-033 section 4 pin for one
// task-node execution lineage: the payload/platform/environment selection
// resolved once, before this node's first execution attempt, and reused
// unchanged by every later attempt (including retries and redeliveries of
// the same remote job) -- "a newer interpreter, adapter, or bundle does
// not silently change an existing run" is the ADR's own framing.
//
// Keyed by (run_id, node_id), NOT (run_id, node_id, attempt): unlike
// ExecutionAttemptStore, whose whole identity is per-attempt by design
// (each retry is a fresh row), the pin is scoped one level up -- one
// record survives every attempt of one node within one run. A task node
// has no expansion sub-instances (its one instance IS the whole node,
// per engine/task.go), so no instance_key is needed either.
//
// OPTIONAL capability, same shape and reasoning as TaskBundleV2Store:
// callers type-assert (`if rs, ok := s.(store.ResolvedExecutionRecordStore); ok`)
// so a store that hasn't adopted it yet keeps satisfying Store, and a
// task node simply re-resolves fresh every attempt on such a store
// (the pre-Phase-2d behavior) rather than panicking or 503ing outright.
type ResolvedExecutionRecordStore interface {
	// PutResolvedExecutionRecord pins record for (runID, nodeID) the
	// first time only. Returns created=true when this pin is new,
	// created=false (nil error) when an identical record is already
	// pinned (a concurrent attempt-0 race resolving the same way), and
	// ErrResolvedExecutionRecordConflict when a DIFFERENT record already
	// occupies this (runID, nodeID) -- the pin is immutable once set,
	// the same content-identity discipline TaskBundleV2Store already
	// uses for archive bytes.
	PutResolvedExecutionRecord(runID, nodeID string, record *taskruntime.ResolvedExecutionRecord) (created bool, err error)
	// GetResolvedExecutionRecord returns the pinned record for
	// (runID, nodeID), or ErrResolvedExecutionRecordNotFound when this
	// node's lineage has not resolved (and pinned) one yet.
	GetResolvedExecutionRecord(runID, nodeID string) (*taskruntime.ResolvedExecutionRecord, error)
}

// ErrResolvedExecutionRecordConflict reports that a different record is
// already pinned for this (run_id, node_id) -- a determinism violation
// that must surface loudly, never as a silent overwrite.
var ErrResolvedExecutionRecordConflict = errors.New("a different resolved execution record is already pinned for this node")

// ErrResolvedExecutionRecordNotFound reports that no record is pinned
// yet for this (run_id, node_id).
var ErrResolvedExecutionRecordNotFound = errors.New("resolved execution record not found")

// ErrDuplicateScheduledRun reports that a scheduled run for this pipeline
// and data interval already exists (ADR-028's dispatch-idempotency guard).
// It is the leader-failover race resolving correctly: the second instance
// to fire a tick loses the insert and treats this as "already dispatched",
// not as a failure.
var ErrDuplicateScheduledRun = errors.New("a scheduled run for this pipeline and data interval already exists")

// ErrDuplicatePipelineID reports that a pipeline with this pipeline_id
// already exists. The id is derived from the name when a caller does not
// supply one, so two creates with the same name collide here, which is a
// precondition failure the caller can act on rather than a server fault.
var ErrDuplicatePipelineID = errors.New("a pipeline with this pipeline_id already exists")

// ErrAmbiguousPipelineID is an organization-wide lookup by pipeline_id
// that matches pipelines in more than one workspace: pipeline_id is unique
// within a workspace, so the caller must say which one.
var ErrAmbiguousPipelineID = errors.New("more than one workspace has a pipeline with this pipeline_id")

// isPipelineIDConflict recognises the unique-index violation behind
// ErrDuplicatePipelineID on either backend, the same way
// isScheduledIntervalConflict does for its own index. Postgres names the
// index; SQLite names the column. Matching these specifics keeps the
// sentinel from swallowing another constraint's violation.
func isPipelineIDConflict(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	// idx_pipeline_ws_pid is the per-workspace index; idx_pipeline_org_pid
	// and idx_pipeline_pid the per-organization and server-wide ones before
	// it, still present until a database has been opened by this version.
	if strings.Contains(msg, "idx_pipeline_ws_pid") || strings.Contains(msg, "idx_pipeline_org_pid") || strings.Contains(msg, "idx_pipeline_pid") {
		return true
	}
	return strings.Contains(msg, "UNIQUE constraint failed") &&
		strings.Contains(msg, "pipelines.pipeline_id")
}

// isScheduledIntervalConflict recognises the unique-index violation behind
// ErrDuplicateScheduledRun on either backend. Postgres names the index in
// its message; SQLite names the column pair instead -- and only this index
// covers runs.data_interval_start, so the pair is just as unambiguous.
// Matching these specifics keeps the sentinel from swallowing any other
// constraint's violation.
func isScheduledIntervalConflict(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	if strings.Contains(msg, "uq_runs_scheduled_interval") {
		return true
	}
	return strings.Contains(msg, "UNIQUE constraint failed") &&
		strings.Contains(msg, "runs.data_interval_start")
}
