package store

import (
	"bytes"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/Tnsor-Labs/brokoli/pkg/taskbundle"
	"github.com/Tnsor-Labs/brokoli/pkg/taskbundlev2"
)

// taskBundles is what differs between the two formats of a task bundle
// (ADR-031 and ADR-033). Each has its own table.
type taskBundles struct {
	table               string
	maxBytes            int
	digestOf            func([]byte) string
	notFound, collision error
}

var (
	taskBundlesV1 = taskBundles{"task_bundles", taskbundle.MaxArchiveBytes, taskbundle.DigestOf,
		ErrTaskBundleNotFound, ErrTaskBundleCollision}
	taskBundlesV2 = taskBundles{"task_bundles_v2", taskbundlev2.MaxArchiveBytes, taskbundlev2.DigestOf,
		ErrTaskBundleV2NotFound, ErrTaskBundleV2Collision}
)

// putBundle stores an archive under the digest of its content, and reports
// whether it was new. An archive never changes: the insert leaves one that
// is there, which is then compared, so two uploads at once are safe too.
func (s sqlStore) putBundle(b taskBundles, orgID, digest string, archive []byte) (bool, error) {
	if len(archive) > b.maxBytes {
		return false, fmt.Errorf("task bundle archive %d bytes exceeds the %d-byte cap", len(archive), b.maxBytes)
	}
	if actual := b.digestOf(archive); actual != digest {
		return false, fmt.Errorf("task bundle digest %q does not match the archive's actual digest %q", digest, actual)
	}
	result, err := s.exec(`INSERT INTO `+b.table+` (org_id, digest, size_bytes, archive, created_at) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (org_id, digest) DO NOTHING`, orgID, digest, len(archive), archive, s.at(time.Now()))
	if err != nil {
		return false, wrapStoreErr("put "+b.table, digest, err)
	}
	if n, err := result.RowsAffected(); err == nil && n > 0 {
		return true, nil
	}
	existing, err := s.getBundle(b, orgID, digest)
	if err != nil {
		return false, err
	}
	if !bytes.Equal(existing, archive) {
		return false, b.collision
	}
	return false, nil
}

func (s sqlStore) getBundle(b taskBundles, orgID, digest string) ([]byte, error) {
	var archive []byte
	err := s.queryRow(`SELECT archive FROM `+b.table+` WHERE org_id = ? AND digest = ?`, orgID, digest).Scan(&archive)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, b.notFound
	}
	return archive, wrapStoreErr("get "+b.table, digest, err)
}

func (s sqlStore) PutTaskBundle(orgID, digest string, archive []byte) (bool, error) {
	return s.putBundle(taskBundlesV1, orgID, digest, archive)
}

func (s sqlStore) GetTaskBundle(orgID, digest string) ([]byte, error) {
	return s.getBundle(taskBundlesV1, orgID, digest)
}

func (s sqlStore) PutTaskBundleV2(orgID, digest string, archive []byte) (bool, error) {
	return s.putBundle(taskBundlesV2, orgID, digest, archive)
}

func (s sqlStore) GetTaskBundleV2(orgID, digest string) ([]byte, error) {
	return s.getBundle(taskBundlesV2, orgID, digest)
}
