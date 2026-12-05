package cosi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"sync"
	"time"

	"github.com/ankraio/ankra-cloud-csi/internal/cloud"
)

// Keys to one bucket after their BucketAccess is gone.
//
// The provisioner sidecar (COSI v0.2.2, sidecar/pkg/bucketaccess) calls DriverGrantBucketAccess before it puts its
// finalizer on the BucketAccess, and records the account id the grant answered after that. A BucketAccess deleted
// while its grant runs, or between a grant that failed after the key was made and its retry, has no finalizer yet: it
// is gone at once, the sidecar's Delete handler does nothing, and DriverRevokeBucketAccess is never called for the key.
// One deleted after the finalizer but before the account id was recorded gets a revoke with an empty account id. Both
// leave a working key on the account, which also counts against its 500 keys in the zone.
//
// So a key is named after its BucketAccess's UID and this installation of the driver (keyName), and ReapBucketKeys
// revokes the keys whose BucketAccess is being deleted or gone.

const (
	accessLockPrefix = "access/"
	// accountNamePrefix starts the account name the sidecar passes to a grant: `ba-<BucketAccess UID>`.
	accountNamePrefix = "ba-"
	// installationTagLength is how many hex digits of a hash the installation tag keeps.
	installationTagLength = 12
	// orphanMinimumAge is how old a key must be before it is revoked because its BucketAccess is missing from the list.
	// The BucketAccesses are listed after the keys, so a missing one was deleted; the age only keeps the reaper clear of
	// anything still settling.
	orphanMinimumAge = 10 * time.Minute
	// revokedKeyMemory is how long a revoked key is refused to a grant that arrives after the revoke.
	revokedKeyMemory = time.Hour
	// DefaultReapInterval is how often RunReaper looks for keys no BucketAccess needs.
	DefaultReapInterval = 10 * time.Minute
)

var (
	installationTagPattern = regexp.MustCompile(`^[0-9a-f]{12}$`)
	accountNamePattern     = regexp.MustCompile(`^ba-[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	keyNamePattern         = regexp.MustCompile(`^ba-([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})(?:-([0-9a-f]{12}))?$`)

	// errKeyBusy says a grant or revoke of the same key is in progress in this driver.
	errKeyBusy = errors.New("a grant or revoke of the key is in progress")
)

// InstallationTag derives the tag a driver installation puts in its key names from a UID that identifies it, the UID of
// the service account it runs as: 12 hex digits of its SHA-256.
func InstallationTag(uid string) string {
	digest := sha256.Sum256([]byte(uid))
	return hex.EncodeToString(digest[:])[:installationTagLength]
}

// keyName is the name of the key a grant makes: the sidecar's account name `ba-<BucketAccess UID>`, then the
// installation tag. An account name of another shape, or a driver without a tag, names the key after the account
// alone.
func (driver *Driver) keyName(accountName string) string {
	if driver.options.InstallationTag == "" || !accountNamePattern.MatchString(accountName) {
		return accountName
	}
	return accountName + "-" + driver.options.InstallationTag
}

// parseKeyName answers the BucketAccess UID a key name holds and its installation tag, which is empty for a key named
// after its BucketAccess alone. isAccessKey is false for a name the driver did not derive from a BucketAccess.
func parseKeyName(name string) (uid string, tag string, isAccessKey bool) {
	match := keyNamePattern.FindStringSubmatch(name)
	if match == nil {
		return "", "", false
	}
	return match[1], match[2], true
}

// revokedKeys remembers the keys this driver revoked, by `<zone>/<name>`, so a grant that arrives after the revoke does
// not make the key again. Names hold a BucketAccess UID, which is never reused, and a BucketAccess is only revoked once
// it is being deleted, so no grant may follow a revoke.
type revokedKeys struct {
	mutex     sync.Mutex
	revokedAt map[string]time.Time
}

func (keys *revokedKeys) remember(name string, now time.Time) {
	keys.mutex.Lock()
	defer keys.mutex.Unlock()
	for known, revokedAt := range keys.revokedAt {
		if now.Sub(revokedAt) >= revokedKeyMemory {
			delete(keys.revokedAt, known)
		}
	}
	keys.revokedAt[name] = now
}

func (keys *revokedKeys) wasRevoked(name string, now time.Time) bool {
	keys.mutex.Lock()
	defer keys.mutex.Unlock()
	revokedAt, isKnown := keys.revokedAt[name]
	return isKnown && now.Sub(revokedAt) < revokedKeyMemory
}

// revokeKey makes a bucket key stop working; a key that is gone is success. It answers errKeyBusy while a grant or
// revoke of the same key runs. API errors are returned as they are.
func (driver *Driver) revokeKey(ctx context.Context, zone string, name string) error {
	release, isLocked := driver.lock(accessLockPrefix + zone + "/" + name)
	if !isLocked {
		return errKeyBusy
	}
	defer release()
	revokeError := driver.options.API.RevokeObjectStorageBucketKey(ctx, zone, name)
	if revokeError != nil && !cloud.IsNotFound(revokeError) {
		return revokeError
	}
	driver.revoked.remember(zone+"/"+name, driver.options.Now())
	return nil
}

// ReapBucketKeys revokes, in every zone where the account has replicated object storage, the keys no BucketAccess
// needs (see reap), and answers how many it revoked. A zone whose keys cannot be listed is skipped and reported in the
// error; when the BucketAccesses cannot be listed, nothing is revoked. Without a BucketAccessLister it does nothing.
func (driver *Driver) ReapBucketKeys(ctx context.Context) (int, error) {
	if driver.options.BucketAccesses == nil {
		return 0, nil
	}
	storages, listError := driver.options.API.ListObjectStorage(ctx)
	if listError != nil {
		return 0, fmt.Errorf("list the zones with object storage: %w", listError)
	}
	var keys []cloud.ObjectStorageBucketKey
	var failures []error
	for _, storage := range storages {
		if storage.Backend == cloud.ObjectStorageBackendSingleNode {
			continue
		}
		zoneKeys, keysError := driver.options.API.ListObjectStorageBucketKeys(ctx, storage.Zone)
		if keysError != nil {
			failures = append(failures, fmt.Errorf("list the bucket keys of zone %s: %w", storage.Zone, keysError))
			continue
		}
		keys = append(keys, zoneKeys...)
	}
	revoked, _, reapError := driver.reap(ctx, keys)
	return revoked, errors.Join(append(failures, reapError)...)
}

// reap revokes the keys among keys that no BucketAccess needs:
//
//   - a key whose BucketAccess is being deleted, whatever installation made it: the UID in its name is of a
//     BucketAccess of this cluster, and the sidecar revokes a BucketAccess's key first thing when it is deleted;
//   - a key this installation made (its tag is the driver's) whose BucketAccess is not in the cluster any more, once it
//     is orphanMinimumAge old.
//
// A key of another installation, or one without a tag, whose BucketAccess is not in this cluster is left alone: it may
// be another cluster's on the same account. The BucketAccesses are listed after the keys were: a listed key was made
// for a BucketAccess that existed before the key did, so one missing from the later list was deleted.
//
// It answers how many keys it revoked and whether it left one alone because a grant or revoke of it was running.
func (driver *Driver) reap(ctx context.Context, keys []cloud.ObjectStorageBucketKey) (int, bool, error) {
	if len(keys) == 0 {
		return 0, false, nil
	}
	accesses, accessError := driver.options.BucketAccesses.ListBucketAccesses(ctx)
	if accessError != nil {
		return 0, false, fmt.Errorf("list the BucketAccesses: %w", accessError)
	}
	isDeleting := make(map[string]bool, len(accesses))
	for _, access := range accesses {
		isDeleting[access.UID] = access.IsDeleting
	}
	now := driver.options.Now()
	revoked := 0
	isBusy := false
	var failures []error
	for _, key := range keys {
		reason, isOrphan := driver.orphanReason(key, isDeleting, now)
		if !isOrphan {
			continue
		}
		revokeError := driver.revokeKey(ctx, key.Zone, key.Name)
		switch {
		case errors.Is(revokeError, errKeyBusy):
			isBusy = true
		case revokeError != nil:
			failures = append(failures, fmt.Errorf("revoke the key %s to bucket %s in zone %s: %w", key.Name, key.Bucket, key.Zone, revokeError))
		default:
			driver.logger.Info("bucket key revoked", "key", key.Name, "bucket", key.Bucket, "zone", key.Zone, "reason", reason)
			revoked++
		}
	}
	return revoked, isBusy, errors.Join(failures...)
}

// orphanReason says why no BucketAccess needs a key, if none does. isDeleting holds the cluster's BucketAccesses by UID.
func (driver *Driver) orphanReason(key cloud.ObjectStorageBucketKey, isDeleting map[string]bool, now time.Time) (string, bool) {
	uid, tag, isAccessKey := parseKeyName(key.Name)
	if !isAccessKey {
		return "", false
	}
	deleting, exists := isDeleting[uid]
	switch {
	case exists && deleting:
		return "its BucketAccess is being deleted", true
	case exists:
		return "", false
	case tag == "" || tag != driver.options.InstallationTag:
		return "", false
	case now.Sub(key.CreatedAt) < orphanMinimumAge:
		return "", false
	}
	return "its BucketAccess is gone", true
}

// RunReaper calls ReapBucketKeys now and then every interval until ctx ends, and logs what it did. Without a
// BucketAccessLister, or with an interval of zero, it returns at once.
func (driver *Driver) RunReaper(ctx context.Context, interval time.Duration) {
	if driver.options.BucketAccesses == nil || interval <= 0 {
		return
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		revoked, reapError := driver.ReapBucketKeys(ctx)
		switch {
		case reapError != nil && ctx.Err() == nil:
			driver.logger.Warn("revoking the bucket keys no BucketAccess needs", "revoked", revoked, "error", reapError)
		case revoked > 0:
			driver.logger.Info("revoked the bucket keys no BucketAccess needs", "revoked", revoked)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
