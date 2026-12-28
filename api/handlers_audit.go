package api

import (
	"net/http"

	"github.com/Tnsor-Labs/brokoli/extensions"
	"github.com/go-chi/chi/v5"
)

// auditHandler answers for the audit log, to those who may see each entry.
type auditHandler struct{ log extensions.AuditLogger }

// auditSummary is an entry as a list shows it, without its values.
type auditSummary struct {
	ID         string `json:"id"`
	Timestamp  string `json:"timestamp"`
	UserID     string `json:"user_id"`
	Username   string `json:"username"`
	Action     string `json:"action"`
	Resource   string `json:"resource"`
	ResourceID string `json:"resource_id"`
	IP         string `json:"ip"`
	HasDiff    bool   `json:"has_diff"`
}

func (h *auditHandler) list(w http.ResponseWriter, r *http.Request) {
	filter := extensions.AuditFilter{Limit: 500}
	if u := r.URL.Query().Get("user_id"); u != "" {
		filter.UserID = u
	}
	if a := r.URL.Query().Get("action"); a != "" {
		filter.Action = a
	}
	if res := r.URL.Query().Get("resource"); res != "" {
		filter.Resource = res
	}
	entries, err := h.log.Query(filter)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	// An entry from another organization is not this caller's to list.
	visible := make([]extensions.AuditEntry, 0, len(entries))
	for _, e := range entries {
		if auditEntryVisibleTo(r, e) {
			visible = append(visible, e)
		}
	}
	entries = visible
	if r.URL.Query().Get("detail") != "true" {
		summaries := make([]auditSummary, len(entries))
		for i, e := range entries {
			summaries[i] = auditSummary{
				ID: e.ID, Timestamp: e.Timestamp.Format("2006-01-02T15:04:05Z07:00"),
				UserID: e.UserID, Username: e.Username,
				Action: e.Action, Resource: e.Resource,
				ResourceID: e.ResourceID, IP: e.IP,
				HasDiff: len(e.Before) > 0 || len(e.After) > 0,
			}
		}
		writeJSON(w, http.StatusOK, summaries)
		return
	}
	writeJSON(w, http.StatusOK, entries)
}

// get answers with one of the newest 500 entries, and only with one that list
// shows the same caller: an entry names who acted and carries the values before
// and after the change.
func (h *auditHandler) get(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	entries, err := h.log.Query(extensions.AuditFilter{Limit: 500})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	for _, e := range entries {
		if e.ID != id {
			continue
		}
		if !auditEntryVisibleTo(r, e) {
			// Not found, not forbidden: the two answers together would
			// confirm which ids exist elsewhere, which is most of what an
			// enumeration needs.
			break
		}
		writeJSON(w, http.StatusOK, e)
		return
	}
	writeError(w, http.StatusNotFound, "audit entry not found")
}
