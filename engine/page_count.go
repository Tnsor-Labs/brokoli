package engine

import (
	"strconv"
	"strings"

	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/pkg/fetchers"
)

// A worker gives back the rows of a page and nothing else, and the runner also
// needs the page count to know where to stop. So the worker adds the count to
// the page as the name of a last column that has no values, and the runner
// takes it off. That goes through every queue and store that rows go through.
// A worker of a version before this adds none, which the runner can tell from a
// page that does not know its count.
const pageCountColumn = "brokoli.page_count="

func addPageCount(page *common.DataSet, count fetchers.PageCount) {
	page.Columns = append(page.Columns, pageCountColumn+strconv.Itoa(int(count)))
}

// takePageCount takes the count off a page. It is false for a page without one.
func takePageCount(page *common.DataSet) (fetchers.PageCount, bool) {
	last := len(page.Columns) - 1
	if last < 0 {
		return fetchers.UnknownPageCount, false
	}
	column := page.Columns[last]
	digits, ok := strings.CutPrefix(column, pageCountColumn)
	count, err := strconv.Atoi(digits)
	if !ok || err != nil {
		return fetchers.UnknownPageCount, false
	}
	page.Columns = page.Columns[:last]
	for _, row := range page.Rows {
		delete(row, column) // a store may have given the column a null
	}
	return fetchers.PageCount(count), true
}
