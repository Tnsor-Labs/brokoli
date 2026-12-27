package common

import (
	"io"
	"os"
)

// File operations confined to the data directories (DataDirs). Each goes
// through OpenInDataDir, so a path that leads out of them, by ".." or by
// a symlink, is refused when the file is opened.

// SafeReadFile is os.ReadFile confined to the data directories.
func SafeReadFile(filePath string) ([]byte, error) {
	f, err := SafeOpenFile(filePath)
	if err != nil {
		return nil, err
	}
	defer f.Close() //nolint:errcheck // read-only
	return io.ReadAll(f)
}

// SafeOpenFile is os.Open confined to the data directories.
func SafeOpenFile(filePath string) (*os.File, error) {
	return OpenInDataDir(filePath, os.O_RDONLY, 0)
}
