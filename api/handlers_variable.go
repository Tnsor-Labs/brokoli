package api

import (
	"net/http"
	"strings"
	"time"

	"github.com/Tnsor-Labs/brokoli/crypto"
	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/store"
	"github.com/go-chi/chi/v5"
)

type VariableHandler struct {
	store  store.Store
	crypto *crypto.Config
}

func NewVariableHandler(s store.Store, c *crypto.Config) *VariableHandler {
	return &VariableHandler{store: s, crypto: c}
}

func (h *VariableHandler) List(w http.ResponseWriter, r *http.Request) {
	vars, err := scopedStore(h.store, r).Variables()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if vars == nil {
		vars = []models.Variable{}
	}
	for i := range vars {
		if vars[i].Type == models.VarTypeSecret {
			vars[i].Value = "********"
		}
	}

	// Paginated response when ?page= is set
	if r.URL.Query().Get("page") != "" {
		pp := ParsePageParams(r)
		total := len(vars)
		start := pp.Offset()
		end := start + pp.Limit()
		if start > total {
			start = total
		}
		if end > total {
			end = total
		}
		writeJSON(w, http.StatusOK, PaginateSlice(vars[start:end], total, pp))
		return
	}

	writeJSON(w, http.StatusOK, vars)
}

func (h *VariableHandler) Get(w http.ResponseWriter, r *http.Request) {
	key := chi.URLParam(r, "key")
	v, err := scopedStore(h.store, r).Variable(key)
	if err != nil {
		writeError(w, http.StatusNotFound, "variable not found")
		return
	}
	if v.Type == models.VarTypeSecret {
		v.Value = "********"
	}
	writeJSON(w, http.StatusOK, v)
}

func (h *VariableHandler) Set(w http.ResponseWriter, r *http.Request) {
	var v models.Variable
	if err := decodeJSON(w, r, &v); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON")
		return
	}

	// PUT /variables/{key} names the variable in its path. The body used to
	// win silently, so a request authorized for one key wrote another.
	if urlKey := chi.URLParam(r, "key"); urlKey != "" {
		if v.Key == "" {
			v.Key = urlKey
		} else if v.Key != urlKey {
			writeError(w, http.StatusBadRequest, "key in the body does not match the key in the path")
			return
		}
	}
	if v.Key == "" {
		writeError(w, http.StatusBadRequest, "key is required")
		return
	}

	// Validate key format (alphanumeric, dots, underscores, hyphens)
	v.Key = strings.TrimSpace(v.Key)
	if v.Type == "" {
		v.Type = models.VarTypeString
	}

	now := time.Now()

	ws, ok := writeWorkspace(r, v.WorkspaceID)
	if !ok {
		writeError(w, http.StatusForbidden, "workspace_id must be the workspace this request acts in")
		return
	}
	v.WorkspaceID = ws

	// Check if update (preserve created_at)
	//
	// keptCiphertext records that the value below is the stored one,
	// which is ALREADY encrypted. Without it the encrypt step cannot tell
	// restored ciphertext from a freshly typed secret -- neither is empty
	// and neither is the mask -- so saving a secret without re-entering
	// its value encrypted the ciphertext a second time. A pipeline then
	// decrypted once and got ciphertext, and the only way to recover was
	// to type the secret again.
	keptCiphertext := false
	scoped := scopedStore(h.store, r)
	existing, err := scoped.VariableIn(v.WorkspaceID, v.Key)
	if err == nil {
		v.CreatedAt = existing.CreatedAt
		// If secret and value is masked, keep the existing encrypted value
		if v.Type == models.VarTypeSecret && (v.Value == "********" || v.Value == "") {
			v.Value = existing.Value
			keptCiphertext = true
		}
	} else {
		v.CreatedAt = now
	}
	v.UpdatedAt = now

	// Encrypt secret values
	if v.Type == models.VarTypeSecret && !keptCiphertext && v.Value != "" && v.Value != "********" {
		enc, err := h.crypto.EncryptInScope(r.Context(), v.WorkspaceID, v.Value)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "encryption failed")
			return
		}
		v.Value = enc
	}

	if err := scoped.SetVariable(&v); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	AuditLog(r, "set", "variable", v.Key, nil, map[string]any{"type": string(v.Type)})

	// Return with masked secret
	if v.Type == models.VarTypeSecret {
		v.Value = "********"
	}
	writeJSON(w, http.StatusOK, v)
}

func (h *VariableHandler) Delete(w http.ResponseWriter, r *http.Request) {
	key := chi.URLParam(r, "key")
	if err := scopedStore(h.store, r).DeleteVariable(key); err != nil {
		writeError(w, http.StatusNotFound, "variable not found")
		return
	}
	AuditLog(r, "delete", "variable", key, nil, nil)
	w.WriteHeader(http.StatusNoContent)
}
