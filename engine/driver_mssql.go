//go:build !no_drivers && !no_mssql

package engine

import mssql "github.com/microsoft/go-mssqldb" // also the database/sql driver

// sqlServerCopyIn is the statement that starts a bulk copy into table.
func sqlServerCopyIn(table string, columns []string) string {
	return mssql.CopyIn(table, mssql.BulkOptions{
		KeepNulls:    true,
		RowsPerBatch: 5000,
		Tablock:      true,
	}, columns...)
}
