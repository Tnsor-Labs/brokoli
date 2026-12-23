//go:build no_drivers || no_mssql

package engine

// sqlServerCopyIn is never reached: the connection it would run on cannot be
// opened without the driver.
func sqlServerCopyIn(string, []string) string { return "" }
