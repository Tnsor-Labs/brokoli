package api

import (
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Tnsor-Labs/brokoli/store"
	"github.com/Tnsor-Labs/brokoli/store/storetest"
	_ "github.com/jackc/pgx/v5/stdlib"

	_ "modernc.org/sqlite"
)

// The placeholder rewriter: ? stays ? on SQLite and becomes $n on
// Postgres, counting from one, in order.
func TestUserStorePlaceholderRewrite(t *testing.T) {
	sqlite := &UserStore{dialect: "sqlite"}
	pg := &UserStore{dialect: "postgres"}

	const in = `UPDATE users SET display_name = ?, email = ? WHERE id = ?`
	if got := sqlite.q(in); got != in {
		t.Errorf("sqlite should pass through: %q", got)
	}
	want := `UPDATE users SET display_name = $1, email = $2 WHERE id = $3`
	if got := pg.q(in); got != want {
		t.Errorf("postgres:\n got %q\nwant %q", got, want)
	}
	if got := pg.q(`SELECT 1`); got != `SELECT 1` {
		t.Errorf("no placeholders should be untouched: %q", got)
	}
}

// Account lockout, driven through the store layer on whichever backend
// is configured. This is the control that was silently absent on
// Postgres: UserStore wrote its own SQL against a raw *sql.DB and guessed
// the column types wrong — an integer into a boolean `success`, an
// RFC3339 string into a timestamptz `attempted_at` — while discarding
// every error. The live control database sat at 0 rows through thousands
// of logins and IsLocked answered "not locked" throughout.
func TestAccountLockoutWorksOnBothDialects(t *testing.T) {
	run := func(t *testing.T, st store.Store, db *sql.DB, wantDialect string) {
		t.Helper()
		us, err := NewUserStore(db)
		if err != nil {
			t.Fatalf("NewUserStore: %v", err)
		}
		if us.dialect != wantDialect {
			t.Fatalf("dialect detected as %q, want %q", us.dialect, wantDialect)
		}
		la, ok := st.(store.LoginAttemptStore)
		if !ok {
			t.Fatalf("%s store does not implement LoginAttemptStore", wantDialect)
		}
		us.UseLoginAttemptStore(la)

		if isLocked(t, us, "lockme") {
			t.Fatal("a fresh account must not be locked")
		}
		for range lockoutThreshold - 1 {
			us.RecordLoginAttempt("lockme", "10.0.0.1", false)
		}
		if isLocked(t, us, "lockme") {
			t.Errorf("%d failures should not lock the account yet", lockoutThreshold-1)
		}
		us.RecordLoginAttempt("lockme", "10.0.0.1", false)
		if !isLocked(t, us, "lockme") {
			t.Errorf("%d failed attempts must lock the account", lockoutThreshold)
		}

		// A successful login clears the streak.
		us.ClearAttempts("lockme")
		if isLocked(t, us, "lockme") {
			t.Error("clearing attempts should unlock the account")
		}

		// So does an administrator who sets a new password.
		if _, err := db.Exec("DELETE FROM users WHERE username = 'lockme'"); err != nil {
			t.Fatal(err)
		}
		u, err := us.CreateUser("lockme", "Old-Password-1", RoleEditor)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := us.CreateUser("lockme", "Old-Password-1", RoleEditor); !errors.Is(err, ErrUserExists) {
			t.Errorf("the same name twice: %v", err)
		}
		for range lockoutThreshold {
			us.RecordLoginAttempt("lockme", "10.0.0.1", false)
		}
		if err := us.AdminResetPassword(u.ID, "New-Password-1"); err != nil {
			t.Fatal(err)
		}
		if isLocked(t, us, "lockme") {
			t.Error("a reset password should unlock the account")
		}
		if _, err := us.Authenticate("lockme", "New-Password-1"); err != nil {
			t.Error(err)
		}
		if got, err := us.GetUserByID(u.ID); err != nil || got.Username != "lockme" {
			t.Errorf("GetUserByID: %+v, %v", got, err)
		}
		if err := us.AdminResetPassword("nobody", "New-Password-1"); err == nil || err.Error() != "user not found" {
			t.Errorf("a user who does not exist: %v", err)
		}
	}

	t.Run("sqlite", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "u.db")
		st, err := storetest.NewSQLiteStore(path)
		if err != nil {
			t.Fatal(err)
		}
		db, ok := st.RawDB().(*sql.DB)
		if !ok {
			t.Fatal("RawDB did not return *sql.DB")
		}
		run(t, st, db, "sqlite")
	})

	t.Run("postgres", func(t *testing.T) {
		uri := os.Getenv("BROKOLI_TEST_POSTGRES_URL")
		if uri == "" {
			t.Skip("BROKOLI_TEST_POSTGRES_URL not set")
		}
		st, err := store.NewPostgresStore(uri)
		if err != nil {
			t.Fatal(err)
		}
		db, ok := st.RawDB().(*sql.DB)
		if !ok {
			t.Fatal("RawDB did not return *sql.DB")
		}
		if _, err := db.Exec("DELETE FROM login_attempts WHERE username = 'lockme'"); err != nil {
			t.Fatal(err)
		}
		run(t, st, db, "postgres")
	})
}

// Without a backend the store must not pretend to enforce lockout, and
// must not blow up either — the server logs the gap at startup.
func TestLockoutWithoutAStoreIsInertNotFatal(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "u.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	us, err := NewUserStore(db)
	if err != nil {
		t.Fatal(err)
	}
	us.RecordLoginAttempt("nobody", "10.0.0.1", false)
	us.ClearAttempts("nobody")
	if isLocked(t, us, "nobody") {
		t.Error("with no backend wired, IsLocked should report false rather than lock everyone out")
	}
}

// UserStore must not create login_attempts: the store layer owns that
// schema, and a second creator racing it is how the two diverged.
func TestUserStoreDoesNotCreateLoginAttempts(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "u.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := NewUserStore(db); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='table' AND name='login_attempts'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Error("UserStore created login_attempts; the store layer owns that table")
	}
}

func isLocked(t *testing.T, us *UserStore, username string) bool {
	t.Helper()
	locked, err := us.IsLocked(username)
	if err != nil {
		t.Fatal(err)
	}
	return locked
}

// A database that does not answer said "invalid credentials", and five of those
// locked the account. When it was the count of failed sign-ins that did not
// work, the answer was to come back in 15 minutes.
func TestSignInWhenTheDatabaseFails(t *testing.T) {
	st, err := storetest.NewSQLiteStore(filepath.Join(t.TempDir(), "u.db"))
	if err != nil {
		t.Fatal(err)
	}
	db := st.RawDB().(*sql.DB)
	us, err := NewUserStore(db)
	if err != nil {
		t.Fatal(err)
	}
	us.UseLoginAttemptStore(st)
	if _, err := us.CreateUser("ada", "Correct-Password-1", RoleEditor); err != nil {
		t.Fatal(err)
	}
	signIn := func(user, password string) (int, string) {
		body := fmt.Sprintf(`{"username":%q,"password":%q}`, user, password)
		rec := httptest.NewRecorder()
		LoginHandler(us).ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(body)))
		return rec.Code, rec.Body.String()
	}
	for _, table := range []string{"users", "login_attempts"} {
		if _, err := db.Exec("ALTER TABLE " + table + " RENAME TO away"); err != nil {
			t.Fatal(err)
		}
		for range lockoutThreshold {
			if code, body := signIn("ada", "Correct-Password-1"); code != http.StatusServiceUnavailable || strings.Contains(body, "away") || strings.Contains(body, table) {
				t.Errorf("without %s: %d %s", table, code, body)
			}
		}
		if _, err := db.Exec("ALTER TABLE away RENAME TO " + table); err != nil {
			t.Fatal(err)
		}
		if code, body := signIn("ada", "Correct-Password-1"); code != http.StatusOK {
			t.Errorf("once %s is back: %d %s", table, code, body)
		}
	}

	_, wrong := signIn("ada", "Wrong-Password-1")
	code, unknown := signIn("nobody", "Wrong-Password-1")
	if code != http.StatusUnauthorized || wrong != unknown {
		t.Errorf("a wrong password says %s, an unknown user %d %s; want 401 and the same for both", wrong, code, unknown)
	}
}
