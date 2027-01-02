package api

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/Tnsor-Labs/brokoli/crypto"
	"github.com/Tnsor-Labs/brokoli/engine"
	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/pkg/identity"
	"github.com/Tnsor-Labs/brokoli/pkg/secrets"
	"github.com/Tnsor-Labs/brokoli/store"
	"github.com/go-chi/chi/v5"
)

type ConnectionHandler struct {
	store  store.Store
	crypto *crypto.Config
	// creds resolves a connection's credential references for the test,
	// with the same chain a run resolves them with (#752).
	creds *engine.ConnectionResolver
	// nativeWorker returns the isolated worker that tests a connection read
	// through a native driver; nil, or a nil result, means there is none.
	// A function, because the server wires its worker after routes exist.
	nativeWorker func() engine.NativeADBCRunner
	// tokens is the deployment's OIDC token source, for connections that
	// authenticate by workload identity federation. Nil when there is none.
	tokens identity.TokenSource
	// secretStores resolves and checks secret:// references (ADR-041).
	// Nil when the server has no secret stores.
	secretStores *engine.SecretStoreResolver
}

// useSecretStores makes the connection test resolve secret:// references
// through res, with the chain a run uses, and lets saving check them.
func (h *ConnectionHandler) useSecretStores(res *engine.SecretStoreResolver) {
	chain := secrets.NewDefaultChain(h.crypto)
	chain.Register(res)
	h.creds = engine.NewConnectionResolver(h.store, chain)
	h.secretStores = res
}

// find is the connection that the route names, in the workspace the request
// acts in. Otherwise it has written the answer, and ok is false.
func (h *ConnectionHandler) find(w http.ResponseWriter, r *http.Request) (c *models.Connection, ok bool) {
	c, err := scopedStore(h.store, r).Connection(chi.URLParam(r, "connId"))
	switch {
	case errors.Is(err, store.ErrNotVisible):
		writeError(w, http.StatusNotFound, "connection not found")
	case err != nil:
		writeError(w, http.StatusInternalServerError, err.Error())
	}
	return c, err == nil
}

func NewConnectionHandler(s store.Store, c *crypto.Config) *ConnectionHandler {
	// The chain is built the way serve builds the one runs use
	// (secrets.NewDefaultChain over the same key), so a reference the test
	// resolves is one a run on this server resolves, allowlists included.
	return &ConnectionHandler{store: s, crypto: c, creds: engine.NewConnectionResolver(s, secrets.NewDefaultChain(c))}
}

func (h *ConnectionHandler) List(w http.ResponseWriter, r *http.Request) {
	scoped := scopedStore(h.store, r)
	// Paginated — use SQL LIMIT/OFFSET
	if r.URL.Query().Get("page") != "" {
		pp := ParsePageParams(r)
		conns, total, err := scoped.ConnectionsPage(pp.Limit(), pp.Offset())
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		maskConnections(conns)
		if conns == nil {
			conns = []models.Connection{}
		}
		writeJSON(w, http.StatusOK, store.NewPageResult(conns, total, pp))
		return
	}

	conns, err := scoped.Connections()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if conns == nil {
		conns = []models.Connection{}
	}
	maskConnections(conns)
	writeJSON(w, http.StatusOK, conns)
}

func (h *ConnectionHandler) Get(w http.ResponseWriter, r *http.Request) {
	c, ok := h.find(w, r)
	if !ok {
		return
	}
	maskConnection(c)
	writeJSON(w, http.StatusOK, c)
}

func (h *ConnectionHandler) Create(w http.ResponseWriter, r *http.Request) {
	var c models.Connection
	if err := decodeJSON(w, r, &c); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON")
		return
	}

	if c.ConnID == "" {
		writeError(w, http.StatusBadRequest, "conn_id is required")
		return
	}
	if c.Type == "" {
		writeError(w, http.StatusBadRequest, "type is required")
		return
	}

	// Validate conn_id format (slug-like)
	c.ConnID = strings.ToLower(strings.TrimSpace(c.ConnID))

	c.ID = common.NewID()
	now := time.Now()
	c.CreatedAt = now
	c.UpdatedAt = now

	ws, ok := writeWorkspace(r, c.WorkspaceID)
	if !ok {
		writeError(w, http.StatusForbidden, "workspace_id must be the workspace this request acts in")
		return
	}
	c.WorkspaceID = ws

	if msg := h.problem(r, &c, nil); msg != "" {
		writeError(w, http.StatusBadRequest, msg)
		return
	}
	if err := h.seal(r.Context(), &c); err != nil {
		writeError(w, http.StatusInternalServerError, "encryption failed")
		return
	}

	if err := scopedStore(h.store, r).CreateConnection(&c); err != nil {
		if strings.Contains(err.Error(), "UNIQUE") || strings.Contains(err.Error(), "unique") {
			writeError(w, http.StatusConflict, "conn_id already exists")
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	maskConnection(&c)
	AuditLog(r, "create", "connection", c.ConnID, nil, connectionAudit(&c))
	writeJSON(w, http.StatusCreated, c)
}

func (h *ConnectionHandler) Update(w http.ResponseWriter, r *http.Request) {
	existing, ok := h.find(w, r)
	if !ok {
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, maxConnectionBodyBytes))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	var c models.Connection
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &c); err != nil || json.Unmarshal(body, &fields) != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	keepUnsent(&c, existing, fields)
	// A client that read this connection back got masked credentials. Echoing
	// them into an update means "unchanged", never "set the credential to the
	// mask".
	unmaskCredentials(&c)
	if msg := h.problem(r, &c, existing); msg != "" {
		writeError(w, http.StatusBadRequest, msg)
		return
	}
	if msg := movedSecretsProblem(&c, existing); msg != "" {
		writeError(w, http.StatusBadRequest, msg)
		return
	}
	// What was typed is sealed before what is stored is put back: that is
	// sealed already.
	if err := h.seal(r.Context(), &c); err != nil {
		writeError(w, http.StatusInternalServerError, "encryption failed")
		return
	}
	keepSecrets(&c, existing)

	if err := scopedStore(h.store, r).UpdateConnection(&c); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	maskConnection(&c)
	AuditLog(r, "update", "connection", c.ConnID, nil, connectionAudit(&c))
	writeJSON(w, http.StatusOK, c)
}

func (h *ConnectionHandler) Delete(w http.ResponseWriter, r *http.Request) {
	existing, ok := h.find(w, r)
	if !ok {
		return
	}
	if err := scopedStore(h.store, r).DeleteConnection(existing); err != nil {
		writeError(w, http.StatusNotFound, "connection not found")
		return
	}
	AuditLog(r, "delete", "connection", existing.ConnID, nil, nil)
	w.WriteHeader(http.StatusNoContent)
}

// connectionAudit is what the audit log keeps of a saved connection.
func connectionAudit(c *models.Connection) map[string]any {
	entry := map[string]any{"type": string(c.Type), "host": c.Host}
	if c.HostKey != "" {
		entry["host_key"] = c.HostKey
	}
	if c.SkipHostKeyCheck {
		entry["insecure_skip_host_key_check"] = true
	}
	return entry
}

// maxConnectionBodyBytes bounds a connection create or update request.
const maxConnectionBodyBytes = 1 << 20

// maskedRef is what Get and List return in place of an encrypted credential
// ref, and maskedSecret is the same for a bare password. Both are sentinels,
// not values: a client doing read-modify-write against the REST API sends
// them straight back, so the update path has to read them as "unchanged".
// Storing one as though it were the credential destroys the real one, and
// nothing surfaces until the next run tries to use the connection.
const (
	maskedRef    = "encrypted://********"
	maskedSecret = "********"
)

// maskRef returns a credential reference as the API may show it (#755).
//
// "encrypted://<ciphertext>" becomes "encrypted://********": the body is
// the credential itself, encrypted under the server's key, and nobody needs
// to see it to edit the connection.
//
// Every other reference -- "env://NAME", "vault://path#key",
// "k8s://ns/secret/key" -- is returned as stored. It is the location of a
// credential, not the credential, and it is what a user types: the form
// shows it so the connection can be edited without retyping it, and a
// reference to a workspace's own secret store (ADR-041) has to be visible
// to be usable. Reading it requires access to the connection; resolving it
// requires the operator's allowlist on the machine that runs the node.
func maskRef(ref string) string {
	if ref == "" {
		return ""
	}
	if strings.HasPrefix(ref, "encrypted://") {
		return maskedRef
	}
	return ref
}

// unmaskCredentials normalises the sentinels a client may echo back into the
// empty values that mean "keep what is stored".
func unmaskCredentials(c *models.Connection) {
	if c.PasswordRef == maskedRef {
		c.PasswordRef = ""
	}
	if c.ExtraRef == maskedRef {
		c.ExtraRef = ""
	}
	if c.Password == maskedSecret {
		c.Password = ""
	}
	if c.Extra == maskedSecret {
		c.Extra = ""
	}
}
