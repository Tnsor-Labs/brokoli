//go:build !windows

package artifact

import "os"

// rename gives a file its name. A file that has the name is replaced, and
// whoever reads it keeps reading it.
func rename(from, to string) error { return os.Rename(from, to) }
