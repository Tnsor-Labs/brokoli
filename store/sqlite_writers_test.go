package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

func queuedDB(t *testing.T, wait time.Duration) (*sql.DB, *writerQueue) {
	t.Helper()
	q := newWriterQueue(wait)
	// A locked database fails at once, so only the queue can make a write wait.
	db := sql.OpenDB(&sqliteConnector{driver: sqliteDriver, dsn: filepath.Join(t.TempDir(), "q.db") + "?_pragma=journal_mode(wal)&_pragma=busy_timeout(0)", queue: q})
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec(`CREATE TABLE t (n INTEGER)`); err != nil {
		t.Fatal(err)
	}
	return db, q
}

func TestWritersWaitForEachOther(t *testing.T) {
	db, _ := queuedDB(t, time.Minute)
	const writers, each = 18, 20
	var wg sync.WaitGroup
	for w := range writers {
		wg.Go(func() {
			for range each {
				switch w % 3 {
				case 0:
					if _, err := db.Exec(`INSERT INTO t VALUES (1)`); err != nil {
						t.Error(err)
					}
					continue
				case 1:
					var n int
					if err := db.QueryRow(`INSERT INTO t VALUES (7) RETURNING n`).Scan(&n); err != nil || n != 7 {
						t.Errorf("wrote %d, %v", n, err)
					}
					continue
				}
				// Reads first: with another writer in between, SQLite
				// refuses the write at once.
				tx, err := db.Begin()
				if err != nil {
					t.Error(err)
					return
				}
				var n int
				if err := tx.QueryRow(`SELECT count(*) FROM t`).Scan(&n); err != nil {
					t.Error(err)
				}
				if _, err := tx.Exec(`INSERT INTO t VALUES (?)`, n); err != nil {
					t.Error(err)
				}
				if err := tx.Commit(); err != nil {
					t.Error(err)
				}
			}
		})
	}
	wg.Wait()
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM t`).Scan(&n); err != nil || n != writers*each {
		t.Errorf("%d rows, want %d (%v)", n, writers*each, err)
	}
}

func TestWritersGetTheirTurnInOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := newWriterQueue(time.Hour)
		first, err := q.acquire(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		var got []int
		for i := range 10 {
			go func() {
				release, err := q.acquire(t.Context())
				if err != nil {
					t.Error(err)
					return
				}
				got = append(got, i)
				release()
			}()
			synctest.Wait()
		}
		first()
		synctest.Wait()
		if len(got) != 10 || !slices.IsSorted(got) {
			t.Errorf("order %v", got)
		}
	})
}

func TestAWaitForTheTurnEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := newWriterQueue(time.Minute)
		release, _ := q.acquire(t.Context())

		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if _, err := q.acquire(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("a cancelled wait: %v", err)
		}

		began := time.Now()
		late, err := q.acquire(t.Context())
		if err != nil || time.Since(began) != time.Minute {
			t.Errorf("went ahead after %v (%v), want a minute", time.Since(began), err)
		}
		late() // it never had the turn, and must not end the first one's
		if len(q.turn) != 1 {
			t.Error("the turn of the first writer ended")
		}
		release()
		if len(q.turn) != 0 {
			t.Error("the turn did not end")
		}
	})
}

// However a transaction ends, the next writer gets its turn, on the same
// connection too.
func TestATransactionGivesUpItsTurn(t *testing.T) {
	db, q := queuedDB(t, time.Minute)
	db.SetMaxOpenConns(1)
	write := func(tx *sql.Tx) {
		t.Helper()
		if len(q.turn) != 1 {
			t.Error("a transaction without the turn")
		}
		if _, err := tx.Exec(`INSERT INTO t VALUES (1)`); err != nil {
			t.Error(err)
		}
	}
	for name, end := range map[string]func(){
		"commit":   func() { tx, _ := db.Begin(); write(tx); _ = tx.Commit() },
		"rollback": func() { tx, _ := db.Begin(); write(tx); _ = tx.Rollback() },
		"cancel": func() {
			ctx, cancel := context.WithCancel(t.Context())
			tx, _ := db.BeginTx(ctx, nil)
			write(tx)
			cancel()
			_ = tx.Rollback()
		},
	} {
		end()
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		if _, err := db.ExecContext(ctx, `INSERT INTO t VALUES (2)`); err != nil {
			t.Errorf("after a %s: %v", name, err)
		}
		cancel()
		if len(q.turn) != 0 {
			t.Errorf("after a %s and a write the turn is still taken", name)
		}

		// The connection waits again, now that its transaction is over.
		release, _ := q.acquire(t.Context())
		ctx, cancel = context.WithTimeout(t.Context(), 20*time.Millisecond)
		if _, err := db.ExecContext(ctx, `INSERT INTO t VALUES (3)`); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("after a %s a write did not wait: %v", name, err)
		}
		cancel()
		release()
	}
}

// A write that returns rows has the turn until they are closed, and a read
// never waits for it.
func TestAWriteThatReturnsRowsTakesItsTurn(t *testing.T) {
	db, q := queuedDB(t, time.Minute)
	taken := func(want int, when string) {
		t.Helper()
		if len(q.turn) != want {
			t.Errorf("%s the turn is taken %d times, want %d", when, len(q.turn), want)
		}
	}
	rows, err := db.Query(`INSERT INTO t VALUES (1), (2) returning n`)
	if err != nil {
		t.Fatal(err)
	}
	taken(1, "before the rows are read")
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM t`).Scan(&n); err != nil {
		t.Errorf("a read meanwhile: %v", err)
	}
	if err := rows.Close(); err != nil {
		t.Error(err)
	}
	taken(0, "once they are closed")

	if err := db.QueryRow(`INSERT INTO none VALUES (1) RETURNING n`).Scan(&n); err == nil {
		t.Error("wrote to a table that does not exist")
	}
	taken(0, "after a write that failed")

	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	inTime, stop := context.WithTimeout(t.Context(), 10*time.Second) // it would wait for itself
	defer stop()
	if err := tx.QueryRowContext(inTime, `UPDATE t SET n = 3 WHERE n = 2 RETURNING n`).Scan(&n); err != nil || n != 3 {
		t.Errorf("in a transaction: %d, %v", n, err)
	}
	taken(1, "in a transaction, after such a write,")
	if err := tx.Commit(); err != nil {
		t.Error(err)
	}
	taken(0, "after the transaction")

	release, _ := q.acquire(t.Context())
	defer release()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if err := db.QueryRowContext(ctx, `INSERT INTO t VALUES (4) RETURNING n`).Scan(&n); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("a write did not wait: %v", err)
	}
}
