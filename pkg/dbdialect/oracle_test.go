package dbdialect

import "testing"

func TestOracleDDLType(t *testing.T) {
	for _, c := range []struct {
		in   ColumnType
		want string // empty when Oracle has no such column
	}{
		{ColumnType{Class: TypeInt}, "NUMBER(19)"},
		{ColumnType{Class: TypeInt, Bits: 16}, "NUMBER(5)"},
		{ColumnType{Class: TypeFloat, Bits: 32}, "BINARY_FLOAT"},
		{ColumnType{Class: TypeDecimal}, "NUMBER"},
		{ColumnType{Class: TypeDecimal, Precision: 38, Scale: 10}, "NUMBER(38,10)"},
		{ColumnType{Class: TypeDecimal, Precision: 39}, ""},
		{ColumnType{Class: TypeText}, "VARCHAR2(4000)"},
		{ColumnType{Class: TypeText, Length: 4000}, "VARCHAR2(4000 CHAR)"},
		{ColumnType{Class: TypeText, Length: 4001}, "CLOB"},
		{ColumnType{Class: TypeText, Length: 1<<63 - 1}, "VARCHAR2(4000)"},
		{ColumnType{Class: TypeBytes, Length: 2000}, "RAW(2000)"},
		{ColumnType{Class: TypeBytes, Length: 2001}, "BLOB"},
		{ColumnType{Class: TypeTime}, ""},
		{ColumnType{Class: TypeUnknown}, ""},
	} {
		got, ok := oracle{}.DDLType(c.in)
		if ok != (c.want != "") || ok && got != c.want {
			t.Errorf("%s is %q, %v, want %q", c.in, got, ok, c.want)
		}
	}
}
