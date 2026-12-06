package engine

import (
	"context"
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
// the caller must drop the slot when the capture is retired (DropSlot), not only
// Close the connection.

type pgCDCSource struct {
	sourceURI string
	slotName  string
	pubName   string
	// relations caches the pgoutput RELATION messages (schema of each captured
	// table) so later INSERT/UPDATE/DELETE tuples can be decoded by column.
	relations map[uint32]*pglogrepl.RelationMessage
}

// NewPostgresCDCSource builds a CDC source for a Postgres connection. slotName
// and pubName identify the slot and publication this capture owns; they are stable
// for the life of the capture so the slot survives between runs.
func NewPostgresCDCSource(sourceURI, slotName, pubName string) *pgCDCSource {
	return &pgCDCSource{
		sourceURI: sourceURI,
		slotName:  slotName,
		pubName:   pubName,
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

// EnsureSetup creates the publication and slot if absent. When it creates the
// slot it returns the slot's consistent point (the LSN at which a snapshot is
// consistent and from which streaming begins); when the slot already exists it
// returns an empty position so the caller keeps its stored one.
func (s *pgCDCSource) EnsureSetup(ctx context.Context, tables []string) (string, bool, error) {
	// Publication: a plain SQL connection. CREATE PUBLICATION has no IF NOT
	// EXISTS, so check the catalog first.
	if err := s.ensurePublication(ctx, tables); err != nil {
		return "", false, err
	}

	conn, err := pgconn.Connect(ctx, s.replicationConnString())
	if err != nil {
		return "", false, fmt.Errorf("cdc: open replication connection: %w", err)
	}
	defer conn.Close(ctx)

	exists, err := s.slotExists(ctx)
	if err != nil {
		return "", false, err
	}
	if exists {
		return "", false, nil
	}
	res, err := pglogrepl.CreateReplicationSlot(ctx, conn, s.slotName, "pgoutput",
		pglogrepl.CreateReplicationSlotOptions{Temporary: false})
	if err != nil {
		return "", false, fmt.Errorf("cdc: create replication slot %q: %w", s.slotName, err)
	}
	return res.ConsistentPoint, true, nil
}

func (s *pgCDCSource) ensurePublication(ctx context.Context, tables []string) error {
	q := fmt.Sprintf("SELECT 1 FROM pg_publication WHERE pubname = '%s'", sqlEscapeLiteral(s.pubName))
	ds, err := QueryDatabaseContext(ctx, s.sourceURI, q)
	if err != nil {
		return fmt.Errorf("cdc: check publication: %w", err)
	}
	if len(ds.Rows) > 0 {
		return nil
	}
	quoted := make([]string, 0, len(tables))
	for _, t := range tables {
		quoted = append(quoted, qualifiedTableSQL(t))
	}
	create := fmt.Sprintf("CREATE PUBLICATION %s FOR TABLE %s",
		pgQuoteIdent(s.pubName), strings.Join(quoted, ", "))
	if _, err := ExecuteSQLContext(ctx, s.sourceURI, create); err != nil {
		return fmt.Errorf("cdc: create publication %q: %w", s.pubName, err)
	}
	return nil
}

func (s *pgCDCSource) slotExists(ctx context.Context) (bool, error) {
	q := fmt.Sprintf("SELECT 1 FROM pg_replication_slots WHERE slot_name = '%s'", sqlEscapeLiteral(s.slotName))
	ds, err := QueryDatabaseContext(ctx, s.sourceURI, q)
	if err != nil {
		return false, fmt.Errorf("cdc: check slot: %w", err)
	}
	return len(ds.Rows) > 0, nil
}

// Drain streams changes from fromPos up to the server's current WAL end, decodes
// the pgoutput messages into ChangeEvents, and returns the last commit position
// to persist. It stops once it has caught up to the WAL end captured at the
// start, or after max events, or after a short idle with no data.
func (s *pgCDCSource) Drain(ctx context.Context, fromPos string, max int) ([]ChangeEvent, string, error) {
	startLSN, err := pglogrepl.ParseLSN(fromPos)
	if err != nil {
		return nil, fromPos, fmt.Errorf("cdc: parse start position %q: %w", fromPos, err)
	}

	conn, err := pgconn.Connect(ctx, s.replicationConnString())
	if err != nil {
		return nil, fromPos, fmt.Errorf("cdc: open replication connection: %w", err)
	}
	defer conn.Close(ctx)

	// The WAL end now is the target: once the stream reaches it, this batch has
	// caught up and returns. Changes after it belong to the next run.
	ident, err := pglogrepl.IdentifySystem(ctx, conn)
	if err != nil {
		return nil, fromPos, fmt.Errorf("cdc: identify system: %w", err)
	}
	targetEnd := ident.XLogPos
	if targetEnd <= startLSN {
		return nil, fromPos, nil // already current
	}

	err = pglogrepl.StartReplication(ctx, conn, s.slotName, startLSN, pglogrepl.StartReplicationOptions{
		PluginArgs: []string{"proto_version '1'", fmt.Sprintf("publication_names '%s'", s.pubName)},
	})
	if err != nil {
		return nil, fromPos, fmt.Errorf("cdc: start replication: %w", err)
	}

	var events []ChangeEvent
	lastCommit := startLSN
	for {
		if max > 0 && len(events) >= max {
			break
		}
		recvCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		msg, err := conn.ReceiveMessage(recvCtx)
		cancel()
		if err != nil {
			if pgconn.Timeout(err) {
				break // idle: nothing more pending
			}
			return events, lsnString(lastCommit), fmt.Errorf("cdc: receive: %w", err)
		}
		cd, ok := msg.(*pgproto3.CopyData)
		if !ok || len(cd.Data) == 0 {
			continue
		}
		switch cd.Data[0] {
		case pglogrepl.PrimaryKeepaliveMessageByteID:
			ka, err := pglogrepl.ParsePrimaryKeepaliveMessage(cd.Data[1:])
			if err != nil {
				return events, lsnString(lastCommit), fmt.Errorf("cdc: parse keepalive: %w", err)
			}
			if ka.ServerWALEnd >= targetEnd && lastCommit >= targetEnd {
				return events, lsnString(lastCommit), nil
			}
		case pglogrepl.XLogDataByteID:
			xld, err := pglogrepl.ParseXLogData(cd.Data[1:])
			if err != nil {
				return events, lsnString(lastCommit), fmt.Errorf("cdc: parse xlogdata: %w", err)
			}
			done, cerr := s.handleWAL(xld, targetEnd, &lastCommit, &events)
			if cerr != nil {
				return events, lsnString(lastCommit), cerr
			}
			if done {
				return events, lsnString(lastCommit), nil
			}
		}
	}
	return events, lsnString(lastCommit), nil
}

// handleWAL decodes one pgoutput message and appends any row change. It reports
// done when a COMMIT reaches the target WAL end: the batch is caught up.
func (s *pgCDCSource) handleWAL(xld pglogrepl.XLogData, targetEnd pglogrepl.LSN, lastCommit *pglogrepl.LSN, events *[]ChangeEvent) (bool, error) {
	m, err := pglogrepl.Parse(xld.WALData)
	if err != nil {
		return false, fmt.Errorf("cdc: parse logical message: %w", err)
	}
	switch v := m.(type) {
	case *pglogrepl.RelationMessage:
		s.relations[v.RelationID] = v
	case *pglogrepl.InsertMessage:
		if ev, ok := s.decodeRow(v.RelationID, v.Tuple, ChangeInsert); ok {
			*events = append(*events, ev)
		}
	case *pglogrepl.UpdateMessage:
		if ev, ok := s.decodeRow(v.RelationID, v.NewTuple, ChangeUpdate); ok {
			*events = append(*events, ev)
		}
	case *pglogrepl.DeleteMessage:
		if ev, ok := s.decodeRow(v.RelationID, v.OldTuple, ChangeDelete); ok {
			*events = append(*events, ev)
		}
	case *pglogrepl.CommitMessage:
		*lastCommit = v.CommitLSN
		if v.CommitLSN >= targetEnd {
			return true, nil
		}
	}
	return false, nil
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

// CurrentPosition returns the source's current WAL end, used as the start
// position when a snapshot is taken against a slot that already exists (a slot
// with no stored offset, say after a backfill reset).
func (s *pgCDCSource) CurrentPosition(ctx context.Context) (string, error) {
	conn, err := pgconn.Connect(ctx, s.replicationConnString())
	if err != nil {
		return "", fmt.Errorf("cdc: open replication connection: %w", err)
	}
	defer conn.Close(ctx)
	ident, err := pglogrepl.IdentifySystem(ctx, conn)
	if err != nil {
		return "", fmt.Errorf("cdc: identify system: %w", err)
	}
	return ident.XLogPos.String(), nil
}

// Close releases nothing persistent: the slot and publication outlive the
// connection by design so the next run resumes. Dropping them is DropSlot's job.
func (s *pgCDCSource) Close() error { return nil }

// DropSlot removes the slot and publication when the capture is retired, so an
// abandoned slot cannot pin WAL and fill the source's disk.
func (s *pgCDCSource) DropSlot(ctx context.Context) error {
	conn, err := pgconn.Connect(ctx, s.replicationConnString())
	if err != nil {
		return err
	}
	defer conn.Close(ctx)
	if exists, _ := s.slotExists(ctx); exists {
		if err := pglogrepl.DropReplicationSlot(ctx, conn, s.slotName, pglogrepl.DropReplicationSlotOptions{Wait: true}); err != nil {
			return fmt.Errorf("cdc: drop slot %q: %w", s.slotName, err)
		}
	}
	_, _ = ExecuteSQLContext(ctx, s.sourceURI, "DROP PUBLICATION IF EXISTS "+pgQuoteIdent(s.pubName))
	return nil
}

// decodePGValue coerces a pgoutput text value to a Go type by the column's type
// OID, so an int lands as an int (not the string "5") for both the upsert render
// and the delete bind. Unknown types stay as the text string.
func decodePGValue(oid uint32, data []byte) interface{} {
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

func lsnString(l pglogrepl.LSN) string { return l.String() }

// pgQuoteIdent double-quotes a Postgres identifier.
func pgQuoteIdent(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }

// qualifiedTableSQL renders a possibly schema-qualified table name for DDL,
// quoting each part. "public.orders" -> "public"."orders"; "orders" -> "orders".
func qualifiedTableSQL(t string) string {
	parts := strings.SplitN(t, ".", 2)
	for i := range parts {
		parts[i] = pgQuoteIdent(parts[i])
	}
	return strings.Join(parts, ".")
}

// sqlEscapeLiteral escapes a single-quoted SQL string literal's contents.
func sqlEscapeLiteral(s string) string { return strings.ReplaceAll(s, "'", "''") }
