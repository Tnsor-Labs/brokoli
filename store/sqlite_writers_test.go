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
	db := sql.OpenDB(&sqliteConnector{dsn: filepath.Join(t.TempDir(), "q.db") + "?_pragma=journal_mode(wal)&_pragma=busy_timeout(0)", queue: q})
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec(`CREATE TABLE t (n INTEGER)`); err != nil {
		t.Fatal(err)
	}
	return db, q
}

func TestWritersWaitForEachOther(t *testing.T) {
	db, _ := queuedDB(t, time.Minute)
	const writers, each = 16, 20
	var wg sync.WaitGroup
	for w := range writers {
		wg.Go(func() {
			for range each {
				if w%2 == 0 {
					if _, err := db.Exec(`INSERT INTO t VALUES (1)`); err != nil {
						t.Error(err)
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
