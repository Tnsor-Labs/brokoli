package engine

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pglogrepl"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"

	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// Postgres CDC via logical decoding: a replication slot with the built-in
// pgoutput plugin, read in micro-batches. pgoutput needs no extension on the
// source (unlike wal2json), so a caller can capture a Postgres database without
// installing anything, given only wal_level=logical and a role with REPLICATION.
//
// The slot is durable: it holds WAL from the last confirmed position until the
// next drain consumes it, so no change is missed between runs. That is also its
// one operational hazard -- an abandoned slot pins WAL and fills the disk -- so
// the caller must Drop it when the capture is retired. A slot in use is told in
// every drain which position is safely applied, so the source can recycle the WAL
// before it.

type pgCDCSource struct {
	sourceURI string
	slotName  string
	pubName   string
	// inTxn is set between a BEGIN and its COMMIT.
	inTxn bool
	// relations caches the pgoutput RELATION messages (schema of each captured
	// table) so later INSERT/UPDATE/DELETE tuples can be decoded by column.
	relations map[uint32]*pglogrepl.RelationMessage
}

var _ CDCSource = (*pgCDCSource)(nil)

// newPGCDCSource reads the change log of a Postgres database through the slot
// and publication named, which must stay the same for the life of the capture.
func newPGCDCSource(sourceURI string, names cdcNames) *pgCDCSource {
	return &pgCDCSource{
		sourceURI: sourceURI,
		slotName:  names.slot,
		pubName:   names.pub,
		relations: map[uint32]*pglogrepl.RelationMessage{},
	}
}

// replicationConnString adds replication=database to the source URI so pgconn
// opens a replication connection (the normal connection cannot START_REPLICATION).
func (s *pgCDCSource) replicationConnString() string {
	sep := "?"
	if strings.Contains(s.sourceURI, "?") {
		sep = "&"
	}
	return s.sourceURI + sep + "replication=database"
}

// EnsureSetup creates the publication and slot if absent. A slot that is there
// kept the log from where the last drain stopped. One that was made for other
// tables holds their changes, so it is made again.
func (s *pgCDCSource) EnsureSetup(ctx context.Context, tables []string) (string, error) {
	kept, err := s.slotPosition(ctx)
	if err != nil {
		return "", err
	}
	if kept != "" {
		for _, table := range tables {
			same, err := s.publishes(ctx, table)
			if err != nil {
				return "", err
			}
			if !same {
				if err := s.Drop(ctx); err != nil {
					return "", err
				}
				kept = ""
				break
			}
		}
	}
	if kept != "" {
		return kept, nil
	}

	// Publication: a plain SQL connection. CREATE PUBLICATION has no IF NOT
	// EXISTS, so check the catalog first.
	if err := s.ensurePublication(ctx, tables); err != nil {
		return "", err
	}
	conn, err := pgconn.Connect(ctx, s.replicationConnString())
	if err != nil {
		return "", fmt.Errorf("cdc: open replication connection: %w", err)
	}
	defer conn.Close(ctx)
	res, err := pglogrepl.CreateReplicationSlot(ctx, conn, s.slotName, "pgoutput",
		pglogrepl.CreateReplicationSlotOptions{Temporary: false})
	if err != nil {
		return "", fmt.Errorf("cdc: create replication slot %q: %w", s.slotName, err)
	}
	return res.ConsistentPoint, nil
}

func (s *pgCDCSource) ensurePublication(ctx context.Context, tables []string) error {
	q := fmt.Sprintf("SELECT 1 FROM pg_publication WHERE pubname = '%s'", sqlEscapeLiteral(s.pubName))
	ds, err := QueryDatabaseContext(ctx, s.sourceURI, q)
	if err != nil {
		return fmt.Errorf("cdc: check publication: %w", err)
	}
	quoted := make([]string, 0, len(tables))
	for _, t := range tables {
		quoted = append(quoted, qualifiedTableSQL(t))
	}
	// One left by an earlier capture may name another table.
	stmt := "CREATE PUBLICATION %s FOR TABLE %s"
	if len(ds.Rows) > 0 {
		stmt = "ALTER PUBLICATION %s SET TABLE %s"
	}
	if _, err := ExecuteSQLContext(ctx, s.sourceURI, fmt.Sprintf(stmt, pgQuoteIdent(s.pubName), strings.Join(quoted, ", "))); err != nil {
		return fmt.Errorf("cdc: set up publication %q: %w", s.pubName, err)
	}
	return nil
}

// publishes reports whether the publication exists and covers table.
func (s *pgCDCSource) publishes(ctx context.Context, table string) (bool, error) {
	schema, name := pgTableName(table)
	q := fmt.Sprintf("SELECT 1 FROM pg_publication_tables WHERE pubname = '%s' AND tablename = '%s'",
		sqlEscapeLiteral(s.pubName), sqlEscapeLiteral(name))
	if schema != "" {
		q += fmt.Sprintf(" AND schemaname = '%s'", sqlEscapeLiteral(schema))
	}
	ds, err := QueryDatabaseContext(ctx, s.sourceURI, q)
	if err != nil {
		return false, fmt.Errorf("cdc: check publication: %w", err)
	}
	return len(ds.Rows) > 0, nil
}

// slotPosition is where the slot keeps the log from, "" without the slot.
func (s *pgCDCSource) slotPosition(ctx context.Context) (string, error) {
	q := fmt.Sprintf("SELECT confirmed_flush_lsn::text AS lsn FROM pg_replication_slots WHERE slot_name = '%s'", sqlEscapeLiteral(s.slotName))
	ds, err := QueryDatabaseContext(ctx, s.sourceURI, q)
	if err != nil {
		return "", fmt.Errorf("cdc: check slot: %w", err)
	}
	if len(ds.Rows) == 0 {
		return "", nil
	}
	return fmt.Sprint(ds.Rows[0]["lsn"]), nil
}

// cdcQuiet is how long the stream may say nothing before the server is asked
// where it is. A server reading through WAL that has nothing for this capture
// is silent.
const cdcQuiet = 2 * time.Second

// Vars so that a test can shorten them.
var (
	// cdcReplyWait is how long an asked server has to answer.
	cdcReplyWait = 30 * time.Second
	// cdcStatusEvery keeps the server's wal_sender_timeout (60s by default)
	// from ending a long drain.
	cdcStatusEvery = 10 * time.Second
	// cdcSlotWait is how long a drain waits for its slot. The server keeps it
	// for a connection that was lost until its wal_sender_timeout is over.
	cdcSlotWait = 90 * time.Second
)

// Drain reads the committed changes from fromPos up to the WAL end at the
// time of the call. It starts by confirming fromPos, which lets the server
// recycle the WAL before it.
//
// The returned position moves past WAL that held nothing for this capture
// too. Without that, a quiet table in a busy database would hold every other
// table's WAL.
func (s *pgCDCSource) Drain(ctx context.Context, fromPos string, maxEvents int, apply func([]ChangeEvent) error) (string, error) {
	start, err := pglogrepl.ParseLSN(fromPos)
	if err != nil {
		return fromPos, fmt.Errorf("cdc: parse start position %q: %w", fromPos, err)
	}

	conn, err := pgconn.Connect(ctx, s.replicationConnString())
	if err != nil {
		return fromPos, fmt.Errorf("cdc: open replication connection: %w", err)
	}
	defer conn.Close(ctx)

	// Changes after the WAL end now belong to the next run.
	ident, err := pglogrepl.IdentifySystem(ctx, conn)
	if err != nil {
		return fromPos, fmt.Errorf("cdc: identify system: %w", err)
	}
	target := ident.XLogPos
	if target <= start {
		return fromPos, nil // already current
	}

	if err := s.startReplication(ctx, conn, start); err != nil {
		return fromPos, err
	}

	// Only start is ever confirmed: what this drain reads is not applied yet.
	var lastStatus time.Time
	status := func(askReply bool) error {
		lastStatus = time.Now()
		if err := pglogrepl.SendStandbyStatusUpdate(ctx, conn, pglogrepl.StandbyStatusUpdate{
			WALWritePosition: start, ReplyRequested: askReply,
		}); err != nil {
			return fmt.Errorf("cdc: confirm position: %w", err)
		}
		return nil
	}
	if err := status(false); err != nil {
		return fromPos, err
	}

	var events []ChangeEvent // read and not applied yet
	read := 0                // all that were read
	flush := func() error {
		if len(events) == 0 {
			return nil
		}
		stop := keepAlive(status)
		err := apply(events)
		lost := stop()
		events = nil
		if err != nil {
			return err
		}
		return lost
	}
	pos := start               // everything before pos has been delivered
	var asked time.Time        // when the server was asked where it is, zero if it was not
	var answered pglogrepl.LSN // where the server last said it was
	for pos < target && (s.inTxn || read < maxEvents) {
		recvCtx, cancel := context.WithTimeout(ctx, min(cdcQuiet, cdcStatusEvery))
		msg, err := conn.ReceiveMessage(recvCtx)
		cancel()
		if err != nil {
			if ctx.Err() != nil || !pgconn.Timeout(err) {
				return fromPos, fmt.Errorf("cdc: receive: %w", err)
			}
			if !asked.IsZero() && time.Since(asked) >= cdcReplyWait {
				return fromPos, fmt.Errorf("cdc: the source stopped answering at %s, short of %s", pos, target)
			}
			// Asks once, and goes on reporting while it waits for the answer.
			if err := status(asked.IsZero()); err != nil {
				return fromPos, err
			}
			if asked.IsZero() {
				asked = time.Now()
			}
			continue
		}
		if e, ok := msg.(*pgproto3.ErrorResponse); ok {
			return fromPos, fmt.Errorf("cdc: read the change log: %w", pgconn.ErrorResponseToPgError(e))
		}
		data, ok := msg.(*pgproto3.CopyData)
		if !ok || len(data.Data) == 0 {
			continue
		}

		replyWanted := false
		switch data.Data[0] {
		case pglogrepl.PrimaryKeepaliveMessageByteID:
			ka, err := pglogrepl.ParsePrimaryKeepaliveMessage(data.Data[1:])
			if err != nil {
				return fromPos, fmt.Errorf("cdc: parse keepalive: %w", err)
			}
			replyWanted = ka.ReplyRequested
			if s.inTxn {
				break
			}
			if !asked.IsZero() {
				if ka.ServerWALEnd == answered {
					// Asked twice, and no further: this is all there is.
					return pos.String(), flush()
				}
				answered = ka.ServerWALEnd
			}
			pos = max(pos, ka.ServerWALEnd)
		case pglogrepl.XLogDataByteID:
			xld, err := pglogrepl.ParseXLogData(data.Data[1:])
			if err != nil {
				return fromPos, fmt.Errorf("cdc: parse xlogdata: %w", err)
			}
			before := len(events)
			end, err := s.handleWAL(xld.WALData, &events)
			if err != nil {
				return fromPos, err
			}
			read += len(events) - before
			if len(events) >= maxEvents {
				if err := flush(); err != nil {
					return fromPos, err
				}
			}
			pos = max(pos, end)
		}
		asked = time.Time{}
		if replyWanted || time.Since(lastStatus) >= cdcStatusEvery {
			if err := status(false); err != nil {
				return fromPos, err
			}
		}
	}
	return pos.String(), flush()
}

// keepAlive calls status every cdcStatusEvery until stop, which returns its
// first error. The destination can need longer for a part than the source's
// wal_sender_timeout. Nothing else may use the connection meanwhile.
func keepAlive(status func(askReply bool) error) (stop func() error) {
	quit, failed := make(chan struct{}), make(chan error, 1)
	go func() {
		tick := time.NewTicker(cdcStatusEvery)
		defer tick.Stop()
		for {
			select {
			case <-quit:
				failed <- nil
				return
			case <-tick.C:
				if err := status(false); err != nil {
					failed <- err
					return
				}
			}
		}
	}()
	return func() error {
		close(quit)
		return <-failed
	}
}

// handleWAL decodes one pgoutput message and appends any row change. For a
// COMMIT it returns the end of the transaction, otherwise 0.
func (s *pgCDCSource) handleWAL(data []byte, events *[]ChangeEvent) (pglogrepl.LSN, error) {
	m, err := pglogrepl.Parse(data)
	if err != nil {
		return 0, fmt.Errorf("cdc: parse logical message: %w", err)
	}
	switch v := m.(type) {
	case *pglogrepl.RelationMessage:
		s.relations[v.RelationID] = v
	case *pglogrepl.BeginMessage:
		s.inTxn = true
	case *pglogrepl.CommitMessage:
		s.inTxn = false
		return v.TransactionEndLSN, nil
	case *pglogrepl.InsertMessage:
		if ev, ok := s.decodeRow(v.RelationID, v.Tuple, ChangeInsert); ok {
			*events = append(*events, ev)
		}
	case *pglogrepl.UpdateMessage:
		if ev, ok := s.decodeRow(v.RelationID, v.NewTuple, ChangeUpdate); ok {
			// The old tuple comes when the key changed, or always under
			// REPLICA IDENTITY FULL.
			if old, ok := s.decodeRow(v.RelationID, v.OldTuple, ChangeDelete); ok {
				ev.Before = old.Key
			}
			*events = append(*events, ev)
		}
	case *pglogrepl.DeleteMessage:
		if ev, ok := s.decodeRow(v.RelationID, v.OldTuple, ChangeDelete); ok {
			*events = append(*events, ev)
		}
	case *pglogrepl.TruncateMessage:
		for _, id := range v.RelationIDs {
			if rel, ok := s.relations[id]; ok {
				*events = append(*events, ChangeEvent{Op: ChangeTruncate, Namespace: rel.Namespace, Table: rel.RelationName})
			}
		}
	}
	return 0, nil
}

// decodeRow turns a pgoutput tuple into a ChangeEvent, mapping columns by the
// cached RELATION message and coercing text values to Go types by column OID.
// A delete carries only the key columns (REPLICA IDENTITY), so its row is the key.
func (s *pgCDCSource) decodeRow(relID uint32, tuple *pglogrepl.TupleData, op ChangeOp) (ChangeEvent, bool) {
	rel, ok := s.relations[relID]
	if !ok || tuple == nil {
		return ChangeEvent{}, false
	}
	row := common.DataRow{}
	key := common.DataRow{}
	for i, col := range tuple.Columns {
		if i >= len(rel.Columns) {
			break
		}
		rc := rel.Columns[i]
		switch col.DataType {
		case pglogrepl.TupleDataTypeNull:
			row[rc.Name] = nil
		case pglogrepl.TupleDataTypeToast:
			continue // unchanged TOAST: not sent, leave it out of the upsert
		default:
			v := decodePGValue(rc.DataType, col.Data)
			row[rc.Name] = v
			if rc.Flags&1 == 1 { // part of the key (REPLICA IDENTITY)
				key[rc.Name] = v
			}
		}
	}
	ev := ChangeEvent{Op: op, Namespace: rel.Namespace, Table: rel.RelationName, After: row, Key: key}
	if op == ChangeDelete {
		ev.After = nil
		if len(key) == 0 {
			ev.Key = row // REPLICA IDENTITY FULL: the whole old row is the key set
		}
	}
	return ev, true
}

// startReplication starts the stream of changes from start. It waits for the
// slot, which the server may still hold for the connection of a drain before.
func (s *pgCDCSource) startReplication(ctx context.Context, conn *pgconn.PgConn, start pglogrepl.LSN) error {
	const objectInUse = "55006"
	for deadline := time.Now().Add(cdcSlotWait); ; {
		err := pglogrepl.StartReplication(ctx, conn, s.slotName, start, pglogrepl.StartReplicationOptions{
			PluginArgs: []string{"proto_version '1'", fmt.Sprintf("publication_names '%s'", sqlEscapeLiteral(s.pubName))},
		})
		if err == nil {
			return nil
		}
		pgErr, ok := errors.AsType[*pgconn.PgError](err)
		if !ok || pgErr.Code != objectInUse || time.Now().After(deadline) {
			return fmt.Errorf("cdc: start replication: %w", err)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("cdc: wait for the replication slot: %w", ctx.Err())
		case <-time.After(250 * time.Millisecond):
		}
	}
}

// Drop removes the slot and publication. It waits, within ctx, for a run that
// is reading the slot to finish.
func (s *pgCDCSource) Drop(ctx context.Context) error {
	kept, err := s.slotPosition(ctx)
	if err != nil {
		return err
	}
	if kept != "" {
		conn, err := pgconn.Connect(ctx, s.replicationConnString())
		if err != nil {
			return fmt.Errorf("cdc: open replication connection: %w", err)
		}
		defer conn.Close(ctx)
		if err := pglogrepl.DropReplicationSlot(ctx, conn, s.slotName, pglogrepl.DropReplicationSlotOptions{Wait: true}); err != nil {
			return fmt.Errorf("cdc: drop slot %q: %w", s.slotName, err)
		}
	}
	if _, err := ExecuteSQLContext(ctx, s.sourceURI, "DROP PUBLICATION IF EXISTS "+pgQuoteIdent(s.pubName)); err != nil {
		return fmt.Errorf("cdc: drop publication %q: %w", s.pubName, err)
	}
	return nil
}

// decodePGValue coerces a pgoutput text value to a Go type by the column's type
// OID, so an int lands as an int (not the string "5") for both the upsert render
// and the delete bind. Unknown types stay as the text string.
func decodePGValue(oid uint32, data []byte) any {
	s := string(data)
	switch oid {
	case 20, 21, 23: // int8, int2, int4
		if n, err := strconv.ParseInt(s, 10, 64); err == nil {
			return n
		}
	case 700, 701: // float4, float8
		if f, err := strconv.ParseFloat(s, 64); err == nil {
			return f
		}
	case 16: // bool
		return s == "t" || s == "true"
	}
	return s
}

// pgQuoteIdent double-quotes a Postgres identifier.
func pgQuoteIdent(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }

// qualifiedTableSQL renders a possibly schema-qualified table name for DDL,
// quoting each part. "public.orders" -> "public"."orders"; "orders" -> "orders".
func qualifiedTableSQL(t string) string {
	schema, name := pgTableName(t)
	if schema == "" {
		return pgQuoteIdent(name)
	}
	return pgQuoteIdent(schema) + "." + pgQuoteIdent(name)
}

// pgTableName splits a table into its schema, "" without one, and its name.
// A part may have its quotes already, as it does in the query that reads it.
func pgTableName(t string) (schema, name string) {
	schema, name, qualified := strings.Cut(t, ".")
	if !qualified {
		schema, name = "", t
	}
	return pgUnquote(schema), pgUnquote(name)
}

func pgUnquote(s string) string {
	if len(s) < 2 || s[0] != '"' || s[len(s)-1] != '"' {
		return s
	}
	return strings.ReplaceAll(s[1:len(s)-1], `""`, `"`)
}

// sqlEscapeLiteral escapes a single-quoted SQL string literal's contents.
func sqlEscapeLiteral(s string) string { return strings.ReplaceAll(s, "'", "''") }
