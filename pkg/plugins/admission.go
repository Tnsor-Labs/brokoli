package plugins

import (
	"errors"
	"fmt"
)

// Admission decides, for a host that sets it, which plugins may be installed
// here. Without it every intact one may. It gets the package archive, whose
// hashes have been checked, or the copy of the plugin's directory. No code of
// either has run. A rollback does not ask: what it returns to was admitted.
// Set it before the first install.
var Admission func(src string, m *Manifest) error

// ErrNotAdmitted says that Admission refused a plugin. The reason follows it.
var ErrNotAdmitted = errors.New("this server does not accept the plugin")

func admit(src string, m *Manifest) error {
	if Admission == nil {
		return nil
	}
	if err := Admission(src, m); err != nil {
		return fmt.Errorf("%s %s: %w: %w", m.Name, m.Version, ErrNotAdmitted, err)
	}
	return nil
}
