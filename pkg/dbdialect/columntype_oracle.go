package dbdialect

import "fmt"

// maxOracleNumber is the most digits that a NUMBER can be declared with.
const maxOracleNumber = 38

// DDLType renders a canonical type as Oracle DDL.
//
// BOOLEAN is only a column type from 23ai on, so a boolean is a NUMBER(1).
// There is no type for a time of day.
func (oracle) DDLType(c ColumnType) (string, bool) {
	switch c.Class {
	case TypeBool:
		return "NUMBER(1)", true
	case TypeInt:
		switch {
		case c.Bits <= 16 && c.Bits > 0:
			return "NUMBER(5)", true
		case c.Bits <= 32 && c.Bits > 0:
			return "NUMBER(10)", true
		default:
			return "NUMBER(19)", true
		}
	case TypeFloat:
		if c.Bits == 32 {
			return "BINARY_FLOAT", true
		}
		return "BINARY_DOUBLE", true
	case TypeDecimal:
		if c.Precision <= 0 {
			return "NUMBER", true
		}
		return fmt.Sprintf("NUMBER(%d,%d)", c.Precision, c.Scale), c.Precision <= maxOracleNumber
	case TypeText:
		switch {
		case c.Length > 0 && c.Length <= 4000:
			return fmt.Sprintf("VARCHAR2(%d CHAR)", c.Length), true
		case c.Length > 4000 && c.Length <= maxPostgresVarchar:
			return "CLOB", true
		default:
			// Text of no declared length, which PostgreSQL reports as the
			// largest number there is.
			return oracle{}.WriteSyntax().TypeMap["TEXT"], true
		}
	case TypeBytes:
		if c.Length > 0 && c.Length <= 2000 {
			return fmt.Sprintf("RAW(%d)", c.Length), true
		}
		return "BLOB", true
	case TypeDate:
		return "DATE", true
	case TypeTimestamp:
		return "TIMESTAMP(6)", true
	case TypeTimestampTZ:
		return "TIMESTAMP(6) WITH TIME ZONE", true
	case TypeJSON:
		return "CLOB", true
	case TypeUUID:
		return "VARCHAR2(36)", true
	default:
		return "", false
	}
}
