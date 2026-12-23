package api

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Tnsor-Labs/brokoli/engine"
	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/store"
)

// GeneratorStore keeps who answers for each generator, and which pipelines
// each one made (ADR-050 phase 4).
type GeneratorStore struct {
	db      *sql.DB
	dialect string
}

// generatorAuthor is the person who last saved a generator, and what they
// saved. Its runs act with that person's permissions, for that definition
// only: a definition that reached the store another way is nobody's.
type generatorAuthor struct {
	UserID     string
	Name       string
	Kind       string
	Definition string // definitionDigest
}

// generatedPipeline ties a pipeline to the generator and key it was made
// from.
type generatedPipeline struct {
	PipelineID  string
	GeneratorID string
	Key         string
	// Output is the digest of the definition the generator last returned,
	// and InputFingerprint what it was made from.
	Output           string
	InputFingerprint string
	RunID            string
	ChangeRequestID  string // the last change proposed instead of made
	UpdatedAt        time.Time
	RetiredAt        *time.Time
	WasEnabled       bool // when it was retired
}

// NewGeneratorStore creates the store and its tables.
func NewGeneratorStore(db *sql.DB) (*GeneratorStore, error) {
	gs := &GeneratorStore{db: db, dialect: detectUserStoreDialect(db)}
	create := func() error {
		for _, stmt := range []string{
			`CREATE TABLE IF NOT EXISTS generators (
				pipeline_id TEXT PRIMARY KEY,
				author_id TEXT NOT NULL,
				author_name TEXT NOT NULL DEFAULT '',
				author_kind TEXT NOT NULL DEFAULT 'person',
				definition TEXT NOT NULL,
				last_run_id TEXT NOT NULL DEFAULT '',
				last_run_at BIGINT NOT NULL DEFAULT 0
			)`,
			`CREATE TABLE IF NOT EXISTS generated_pipelines (
				pipeline_id TEXT PRIMARY KEY,
				generator_id TEXT NOT NULL,
				item_key TEXT NOT NULL,
				output TEXT NOT NULL,
				input_fingerprint TEXT NOT NULL DEFAULT '',
				run_id TEXT NOT NULL DEFAULT '',
				change_request_id TEXT NOT NULL DEFAULT '',
				updated_at BIGINT NOT NULL,
				retired_at BIGINT NOT NULL DEFAULT 0,
				was_enabled INTEGER NOT NULL DEFAULT 0,
				UNIQUE (generator_id, item_key)
			)`,
			`CREATE TABLE IF NOT EXISTS generator_answers (
				generator_id TEXT PRIMARY KEY,
				run_id TEXT NOT NULL,
				request TEXT NOT NULL,
				changes TEXT NOT NULL
			)`,
		} {
			if _, err := db.Exec(stmt); err != nil {
				return fmt.Errorf("create the generator tables: %w", err)
			}
		}
		return nil
	}
	if gs.dialect == "postgres" {
		return gs, store.WithMigrationLock(db, create)
	}
	return gs, create()
}

func (gs *GeneratorStore) q(query string) string { return dialectQuery(gs.dialect, query) }

func (gs *GeneratorStore) setAuthor(pipelineID string, a generatorAuthor) error {
	_, err := gs.db.Exec(gs.q(`INSERT INTO generators (pipeline_id, author_id, author_name, author_kind, definition) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (pipeline_id) DO UPDATE SET author_id = excluded.author_id, author_name = excluded.author_name,
			author_kind = excluded.author_kind, definition = excluded.definition`),
		pipelineID, a.UserID, a.Name, a.Kind, a.Definition)
	return err
}

// author answers sql.ErrNoRows when nobody saved this generator.
func (gs *GeneratorStore) author(pipelineID string) (a generatorAuthor, err error) {
	err = gs.db.QueryRow(gs.q(`SELECT author_id, author_name, author_kind, definition FROM generators WHERE pipeline_id = ?`), pipelineID).
		Scan(&a.UserID, &a.Name, &a.Kind, &a.Definition)
	return a, err
}

// Generators implements engine.GeneratorLister.
func (gs *GeneratorStore) Generators(orgID, workspaceID string) ([]string, error) {
	rows, err := gs.db.Query(gs.q(`SELECT g.pipeline_id FROM generators g JOIN pipelines p ON p.id = g.pipeline_id
		WHERE COALESCE(p.org_id, '') = ? AND COALESCE(p.workspace_id, '') = ?`), orgID, workspaceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close() //nolint:errcheck
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// claimRun makes runID the run whose pipelines count, and reports false when
// a run that started later already is.
func (gs *GeneratorStore) claimRun(pipelineID, runID string, startedAt time.Time) (bool, error) {
	at := startedAt.UnixMicro()
	res, err := gs.db.Exec(gs.q(`UPDATE generators SET last_run_id = ?, last_run_at = ?
		WHERE pipeline_id = ? AND (last_run_at < ? OR last_run_id = ? OR last_run_id = '')`),
		runID, at, pipelineID, at, runID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// answer is what the generator's last run was told, when that run asked for
// just this: a worker that lost the answer asks again.
func (gs *GeneratorStore) answer(generatorID, runID, request string) ([]engine.GeneratedChange, bool, error) {
	var stored string
	err := gs.db.QueryRow(gs.q(`SELECT changes FROM generator_answers WHERE generator_id = ? AND run_id = ? AND request = ?`),
		generatorID, runID, request).Scan(&stored)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	var changes []engine.GeneratedChange
	err = json.Unmarshal([]byte(stored), &changes)
	return changes, err == nil, err
}

func (gs *GeneratorStore) saveAnswer(generatorID, runID, request string, changes []engine.GeneratedChange) error {
	stored, err := json.Marshal(changes)
	if err != nil {
		return err
	}
	_, err = gs.db.Exec(gs.q(`INSERT INTO generator_answers (generator_id, run_id, request, changes) VALUES (?, ?, ?, ?)
		ON CONFLICT (generator_id) DO UPDATE SET run_id = excluded.run_id, request = excluded.request, changes = excluded.changes`),
		generatorID, runID, request, string(stored))
	return err
}

// lock keeps the processes that share the database from applying for one
// generator at the same time, until unlock. The caller has already seen to
// its own process, which is all there is on SQLite.
func (gs *GeneratorStore) lock(ctx context.Context, generatorID string) (unlock func(), err error) {
	if gs.dialect != "postgres" {
		return func() {}, nil
	}
	conn, err := gs.db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	release := func() {
		// Ending the session releases the lock, whatever state it is in.
		_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		_ = conn.Close()
	}
	if _, err := conn.ExecContext(ctx, `SELECT pg_advisory_lock(hashtextextended($1, 0))`, "brokoli generator "+generatorID); err != nil {
		release()
		return nil, err
	}
	return release, nil
}

const generatedColumns = `pipeline_id, generator_id, item_key, output, input_fingerprint, run_id, change_request_id,
	updated_at, retired_at, was_enabled`

// scanGenerated reads generatedColumns, and into more what follows them.
func scanGenerated(row interface{ Scan(...any) error }, more ...any) (*generatedPipeline, error) {
	var g generatedPipeline
	var updated, retired int64
	var enabled int
	if err := row.Scan(append([]any{&g.PipelineID, &g.GeneratorID, &g.Key, &g.Output, &g.InputFingerprint, &g.RunID, &g.ChangeRequestID,
		&updated, &retired, &enabled}, more...)...); err != nil {
		return nil, err
	}
	g.UpdatedAt, g.WasEnabled = time.UnixMicro(updated).UTC(), enabled == 1
	if retired != 0 {
		at := time.UnixMicro(retired).UTC()
		g.RetiredAt = &at
	}
	return &g, nil
}

// madeBy lists the pipelines of one generator, retired ones included, by key.
func (gs *GeneratorStore) madeBy(generatorID string) ([]generatedPipeline, error) {
	rows, err := gs.db.Query(gs.q(`SELECT `+generatedColumns+` FROM generated_pipelines WHERE generator_id = ? ORDER BY item_key`), generatorID)
	if err != nil {
		return nil, err
	}
	defer rows.Close() //nolint:errcheck
	var out []generatedPipeline
	for rows.Next() {
		g, err := scanGenerated(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *g)
	}
	return out, rows.Err()
}

// describe lists gen's pipelines as the API shows them, by key.
func (gs *GeneratorStore) describe(gen *models.Pipeline) ([]GeneratedPipelineInfo, error) {
	columns := "g." + strings.Join(strings.Fields(generatedColumns), " g.")
	rows, err := gs.db.Query(gs.q(`SELECT `+columns+`, COALESCE(p.pipeline_id, ''), p.name, p.enabled
		FROM generated_pipelines g JOIN pipelines p ON p.id = g.pipeline_id
		WHERE g.generator_id = ? AND COALESCE(p.org_id, '') = ? AND COALESCE(p.workspace_id, '') = ? ORDER BY g.item_key`),
		gen.ID, gen.OrgID, gen.WorkspaceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close() //nolint:errcheck
	out := []GeneratedPipelineInfo{}
	for rows.Next() {
		var pipelineID, name string
		var enabled bool
		g, err := scanGenerated(rows, &pipelineID, &name, &enabled)
		if err != nil {
			return nil, err
		}
		out = append(out, g.info(pipelineID, name, enabled))
	}
	return out, rows.Err()
}

// origin is the generator and key pipelineID was made from, or nil when no
// generator made it.
func (gs *GeneratorStore) origin(pipelineID string) (*generatedPipeline, error) {
	g, err := scanGenerated(gs.db.QueryRow(gs.q(`SELECT `+generatedColumns+` FROM generated_pipelines WHERE pipeline_id = ?`), pipelineID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return g, err
}

func (gs *GeneratorStore) save(g *generatedPipeline) error {
	var retired int64
	if g.RetiredAt != nil {
		retired = g.RetiredAt.UnixMicro()
	}
	enabled := 0
	if g.WasEnabled {
		enabled = 1
	}
	// A key whose pipeline was deleted by hand gets a new pipeline.
	if _, err := gs.db.Exec(gs.q(`DELETE FROM generated_pipelines WHERE generator_id = ? AND item_key = ? AND pipeline_id <> ?`),
		g.GeneratorID, g.Key, g.PipelineID); err != nil {
		return err
	}
	_, err := gs.db.Exec(gs.q(`INSERT INTO generated_pipelines (`+generatedColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (pipeline_id) DO UPDATE SET output = excluded.output, input_fingerprint = excluded.input_fingerprint,
			run_id = excluded.run_id, change_request_id = excluded.change_request_id, updated_at = excluded.updated_at,
			retired_at = excluded.retired_at, was_enabled = excluded.was_enabled`),
		g.PipelineID, g.GeneratorID, g.Key, g.Output, g.InputFingerprint, g.RunID, g.ChangeRequestID,
		g.UpdatedAt.UnixMicro(), retired, enabled)
	return err
}

// forget drops what is known of a deleted pipeline. The pipelines a deleted
// generator made stay, and are ordinary ones from then on.
func (gs *GeneratorStore) forget(pipelineID string) error {
	for _, stmt := range []string{
		`UPDATE pipelines SET source = '` + models.PipelineSourceUI + `' WHERE source = '` + models.PipelineSourceGenerated + `'
			AND id IN (SELECT pipeline_id FROM generated_pipelines WHERE generator_id = ?)`,
		`DELETE FROM generated_pipelines WHERE generator_id = ?`,
		`DELETE FROM generated_pipelines WHERE pipeline_id = ?`,
		`DELETE FROM generator_answers WHERE generator_id = ?`,
		`DELETE FROM generators WHERE pipeline_id = ?`,
	} {
		if _, err := gs.db.Exec(gs.q(stmt), pipelineID); err != nil {
			return err
		}
	}
	return nil
}

// definitionDigest identifies what a pipeline does. Its identity, its canvas
// layout and whether it is enabled are not part of that: a person may pause
// or rearrange a pipeline without changing it.
func definitionDigest(p *models.Pipeline) (string, error) {
	cp := *p
	cp.Nodes = withoutPositionsDeep(p.Nodes)
	data, err := json.Marshal(cp)
	if err != nil {
		return "", err
	}
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err != nil {
		return "", err
	}
	for field, value := range doc {
		// An absent field and an empty one mean the same, and a store may
		// give back either.
		graph := field == "nodes" || field == "edges"
		if (diffIgnored[field] && !graph) || field == "enabled" || isEmptyValue(value) {
			delete(doc, field)
		}
	}
	if data, err = json.Marshal(doc); err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

func withoutPositionsDeep(nodes []models.Node) []models.Node {
	out := withoutPositions(nodes)
	for i := range out {
		if out[i].Config == nil {
			out[i].Config = map[string]any{}
		}
		if len(out[i].Nodes) > 0 {
			out[i].Nodes = withoutPositionsDeep(out[i].Nodes)
		}
	}
	return out
}
