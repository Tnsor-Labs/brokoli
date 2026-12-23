package engine

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"reflect"
	"strings"
	"time"

	"github.com/Tnsor-Labs/brokoli/extensions"
	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/drivers"
	"github.com/Tnsor-Labs/brokoli/pkg/identity"
	"github.com/Tnsor-Labs/brokoli/pkg/secrets"
	"github.com/Tnsor-Labs/brokoli/pkg/secretstore"
	"github.com/Tnsor-Labs/brokoli/store"
)

// ConnectionResolver resolves conn_id in node configs to actual connection URIs and headers.
// Credentials are resolved via the secrets.Chain at execution time — the resolver never
// caches plaintext passwords beyond the scope of a single Resolve call.
type ConnectionResolver struct {
	store   store.Store
	secrets *secrets.Chain
	// pools carries the per-connection concurrency budgets (#398); it
	// lives here because the resolver is the one engine-wide object every
	// Runner already holds, and pool membership is decided by the same
	// conn_id the resolver resolves.
	pools *connectionPools
	// tokens issues OIDC tokens for connections that authenticate by
	// workload identity federation. Nil when the deployment has none.
	tokens identity.TokenSource
	// driverManager verifies pinned native driver identities. It never loads a
	// driver; execution remains restricted to the isolated native worker.
	driverManager *drivers.Manager
	// audit records that a run resolved (decrypted) a connection's
	// credentials. Nil unless a distribution wires it (SetAuditLogger), which
	// only the in-process execution path does: when a run is dispatched to an
	// enterprise worker, the API that hands the worker its credentials audits
	// that instead, so the worker's own resolver is left unwired to avoid a
	// double record.
	audit extensions.AuditLogger
}

// SetAuditLogger wires the sink that records run-time credential resolution.
// nil (the default) makes auditRunResolution a no-op. Set it only on the
// resolver used for in-process execution; see the audit field's note.
func (cr *ConnectionResolver) SetAuditLogger(l extensions.AuditLogger) {
	cr.audit = l
}

// SetTokenSource sets where connections authenticating by OIDC get their
// tokens. A nil pointer inside a non-nil interface is treated as none, so a
// caller can pass a constructor's nil result through unchanged.
func (cr *ConnectionResolver) SetTokenSource(src identity.TokenSource) {
	if src == nil || reflect.ValueOf(src).Kind() == reflect.Ptr && reflect.ValueOf(src).IsNil() {
		cr.tokens = nil
		return
	}
	cr.tokens = src
}

// TokenSource returns the deployment's OIDC token source, or nil. A backend
// gets its token through identity.Token with this source, which refuses a
// machine's identity where ambient identity is denied.
func (cr *ConnectionResolver) TokenSource() identity.TokenSource {
	if cr == nil {
		return nil
	}
	return cr.tokens
}

// NewConnectionResolver creates a new resolver.
func NewConnectionResolver(s store.Store, sec *secrets.Chain) *ConnectionResolver {
	return &ConnectionResolver{store: s, secrets: sec, pools: newConnectionPools(s)}
}

// ResolveWithWarnings is Resolve, plus the warnings it would otherwise only
// write to the process log.
//
// A connection that resolves to nothing usable is a pipeline-authoring
// problem, and the author reads the run's node log, not the server's stdout
// -- so the message that explains the failure has to reach them there.
// Without this, a run against an Oracle connection (advertised in the
// catalog, no driver compiled in) failed with an error naming neither
// Oracle nor the connection, while the sentence that would have explained
// it went to a log the author cannot see.
func (cr *ConnectionResolver) ResolveWithWarnings(config map[string]interface{}, nodeType models.NodeType) (map[string]interface{}, []string, error) {
	return cr.ResolveWithWarningsIn(config, nodeType, "")
}

// ResolveWithWarningsIn is ResolveWithWarnings for a pipeline in
// workspaceID: a conn_id naming another workspace's connection is not
// resolved. conn_id is unique across the whole store, so without this a
// pipeline could name any workspace's connection and run with its
// credentials. Runs resolve through the *In methods; the unscoped ones
// remain for callers with no pipeline, which decide access themselves.
//
// The error is a connection whose credentials could not be resolved. The
// node must not run: it would run with an empty or unresolved credential
// and fail, if at all, with the target's authentication error instead of
// the reason (#751).
func (cr *ConnectionResolver) ResolveWithWarningsIn(config map[string]interface{}, nodeType models.NodeType, workspaceID string) (map[string]interface{}, []string, error) {
	return cr.ResolveWithWarningsScoped(config, nodeType, secrets.Scope{WorkspaceID: workspaceID})
}

// ResolveWithWarningsScoped is ResolveWithWarningsIn for one node of one
// run: the scope's workspace bounds which connections it may use, and
// the run and node say whose work a reference is resolved for (ADR-041
// section 5). Credentials resolved for a run are redacted from what the
// run records.
func (cr *ConnectionResolver) ResolveWithWarningsScoped(config map[string]interface{}, nodeType models.NodeType, scope secrets.Scope) (map[string]interface{}, []string, error) {
	var warnings []string
	resolved, err := cr.resolve(config, nodeType, scope, func(format string, args ...interface{}) {
		warnings = append(warnings, fmt.Sprintf(format, args...))
	})
	return resolved, warnings, err
}

// ResolveIn is Resolve for a pipeline in workspaceID; see
// ResolveWithWarningsIn.
func (cr *ConnectionResolver) ResolveIn(config map[string]interface{}, nodeType models.NodeType, workspaceID string) (map[string]interface{}, error) {
	return cr.resolve(config, nodeType, secrets.Scope{WorkspaceID: workspaceID}, nil)
}

// ResolveScoped is ResolveIn for one node of one run; see
// ResolveWithWarningsScoped.
func (cr *ConnectionResolver) ResolveScoped(config map[string]interface{}, nodeType models.NodeType, scope secrets.Scope) (map[string]interface{}, error) {
	return cr.resolve(config, nodeType, scope, nil)
}

// sameWorkspace reports whether conn may serve a pipeline in workspaceID.
// An unknown workspace on either side is not a refusal: a runner with no
// pipeline, or a store that does not carry workspaces, has nothing to
// compare, and refusing would break it rather than protect anything.
// lookup finds conn_id in the workspace a run belongs to. conn_id is
// unique only within a workspace, so a lookup with a workspace is scoped to
// it; one without (a single-tenant run) matches conn_id alone.
//
// A scoped miss reads as notInWorkspace whether the name exists elsewhere
// or nowhere, so the answer says nothing about other workspaces.
func (cr *ConnectionResolver) lookup(connID, workspaceID string) (*models.Connection, error) {
	if workspaceID != "" {
		c, err := cr.store.GetConnectionIn(workspaceID, connID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf(notInWorkspace, connID)
		}
		return c, err
	}
	return cr.store.GetConnection(connID)
}

func sameWorkspace(conn *models.Connection, workspaceID string) bool {
	return workspaceID == "" || conn.WorkspaceID == "" || conn.WorkspaceID == workspaceID
}

// notInWorkspace is worded exactly like a missing connection on purpose:
// "belongs to another workspace" would tell a pipeline author which slugs
// exist elsewhere.
const notInWorkspace = "conn_id %q not found in this pipeline's workspace"

// Resolve checks if the config has a conn_id and replaces connection fields with resolved values.
// Returns the config unchanged if no conn_id is present (backward compatible).
//
// Callers that can reach the run's log should prefer ResolveWithWarnings.
func (cr *ConnectionResolver) Resolve(config map[string]interface{}, nodeType models.NodeType) (map[string]interface{}, error) {
	return cr.resolve(config, nodeType, secrets.Scope{}, nil)
}

func (cr *ConnectionResolver) resolve(config map[string]interface{}, nodeType models.NodeType, scope secrets.Scope, warn func(string, ...interface{})) (map[string]interface{}, error) {
	workspaceID := scope.WorkspaceID
	connID, ok := config["conn_id"].(string)
	if !ok || connID == "" {
		return config, nil
	}

	conn, err := cr.lookup(connID, workspaceID)
	if errors.Is(err, store.ErrCredentialsUnresolved) {
		// The connection exists; its credentials could not be resolved
		// where the store resolves them. Stop the node with that reason,
		// as resolveCredentials does for a local reference (#751).
		// Falling through to "not found" ran the node without them, and
		// it failed later on a missing uri.
		return config, fmt.Errorf("connection %q: %w", connID, err)
	}
	if err != nil {
		// "this store cannot look connections up" and "there is no such
		// connection" are different facts and were wearing the same
		// sentence. A worker on an HTTP-backed store refuses
		// GetConnection outright, and the operator was told
		// `conn_id "x" not found` -- a statement about their data
		// describing a property of their deployment, while the node went
		// on to run with its credentials unresolved and failed somewhere
		// less obvious.
		//
		// Returning the config unchanged stays right for a genuinely
		// missing connection, because a node may carry inline fields as a
		// fallback and that is the backward-compatible behaviour. It is
		// wrong for a store that can never resolve one.
		msg, args := "conn_id %q not found: %v", []interface{}{connID, err}
		if errors.Is(err, store.ErrUnsupported) {
			msg = "conn_id %q cannot be resolved here: this worker has no access to stored connections, " +
				"so the node would run without its credentials. Give the node inline connection fields, " +
				"or run it on a worker that can reach the control plane's connection store (%v)"
		}
		log.Printf("[conn-resolver] WARNING: "+msg, args...)
		if warn != nil {
			warn(msg, args...)
		}
		return config, nil
	}
	if !sameWorkspace(conn, workspaceID) {
		log.Printf("[conn-resolver] WARNING: "+notInWorkspace, connID)
		if warn != nil {
			warn(notInWorkspace, connID)
		}
		return config, nil
	}
	// A Flight SQL connection is read only through a native driver, and only
	// a source_db node does that. Anywhere else it would reach a database/sql
	// path with a gRPC URI and fail somewhere less clear than here.
	if conn.Type == models.ConnTypeFlightSQL && nodeType != models.NodeTypeSourceDB {
		return config, fmt.Errorf("connection %q is a Flight SQL connection, which only a source_db node can read", connID)
	}

	if err := cr.resolveCredentials(conn, scope); err != nil {
		return config, err
	}

	// Parse decrypted extra into a map
	var extra map[string]interface{}
	if conn.Extra != "" {
		if err := json.Unmarshal([]byte(conn.Extra), &extra); err != nil {
			return config, fmt.Errorf("parse connection extra: %w", err)
		}
	}

	// Inject connection fields based on node type
	resolved := make(map[string]interface{}, len(config))
	for k, v := range config {
		resolved[k] = v
	}

	switch nodeType {
	case models.NodeTypeSourceDB, models.NodeTypeSinkDB:
		// A connection type with no engine driver has no URI to inject. Leaving
		// the node's own uri untouched makes the failure say so; fabricating one
		// from the bare hostname used to hand the Postgres driver a malformed
		// DSN, losing the port, database, and credentials on the way.
		// A connection read through a native ADBC driver is not one: the
		// runner builds its request from the stored connection, and warning
		// that "the run will fail" here put a false alarm in front of every
		// successful native run.
		if !conn.IsDatabase() && !IsNativeADBCConnection(conn) {
			msg := "conn_id %q is type %q, which has no database driver in this build; the node's own uri is used unchanged, and the run will fail against it if there is none"
			args := []interface{}{connID, conn.Type}
			log.Printf("[conn-resolver] WARNING: "+msg, args...)
			if warn != nil {
				warn(msg, args...)
			}
			break
		}
		// A BigQuery URI names only the project, dataset and location. Its
		// key stays out of the node config: the backend resolves it by the
		// conn_id already there, where the node runs (ADR-042 section 1).
		resolved["uri"] = conn.BuildURI()

	case models.NodeTypeSourceAPI, models.NodeTypeSinkAPI:
		resolveAPIConnectionFields(config, resolved, conn, extra)
	}

	return resolved, nil
}

// resolveAPIConnectionFields injects a connection's base URL, merged headers,
// and Basic Auth credentials into an HTTP node's resolved config. Shared by
// source_api and sink_api -- both are plain HTTP requests against the same
// kind of connection, so they resolve identically (previously sink_api had
// no case here at all: a conn_id on a sink_api node silently injected
// nothing, unlike every other node type that accepts one).
func resolveAPIConnectionFields(
	config map[string]interface{},
	resolved map[string]interface{},
	conn *models.Connection,
	extra map[string]interface{},
) {
	baseURL := conn.BuildURI()
	if path, ok := config["url"].(string); ok && path != "" && path[0] == '/' {
		resolved["url"] = baseURL + path
	} else if _, ok := config["url"].(string); !ok || config["url"] == "" {
		resolved["url"] = baseURL
	}
	if extra != nil {
		if connHeaders, ok := extra["headers"].(map[string]interface{}); ok {
			merged := make(map[string]interface{})
			for k, v := range connHeaders {
				merged[k] = v
			}
			if nodeHeaders, ok := config["headers"].(map[string]interface{}); ok {
				for k, v := range nodeHeaders {
					merged[k] = v
				}
			}
			resolved["headers"] = merged
		}
	}
	if conn.Login != "" {
		resolved["auth_user"] = conn.Login
		resolved["auth_password"] = conn.Password
	}
}

// resolveCredentials resolves password_ref and extra_ref using the secrets chain,
// populating the plaintext Password and Extra fields on the connection.
//
// A reference that cannot be resolved is an error (#751). It used to be
// logged to the server and skipped, so the node ran with whatever the
// field held before: an empty password for env://, vault:// and k8s://,
// and the ciphertext itself for an encrypted:// value that failed to
// decrypt. The author then saw the target's authentication error, with
// nothing in the run log to say the reference was the cause.
//
// With no secrets chain there is nothing to resolve, and the connection is
// used as it is. That is the contract for a connection that arrives
// already resolved, as it does on a worker that receives credentials from
// its control plane rather than reading them itself.
//
// A value with no reference is the legacy shape: plaintext from before
// references existed, or an encrypted blob. It is offered to the chain's
// fallback, and when that cannot decrypt it, it is kept, because failing
// to decrypt is how a legacy plaintext value is recognised. Connections
// read from the store always carry a reference for an encrypted value
// (the startup backfill in both stores), so this path does not hide a
// failed decryption of a stored credential.
//
// Each value resolved for a run (scope.RunID) joins that run's redaction
// set (run_redaction.go): the password, and the credential-like values of
// the extra document.
func (cr *ConnectionResolver) resolveCredentials(conn *models.Connection, scope secrets.Scope) error {
	if cr.secrets == nil {
		return nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	if conn.PasswordRef != "" {
		plain, err := cr.secrets.ResolveIn(ctx, scope, conn.PasswordRef)
		if err != nil {
			return credentialError(conn.ConnID, "password", conn.PasswordRef, err)
		}
		conn.Password = plain
		addRunSecret(scope.RunID, plain)
	} else if conn.Password != "" {
		if plain, err := cr.secrets.ResolveIn(ctx, scope, conn.Password); err == nil {
			conn.Password = plain
			addRunSecret(scope.RunID, plain)
		}
	}

	if conn.ExtraRef != "" {
		plain, err := cr.secrets.ResolveIn(ctx, scope, conn.ExtraRef)
		if err != nil {
			return credentialError(conn.ConnID, "extra settings", conn.ExtraRef, err)
		}
		conn.Extra = plain
		addRunExtraSecrets(scope.RunID, plain)
	} else if conn.Extra != "" {
		if plain, err := cr.secrets.ResolveIn(ctx, scope, conn.Extra); err == nil {
			conn.Extra = plain
			addRunExtraSecrets(scope.RunID, plain)
		}
	}
	if err := cr.resolveExtraFieldRefs(ctx, conn, scope); err != nil {
		return err
	}
	cr.auditRunResolution(conn, scope)
	return nil
}

// auditRunResolution records that a run resolved (decrypted) a connection's
// credentials. It fires only during a run (scope.RunID set) and only when a
// sink is wired, so the interactive connection-test path -- audited at its
// handler -- is never double-recorded. Secret values are never included: the
// entry names the connection, the run and node, and the actor and org taken
// from the run record.
func (cr *ConnectionResolver) auditRunResolution(conn *models.Connection, scope secrets.Scope) {
	if cr.audit == nil || scope.RunID == "" || cr.store == nil {
		return
	}
	entry := extensions.AuditEntry{
		Timestamp:  time.Now(),
		Action:     "secret.connection_resolved",
		Resource:   "connection",
		ResourceID: conn.ConnID,
		After: map[string]interface{}{
			"run_id":  scope.RunID,
			"node_id": scope.NodeID,
		},
	}
	// The org and actor come from the run, the only identity available this
	// deep in execution (there is no request context here). Attribution lives
	// in its own table (run_attribution), not on the run row, so it is read
	// separately. Any lookup failure must not fail the resolution, so the
	// entry is still written, unattributed.
	if run, err := cr.store.GetRun(scope.RunID); err == nil && run != nil && run.OrgID != "" {
		entry.Metadata = map[string]interface{}{"org_id": run.OrgID}
	}
	if attrs, err := cr.store.GetRunAttribution([]string{scope.RunID}); err == nil {
		if a, ok := attrs[scope.RunID]; ok {
			entry.UserID = a.UserID
			entry.Username = a.UserName
			if a.TokenName != "" {
				if entry.Metadata == nil {
					entry.Metadata = map[string]interface{}{}
				}
				entry.Metadata["token_name"] = a.TokenName
			}
		}
	}
	_ = cr.audit.Log(entry)
}

// resolveExtraFieldRefs resolves secret:// references held by single string
// values inside the extra document (ADR-041 section 2): S3's secret_key or
// SFTP's private_key as a reference to one secret, beside plain values
// such as access_key and host. Each resolved value joins the run's
// redaction set. An error names the field and the reference, never the
// value.
func (cr *ConnectionResolver) resolveExtraFieldRefs(ctx context.Context, conn *models.Connection, scope secrets.Scope) error {
	if !strings.Contains(conn.Extra, secretstore.Scheme+"://") {
		return nil
	}
	var doc map[string]interface{}
	if err := json.Unmarshal([]byte(conn.Extra), &doc); err != nil {
		return nil
	}
	changed := false
	var walk func(m map[string]interface{}, prefix string) error
	walk = func(m map[string]interface{}, prefix string) error {
		for key, raw := range m {
			path := prefix + key
			switch v := raw.(type) {
			case string:
				if !secretstore.IsRef(v) {
					continue
				}
				plain, err := cr.secrets.ResolveIn(ctx, scope, v)
				if err != nil {
					return credentialError(conn.ConnID, "extra."+path, v, err)
				}
				m[key] = plain
				addRunSecret(scope.RunID, plain)
				changed = true
			case map[string]interface{}:
				if err := walk(v, path+"."); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if err := walk(doc, ""); err != nil {
		return err
	}
	if changed {
		b, err := json.Marshal(doc)
		if err != nil {
			return fmt.Errorf("connection %q: encode extra settings: %w", conn.ConnID, err)
		}
		conn.Extra = string(b)
	}
	return nil
}

// ResolveCredentials resolves conn's password_ref and extra_ref in place,
// through the same path a run uses, and returns the same error a run would
// fail with. For callers that already hold the connection and have
// decided access themselves, such as the API's connection test.
func (cr *ConnectionResolver) ResolveCredentials(conn *models.Connection) error {
	return cr.resolveCredentials(conn, secrets.Scope{WorkspaceID: conn.WorkspaceID})
}

// ErrCredentialResolution marks an error that reached a connection (it exists
// and is in the caller's workspace) but could not resolve one of its stored
// credential values -- a decrypt, secret-store, or reference failure, not a
// missing or cross-workspace connection. Callers that word a not-found and a
// cannot-read differently use errors.Is to tell them apart. It is matched by
// Is() alone, so wrapping leaves the human-readable message untouched.
var ErrCredentialResolution = errors.New("credential resolution failed")

// credResolveError carries ErrCredentialResolution for errors.Is while keeping
// its wrapped error's exact message, so the readable text (which the run log
// and tests assert on) is unchanged.
type credResolveError struct{ err error }

func (e *credResolveError) Error() string        { return e.err.Error() }
func (e *credResolveError) Unwrap() error        { return e.err }
func (e *credResolveError) Is(target error) bool { return target == ErrCredentialResolution }

// credentialError names the connection, the field, where its value was
// to come from, and why it could not be read. Never the value, and never
// an encrypted:// reference's ciphertext: that is described, not quoted.
func credentialError(connID, field, ref string, err error) error {
	source := ref
	if strings.HasPrefix(ref, "encrypted://") {
		source = "its stored encrypted value"
	}
	return &credResolveError{fmt.Errorf("connection %q: %s: could not resolve %s: %w", connID, field, source, err)}
}

// ResolveConnection returns a connection with its credentials resolved.
//
// Most nodes want a URI and get one from Resolve. dbt is different: it needs
// the fields separately, because a dbt profile is structured YAML rather
// than a connection string, so it cannot go through the URI path without
// being taken apart again on the other side.
//
// The returned Connection carries plaintext credentials in memory, the same
// contract Resolve already has, and must not be persisted or logged.
func (cr *ConnectionResolver) ResolveConnection(connID string) (*models.Connection, error) {
	return cr.ResolveConnectionIn(connID, "")
}

// ResolveConnectionIn is ResolveConnection for a pipeline in workspaceID:
// another workspace's connection is refused before its credentials are
// resolved.
func (cr *ConnectionResolver) ResolveConnectionIn(connID, workspaceID string) (*models.Connection, error) {
	return cr.ResolveConnectionScoped(connID, secrets.Scope{WorkspaceID: workspaceID})
}

// ResolveConnectionScoped is ResolveConnectionIn for one node of one run;
// see ResolveWithWarningsScoped.
func (cr *ConnectionResolver) ResolveConnectionScoped(connID string, scope secrets.Scope) (*models.Connection, error) {
	workspaceID := scope.WorkspaceID
	if connID == "" {
		return nil, fmt.Errorf("no conn_id given")
	}
	conn, err := cr.lookup(connID, workspaceID)
	if err != nil {
		return nil, fmt.Errorf("conn_id %q not found: %w", connID, err)
	}
	if !sameWorkspace(conn, workspaceID) {
		return nil, fmt.Errorf(notInWorkspace, connID)
	}
	if err := cr.resolveCredentials(conn, scope); err != nil {
		return nil, err
	}
	return conn, nil
}

// ResolveConnectionByID returns a connection with its credentials already
// resolved to plaintext.
//
// This exists so the control plane can resolve on a worker's behalf. A
// worker that holds no encryption key cannot turn an `encrypted://` ref
// into a password, and giving it the key to do so is exactly what the
// API-only worker exists to avoid: the key decrypts every stored
// credential in the deployment, not the one connection a job needs.
//
// So the resolution happens here, where the key already legitimately
// lives, and only the result crosses the wire. The caller is responsible
// for deciding WHICH connections a given requester may resolve; this
// answers "what is this one", not "may you have it".
//
// The returned value carries plaintext in Password and Extra and is
// never persisted in that form -- the same in-memory-only contract the
// model's own field comments already state.
func (cr *ConnectionResolver) ResolveConnectionByID(connID string) (*models.Connection, error) {
	if cr == nil || cr.store == nil {
		return nil, fmt.Errorf("resolve connection %q: no connection store", connID)
	}
	conn, err := cr.store.GetConnection(connID)
	if err != nil {
		return nil, err
	}
	if conn == nil {
		return nil, fmt.Errorf("resolve connection %q: not found", connID)
	}
	if err := cr.resolveCredentials(conn, secrets.Scope{WorkspaceID: conn.WorkspaceID}); err != nil {
		return nil, err
	}
	return conn, nil
}
