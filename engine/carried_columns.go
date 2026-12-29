package engine

import (
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"

	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// A row is a map, and to fill it and to read it again is most of what a rule
// over Arrow data costs. The rules read few of the columns, so the rows get the
// cells of those only. The other columns go from the input to the output as they
// are, whatever name they have by then.

// rowBatch is a batch of rows that do not hold all of their cells. A row that
// holds none may be nil.
type rowBatch struct {
	*common.DataSet
	carried map[string]carriedCells // the columns that the rows do not hold
}

// carriedCells is a column of a rowBatch: for each row the place of its cell in
// the array, or noCell.
type carriedCells struct {
	arrow.Array
	at []int
}

// noCell is the place of a cell that is null, whatever the array has.
const noCell = -1

func (c carriedCells) value(row int) (any, error) {
	if c.at[row] == noCell {
		return nil, nil
	}
	return arrowValue(c.Array, c.at[row])
}

func (c carriedCells) allNull() bool {
	return !slices.ContainsFunc(c.at, func(at int) bool { return at != noCell && c.IsValid(at) })
}

// from returns the batch without its first n rows.
func (b rowBatch) from(n int) rowBatch {
	rest := rowBatch{
		DataSet: &common.DataSet{Columns: b.Columns, Rows: b.Rows[n:]},
		carried: make(map[string]carriedCells, len(b.carried)),
	}
	for column, cells := range b.carried {
		rest.carried[column] = carriedCells{cells.Array, cells.at[n:]}
	}
	return rest
}

// fill puts the cells of a carried column into the rows.
func (b rowBatch) fill(column string) error {
	cells := b.carried[column]
	for i := range b.Rows {
		value, err := cells.value(i)
		if err != nil {
			return err
		}
		if b.Rows[i] == nil {
			b.Rows[i] = make(common.DataRow, len(b.Columns))
		}
		b.Rows[i][column] = value
	}
	delete(b.carried, column)
	return nil
}

// whole returns the rows with all of their cells.
func (b rowBatch) whole() (*common.DataSet, error) {
	for column := range b.carried {
		if err := b.fill(column); err != nil {
			return nil, err
		}
	}
	return b.DataSet, nil
}

// arrowTypes is arrowTypesOf for the batch.
func (b rowBatch) arrowTypes() ([]arrow.DataType, string) {
	if b.DataSet == nil || len(b.Columns) == 0 || len(b.Rows) == 0 {
		return nil, ""
	}
	types := make([]arrow.DataType, len(b.Columns))
	for i, column := range b.Columns {
		if cells, ok := b.carried[column]; ok {
			if !cells.allNull() {
				types[i] = cells.DataType()
			}
			continue
		}
		var reason string
		if types[i], reason = arrowTypeOf(b.Rows, column); reason != "" {
			return nil, reason
		}
	}
	return types, ""
}

// canCarry says whether a column of the type can go into an output as it is.
// They are the types that arrowTypeOf gives. A column of another one, such as a
// timestamp, has other values in a row than in Arrow.
func canCarry(t arrow.DataType) bool {
	switch t.ID() {
	case arrow.BOOL, arrow.STRING, arrow.BINARY, arrow.INT64, arrow.FLOAT64:
		return true
	default:
		return false
	}
}

// appendCarried copies the cells at the given places. The types of both are the
// same, and one that canCarry allows.
func appendCarried(to array.Builder, from arrow.Array, at []int) {
	to.Reserve(len(at))
	switch to := to.(type) {
	case *array.BooleanBuilder:
		copyCells(to, from.(*array.Boolean), at)
	case *array.StringBuilder:
		text := from.(*array.String)
		to.ReserveData(bytesAt(text, at))
		copyCells(to, text, at)
	case *array.BinaryBuilder:
		content := from.(*array.Binary)
		to.ReserveData(bytesAt(content, at))
		copyCells(to, content, at)
	case *array.Int64Builder:
		copyCells(to, from.(*array.Int64), at)
	case *array.Float64Builder:
		copyCells(to, from.(*array.Float64), at)
	}
}

// bytesAt is how many bytes the cells at the given places have.
func bytesAt(from interface{ ValueLen(int) int }, at []int) int {
	n := 0
	for _, i := range at {
		if i != noCell {
			n += from.ValueLen(i)
		}
	}
	return n
}

func copyCells[T any](to interface {
	Append(T)
	AppendNull()
}, from interface {
	IsNull(int) bool
	Value(int) T
}, at []int) {
	for _, i := range at {
		if i == noCell || from.IsNull(i) {
			to.AppendNull()
		} else {
			to.Append(from.Value(i))
		}
	}
}

// columnUse is what the rules of a stream do with the columns of its input.
type columnUse struct {
	columns   []string
	read      map[string]bool   // columns of the input that a rule reads
	unchanged map[string]string // columns of the output, and what each is in the input
}

// columnUseOf follows the columns through the rules. It returns nil when it
// cannot, and the rows then need all of their cells.
func columnUseOf(plan transformStreamPlan, columns []string) *columnUse {
	use := &columnUse{columns: columns, read: map[string]bool{}, unchanged: map[string]string{}}
	now := map[string]bool{}
	for _, column := range columns {
		if now[column] {
			return nil
		}
		now[column], use.unchanged[column] = true, column
	}
	read := func(names ...string) {
		for _, name := range names {
			if column, ok := use.unchanged[name]; ok {
				use.read[column] = true
			}
		}
	}
	for _, rule := range plan.prefix {
		switch rule.Type {
		case "rename_columns", "rename":
			renamed := make(map[string]bool, len(now))
			unchanged := make(map[string]string, len(use.unchanged))
			for column := range now {
				name, ok := rule.Mapping[column]
				if !ok {
					name = column
				}
				if renamed[name] {
					return nil // which of the two it is depends on their order
				}
				renamed[name] = true
				if was, ok := use.unchanged[column]; ok {
					unchanged[name] = was
				}
			}
			now, use.unchanged = renamed, unchanged
		case "add_column":
			read(expressionReads(rule.Expression, slices.Collect(maps.Keys(now)))...)
			now[rule.Name] = true
			delete(use.unchanged, rule.Name)
		case "filter_rows", "filter":
			condition, err := parseCondition(rule.Condition)
			if err != nil {
				return nil
			}
			read(condition.Column)
		case "filter_native":
			read(nativeExpressionReads(rule.Predicate)...)
		case "apply_function", "function", "replace_values", "replace":
			read(rule.Column)
			delete(use.unchanged, rule.Column)
		case "deduplicate", "dedup":
			read(rule.Columns...)
		case "project", "projection":
			projected := make(map[string]bool, len(rule.Projections))
			unchanged := make(map[string]string, len(rule.Projections))
			for _, projection := range rule.Projections {
				projected[projection.Name] = true
				reads := nativeExpressionReads(projection.Expr)
				path, _ := projection.Expr["path"].([]any)
				if projection.Expr["op"] == "column" && len(path) == 1 && len(reads) == 1 {
					if was, ok := use.unchanged[reads[0]]; ok {
						unchanged[projection.Name] = was
						continue
					}
				}
				read(reads...)
			}
			now, use.unchanged = projected, unchanged
		case "drop_columns", "drop":
			for _, column := range rule.Columns {
				delete(now, column)
				delete(use.unchanged, column)
			}
		default:
			return nil
		}
	}
	if plan.agg != nil {
		read(plan.agg.GroupBy...)
		for _, field := range aggFieldsOf(*plan.agg) {
			read(field.Column)
		}
	}
	if plan.sort != nil { // the rows it holds have every cell that goes on
		read(slices.Collect(maps.Keys(now))...)
	}
	if plan.agg != nil || plan.sort != nil {
		clear(use.unchanged) // what comes out is not the rows of a batch
	}
	return use
}

// expressionReads returns the names that the expression of an add_column rule
// looks for in a row.
func expressionReads(expression string, columns []string) []string {
	if parsed, err := parseTextExpression(expression, columns); err == nil {
		return parsed.columns
	}
	parts := strings.Split(expression, "+") // see addColumnText
	for i, part := range parts {
		parts[i] = strings.TrimSpace(part)
	}
	return parts
}

// carriedInput reads the input of rules without the cells that they do not
// need.
type carriedInput struct {
	DatasetBatchReader
	use    *columnUse
	fields map[string]int // the columns of the output that the schema being read has
	all    []common.DataRow
	at     []int
}

// columnarReader is a DatasetBatchReader whose batches are Arrow.
type columnarReader interface {
	// PickCells takes a function that says, for a schema, which of its columns
	// the rows get. They get all of them when it returns nil.
	PickCells(pick func(*arrow.Schema) []bool)
	// Record is what the rows of the last batch came from. It is nil for rows
	// that were not Arrow.
	Record() arrow.RecordBatch
}

func newCarriedInput(batches DatasetBatchReader, plan transformStreamPlan) *carriedInput {
	in := &carriedInput{DatasetBatchReader: batches}
	if columnar, ok := batches.(columnarReader); ok {
		if in.use = columnUseOf(plan, batches.Columns()); in.use != nil {
			columnar.PickCells(in.pick)
		}
	}
	return in
}

func (in *carriedInput) pick(schema *arrow.Schema) []bool {
	in.fields = nil
	cells := make([]bool, schema.NumFields())
	index := make(map[string]int, len(cells))
	for i, field := range schema.Fields() {
		if _, twice := index[field.Name]; twice || !slices.Contains(in.use.columns, field.Name) {
			return nil // a rule may find a cell that no column is there for
		}
		index[field.Name] = i
		cells[i] = in.use.read[field.Name] || !canCarry(field.Type)
	}
	in.fields = make(map[string]int, len(in.use.unchanged))
	for name, column := range in.use.unchanged {
		if i, ok := index[column]; ok && canCarry(schema.Field(i).Type) {
			in.fields[name] = i
		}
	}
	return cells
}

// Next implements DatasetBatchReader.
func (in *carriedInput) Next() (*common.DataSet, error) {
	batch, err := in.DatasetBatchReader.Next()
	if err != nil {
		return nil, err
	}
	in.all = batch.Rows
	return batch, nil
}

// output is what the rules made of the last batch: ds, whose rows are those of
// the batch or some of them, in the same order.
func (in *carriedInput) output(ds *common.DataSet) rowBatch {
	out := rowBatch{DataSet: ds}
	if in.use == nil || len(in.fields) == 0 {
		return out
	}
	record := in.DatasetBatchReader.(columnarReader).Record()
	if record == nil {
		return out
	}
	in.at = placesOf(ds.Rows, in.all, in.at[:0])
	out.carried = make(map[string]carriedCells, len(in.fields))
	for name, i := range in.fields {
		out.carried[name] = carriedCells{record.Column(i), in.at}
	}
	return out
}

// placesOf appends to at where each of the rows is in all of them.
func placesOf(rows, all []common.DataRow, at []int) []int {
	for i := range all {
		if len(at) == len(rows) {
			break
		}
		if len(rows) == len(all) || reflect.ValueOf(rows[len(at)]).Pointer() == reflect.ValueOf(all[i]).Pointer() {
			at = append(at, i)
		}
	}
	return at
}
