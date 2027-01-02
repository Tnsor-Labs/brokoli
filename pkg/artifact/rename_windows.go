package artifact

import (
	"os"

	"golang.org/x/sys/windows"
)

// rename gives a file its name, and fails when that name is taken. os.Rename
// replaces the file there, which Windows refuses while it is open, and for
// that moment others cannot open it.
func rename(from, to string) error {
	err := func() error {
		f, err := windows.UTF16PtrFromString(from)
		if err != nil {
			return err
		}
		t, err := windows.UTF16PtrFromString(to)
		if err != nil {
			return err
		}
		return windows.MoveFileEx(f, t, 0)
	}()
	if err != nil {
		return &os.LinkError{Op: "rename", Old: from, New: to, Err: err}
	}
	return nil
}
