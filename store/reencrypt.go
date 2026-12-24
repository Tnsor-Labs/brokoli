package store

import (
	"context"
	"database/sql"
	"encoding/base64"
	"fmt"
	"strings"

	"github.com/Tnsor-Labs/brokoli/crypto"
)

// Re-encrypt sweep (ADR-051, Stage 1b).
//
// Stage 1 made new writes use the envelope format while legacy blobs kept
// decrypting under the master key. This sweep rewrites the legacy blobs that
// already exist so every stored credential ends up in the envelope format and
// the legacy read path can eventually be dropped.
//
// It is deliberately a separate, operator-invoked command rather than a
// startup migration: the data rewrite should be rehearsed on a copy of the
// database first, and it needs the crypto layer (decrypt then re-encrypt),
// which a store migration's bare *sql.Tx does not have.
//
// Safety comes from two properties:
//   - A value is rewritten only when it decrypts as a legacy blob under the
//     current key. AES-GCM authenticates, so Decrypt fails on anything that is
//     not genuine ciphertext; such a value is counted and left untouched, never
//     re-encrypted into garbage.
//   - An already-envelope value is skipped. That makes a second run a no-op, so
//     an interrupted sweep resumes simply by being run again -- no cursor.

// ReencryptStats is the outcome of the sweep for one table.column.
type ReencryptStats struct {
	Rewritten  int // re-sealed under the row's target tenant (legacy or a tenant move)
	AlreadyNew int // already an envelope blob under the target tenant, left as is
	Skipped    int // empty, masked, a non-encrypted:// reference, or not base64
	Unreadable int // looked like a managed ciphertext but would not decrypt
	Foreign    int // envelope under a non-default tenant that is not the target; left as is
}

// SecretReencryptor is implemented by the built-in stores; the reencrypt
// command type-asserts it. A store without it cannot host the envelope format.
type SecretReencryptor interface {
	ReencryptSecrets(ctx context.Context, cfg *crypto.Config, dryRun bool) (map[string]*ReencryptStats, error)
}

func (s *SQLiteStore) ReencryptSecrets(ctx context.Context, cfg *crypto.Config, dryRun bool) (map[string]*ReencryptStats, error) {
	return reencryptSecrets(ctx, s.db, false, cfg, dryRun)
}

func (s *PostgresStore) ReencryptSecrets(ctx context.Context, cfg *crypto.Config, dryRun bool) (map[string]*ReencryptStats, error) {
	return reencryptSecrets(ctx, s.db, true, cfg, dryRun)
}

var (
	_ SecretReencryptor = (*SQLiteStore)(nil)
	_ SecretReencryptor = (*PostgresStore)(nil)
)

// secretTable names a table holding encrypted columns and the primary-key
// columns used to update one of its rows. keys must be the whole primary key:
// variables are keyed by (workspace_id, key), so a bare key would rewrite a
// same-named secret in every workspace. filter restricts the rows (e.g. only
// secret-typed variables). All identifiers here are constants, never input.
type secretTable struct {
	table  string
	keys   []string
	scope  string // the column whose value is the encryption scope key (workspace)
	cols   []string
	filter string
}

// secretTables is every place a stored credential lives. connections keep both
// the bare *_enc columns (legacy read compat) and the encrypted:// *_ref
// columns; both are swept so neither path is left on a legacy blob. scope is
// the workspace column, which a TenantBinder maps to the tenant the row's
// values should be sealed under.
func secretTables() []secretTable {
	return []secretTable{
		{"connections", []string{"id"}, "workspace_id", []string{"password_enc", "extra_enc", "password_ref", "extra_ref"}, ""},
		{"variables", []string{"workspace_id", "key"}, "workspace_id", []string{"value"}, "type = 'secret'"},
		{"secret_stores", []string{"id"}, "workspace_id", []string{"credential_ref"}, ""},
		{"agent_triggers", []string{"id"}, "workspace_id", []string{"secret", "previous_secret"}, ""},
	}
}

func reencryptSecrets(ctx context.Context, db *sql.DB, pg bool, cfg *crypto.Config, dryRun bool) (map[string]*ReencryptStats, error) {
	out := map[string]*ReencryptStats{}
	for _, st := range secretTables() {
		ok, err := tableExists(ctx, db, pg, st.table)
		if err != nil {
			return out, fmt.Errorf("check %s: %w", st.table, err)
		}
		if !ok {
			continue // created lazily, and not in this database yet
		}
		if err := reencryptTable(ctx, db, pg, cfg, dryRun, st, out); err != nil {
			return out, fmt.Errorf("%s: %w", st.table, err)
		}
	}
	return out, nil
}

// rowChange is one row's pending update: the new values for the columns that
// changed, keyed by the row's full primary key.
type rowChange struct {
	keyVals []any
	setCol  []string
	setVal  []any
}

func reencryptTable(ctx context.Context, db *sql.DB, pg bool, cfg *crypto.Config, dryRun bool, st secretTable, out map[string]*ReencryptStats) error {
	for _, c := range st.cols {
		out[st.table+"."+c] = &ReencryptStats{}
	}
	changes, err := collectChanges(ctx, db, cfg, st, out)
	if err != nil {
		return err
	}
	if dryRun {
		return nil
	}
	// UPDATE only after the SELECT cursor is closed (collectChanges closed it):
	// SQLite will not write through an open read.
	for _, ch := range changes {
		if err := applyRowUpdate(ctx, db, pg, st.table, st.keys, ch.keyVals, ch.setCol, ch.setVal); err != nil {
			return err
		}
	}
	return nil
}

func collectChanges(ctx context.Context, db *sql.DB, cfg *crypto.Config, st secretTable, out map[string]*ReencryptStats) ([]rowChange, error) {
	// Identifiers (table, columns, keys, scope, filter) are constants from
	// secretTables, never input; row values are read, not interpolated. The
	// scope column is selected first, then the key columns, then the values.
	sel := fmt.Sprintf("SELECT %s, %s, %s FROM %s", // #nosec G201 -- constant identifiers from secretTables, not input
		st.scope, strings.Join(st.keys, ", "), strings.Join(st.cols, ", "), st.table)
	if st.filter != "" {
		sel += " WHERE " + st.filter
	}
	rows, err := db.QueryContext(ctx, sel)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var changes []rowChange
	nkeys := len(st.keys)
	for rows.Next() {
		cells := make([]any, 1+nkeys+len(st.cols))
		ptrs := make([]any, len(cells))
		for i := range cells {
			ptrs[i] = &cells[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		scopeKey := asString(cells[0])
		ch := rowChange{}
		for i := range nkeys {
			ch.keyVals = append(ch.keyVals, asString(cells[1+i]))
		}
		for i, col := range st.cols {
			stat := out[st.table+"."+col]
			newVal, action := reseal(ctx, cfg, scopeKey, asString(cells[1+nkeys+i]))
			switch action {
			case actionRewrote:
				stat.Rewritten++
				ch.setCol = append(ch.setCol, col)
				ch.setVal = append(ch.setVal, newVal)
			case actionAlready:
				stat.AlreadyNew++
			case actionUnreadable:
				stat.Unreadable++
			case actionForeign:
				stat.Foreign++
			default:
				stat.Skipped++
			}
		}
		if len(ch.setCol) > 0 {
			changes = append(changes, ch)
		}
	}
	return changes, rows.Err()
}

func applyRowUpdate(ctx context.Context, db *sql.DB, pg bool, table string, keyCols []string, keyVals []any, cols []string, vals []any) error {
	set := make([]string, len(cols))
	args := make([]any, 0, len(cols)+len(keyCols))
	n := 0
	for i, col := range cols {
		n++
		set[i] = fmt.Sprintf("%s = %s", col, placeholder(pg, n))
		args = append(args, vals[i])
	}
	where := make([]string, len(keyCols))
	for i, kc := range keyCols {
		n++
		where[i] = fmt.Sprintf("%s = %s", kc, placeholder(pg, n))
		args = append(args, keyVals[i])
	}
	// Identifiers are constants from secretTables; every value is a bound arg.
	upd := fmt.Sprintf("UPDATE %s SET %s WHERE %s", // #nosec G201 -- constant identifiers from secretTables, values are bound args
		table, strings.Join(set, ", "), strings.Join(where, " AND "))
	_, err := db.ExecContext(ctx, upd, args...)
	return err
}

type resealAction int

const (
	actionSkipped resealAction = iota
	actionRewrote
	actionAlready
	actionUnreadable
	actionForeign
)

// reseal decides what to do with one stored value for the row's scope and, when
// it rewrites, returns the new value preserving the original encrypted:// prefix.
//
// The target tenant is what a value for scopeKey is sealed under now (the
// TenantBinder, or the default tenant when none is installed). The rule:
//
//   - a legacy (non-envelope) blob is decrypted under the master key and
//     re-sealed under the target tenant;
//   - an envelope blob already under the target tenant is left alone (so a
//     second run is a no-op and the sweep resumes by re-running);
//   - an envelope blob under the default tenant but whose target is a non-default
//     tenant is moved: decrypted with no binding and re-sealed under the target;
//   - an envelope blob under some other non-default tenant is left alone and
//     counted foreign, rather than guessing the binding it was sealed with.
//
// With no binder the target is always the default tenant, so this reduces to
// the Stage 1b behaviour: legacy blobs move to the default-tenant envelope and
// everything already in that form is skipped.
func reseal(ctx context.Context, cfg *crypto.Config, scopeKey, v string) (string, resealAction) {
	cipher, prefix, managed := classifyManaged(v)
	if !managed {
		return "", actionSkipped
	}
	if _, err := base64.StdEncoding.DecodeString(cipher); err != nil {
		return "", actionSkipped // not a blob this server wrote
	}

	targetTenant, targetBinding, err := cfg.TenantForScope(ctx, scopeKey)
	if err != nil {
		return "", actionUnreadable // cannot resolve the scope; leave the row
	}

	var plain string
	curTenant, isEnv, err := cfg.BlobTenant(ctx, cipher)
	if err != nil {
		return "", actionUnreadable
	}
	switch {
	case isEnv && curTenant == targetTenant:
		// Its data key can be missing, and then it is not done.
		if _, err := cfg.DecryptScoped(ctx, targetBinding, cipher); err != nil {
			return "", actionUnreadable
		}
		return "", actionAlready
	case isEnv && curTenant != crypto.DefaultTenant:
		return "", actionForeign // sealed under another tenant; don't guess its binding
	case isEnv:
		// Default-tenant envelope (no binding) moving to the target tenant.
		if plain, err = cfg.DecryptScoped(ctx, nil, cipher); err != nil {
			return "", actionUnreadable
		}
	default:
		// Legacy blob under the master key, no binding.
		if plain, err = cfg.Decrypt(cipher); err != nil {
			return "", actionUnreadable
		}
	}

	sealed, err := cfg.EncryptScoped(ctx, targetTenant, targetBinding, plain)
	if err != nil {
		// Encryption failing is systemic (no DEK), not a per-row problem;
		// surface it as unreadable so the sweep does not claim a rewrite.
		return "", actionUnreadable
	}
	return prefix + sealed, actionRewrote
}

// classifyManaged splits a stored value into the base64 ciphertext this server
// manages and whether it is one. An encrypted:// value yields its remainder and
// the prefix to restore; a bare base64 value (legacy *_enc, secret variable)
// yields itself; a value carrying any other scheme (env://, vault://, k8s://),
// the empty string, or the ******** mask is not managed and is left alone.
func classifyManaged(v string) (cipher, prefix string, managed bool) {
	if v == "" || v == "********" {
		return "", "", false
	}
	if after, ok := strings.CutPrefix(v, "encrypted://"); ok {
		return after, "encrypted://", true
	}
	if strings.ContainsRune(v, ':') {
		return "", "", false // some other reference scheme
	}
	return v, "", true
}

func tableExists(ctx context.Context, db *sql.DB, pg bool, name string) (bool, error) {
	var q string
	if pg {
		q = `SELECT EXISTS (SELECT 1 FROM information_schema.tables WHERE table_schema = 'public' AND table_name = $1)`
	} else {
		q = `SELECT EXISTS (SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = ?)`
	}
	var ok bool
	if err := db.QueryRowContext(ctx, q, name).Scan(&ok); err != nil {
		return false, err
	}
	return ok, nil
}

func placeholder(pg bool, n int) string {
	if pg {
		return fmt.Sprintf("$%d", n)
	}
	return "?"
}

// asString coerces a scanned cell (string, []byte, or nil) to a string.
func asString(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case []byte:
		return string(t)
	default:
		return ""
	}
}
