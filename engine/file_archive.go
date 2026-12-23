package engine

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	pathpkg "path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// Moving a file aside once it has been read (ADR-040, section 14).
//
// With "after_read": {"move_to": "archive/"}, a source_file's file moves to
// that directory when every node of the run has succeeded. Until then it
// stays, because a retry or a resumed run may have to read it again.

// archiveDir is the directory a source_file's file moves to after the run,
// or "" when it stays.
func archiveDir(node models.Node) (string, error) {
	raw, ok := node.Config["after_read"]
	if !ok || raw == nil {
		return "", nil
	}
	after, ok := raw.(map[string]interface{})
	if !ok {
		return "", errors.New(`after_read must be an object, such as {"move_to": "archive/"}`)
	}
	for key := range after {
		if key != "move_to" {
			return "", fmt.Errorf("after_read.%s is not supported: the one setting is move_to", key)
		}
	}
	dir, _ := after["move_to"].(string)
	dir = strings.TrimSpace(dir)
	switch {
	case dir == "":
		return "", errors.New("after_read.move_to must name the directory the file moves to")
	case slices.Contains(strings.Split(dir, "/"), ".."):
		return "", fmt.Errorf("after_read.move_to %q: '..' is not allowed", dir)
	}
	return strings.TrimRight(dir, "/") + "/", nil
}

// fileArchiveErrors is what is wrong with a source_file's after_read, for
// validation.
func fileArchiveErrors(n models.Node) []string {
	dir, err := archiveDir(n)
	if err != nil {
		return []string{err.Error()}
	}
	path := getStr(n.Config, "path")
	if dir == "" || path == "" || strings.Contains(dir+path, "${") {
		return nil
	}
	if err := checkArchiveDir(path, dir); err != nil {
		return []string{err.Error()}
	}
	return nil
}

func checkArchiveDir(path, dir string) error {
	if pathpkg.Clean(pathpkg.Dir(path)) == pathpkg.Clean(dir) {
		return fmt.Errorf("after_read.move_to %q is the directory the file is read from", dir)
	}
	return nil
}

// fileStore is what moving a file needs of the place it is in: this
// machine's data directories, or a connection's transport.
type fileStore interface {
	// version identifies the content at path now, or is "" when there is no
	// file.
	version(ctx context.Context, path string) (string, error)
	// move renames from to to, where there is no file, if from still has the
	// given version.
	move(ctx context.Context, from, to, version string) error
}

// localFiles is the server's data directories as a fileStore.
type localFiles struct{}

func (localFiles) version(_ context.Context, path string) (string, error) {
	info, err := common.StatInDataDir(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return fileInfoVersion(info), nil
}

func (localFiles) move(_ context.Context, from, to, _ string) error {
	if err := common.MkdirAllInDataDir(pathpkg.Dir(to), 0o755); err != nil {
		return err
	}
	return common.RenameInDataDir(from, to)
}

// fileInfoVersion tells two contents of a file apart where the system keeps
// no version of it: by size and time.
func fileInfoVersion(info fs.FileInfo) string {
	return strconv.FormatInt(info.Size(), 10) + "-" + strconv.FormatInt(info.ModTime().UnixNano(), 10)
}

// fileToArchive describes the file at path, before it is read, or returns
// nil when it stays where it is.
func (r *Runner) fileToArchive(ctx context.Context, node models.Node, path string, files fileStore) (*models.FileRead, error) {
	dir, err := archiveDir(node)
	if err != nil || dir == "" || r.dryRun {
		return nil, err
	}
	if err := checkArchiveDir(path, dir); err != nil {
		return nil, err
	}
	// Asked before the file is read: if it is replaced in between, the two
	// differ later and it stays, rather than move unread.
	version, err := files.version(ctx, path)
	if err != nil {
		return nil, fmt.Errorf("after_read: look at %s: %w", path, err)
	}
	return &models.FileRead{ConnID: fileConnID(node), Path: path, Version: version, MoveTo: dir + pathpkg.Base(path)}, nil
}

// recordFileRead keeps which file a node read for the end of the run, which
// may be another run that resumed this one.
func (r *Runner) recordFileRead(node models.Node, file *models.FileRead) {
	if file == nil {
		return
	}
	r.filesRead.Store(node.ID, file)
	r.appendEvent(models.RunEvent{
		RunID: r.run.ID, NodeID: node.ID,
		EventType: models.RunEventFileRead, Payload: models.RunEventPayload{File: file},
	})
}

// archiveFiles moves the files the run read, once every node has succeeded.
// The data is delivered by then, so a file that cannot move is a warning.
func (r *Runner) archiveFiles(ctx context.Context) {
	if !slices.ContainsFunc(r.pipe.Nodes, readsAndArchives) {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, defaultNodeTimeout)
	defer cancel()
	for nodeID, file := range r.filesOfRun() {
		if err := r.archiveFile(ctx, nodeID, file); err != nil {
			r.log(nodeID, models.LogLevelWarning, "Could not move %s to %s, so the next run may read it again: %v", file.Path, file.MoveTo, err)
		}
	}
}

// warnFilesNotMoved says that a run whose process died after its last node
// left its files where they were. Recovery does not move them: it runs before
// the server starts serving, which must not wait for somebody else's.
func (e *Engine) warnFilesNotMoved(run *models.Run, pipe *models.Pipeline) {
	for _, n := range pipe.Nodes {
		if !readsAndArchives(n) {
			continue
		}
		if err := e.store.AppendLog(&models.LogEntry{
			RunID: run.ID, NodeID: n.ID, Level: models.LogLevelWarning, Timestamp: time.Now().UTC(),
			Message: "The server stopped before it could confirm that the file was moved, so the next run may read it again",
		}); err != nil {
			common.SLog().Warn("recovery: could not log that a file was not moved", common.RunAttr(run.ID), "error", err)
		}
	}
}

func readsAndArchives(n models.Node) bool {
	return n.Type == models.NodeTypeSourceFile && n.Config["after_read"] != nil
}

// filesOfRun is the file each node read, by node ID. Nodes that a resumed run
// did not repeat read theirs in the runs before it.
func (r *Runner) filesOfRun() map[string]*models.FileRead {
	files := make(map[string]*models.FileRead)
	run := r.run
	for {
		events, err := r.store.ListEventsByRun(run.ID)
		if err != nil {
			// A remote worker can add to the log and not read it. What this
			// process read, it still knows.
			r.filesRead.Range(func(node, file any) bool {
				files[node.(string)] = file.(*models.FileRead)
				return true
			})
			if run.ResumedFromRunID != "" {
				r.log("", models.LogLevelWarning, "Files read by the run this one resumed stay where they are: its events could not be read here: %v", err)
			}
			return files
		}
		// The last is the attempt whose rows went on. One from an earlier run
		// counts only if no later run read the node's file again.
		here := make(map[string]*models.FileRead)
		for _, e := range events {
			if e.EventType == models.RunEventFileRead && e.Payload.File != nil {
				here[e.NodeID] = e.Payload.File
			}
		}
		for node, file := range here {
			files[node] = cmp.Or(files[node], file)
		}
		if run.ResumedFromRunID == "" {
			return files
		}
		before, err := r.store.GetRun(run.ResumedFromRunID)
		if err != nil {
			r.log("", models.LogLevelWarning, "Files read by run %s stay where they are: %v", run.ResumedFromRunID, err)
			return files
		}
		run = before
	}
}

func (r *Runner) archiveFile(ctx context.Context, nodeID string, file *models.FileRead) error {
	var files fileStore = localFiles{}
	if file.ConnID != "" {
		transport, err := r.openFileTransport(ctx, models.Node{ID: nodeID, Type: models.NodeTypeSourceFile, Config: map[string]interface{}{"conn_id": file.ConnID}})
		if err != nil {
			return err
		}
		defer transport.close() //nolint:errcheck
		files = transport
	}
	now, err := files.version(ctx, file.Path)
	switch {
	case err != nil:
		return err
	case now == "":
		r.log(nodeID, models.LogLevelInfo, "%s is no longer there, so it was not moved", file.Path)
		return nil
	case now != file.Version:
		return errors.New("it changed after this run read it")
	}
	to := file.MoveTo
	taken, err := files.version(ctx, to)
	if err != nil {
		return err
	}
	if taken != "" {
		// Never over a file that is there: name it after the run.
		ext := pathpkg.Ext(to)
		to = strings.TrimSuffix(to, ext) + "-" + r.run.ID + ext
	}
	if err := files.move(ctx, file.Path, to, file.Version); err != nil {
		return err
	}
	r.log(nodeID, models.LogLevelInfo, "Moved %s to %s", file.Path, to)
	return nil
}
