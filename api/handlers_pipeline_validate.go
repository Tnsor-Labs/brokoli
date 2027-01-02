package api

import (
	"context"
	"io"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/Tnsor-Labs/brokoli/engine"
	"github.com/Tnsor-Labs/brokoli/models"
)

const (
	// nodeAnswerTimeout is how long a request waits for what plugins say
	// about the nodes of a pipeline, its turn included.
	nodeAnswerTimeout = 30 * time.Second
	// maxNodeAnswers is how many requests ask plugins at the same time. Each
	// starts a process.
	maxNodeAnswers = 4
)

var nodeAnswers = make(chan struct{}, maxNodeAnswers)

// validation is the answer of both validate endpoints.
type validation struct {
	Valid    bool     `json:"valid"`
	Errors   []string `json:"errors"`
	Warnings []string `json:"warnings"`
}

// Validate checks a saved pipeline.
func (h *PipelineHandler) Validate(w http.ResponseWriter, r *http.Request) {
	p, ok := pipelineToRead(w, r, h.store, chi.URLParam(r, "id"))
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, h.validate(r, p, nil))
}

// ValidateDocument checks the pipeline in the request's body, and saves
// nothing (#109 M2).
func (h *PipelineHandler) ValidateDocument(w http.ResponseWriter, r *http.Request) {
	p, err := models.DecodePipelineStrict(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, h.validate(r, p, p.Validate()))
}

// ValidateDocumentNodes says what is wrong with each node of the pipeline in
// the request's body. It saves nothing and asks no plugin, so an editor can
// call it while somebody types.
func (h *PipelineHandler) ValidateDocumentNodes(w http.ResponseWriter, r *http.Request) {
	p, err := models.DecodePipelineStrict(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeNodeIssues(w, p)
}

func writeNodeIssues(w http.ResponseWriter, p *models.Pipeline) {
	issues := engine.ValidateNodes(p.Nodes)
	if issues == nil {
		issues = []engine.NodeValidationResult{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"issues": issues})
}

// validate checks what saving p would, and then asks the plugins about their
// nodes. first is what was found wrong before.
func (h *PipelineHandler) validate(r *http.Request, p *models.Pipeline, first error) validation {
	v := validation{Errors: []string{}, Warnings: append([]string{}, engine.CredentialWarnings(p)...)}
	if first != nil {
		v.Errors = append(v.Errors, first.Error())
	}
	v.Errors = append(v.Errors, engine.ValidatePipeline(p, h.executors...).Errors...)
	if questions := engine.QuestionsAbout(p, h.executors...); questions.Any() {
		errs, warnings := h.askPlugins(r, questions)
		v.Errors = append(v.Errors, errs...)
		v.Warnings = append(v.Warnings, warnings...)
	}
	v.Valid = len(v.Errors) == 0
	return v
}

func (h *PipelineHandler) askPlugins(r *http.Request, questions *engine.NodeQuestions) (errs, warnings []string) {
	// Who can only look may validate too, but not start a process with a
	// config of their own.
	if h.mayChange == nil || !h.mayChange(r) {
		return nil, []string{"Plugins were not asked about their nodes: that needs the permission to create or edit pipelines"}
	}
	ctx, cancel := context.WithTimeout(r.Context(), nodeAnswerTimeout)
	defer cancel()
	select {
	case nodeAnswers <- struct{}{}:
		defer func() { <-nodeAnswers }()
	case <-ctx.Done():
		return nil, []string{"Plugins were not asked about their nodes: the server is busy with other pipelines"}
	}
	return questions.Ask(ctx)
}

// permitted reports whether gate, the permission check of a route, lets r pass.
func permitted(gate func(http.Handler) http.Handler, r *http.Request) bool {
	passed := false
	gate(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { passed = true })).ServeHTTP(discard{}, r)
	return passed
}

// discard is a response that nobody gets.
type discard struct{}

func (discard) Header() http.Header         { return http.Header{} }
func (discard) Write(b []byte) (int, error) { return len(b), nil }
func (discard) WriteHeader(int)             {}
