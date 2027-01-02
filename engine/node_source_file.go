package engine

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/pkg/loaders"
)

// validateFilePath ensures the path is within the configured data
// directories and has no traversal. Delegates to common.PathAllowed so
// the engine and the loaders cannot disagree about which directories are
// usable — they used to, and /data was reachable according to one and
// refused by the other.
func validateFilePath(path string) error {
	return common.PathAllowed(path)
}

func (r *Runner) runSourceFile(ctx context.Context, node models.Node) (*common.DataSet, error) {
	path, _ := node.Config["path"].(string)
	if path == "" {
		return nil, fmt.Errorf("source_file node requires 'path' config")
	}

	file, cleanup, err := r.openSourceFile(ctx, node, path)
	if err != nil {
		return nil, err
	}
	defer cleanup()

	loader, err := loaders.GetLoader(file.local)
	if err != nil {
		return nil, fmt.Errorf("get loader: %w", err)
	}

	ds, err := loader.Load(file.local)
	if err != nil {
		return nil, file.loadError(err)
	}

	// Detailed source logging
	fi, _ := os.Stat(file.local)
	var sizeStr string
	if fi != nil {
		mb := float64(fi.Size()) / 1024 / 1024
		if mb >= 1 {
			sizeStr = fmt.Sprintf("%.1f MB", mb)
		} else {
			sizeStr = fmt.Sprintf("%.0f KB", float64(fi.Size())/1024)
		}
	}
	ext := filepath.Ext(file.name)
	r.log(node.ID, models.LogLevelInfo, "Loaded %d rows, %d columns from %s (%s, %s)", len(ds.Rows), len(ds.Columns), filepath.Base(file.name), ext, sizeStr)
	if unsharedFileStorage() && !file.remote {
		// Which pod, and how old — the two facts an operator needs to tell
		// a correct read from a stale one, recorded while the run is
		// happening rather than reconstructed afterwards.
		host, _ := os.Hostname()
		age := "unknown age"
		if fi != nil {
			age = fmt.Sprintf("last written %s", fi.ModTime().UTC().Format(time.RFC3339))
		}
		r.log(node.ID, models.LogLevelWarning,
			"Read from this worker's own filesystem (%s, %s); another worker may hold a different copy of %s. Set BROKOLI_DATA_DIRS_SHARED=1 once the data directories are on shared storage",
			host, age, file.name)
	}
	r.log(node.ID, models.LogLevelInfo, "Columns: %s", strings.Join(ds.Columns, ", "))
	if len(ds.Rows) > 0 {
		// Log first row as sample
		sample := make([]string, 0, len(ds.Columns))
		for _, col := range ds.Columns {
			v := fmt.Sprintf("%v", ds.Rows[0][col])
			if len(v) > 30 {
				v = v[:27] + "..."
			}
			sample = append(sample, col+"="+v)
		}
		r.log(node.ID, models.LogLevelInfo, "Sample row: %s", strings.Join(sample, " | "))
	}
	throughput := float64(len(ds.Rows))
	if fi != nil {
		mbps := float64(fi.Size()) / 1024 / 1024
		r.log(node.ID, models.LogLevelInfo, "Throughput: %.0f rows loaded, %.1f MB read", throughput, mbps)
	}
	return ds, nil
}
