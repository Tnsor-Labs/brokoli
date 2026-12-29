package engine

import (
	"encoding/csv"
	"fmt"
	"os"

	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// readCSVFile reads a CSV file back into a DataSet.
func readCSVFile(path string) (*common.DataSet, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	r := csv.NewReader(f)

	// Read header
	columns, err := r.Read()
	if err != nil {
		return nil, fmt.Errorf("read header: %w", err)
	}

	// Read all rows
	var rows []common.DataRow
	for {
		record, err := r.Read()
		if err != nil {
			break
		}
		row := make(common.DataRow, len(columns))
		for i, col := range columns {
			if i < len(record) {
				row[col] = record[i]
			}
		}
		rows = append(rows, row)
	}

	return &common.DataSet{
		Columns: columns,
		Rows:    rows,
	}, nil
}
