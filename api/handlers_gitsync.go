package api

import (
	"net/http"

	"github.com/Tnsor-Labs/brokoli/extensions"
	"github.com/Tnsor-Labs/brokoli/store"
	"github.com/go-chi/chi/v5"
)

// gitSyncHandler answers for a distribution's git sync.
type gitSyncHandler struct {
	store store.Store
	sync  extensions.GitSyncProvider
}

func (h *gitSyncHandler) config(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, h.sync.Config())
}

func (h *gitSyncHandler) status(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, h.sync.Status())
}

func (h *gitSyncHandler) pull(w http.ResponseWriter, r *http.Request) {
	count, err := h.sync.Pull()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	AuditLog(r, "git_pull", "repository", "", nil, map[string]any{"imported": count})
	writeJSON(w, http.StatusOK, map[string]any{
		"imported": count,
	})
}

// push exports the named pipeline into the repository.
func (h *gitSyncHandler) push(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	// The push names a pipeline by id or by pipeline_id. Either must be one
	// that the caller may change, or they could commit the definition of
	// another organization's pipeline.
	p, ok := pipelineToChangeNamed(w, r, h.store, id)
	if !ok {
		return
	}
	// The pipeline checked above, by its own id: a pipeline_id would resolve
	// again downstream, outside the caller's organization, to whichever
	// pipeline had that name first.
	if err := h.sync.Push(p.ID); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	AuditLog(r, "git_push", "pipeline", p.ID, nil, map[string]any{"name": p.Name})
	writeJSON(w, http.StatusOK, map[string]any{
		"pushed": id,
	})
}
