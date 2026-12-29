package engine

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/pkg/dbdialect"
)

// declaredOutputSchema converts the validated BPTD output contract into the
// engine's compact runtime type map. Unknown/container types stay unknown but
// the declared column names remain available to downstream nodes.
func declaredOutputSchema(config map[string]any) (columnSchema, error) {
	raw, ok := config["output_schema"]
	if !ok {
		return nil, nil
	}
	schema, ok := raw.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("output_schema must be an object")
	}
	columns, ok := schema["columns"].([]any)
	if !ok {
		return nil, fmt.Errorf("output_schema columns must be an array")
	}
	out := make(columnSchema, len(columns))
	for _, rawColumn := range columns {
		column, ok := rawColumn.(map[string]any)
		if !ok {
			continue
		}
		name, _ := column["name"].(string)
		typ, _ := column["type"].(map[string]any)
		kind, _ := typ["kind"].(string)
		if name == "" {
			continue
		}
		ct := dbdialect.ColumnType{Nullable: true}
		switch kind {
		case "boolean":
			ct.Class = dbdialect.TypeBool
		case "int64":
			ct.Class, ct.Bits = dbdialect.TypeInt, 64
		case "float64":
			ct.Class, ct.Bits = dbdialect.TypeFloat, 64
		case "decimal":
			ct.Class = dbdialect.TypeDecimal
			ct.Precision = declaredSchemaInt(typ, "precision")
			ct.Scale = declaredSchemaInt(typ, "scale")
		case "string", "date", "timestamp", "duration", "enum":
			ct.Class = dbdialect.TypeText
		case "bytes":
			ct.Class = dbdialect.TypeBytes
		default:
			ct.Class = dbdialect.TypeUnknown
		}
		out[name] = ct
	}
	return out, nil
}

func declaredSchemaInt(typ map[string]any, key string) int {
	switch value := typ[key].(type) {
	case int:
		return value
	case int64:
		return int(value)
	case float64:
		return int(value)
	default:
		return 0
	}
}

// Carrying a column's real type across the node boundary, so a sink_db with
// create_table stops guessing it from a sample of values (#363).
//
// #362 fixed this for migrate, which knows both endpoints and can probe the
// source directly. sink_db cannot: by the time rows reach a sink they are a
// common.DataSet, which is column names and rows, so create_table fell back
// to inferColumnType -- rendering each value with %v and trying to parse it.
// That cannot recover what the source declared, with the consequences #360
// documented: a bigint whose sample fits in an int32 becomes INT, an exact
// decimal becomes a float, a timestamp becomes text.
//
// # Where this rides, and what it deliberately is not
//
// A columnSchema is run-scoped state in nodeOutputs, alongside the inline,
// spilled and TableRef output forms. Not on DataSet and not on DatasetRef:
// DataSet would be a pkg/common change, and DatasetRef is serialised, so
// putting types there is a wire-format decision and an ADR-023 change. This
// is neither. Nothing is persisted, so there is nothing to version.
//
// The cost is that a schema does not survive resume-from-artifact and does
// not cross a remote worker boundary. In both cases the sink falls back to
// inference, which is exactly today's behaviour -- nothing breaks, it just
// does not improve.
//
// # Absence is the safe answer
//
// A column with no entry is unknown, and unknown means "infer it", not
// "fail". Every rule below states what it does to a type, and a rule that
// cannot say invalidates the columns it touched rather than guessing.
//
// Degradation is per column, not per table: a dataset where one column went
// through add_column still gets exact types for the other nine.

// columnSchema is what a node's output columns are, by name. A column absent
// from the map has no known type; so does one whose class is TypeUnknown.
type columnSchema map[string]dbdialect.ColumnType

// known reports whether this column has a type worth rendering DDL from.
func (s columnSchema) known(col string) (dbdialect.ColumnType, bool) {
	if s == nil {
		return dbdialect.ColumnType{}, false
	}
	ct, ok := s[col]
	return ct, ok && ct.Class != dbdialect.TypeUnknown
}

// anyKnown reports whether the schema describes at least one of these
// columns. A schema that describes none is worth no more than no schema, and
// the caller keeps the path it had.
func (s columnSchema) anyKnown(columns []string) bool {
	for _, c := range columns {
		if _, ok := s.known(c); ok {
			return true
		}
	}
	return false
}

func (s columnSchema) clone() columnSchema {
	if s == nil {
		return nil
	}
	out := make(columnSchema, len(s))
	maps.Copy(out, s)
	return out
}

// joinSchema carries the two input schemas through the join's exact output
// column plan. Unknown columns remain present as TypeUnknown so a later sink
// can still infer only the columns whose types were not declared.
func joinSchema(left, right columnSchema, leftColumns, rightColumns []string, leftKey, rightKey string, options JoinOptions) (columnSchema, error) {
	if left == nil || right == nil {
		return nil, nil
	}
	outColumns, rightOutputNames, err := planJoinColumns(leftColumns, rightColumns, leftKey, rightKey, options)
	if err != nil {
		return nil, err
	}
	out := make(columnSchema, len(outColumns))
	for _, col := range leftColumns {
		ct, ok := left[col]
		if !ok {
			ct = dbdialect.ColumnType{Class: dbdialect.TypeUnknown, Nullable: true}
		}
		out[col] = ct
	}
	for _, col := range rightColumns {
		if col == rightKey && leftKey == rightKey {
			continue
		}
		ct, ok := right[col]
		if !ok {
			ct = dbdialect.ColumnType{Class: dbdialect.TypeUnknown, Nullable: true}
		}
		out[rightOutputNames[col]] = ct
	}
	return out, nil
}

// applyRuleToSchema returns the schema of a transform rule's output, given
// its input's.
//
// The table:
//
//	filter_rows, deduplicate, sort  pass through unchanged (rows only)
//	drop_columns                    drop the entry
//	rename_columns                  follow the rename
//	add_column                      the new column is unknown
//	apply_function                  the touched column is unknown
//	replace_values                  the touched column is unknown
//	aggregate                       group keys keep their type; see below
//
// An unrecognised rule invalidates everything, because a rule this function
// has not been taught about may do anything. That is the one case where
// degradation is per table rather than per column, and it is deliberate:
// a new transform type must be considered here before it can claim to
// preserve a type.
func applyRuleToSchema(rule TransformRule, in columnSchema) columnSchema {
	switch rule.Type {
	case "filter_rows", "filter", "deduplicate", "dedup", "sort":
		// Row-level operations. Which rows survive does not change what
		// the columns are.
		return in.clone()

	case "drop_columns", "drop":
		out := in.clone()
		for _, c := range rule.Columns {
			delete(out, c)
		}
		return out

	case "rename_columns", "rename":
		out := make(columnSchema, len(in))
		for col, ct := range in {
			if newName, renamed := rule.Mapping[col]; renamed {
				out[newName] = ct
				continue
			}
			out[col] = ct
		}
		// A rename onto a name that is still occupied leaves the dataset
		// with two columns of that name. Its type is not carried.
		for from, to := range rule.Mapping {
			if _, occupied := in[to]; !occupied || to == from {
				continue
			}
			if _, movedAway := rule.Mapping[to]; !movedAway {
				delete(out, to)
			}
		}
		return out

	case "add_column":
		// The expression language has three forms (concatenation,
		// arithmetic, literal) and picks between them per row from the
		// values it finds, so the result type is not a property of the
		// rule. Unknown, and the other columns are untouched.
		out := in.clone()
		delete(out, rule.Name)
		return out

	case "project", "projection":
		out := make(columnSchema, len(rule.Projections))
		for _, projection := range rule.Projections {
			out[projection.Name] = expressionColumnType(projection.Expr, in)
		}
		return out
	case "filter_native":
		return in.clone()

	case "apply_function", "function":
		// Every function today (lower, upper, trim, title) writes a
		// string back, so text would be accurate right now. Unknown is
		// still the answer: the rule is what is being described, not
		// this moment's implementation of it, and a numeric function
		// added later must not silently inherit a claim of text.
		out := in.clone()
		delete(out, rule.Column)
		return out

	case "replace_values", "replace":
		// Mapping is map[string]string, so a replaced value is a string
		// while an unreplaced one keeps its type. The column is mixed,
		// which is exactly what unknown means.
		out := in.clone()
		delete(out, rule.Column)
		return out

	case "aggregate", "agg":
		return aggregateSchema(rule, in)

	default:
		// Not a rule this function knows. Anything could have happened.
		return nil
	}
}

func expressionColumnType(expr map[string]any, in columnSchema) dbdialect.ColumnType {
	unknown := dbdialect.ColumnType{Class: dbdialect.TypeUnknown, Nullable: true}
	op, _ := expr["op"].(string)
	switch op {
	case "column":
		path, _ := expr["path"].([]any)
		if len(path) == 1 {
			name, _ := path[0].(string)
			if ct, ok := in[name]; ok {
				return ct
			}
		}
		return unknown
	case "literal":
		switch expr["value"].(type) {
		case bool:
			return dbdialect.ColumnType{Class: dbdialect.TypeBool, Nullable: true}
		case int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64:
			return dbdialect.ColumnType{Class: dbdialect.TypeInt, Bits: 64, Nullable: true}
		case float32, float64:
			return dbdialect.ColumnType{Class: dbdialect.TypeFloat, Bits: 64, Nullable: true}
		case string:
			return dbdialect.ColumnType{Class: dbdialect.TypeText, Nullable: true}
		default:
			return unknown
		}
	case "concat":
		return dbdialect.ColumnType{Class: dbdialect.TypeText, Nullable: true}
	case "eq", "neq", "lt", "lte", "gt", "gte", "and", "or", "not", "is_null":
		return dbdialect.ColumnType{Class: dbdialect.TypeBool, Nullable: true}
	case "add", "subtract", "multiply", "divide":
		left := expressionColumnType(expressionChild(expr, "left"), in)
		right := expressionColumnType(expressionChild(expr, "right"), in)
		if left.Class == dbdialect.TypeDecimal && right.Class == dbdialect.TypeDecimal && op != "divide" {
			return left
		}
		if left.Class == dbdialect.TypeFloat || right.Class == dbdialect.TypeFloat || op == "divide" {
			return dbdialect.ColumnType{Class: dbdialect.TypeFloat, Bits: 64, Nullable: true}
		}
		if left.Class == dbdialect.TypeInt && right.Class == dbdialect.TypeInt {
			return dbdialect.ColumnType{Class: dbdialect.TypeInt, Bits: 64, Nullable: true}
		}
		return unknown
	case "coalesce":
		args, _ := expr["args"].([]any)
		for _, raw := range args {
			if child, ok := raw.(map[string]any); ok {
				ct := expressionColumnType(child, in)
				if ct.Class != dbdialect.TypeUnknown {
					return ct
				}
			}
		}
	case "case_when":
		branches, _ := expr["branches"].([]any)
		var result dbdialect.ColumnType
		for _, raw := range branches {
			branch, _ := raw.(map[string]any)
			ct := expressionColumnType(expressionChild(branch, "then"), in)
			if ct.Class == dbdialect.TypeUnknown {
				return unknown
			}
			if result.Class == dbdialect.TypeUnknown || result.Class == 0 {
				result = ct
			} else if result.Class != ct.Class {
				return unknown
			}
		}
		elseType := expressionColumnType(expressionChild(expr, "else"), in)
		if result.Class != 0 && result.Class == elseType.Class {
			return result
		}
	}
	return unknown
}

func expressionChild(expr map[string]any, key string) map[string]any {
	child, _ := expr[key].(map[string]any)
	return child
}

// aggregateSchema is the aggregate rule's effect, which is the only one that
// depends on what the engine's own aggregation actually returns.
//
// Group keys are copied from a representative row, so they keep their type.
// sum and avg push every value through toFloat and return a float64.
// min and max do too while every value is a number -- even over an integer
// or an exact decimal column, so declaring that they "keep the column's
// type" would produce DDL the values no longer fit. Over a date, a time, a
// timestamp, or text that holds no number, they return one of the column's
// own values (see extremeAggregator), so they keep that type; a text column
// whose values are numbers gives a float64, which text still holds. When the input column's type is
// unknown, neither is certain, so nothing is declared and the destination
// infers it from the values.
//
// count returns len(rows), a Go int.
func aggregateSchema(rule TransformRule, in columnSchema) columnSchema {
	fields := rule.AggFields
	if len(fields) == 0 {
		fields = rule.Aggregations
	}

	out := make(columnSchema, len(rule.GroupBy)+len(fields))
	for _, key := range rule.GroupBy {
		if ct, ok := in[key]; ok {
			out[key] = ct
		}
	}
	for _, af := range fields {
		name := af.Alias
		if name == "" {
			name = af.Function + "_" + af.Column
		}
		switch strings.ToLower(af.Function) {
		case "count":
			out[name] = dbdialect.ColumnType{Class: dbdialect.TypeInt, Bits: 64, Nullable: false}
		case "count_distinct":
			out[name] = dbdialect.ColumnType{Class: dbdialect.TypeInt, Bits: 64, Nullable: false}
		case "sum", "avg":
			out[name] = dbdialect.ColumnType{Class: dbdialect.TypeFloat, Bits: 64, Nullable: true}
		case "min", "max":
			ct, known := in[af.Column]
			switch {
			case !known:
				// Numbers give a float64, anything else the value itself.
			case orderedKeepsType(ct.Class):
				ct.Nullable = true
				out[name] = ct
			default:
				out[name] = dbdialect.ColumnType{Class: dbdialect.TypeFloat, Bits: 64, Nullable: true}
			}
		default:
			// An unknown function gives nil, and a column of
			// nils has no type to declare.
		}
	}
	return out
}

// applyRulesToSchema folds a node's whole rule list over a schema. A nil
// result at any point stays nil: once the shape is unknown, nothing later
// can make it known again.
func applyRulesToSchema(rules []TransformRule, in columnSchema) columnSchema {
	out := in
	for _, rule := range rules {
		if out == nil {
			return nil
		}
		out = applyRuleToSchema(rule, out)
	}
	return out
}

// unionSchema is the types of the columns that a union of the inputs has: those
// on which every input with the column agrees. A column can hold nulls when it
// can in one of them, or when one does not have it.
func unionSchema(columns []string, inputs []*common.DataSet, schemas []columnSchema) columnSchema {
	out := columnSchema{}
	for _, column := range columns {
		var agreed dbdialect.ColumnType
		found, agree, nullable := false, true, false
		for i, input := range inputs {
			if input == nil {
				continue
			}
			if !slices.Contains(input.Columns, column) {
				nullable = true
				continue
			}
			typ, known := schemas[i].known(column)
			nullable = nullable || typ.Nullable
			typ.Nullable = false
			agree = agree && known && (!found || typ == agreed)
			agreed, found = typ, true
		}
		if agree {
			agreed.Nullable = nullable
			out[column] = agreed
		}
	}
	return out
}

// schemaCarryWanted reports whether anything in this pipeline would use a
// carried schema.
//
// Only sink_db with create_table does: every other consumer either writes to
// a table that already exists, or never renders DDL at all. Asking keeps the
// feature free when it is not needed -- a source that would have to probe
// its server for types skips the round trip entirely, so the common
// source_db pipeline pays nothing for a facility it does not use.
func (r *Runner) schemaCarryWanted() bool {
	if r.pipe == nil {
		return false
	}
	for _, n := range r.pipe.Nodes {
		if n.Type == models.NodeTypeSinkDB && boolConfig(n.Config["create_table"]) {
			return true
		}
	}
	return false
}

// countKnown is how many of these columns the schema can actually describe,
// for a log line that says what fidelity the table was created with.
func (s columnSchema) countKnown(columns []string) int {
	n := 0
	for _, c := range columns {
		if _, ok := s.known(c); ok {
			n++
		}
	}
	return n
}

// orderedKeepsType reports whether min or max over a column of this class
// returns one of its values rather than a float64: its values are not
// numbers, so they are ordered rather than summed.
func orderedKeepsType(c dbdialect.TypeClass) bool {
	switch c {
	case dbdialect.TypeText, dbdialect.TypeDate, dbdialect.TypeTime, dbdialect.TypeTimestamp, dbdialect.TypeTimestampTZ:
		return true
	}
	return false
}
