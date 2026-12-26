package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

// PostgreSQL holds no zero byte in a TEXT, and no \u0000 in a JSONB. SQLite
// holds both, and both reach the store: in the preview of a binary column, in
// a line that a script prints, in the message of an error. Such a statement
// failed, and with it the run, or the record of how the run ended.
//
// The replacement character takes the place of a zero byte here, as it does
// in JSON for any other byte that is no text.

// jsonText is an argument for a JSONB column that can hold data of a run.
type jsonText string

func openPostgres(uri string) (*sql.DB, error) {
	config, err := pgx.ParseConfig(uri)
	if err != nil {
		return nil, err
	}
	return sql.OpenDB(textConnector{stdlib.GetConnector(*config)}), nil
}

// textConnector opens connections that take the zero bytes out of every
// argument, so that no statement of the store has to think of it.
type textConnector struct{ driver.Connector }

func (c textConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return textConn{conn.(*stdlib.Conn)}, nil
}

type textConn struct{ *stdlib.Conn }

func (c textConn) CheckNamedValue(arg *driver.NamedValue) error {
	switch v := arg.Value.(type) {
	case string:
		arg.Value = postgresText(v)
	case jsonText:
		arg.Value = postgresJSON(string(v))
	case sql.NullString:
		v.String = postgresText(v.String)
		arg.Value = v
	case *string:
		if v != nil {
			arg.Value = postgresText(*v)
		}
	}
	return c.Conn.CheckNamedValue(arg)
}

func postgresText(s string) string {
	return strings.ReplaceAll(s, "\x00", "\uFFFD")
}

// postgresJSON puts \ufffd in place of each \u0000 of a JSON document. In
// "\\u0000" the backslash is the one that is escaped, and the rest is text.
func postgresJSON(doc string) string {
	const zero = `\u0000`
	if !strings.Contains(doc, zero) {
		return doc
	}
	var b strings.Builder
	b.Grow(len(doc))
	for {
		i := strings.IndexByte(doc, '\\')
		if i < 0 || i+1 == len(doc) {
			b.WriteString(doc)
			return b.String()
		}
		b.WriteString(doc[:i])
		escape := doc[i : i+2]
		if strings.HasPrefix(doc[i:], zero) {
			escape = zero
			b.WriteString(`\ufffd`)
		} else {
			b.WriteString(escape)
		}
		doc = doc[i+len(escape):]
	}
}
