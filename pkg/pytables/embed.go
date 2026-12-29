// Package pytables is the Python module that gives a script or a task its rows
// as one Arrow table, and writes the table it returns. The wrapper of the code
// nodes (pkg/codeexec) and the harness of the tasks (pkg/taskharness/pyharness)
// each put it next to their own files, so a table is the same in both.
package pytables

import _ "embed"

// Filename is the module's name on disk, which is also what Python imports.
const Filename = "brokoli_tables.py"

//go:embed brokoli_tables.py
var Source []byte
