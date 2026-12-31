package api

// Task bundle API: the host's read/write endpoints for tenant-scoped,
// content-addressed archives, the byte store that the bundle reference of a
// node resolves against at run time. A code node has a task-bundle/1
// (ADR-031) under /api/task-bundles, and a task node a task-bundle/v2
// (ADR-033) under /api/task-bundles-v2. The two are apart (ADR-035 Decision
// 1), and their endpoints do the same.
//
// Uploads are POST /{digest}: the digest is in the URL, not the body, so a
// client can never claim a digest it did not actually hash. The store checks
// the digest and what is in the archive before a single byte is persisted
// (Decision 6's verify-on-upload half), so a malformed bundle fails where the
// author is looking, not at first pipeline run. A byte-identical re-upload is
// a no-op (201 then 200 unchanged); a different archive claiming an occupied
// digest is a 409 collision.
//
// Fetch is GET /{digest}: raw bytes with an ETag equal
// to the digest, the same fetch-by-digest shape as the plugin archive
// endpoint — the pull path a worker would use on a remote engine.
//
// Permissioning: uploads are pipelines.create (authorship of artifacts
// is authorship of pipelines); fetches are auth-only, matching the
// plugin archive endpoint. Both are org-scoped by the same
// pipelineOrg semantics as pipeline authorship, and the store is
// keyed by (org_id, digest), so one tenant can never read or collide
// with another tenant's bundle even when both reference the same digest.

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/Tnsor-Labs/brokoli/pkg/taskbundle"
	"github.com/Tnsor-Labs/brokoli/pkg/taskbundlev2"
	"github.com/Tnsor-Labs/brokoli/store"
	"github.com/go-chi/chi/v5"
)

// TaskBundleHandler serves the endpoints of one format. A store has the
// capability to keep bundles or not, and one that a host wrote before there was
// such a thing answers with a 503.
type TaskBundleHandler struct {
	format   string
	maxBytes int64
	put      func(orgID, digest string, archive []byte) (bool, error) // nil without the capability
	get      func(orgID, digest string) ([]byte, error)
}

// NewTaskBundleHandler is for the bundles of code nodes.
func NewTaskBundleHandler(s store.Store) *TaskBundleHandler {
	h := &TaskBundleHandler{format: taskbundle.Format, maxBytes: taskbundle.MaxArchiveBytes}
	if bundles, ok := s.(store.TaskBundleStore); ok {
		h.put, h.get = bundles.PutTaskBundle, bundles.GetTaskBundle
	}
	return h
}

// NewTaskBundleV2Handler is for the bundles of task nodes.
func NewTaskBundleV2Handler(s store.Store) *TaskBundleHandler {
	h := &TaskBundleHandler{format: taskbundlev2.Format, maxBytes: taskbundlev2.MaxArchiveBytes}
	if bundles, ok := s.(store.TaskBundleV2Store); ok {
		h.put, h.get = bundles.PutTaskBundleV2, bundles.GetTaskBundleV2
	}
	return h
}

// digest is the one in the URL. It has written the error when there is none,
// or when the store cannot keep bundles.
func (h *TaskBundleHandler) digest(w http.ResponseWriter, r *http.Request) (string, bool) {
	if h.put == nil {
		writeError(w, http.StatusServiceUnavailable, "task bundle storage is not available on this server")
		return "", false
	}
	digest := chi.URLParam(r, "digest")
	if !taskbundle.IsDigest(digest) {
		writeError(w, http.StatusBadRequest, "digest must be a content address of the form \"sha256:<64 hex chars>\"")
		return "", false
	}
	return digest, true
}

func (h *TaskBundleHandler) uploadOrg(w http.ResponseWriter, r *http.Request) (string, bool) {
	orgID := GetOrgIDFromRequest(r)
	if orgID != "" {
		return orgID, true
	}
	if OrgResolverFunc != nil {
		writeError(w, http.StatusBadRequest,
			"cannot upload task bundle: user has no organization membership")
		return "", false
	}
	return "", true
}

// Upload stores the archive in the request body under the digest in the URL.
func (h *TaskBundleHandler) Upload(w http.ResponseWriter, r *http.Request) {
	digest, ok := h.digest(w, r)
	if !ok {
		return
	}
	orgID, ok := h.uploadOrg(w, r)
	if !ok {
		return
	}
	archive, err := io.ReadAll(io.LimitReader(r.Body, h.maxBytes+1))
	if err != nil {
		writeError(w, http.StatusBadRequest, "failed to read uploaded archive")
		return
	}
	if int64(len(archive)) > h.maxBytes {
		writeError(w, http.StatusRequestEntityTooLarge,
			fmt.Sprintf("task bundle exceeds the %d-byte limit", h.maxBytes))
		return
	}

	created, err := h.put(orgID, digest, archive)
	switch {
	case errors.Is(err, store.ErrTaskBundleInvalid):
		writeError(w, http.StatusBadRequest, err.Error())
		return
	case errors.Is(err, store.ErrTaskBundleCollision), errors.Is(err, store.ErrTaskBundleV2Collision):
		writeError(w, http.StatusConflict, err.Error())
		return
	case err != nil:
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	status, state := http.StatusOK, "unchanged"
	if created {
		status, state = http.StatusCreated, "stored"
	}
	writeJSON(w, status, map[string]any{
		"status":     state,
		"digest":     digest,
		"format":     h.format,
		"size_bytes": len(archive),
	})
}

// Get serves the stored archive bytes for an org-scoped digest. The ETag
// is the digest itself, and If-None-Match short-circuits, so a re-fetch
// is a cheap 304 exactly when the digest already guarantees the bytes
// have not changed.
func (h *TaskBundleHandler) Get(w http.ResponseWriter, r *http.Request) {
	digest, ok := h.digest(w, r)
	if !ok {
		return
	}
	archive, err := h.get(GetOrgIDFromRequest(r), digest)
	switch {
	case errors.Is(err, store.ErrTaskBundleNotFound), errors.Is(err, store.ErrTaskBundleV2NotFound):
		writeError(w, http.StatusNotFound, "no task bundle with digest "+digest+" for this org")
		return
	case err != nil:
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("X-Content-SHA256", digest)
	w.Header().Set("ETag", `"`+digest+`"`)
	if match := r.Header.Get("If-None-Match"); match == `"`+digest+`"` {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	_, _ = io.Copy(w, bytes.NewReader(archive))
}
