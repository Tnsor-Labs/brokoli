package engine

import (
	"context"
	"crypto/tls"
	"database/sql"
	"net/url"
	"strconv"

	"github.com/jackc/pgx/v5/stdlib"
)

// TrafficEncrypted says whether what goes over db's connections is encrypted.
// known is false if neither the driver nor the server tells.
func TrafficEncrypted(ctx context.Context, db *sql.DB, driver, dsn string) (encrypted, known bool) {
	switch driver {
	case "pgx":
		// The driver has the connection itself. The server would answer for
		// the one it sees, which ends at a pooler in between.
		conn, err := db.Conn(ctx)
		if err != nil {
			return false, false
		}
		defer conn.Close()
		err = conn.Raw(func(dc any) error {
			if c, ok := dc.(*stdlib.Conn); ok {
				_, encrypted = c.Conn().PgConn().Conn().(*tls.Conn)
				known = true
			}
			return nil
		})
		return encrypted, known && err == nil
	case "mysql":
		var name, cipher string
		err := db.QueryRowContext(ctx, "SHOW SESSION STATUS LIKE 'Ssl_cipher'").Scan(&name, &cipher)
		return cipher != "", err == nil
	case "sqlserver":
		// Needs the permission to see the state of the server.
		var option string
		err := db.QueryRowContext(ctx, "SELECT encrypt_option FROM sys.dm_exec_connections WHERE session_id = @@SPID").Scan(&option)
		return option == "TRUE", err == nil
	case "clickhouse":
		// It has no other way than this option.
		u, err := url.Parse(dsn)
		if err != nil {
			return false, false
		}
		encrypted, _ = strconv.ParseBool(u.Query().Get("secure"))
		return encrypted, true
	}
	return false, false
}
