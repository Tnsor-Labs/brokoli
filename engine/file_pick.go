package engine

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"iter"
	"os"
	pathpkg "path"
	"strings"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// Reading the newest of the files a pattern matches (ADR-040, section 13).
//
// With "pick": "newest", the last part of a source_file's path is a pattern
// and the run reads the file most recently modified among those it matches.
// Without it a path is one file's name, whatever characters it has.

const pickNewest = "newest"

// listedFile is one file a location holds.
type listedFile struct {
	// path is what the location's own download, or open, takes.
	path     string
	modified time.Time
}

// fileListing is the files of one directory, not of those below it. It ends
// at the first error, which it yields.
type fileListing = iter.Seq2[listedFile, error]

// picksFile reports whether a source_file's path is a pattern.
func picksFile(node models.Node) (bool, error) {
	switch v := node.Config["pick"]; v {
	case nil, "":
		return false, nil
	case pickNewest:
		return true, nil
	default:
		return false, fmt.Errorf("pick %q is not supported: use %q, or leave it out to read the one file 'path' names", fmt.Sprint(v), pickNewest)
	}
}

// splitPattern divides a path into its directory, with the slash that ends
// it, and the pattern after it.
func splitPattern(path string) (dir, pattern string, err error) {
	dir, pattern = pathpkg.Split(path)
	if pattern == "" {
		return "", "", fmt.Errorf("path %q ends in a slash: name the file to look for, such as %q", path, path+"*.csv")
	}
	if strings.ContainsAny(dir, "*?") {
		return "", "", fmt.Errorf("path %q has a wildcard in a directory: only the file name can be a pattern", path)
	}
	if _, err := pathpkg.Match(pattern, ""); err != nil {
		return "", "", fmt.Errorf("path %q: the file name is not a valid pattern: %w", path, err)
	}
	return dir, pattern, nil
}

// filePickErrors is what is wrong with a source_file's pick, for validation.
func filePickErrors(n models.Node) []string {
	pick, err := picksFile(n)
	if err != nil {
		return []string{err.Error()}
	}
	path := getStr(n.Config, "path")
	// A variable's value is not known yet, and its own syntax may hold a
	// slash. The run checks the path once it is.
	if !pick || path == "" || strings.Contains(path, "${") {
		return nil
	}
	if _, _, err := splitPattern(path); err != nil {
		return []string{err.Error()}
	}
	return nil
}

// newestFile returns the newest file of a listing that matches pattern, and
// how many matched. Of two modified at the same time it is the one whose name
// sorts last, which for dated names is the later.
//
// A pattern matches a name beginning with a dot only if it begins with one
// itself, as in a shell: a delivery in progress is often written under such a
// name, ours included.
func newestFile(files fileListing, pattern string) (newest listedFile, matched int, err error) {
	for f, err := range files {
		if err != nil {
			return listedFile{}, 0, err
		}
		name := pathpkg.Base(f.path)
		if strings.HasPrefix(name, ".") && !strings.HasPrefix(pattern, ".") {
			continue
		}
		if ok, err := pathpkg.Match(pattern, name); err != nil {
			return listedFile{}, 0, err
		} else if !ok {
			continue
		}
		matched++
		if c := f.modified.Compare(newest.modified); matched == 1 || c > 0 || c == 0 && f.path > newest.path {
			newest = f
		}
	}
	return newest, matched, nil
}

// literalPrefix is what every name a pattern matches begins with, so that a
// store can list only those.
func literalPrefix(pattern string) string {
	if i := strings.IndexAny(pattern, `*?[\`); i >= 0 {
		return pattern[:i]
	}
	return pattern
}

// pickSourceFile returns the path of the file a source_file node reads: path
// itself, or the file its pattern picks out of list's directory.
func (r *Runner) pickSourceFile(node models.Node, path string, list func(dir, prefix string) fileListing) (string, error) {
	pick, err := picksFile(node)
	if err != nil || !pick {
		return path, err
	}
	dir, pattern, err := splitPattern(path)
	if err != nil {
		return "", err
	}
	newest, matched, err := newestFile(list(dir, literalPrefix(pattern)), pattern)
	if err != nil {
		return "", fmt.Errorf("look for %s: %w", path, err)
	}
	if matched == 0 {
		return "", fmt.Errorf("no file matches %s", path)
	}
	r.log(node.ID, models.LogLevelInfo, "Picked %s, modified %s: the newest of %d matching %s",
		newest.path, newest.modified.UTC().Format(time.RFC3339), matched, path)
	return newest.path, nil
}

// listLocalFiles lists a directory inside the data directories.
func listLocalFiles(dir, _ string) fileListing {
	return func(yield func(listedFile, error) bool) {
		d, err := common.OpenInDataDir(cmp.Or(dir, "."), os.O_RDONLY, 0)
		if err != nil {
			yield(listedFile{}, err)
			return
		}
		defer d.Close() //nolint:errcheck // read only
		for {
			entries, err := d.ReadDir(256)
			for _, e := range entries {
				if !e.Type().IsRegular() {
					continue
				}
				info, err := e.Info()
				if errors.Is(err, fs.ErrNotExist) {
					continue // removed since it was listed
				}
				if err != nil {
					yield(listedFile{}, err)
					return
				}
				if !yield(listedFile{path: dir + e.Name(), modified: info.ModTime()}, nil) {
					return
				}
			}
			if errors.Is(err, io.EOF) {
				return
			}
			if err != nil {
				yield(listedFile{}, err)
				return
			}
		}
	}
}
