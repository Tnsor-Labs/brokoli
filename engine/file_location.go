package engine

import (
	"bufio"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/pkg/netguard"
	"github.com/Tnsor-Labs/brokoli/pkg/sftpclient"
)

// Where a file node's file lives (ADR-040).
//
// A source_file or sink_file without conn_id reads and writes this
// machine's filesystem, exactly as it always has. With conn_id naming an
// SFTP connection, path is a path on that server. Both sinks, batch and
// streamed, write through writeFileOutput, so there is no way for a node
// with conn_id to write to the local disk instead: a streamed run that
// "succeeded" by writing locally while the partner received nothing is
// the failure this layout exists to rule out.

// fileConnID is the connection a file node goes through, "" for a file on
// this machine.
func fileConnID(node models.Node) string {
	id, _ := node.Config["conn_id"].(string)
	return strings.TrimSpace(id)
}

// remoteFileAssetID is a remote file's identity in lineage and logs. The
// connection's id rather than its host, so drawing a graph never needs
// credentials, and distinct from a local file with the same path.
func remoteFileAssetURI(scheme, connID, path string) string {
	return scheme + "://" + connID + "/" + path
}

func remoteFileAssetID(connID, path string) string {
	return remoteFileAssetURI("sftp", connID, path)
}

// SFTPConfig builds a client configuration from a resolved sftp
// connection. The connection test uses it too, so for settings stored on
// the connection a green test means the ones a run will use work, not a
// similar set. (Credentials given as references are resolved only by
// runs; the test does not see them.)
//
// A private key lives in the connection's encrypted extra settings:
//
//	{"private_key": "-----BEGIN OPENSSH PRIVATE KEY-----...", "passphrase": "...",
//	 "max_download_bytes": 10737418240}
//
// host_key and insecure_skip_host_key_check were kept there too, before they
// were fields of the connection. They still count when neither field is set.
func SFTPConfig(conn *models.Connection) (sftpclient.Config, error) {
	cfg := sftpclient.Config{
		Host:     conn.Host,
		Port:     conn.Port,
		User:     conn.Login,
		Password: conn.Password,
		BaseDir:  strings.TrimSpace(conn.Schema),
		Dial:     netguard.Outbound().DialContext,

		HostKey:                  strings.TrimSpace(conn.HostKey),
		InsecureSkipHostKeyCheck: conn.SkipHostKeyCheck,
	}
	if strings.TrimSpace(conn.Extra) == "" {
		return cfg, nil
	}
	var extra map[string]any
	if err := json.Unmarshal([]byte(conn.Extra), &extra); err != nil {
		// The content is not quoted back: it holds the private key.
		return cfg, fmt.Errorf("the connection's extra settings are not a JSON object")
	}
	str := func(k string) string { s, _ := extra[k].(string); return s }
	cfg.PrivateKey = str("private_key")
	cfg.Passphrase = str("passphrase")
	switch v := extra["max_download_bytes"].(type) {
	case nil:
	case float64:
		if v < 1 || v != float64(int64(v)) {
			return cfg, fmt.Errorf("max_download_bytes must be a positive whole number of bytes")
		}
		cfg.MaxDownloadBytes = int64(v)
	case string:
		n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		if err != nil || n < 1 {
			return cfg, fmt.Errorf("max_download_bytes must be a positive whole number of bytes")
		}
		cfg.MaxDownloadBytes = n
	default:
		return cfg, fmt.Errorf("max_download_bytes must be a positive whole number of bytes")
	}
	if cfg.HostKey != "" || cfg.InsecureSkipHostKeyCheck {
		return cfg, nil
	}
	cfg.HostKey = str("host_key")
	switch v := extra["insecure_skip_host_key_check"].(type) {
	case bool:
		cfg.InsecureSkipHostKeyCheck = v
	case string:
		cfg.InsecureSkipHostKeyCheck = strings.EqualFold(strings.TrimSpace(v), "true")
	}
	return cfg, nil
}

// openFileConnection dials the SFTP connection a file node names. ctx is
// the node attempt's: its timeout, or the run being cancelled, closes the
// connection and ends a transfer in progress.
func (r *Runner) openFileConnection(ctx context.Context, node models.Node) (*sftpclient.Client, error) {
	connID := fileConnID(node)
	conn, err := r.resolveFileConnection(node)
	if err != nil {
		return nil, err
	}
	if conn.Type != models.ConnTypeSFTP {
		return nil, fmt.Errorf("conn_id %q is a %s connection; this path requires an sftp connection", connID, conn.Type)
	}
	cfg, err := SFTPConfig(conn)
	if err != nil {
		return nil, fmt.Errorf("conn_id %q: %w", connID, err)
	}
	cfg.Warn = func(msg string) { r.log(node.ID, models.LogLevelWarning, "%s", msg) }
	if ctx == nil {
		ctx = context.Background()
	}
	client, err := sftpclient.Dial(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("conn_id %q: %w", connID, err)
	}
	return client, nil
}

func (r *Runner) resolveFileConnection(node models.Node) (*models.Connection, error) {
	connID := fileConnID(node)
	if r.connResolver == nil {
		return nil, fmt.Errorf("conn_id %q is set, but this runner has no connection store to resolve it", connID)
	}
	conn, err := r.connResolver.ResolveConnectionScoped(connID, r.credScope(node.ID))
	if err != nil {
		return nil, fmt.Errorf("conn_id %q: %w", connID, err)
	}
	return conn, nil
}

// fileWrite says where a sink_file's output went.
type fileWrite struct {
	bytes int64
	// where is the local path, or the connection and the server's path.
	where  string
	remote bool
	// skipped is set when nothing was written: a dry run never delivers.
	skipped bool
}

// gzipped is write with its output compressed.
func gzipped(write func(io.Writer) error) func(io.Writer) error {
	return func(w io.Writer) error {
		zw := gzip.NewWriter(w)
		if err := write(zw); err != nil {
			return err // unclosed, so that what was written is not a whole file
		}
		return zw.Close()
	}
}

// writeFileOutput is the one place a sink_file's output goes, for the
// batch and the streamed path alike. write receives the destination; on a
// remote destination its bytes land under a temporary name and appear at
// path only once write has returned without error.
func (r *Runner) writeFileOutput(ctx context.Context, node models.Node, path string, write func(io.Writer) error) (fileWrite, error) {
	if sinkFileGzips(node) {
		write = gzipped(write)
	}
	if connID := fileConnID(node); connID != "" {
		return r.deliverRemote(ctx, node, connID, path, write)
	}

	if err := validateFilePath(path); err != nil {
		return fileWrite{}, fmt.Errorf("sink_file: %w", err)
	}
	// Both steps are confined to the data directory, so a symlink planted
	// in it cannot redirect the write.
	if dir := filepath.Dir(path); dir != "" {
		if err := common.MkdirAllInDataDir(dir, 0o755); err != nil {
			return fileWrite{}, fmt.Errorf("create output directory: %w", err)
		}
	}
	// 0644 is what the sink has always produced.
	f, err := common.OpenInDataDir(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return fileWrite{}, fmt.Errorf("write %s: %w", path, err)
	}
	defer f.Close() //nolint:errcheck // closed explicitly on success

	counted := &countingWriter{w: bufio.NewWriterSize(f, encodeBufferSize)}
	if err := write(counted); err != nil {
		return fileWrite{}, err
	}
	if flushable, ok := counted.w.(interface{ Flush() error }); ok {
		if err := flushable.Flush(); err != nil {
			return fileWrite{}, fmt.Errorf("write %s: %w", path, err)
		}
	}
	if err := f.Close(); err != nil {
		return fileWrite{}, fmt.Errorf("write %s: %w", path, err)
	}
	return fileWrite{bytes: counted.n, where: path}, nil
}

func (r *Runner) deliverRemote(ctx context.Context, node models.Node, connID, path string, write func(io.Writer) error) (fileWrite, error) {
	if r.dryRun {
		// A preview must never hand a partner a truncated file. The
		// destination is named with the connection's own scheme when it
		// resolves; a run reports a connection that does not.
		scheme := "sftp"
		if conn, err := r.resolveFileConnection(node); err == nil {
			scheme = fileTransportScheme(conn.Type)
		}
		asset := remoteFileAssetURI(scheme, connID, path)
		r.log(node.ID, models.LogLevelInfo, "Dry run: nothing delivered; a run would write %s", asset)
		return fileWrite{where: asset, remote: true, skipped: true}, nil
	}

	transport, err := r.openFileTransport(ctx, node)
	if err != nil {
		return fileWrite{}, fmt.Errorf("sink_file: %w", err)
	}
	defer transport.close() //nolint:errcheck

	// Unique per run and node, so two runs (or two nodes of one run)
	// delivering the same file never write into each other's temporary.
	tag := node.ID
	if r.run != nil && r.run.ID != "" {
		tag = r.run.ID + "-" + node.ID
	}
	delivered, err := transport.upload(ctx, path, tag, write)
	if err != nil {
		return fileWrite{}, fmt.Errorf("sink_file: deliver %s: %w", remoteFileAssetURI(transport.scheme(), connID, path), err)
	}
	if delivered.warning != "" {
		r.log(node.ID, models.LogLevelWarning, "%s", delivered.warning)
	}
	return fileWrite{bytes: delivered.bytes, where: connID + ":" + delivered.path, remote: true}, nil
}

// sourceFile is the file a source_file node reads, on this machine.
type sourceFile struct {
	// local is where to open it.
	local string
	// name is what to call it: its path here, or its URI at the connection.
	name string
	// remote is set when local is a copy fetched from a connection.
	remote bool
}

// loadError explains why the file could not be loaded.
func (f sourceFile) loadError(err error) error {
	err = fmt.Errorf("load %s: %w", f.name, err)
	if f.remote {
		return err
	}
	return describeMissingFile(f.name, err)
}

// openSourceFile finds the file a source_file node reads, and returns a
// cleanup to call when the node is done with it. A remote file is downloaded
// to a temporary file with the same extension, so the loader it chooses is
// the one a local file would get.
func (r *Runner) openSourceFile(ctx context.Context, node models.Node, path string) (sourceFile, func(), error) {
	connID := fileConnID(node)
	if connID == "" {
		path, err := r.pickSourceFile(node, path, listLocalFiles)
		if err == nil {
			err = validateFilePath(path)
		}
		if err != nil {
			return sourceFile{}, nil, fmt.Errorf("source_file: %w", err)
		}
		read, err := r.fileToArchive(ctx, node, path, localFiles{})
		if err != nil {
			return sourceFile{}, nil, fmt.Errorf("source_file: %w", err)
		}
		r.recordFileRead(node, read)
		return sourceFile{local: path, name: path}, func() {}, nil
	}

	transport, err := r.openFileTransport(ctx, node)
	if err != nil {
		return sourceFile{}, nil, fmt.Errorf("source_file: %w", err)
	}
	defer transport.close() //nolint:errcheck

	path, err = r.pickSourceFile(node, path, func(dir, prefix string) fileListing {
		return transport.list(ctx, dir, prefix)
	})
	if err != nil {
		return sourceFile{}, nil, fmt.Errorf("source_file: conn_id %q: %w", connID, err)
	}
	read, err := r.fileToArchive(ctx, node, path, transport)
	if err != nil {
		return sourceFile{}, nil, fmt.Errorf("source_file: conn_id %q: %w", connID, err)
	}
	dir, err := downloadScratchDir()
	if err != nil {
		return sourceFile{}, nil, fmt.Errorf("source_file: %w", err)
	}
	cleanup := func() { _ = os.RemoveAll(dir) }
	name := remoteFileAssetURI(transport.scheme(), connID, path)
	local, fetched, n, err := transport.download(ctx, path, dir)
	if err != nil {
		cleanup()
		return sourceFile{}, nil, fmt.Errorf("source_file: fetch %s: %w", name, err)
	}
	r.recordFileRead(node, read)
	r.log(node.ID, models.LogLevelInfo, "Fetched %s from %s (%s)", fetched, connID, humanBytes(n))
	return sourceFile{local: local, name: name, remote: true}, cleanup, nil
}

// downloadScratchDir makes a private directory for a downloaded file in
// the first data directory that accepts one. The loaders read only inside
// the data directories, so a copy kept anywhere else, the system temp
// directory included, could not be loaded by a deployment that narrowed
// them. It is also where an operator expects large files to go.
func downloadScratchDir() (string, error) {
	var tried []string
	for _, d := range common.DataDirs() {
		dir, err := os.MkdirTemp(d, ".brokoli-sftp-")
		if err == nil {
			return dir, nil
		}
		tried = append(tried, err.Error())
	}
	return "", fmt.Errorf("no data directory can hold a downloaded file: %s", strings.Join(tried, "; "))
}
