//go:build !no_drivers && !no_clickhouse

package engine

import _ "github.com/ClickHouse/clickhouse-go/v2" // the database/sql driver
