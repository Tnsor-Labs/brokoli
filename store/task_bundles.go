package store

import (
	"bytes"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/taskbundle"
	"github.com/Tnsor-Labs/brokoli/pkg/taskbundlev2"
)

// taskBundles is what differs between the two formats of a task bundle
// (ADR-031 and ADR-033). Each has its own table.
type taskBundles struct {
	table               string
	maxBytes            int
	digestOf            func([]byte) string
	verify              func([]byte) error
	notFound, collision error
}

var (
	taskBundlesV1 = taskBundles{"task_bundles", taskbundle.MaxArchiveBytes, taskbundle.DigestOf, verifyV1,
		ErrTaskBundleNotFound, ErrTaskBundleCollision}
	taskBundlesV2 = taskBundles{"task_bundles_v2", taskbundlev2.MaxArchiveBytes, taskbundlev2.DigestOf, taskbundlev2.Verify,
		ErrTaskBundleV2NotFound, ErrTaskBundleV2Collision}
)

func bundlesOf(ref models.TaskBundleRef) (taskBundles, bool) {
	switch ref.Format {
	case taskbundle.Format:
		return taskBundlesV1, true
	case taskbundlev2.Format:
		return taskBundlesV2, true
	}
	return taskBundles{}, false
}

func verifyV1(archive []byte) error {
	_, err := taskbundle.ParseArchive(archive)
	return err
}

func (b taskBundles) check(digest string, archive []byte) error {
	if len(archive) > b.maxBytes {
		return fmt.Errorf("%w: %d bytes, and the limit is %d", ErrTaskBundleInvalid, len(archive), b.maxBytes)
	}
	if actual := b.digestOf(archive); actual != digest {
		return fmt.Errorf("%w: its digest is %s and not %s", ErrTaskBundleInvalid, actual, digest)
	}
	if err := b.verify(archive); err != nil {
		return fmt.Errorf("%w: %w", ErrTaskBundleInvalid, err)
	}
	return nil
}

// CheckBundle makes the checks of PutBundle and stores nothing.
func CheckBundle(ref models.TaskBundleRef, archive []byte) error {
	b, ok := bundlesOf(ref)
	if !ok {
		return fmt.Errorf("%w: format %q is not known", ErrTaskBundleInvalid, ref.Format)
	}
	return b.check(ref.Digest, archive)
}

// putBundle stores an archive under the digest of its content, and reports
// whether it was new. An archive never changes: the insert leaves one that
// is there, which is then compared, so two uploads at once are safe too.
//
// The archive comes from whoever may write a pipeline. It is checked here, so
// that each way in has the same checks.
func (s sqlStore) putBundle(b taskBundles, orgID, digest string, archive []byte) (bool, error) {
	if err := b.check(digest, archive); err != nil {
		return false, err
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

func (s sqlStore) PutBundle(orgID string, ref models.TaskBundleRef, archive []byte) (bool, error) {
	b, ok := bundlesOf(ref)
	if !ok {
		return false, CheckBundle(ref, archive)
	}
	return s.putBundle(b, orgID, ref.Digest, archive)
}

func (s sqlStore) MissingBundles(orgID string, refs []models.TaskBundleRef) ([]models.TaskBundleRef, error) {
	var missing []models.TaskBundleRef
	for _, ref := range refs {
		var stored bool
		if b, ok := bundlesOf(ref); ok {
			err := s.queryRow(`SELECT EXISTS (SELECT 1 FROM `+b.table+` WHERE org_id = ? AND digest = ?)`, orgID, ref.Digest).Scan(&stored)
			if err != nil {
				return nil, wrapStoreErr("look for "+b.table, ref.Digest, err)
			}
		}
		if !stored {
			missing = append(missing, ref)
		}
	}
	return missing, nil
}
