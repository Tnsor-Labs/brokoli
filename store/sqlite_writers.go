package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"strings"
	"time"
)

// SQLite lets one connection write at a time. A connection that finds the
// database locked sleeps and tries again, up to busy_timeout, and nothing
// makes its turn come: with a few busy writers, one of them regularly waited
// the whole five seconds and failed with "database is locked". Here the
// writers of this process wait in line instead. busy_timeout is left for the
// writers of other processes.

// writerQueueWait bounds the wait in line. Nothing holds the line for that
// long but a transaction that waits for a write outside it, which would
// otherwise never end. The write then goes ahead, and SQLite judges it.
const writerQueueWait = 30 * time.Second

// writerQueue is held by the connection that writes. Those that wait get it
// in the order they came.
type writerQueue struct {
	turn chan struct{}
	wait time.Duration
}

func newWriterQueue(wait time.Duration) *writerQueue {
	return &writerQueue{turn: make(chan struct{}, 1), wait: wait}
}

// acquire waits for the caller's turn and returns what ends it.
func (q *writerQueue) acquire(ctx context.Context) (release func(), err error) {
	free := func() { <-q.turn }
	select {
	case q.turn <- struct{}{}:
		return free, nil
	default:
	}
	timer := time.NewTimer(q.wait)
	defer timer.Stop()
	select {
	case q.turn <- struct{}{}:
		return free, nil
	case <-timer.C:
		return func() {}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// sqliteConnector opens connections to one database that share a
// writerQueue.
type sqliteConnector struct {
	dsn    string
	driver driver.Driver
	queue  *writerQueue
}

// sqliteDriver is the driver that the package registers, since only that one
// has the functions that are made for SQLite in Go.
var sqliteDriver = func() driver.Driver {
	db, err := sql.Open("sqlite", "") // connects to nothing
	if err != nil {
		panic(err)
	}
	return db.Driver()
}()

func (c *sqliteConnector) Driver() driver.Driver { return c.driver }

func (c *sqliteConnector) Connect(context.Context) (driver.Conn, error) {
	conn, err := c.driver.Open(c.dsn)
	if err != nil {
		return nil, err
	}
	inner, ok := conn.(sqliteDriverConn)
	if !ok {
		_ = conn.Close()
		return nil, fmt.Errorf("sqlite driver connection %T lacks a method the store needs", conn)
	}
	return &queuedConn{sqliteDriverConn: inner, queue: c.queue}, nil
}

// sqliteDriverConn is what database/sql uses of the driver's connection.
type sqliteDriverConn interface {
	driver.Conn
	driver.ConnBeginTx
	driver.ConnPrepareContext
	driver.ExecerContext
	driver.QueryerContext
	driver.Pinger
	driver.SessionResetter
	driver.Validator
}

// queuedConn takes its turn for a statement, or for a whole transaction. A
// write through a statement prepared outside a transaction does not wait in
// line; the store has none.
type queuedConn struct {
	sqliteDriverConn
	queue *writerQueue
	inTx  bool // database/sql uses a connection from one goroutine at a time
}

func (c *queuedConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if !c.inTx {
		release, err := c.queue.acquire(ctx)
		if err != nil {
			return nil, err
		}
		defer release()
	}
	return c.sqliteDriverConn.ExecContext(ctx, query, args)
}

// QueryContext takes its turn for a write that returns rows. SQLite has it hold
// the lock until they are closed.
func (c *queuedConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if c.inTx || !strings.Contains(strings.ToUpper(query), "RETURNING") {
		return c.sqliteDriverConn.QueryContext(ctx, query, args)
	}
	release, err := c.queue.acquire(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := c.sqliteDriverConn.QueryContext(ctx, query, args)
	if err != nil {
		release()
		return nil, err
	}
	return &queuedRows{Rows: rows, release: release}, nil
}

// queuedRows gives up its turn when it is closed, which database/sql makes
// happen once, also when its context is cancelled.
type queuedRows struct {
	driver.Rows
	release func()
}

func (r *queuedRows) Close() error {
	defer r.release()
	return r.Rows.Close()
}

func (c *queuedConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	release, err := c.queue.acquire(ctx)
	if err != nil {
		return nil, err
	}
	tx, err := c.sqliteDriverConn.BeginTx(ctx, opts)
	if err != nil {
		release()
		return nil, err
	}
	c.inTx = true
	return &queuedTx{Tx: tx, conn: c, release: release}, nil
}

// queuedTx gives up its turn when it ends, which database/sql makes happen
// once: by Commit or by Rollback, also when its context is cancelled.
type queuedTx struct {
	driver.Tx
	conn    *queuedConn
	release func()
}

func (t *queuedTx) Commit() error {
	defer t.end()
	return t.Tx.Commit()
}

func (t *queuedTx) Rollback() error {
	defer t.end()
	return t.Tx.Rollback()
}

func (t *queuedTx) end() {
	t.conn.inTx = false
	t.release()
}
