package plugins

import (
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// Versions of a plugin on disk (ADR-016, #511).
//
// Installing over a plugin never touches the files of the version there is.
// Each install is a directory of its own in the plugin directory: "hello"
// the first time, then "hello@1", "hello@2" and so on. The highest number is
// the active one, so a single rename activates a version whose files are
// complete and checked, and until that rename the old version is the active
// one. A plugin process still running from the old version keeps its files.
//
// The number says only which install came last. It is not the plugin's
// version, which the manifest has.

// keepVersions is how many installs of a plugin stay on disk: the active one,
// the one before it, which a rollback returns to, and one more, so that a
// process started before an upgrade that was then rolled back still has its
// files.
const keepVersions = 3

// stagePrefix starts the name of a directory an install is preparing. Its
// dot keeps scan from taking it for a plugin.
const stagePrefix = ".stage-"

// ErrNoPreviousVersion is a rollback of a plugin that was never upgraded.
var ErrNoPreviousVersion = errors.New("there is no previous version to roll back to")

// installNumber is the number in a plugin directory's name. A directory
// without one, as every first install and hand-copied plugin is, has 0.
func installNumber(dir string) int {
	_, suffix, ok := strings.Cut(filepath.Base(dir), "@")
	if !ok {
		return 0
	}
	n, err := strconv.Atoi(suffix)
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// scan reads the plugins installed in root: for each name its installs, the
// active one first. A directory that is not a usable plugin is logged and
// left out, so one bad plugin does not hide the others, and a damaged
// upgrade leaves the version before it active. A missing root has none.
func scan(root string) (map[string][]*Manifest, error) {
	entries, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read plugin dir %s: %w", root, err)
	}
	found := make(map[string][]*Manifest)
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		man, err := LoadManifest(filepath.Join(root, e.Name()))
		if err != nil {
			log.Printf("plugins: skipping %s: %v", e.Name(), err)
			continue
		}
		found[man.Name] = append(found[man.Name], man)
	}
	for _, installs := range found {
		// Stable, so that of two hand-copied directories with one name the
		// first is used, as it always was.
		slices.SortStableFunc(installs, func(a, b *Manifest) int {
			return installNumber(b.Dir()) - installNumber(a.Dir())
		})
	}
	return found, nil
}

// newStage makes a directory in root to prepare an install in. It is in root
// so that activating it is a rename within one filesystem even when root is
// a mounted volume. The caller removes it; once activated it is gone.
func newStage(root, name string) (string, error) {
	if err := os.MkdirAll(root, 0o750); err != nil {
		return "", fmt.Errorf("create plugin dir %s: %w", root, err)
	}
	return os.MkdirTemp(root, stagePrefix+name+"-*")
}

// activate makes the plugin prepared in stage the active install of name,
// and deletes the installs beyond keepVersions.
func activate(stage, root, name string) (*Manifest, error) {
	all, err := scan(root)
	if err != nil {
		return nil, err
	}
	installs := all[name]

	n := 0
	if len(installs) > 0 {
		n = installNumber(installs[0].Dir()) + 1
	}
	dst := installDir(root, name, n)
	// A directory scan left out, because it is damaged, still has its name.
	for exists(dst) {
		n++
		dst = installDir(root, name, n)
	}
	if err := os.Rename(stage, dst); err != nil {
		return nil, fmt.Errorf("activate plugin %s: %w", name, err)
	}
	if len(installs) >= keepVersions {
		for _, old := range installs[keepVersions-1:] {
			if err := os.RemoveAll(old.Dir()); err != nil {
				log.Printf("plugins: delete old version %s: %v", old.Dir(), err)
			}
		}
	}
	return LoadManifest(dst)
}

func installDir(root, name string, n int) string {
	if n == 0 {
		return filepath.Join(root, name)
	}
	return filepath.Join(root, name+"@"+strconv.Itoa(n))
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return !errors.Is(err, os.ErrNotExist)
}

// InstallDirectory installs the plugin in the directory src into root, or
// upgrades the one there is. A plugin that does not load, or whose own spec
// disagrees with its manifest, changes nothing.
func InstallDirectory(src, root string) (*Manifest, error) {
	man, err := LoadManifest(src)
	if err != nil {
		return nil, fmt.Errorf("source %q is not a valid plugin: %w", src, err)
	}
	return installCopy(man, root, func(staged *Manifest) error {
		if err := admit(staged.Dir(), staged); err != nil {
			return err
		}
		return VerifySpec(staged)
	})
}

// Rollback makes the version before the active one active again. It is
// installed anew from the copy on disk, so rolling back twice returns to
// where it started.
func Rollback(root, name string) (*Manifest, error) {
	all, err := scan(root)
	if err != nil {
		return nil, err
	}
	installs := all[name]
	if len(installs) < 2 {
		return nil, fmt.Errorf("plugin %q: %w", name, ErrNoPreviousVersion)
	}
	return installCopy(installs[1], root, nil)
}

// installCopy installs a copy of the plugin man was loaded from. check, if
// there is one, may refuse the copy before it becomes active.
func installCopy(man *Manifest, root string, check func(*Manifest) error) (*Manifest, error) {
	stage, err := newStage(root, man.Name)
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(stage)
	if err := copyTree(man.Dir(), stage); err != nil {
		return nil, fmt.Errorf("copy plugin %s: %w", man.Name, err)
	}
	staged, err := LoadManifest(stage)
	if err != nil {
		return nil, fmt.Errorf("staged plugin failed to load: %w", err)
	}
	if check != nil {
		if err := check(staged); err != nil {
			return nil, err
		}
	}
	return activate(stage, root, man.Name)
}

// copyTree copies the directory src into dst, with its permissions. A link
// is followed: the copy must not depend on files outside it.
func copyTree(src, dst string) error {
	info, err := os.Stat(src)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dst, 0o700); err != nil {
		return err
	}
	// #nosec G302 -- a directory needs its execute bit, and the owner's bits let the copy be written
	if err := os.Chmod(dst, info.Mode().Perm()|0o700); err != nil {
		return err
	}
	entries, err := os.ReadDir(src)
	if err != nil {
		return err
	}
	for _, e := range entries {
		from, to := filepath.Join(src, e.Name()), filepath.Join(dst, e.Name())
		info, err := os.Stat(from)
		if err != nil {
			return err
		}
		switch {
		case info.IsDir():
			err = copyTree(from, to)
		case info.Mode().IsRegular():
			err = copyFile(from, to, info.Mode().Perm())
		default:
			err = fmt.Errorf("unsupported file type at %s", from)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func copyFile(src, dst string, perm os.FileMode) (err error) {
	in, err := os.Open(src) // #nosec G304 -- a file of the plugin being installed
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, perm) // #nosec G304 -- inside the directory being prepared
	if err != nil {
		return err
	}
	// A full disk can surface only here.
	defer func() { err = errors.Join(err, out.Close()) }()
	_, err = io.Copy(out, in)
	return err
}
