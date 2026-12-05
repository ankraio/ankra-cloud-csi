package cosi

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ankraio/ankra-cloud-csi/internal/cloud"
)

const (
	testZone            = "fsn1"
	testEndpoint        = "https://s3.fsn1.example.test"
	testAccessKeyID     = "AKIDEXAMPLE"
	testSecretAccessKey = "secret-example"
)

// fakeAPI is an in-memory ObjectStorageAPI: object storage is enabled per zone by EnableObjectStorage, and every call
// can be made to fail with an API status.
type fakeAPI struct {
	mutex sync.Mutex
	// bucketPrefixes is the account bucket prefix a zone gets once enabled (single-node zones).
	bucketPrefixes map[string]string
	enabled        map[string]cloud.ObjectStorage
	// bucketKeys are the bucket keys by `<zone>/<name>`, each with the bucket it opens.
	bucketKeys map[string]string
	// bucketKeysCreatedAt is when each bucket key was made, by `<zone>/<name>`, on clock.
	bucketKeysCreatedAt map[string]time.Time
	// noBucket makes CreateObjectStorageBucketKey answer 404 for these buckets.
	noBucket map[string]bool
	// failAfterCreate makes the next CreateObjectStorageBucketKey make the key and then answer this error, as a call
	// whose answer never arrived does.
	failAfterCreate error
	// createGate, when set, holds every CreateObjectStorageBucketKey after it is sent until the test lets it go on.
	createGate *callGate
	clock      *testClock
	failures   map[string]int
	calls      map[string]int
}

func newFakeAPI() *fakeAPI {
	return &fakeAPI{bucketPrefixes: map[string]string{}, enabled: map[string]cloud.ObjectStorage{},
		bucketKeys: map[string]string{}, bucketKeysCreatedAt: map[string]time.Time{}, noBucket: map[string]bool{},
		clock: newTestClock(), failures: map[string]int{}, calls: map[string]int{}}
}

// testClock is a clock the test moves.
type testClock struct {
	mutex sync.Mutex
	now   time.Time
}

func newTestClock() *testClock {
	return &testClock{now: time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)}
}

func (clock *testClock) Now() time.Time {
	clock.mutex.Lock()
	defer clock.mutex.Unlock()
	return clock.now
}

func (clock *testClock) advance(duration time.Duration) {
	clock.mutex.Lock()
	defer clock.mutex.Unlock()
	clock.now = clock.now.Add(duration)
}

// callGate holds a call: started receives once the call is under way, and the call goes on when release is closed.
type callGate struct {
	started chan struct{}
	release chan struct{}
}

func newCallGate() *callGate {
	return &callGate{started: make(chan struct{}, 1), release: make(chan struct{})}
}

func (api *fakeAPI) record(method string) error {
	api.calls[method]++
	if statusCode, isFailing := api.failures[method]; isFailing {
		return cloud.NewError(statusCode, "injected failure")
	}
	return nil
}

func (api *fakeAPI) key() cloud.ObjectStorageKey {
	return cloud.ObjectStorageKey{AccessKeyID: testAccessKeyID, SecretAccessKey: testSecretAccessKey}
}

func (api *fakeAPI) EnableObjectStorage(_ context.Context, zone string) (cloud.ObjectStorage, cloud.ObjectStorageKey, error) {
	api.mutex.Lock()
	defer api.mutex.Unlock()
	if failure := api.record("EnableObjectStorage"); failure != nil {
		return cloud.ObjectStorage{}, cloud.ObjectStorageKey{}, failure
	}
	storage, isEnabled := api.enabled[zone]
	if !isEnabled {
		storage = cloud.ObjectStorage{Zone: zone, Endpoint: testEndpoint, Backend: cloud.ObjectStorageBackendReplicated,
			Durability: "replicated", QuotaBytes: 1 << 40}
		if prefix, isSingleNode := api.bucketPrefixes[zone]; isSingleNode {
			storage.Backend = cloud.ObjectStorageBackendSingleNode
			storage.BucketPrefix = prefix
		}
		api.enabled[zone] = storage
	}
	return storage, api.key(), nil
}

func (api *fakeAPI) GetObjectStorage(_ context.Context, zone string) (cloud.ObjectStorage, error) {
	api.mutex.Lock()
	defer api.mutex.Unlock()
	if failure := api.record("GetObjectStorage"); failure != nil {
		return cloud.ObjectStorage{}, failure
	}
	storage, isEnabled := api.enabled[zone]
	if !isEnabled {
		return cloud.ObjectStorage{}, cloud.NewError(http.StatusNotFound, fmt.Sprintf("object storage is not enabled in zone %s", zone))
	}
	return storage, nil
}

func (api *fakeAPI) GetObjectStorageKey(_ context.Context, zone string) (cloud.ObjectStorageKey, error) {
	api.mutex.Lock()
	defer api.mutex.Unlock()
	if failure := api.record("GetObjectStorageKey"); failure != nil {
		return cloud.ObjectStorageKey{}, failure
	}
	if _, isEnabled := api.enabled[zone]; !isEnabled {
		return cloud.ObjectStorageKey{}, cloud.NewError(http.StatusNotFound, "object storage is not enabled")
	}
	return api.key(), nil
}

// bucketKey is the key the fake answers for a bucket key: never the account's.
func bucketKey(name string) cloud.ObjectStorageKey {
	return cloud.ObjectStorageKey{AccessKeyID: "BUCKETKEY-" + name, SecretAccessKey: "bucket-secret-" + name}
}

func (api *fakeAPI) ListObjectStorage(_ context.Context) ([]cloud.ObjectStorage, error) {
	api.mutex.Lock()
	defer api.mutex.Unlock()
	if failure := api.record("ListObjectStorage"); failure != nil {
		return nil, failure
	}
	storages := make([]cloud.ObjectStorage, 0, len(api.enabled))
	for _, storage := range api.enabled {
		storages = append(storages, storage)
	}
	sort.Slice(storages, func(first, second int) bool { return storages[first].Zone < storages[second].Zone })
	return storages, nil
}

func (api *fakeAPI) ListObjectStorageBucketKeys(_ context.Context, zone string) ([]cloud.ObjectStorageBucketKey, error) {
	api.mutex.Lock()
	defer api.mutex.Unlock()
	if failure := api.record("ListObjectStorageBucketKeys"); failure != nil {
		return nil, failure
	}
	if _, isEnabled := api.enabled[zone]; !isEnabled {
		return nil, cloud.NewError(http.StatusNotFound, "object storage is not enabled")
	}
	var keys []cloud.ObjectStorageBucketKey
	for zoneAndName, bucket := range api.bucketKeys {
		keyZone, name, _ := strings.Cut(zoneAndName, "/")
		if keyZone == zone {
			keys = append(keys, cloud.ObjectStorageBucketKey{Zone: zone, Bucket: bucket, Name: name,
				CreatedAt: api.bucketKeysCreatedAt[zoneAndName]})
		}
	}
	sort.Slice(keys, func(first, second int) bool { return keys[first].Name < keys[second].Name })
	return keys, nil
}

// addBucketKey puts a bucket key on the account as if a grant had made it now.
func (api *fakeAPI) addBucketKey(zone string, bucket string, name string) {
	api.mutex.Lock()
	defer api.mutex.Unlock()
	api.bucketKeys[zone+"/"+name] = bucket
	api.bucketKeysCreatedAt[zone+"/"+name] = api.clock.Now()
}

func (api *fakeAPI) bucketKeyNames() []string {
	api.mutex.Lock()
	defer api.mutex.Unlock()
	names := make([]string, 0, len(api.bucketKeys))
	for zoneAndName := range api.bucketKeys {
		names = append(names, zoneAndName)
	}
	sort.Strings(names)
	return names
}

func (api *fakeAPI) CreateObjectStorageBucketKey(_ context.Context, zone string, bucket string, name string) (cloud.ObjectStorageKey, error) {
	api.mutex.Lock()
	gate := api.createGate
	api.mutex.Unlock()
	if gate != nil {
		gate.started <- struct{}{}
		<-gate.release
	}
	api.mutex.Lock()
	defer api.mutex.Unlock()
	if failure := api.record("CreateObjectStorageBucketKey"); failure != nil {
		return cloud.ObjectStorageKey{}, failure
	}
	storage, isEnabled := api.enabled[zone]
	if !isEnabled || api.noBucket[bucket] {
		return cloud.ObjectStorageKey{}, cloud.NewError(http.StatusNotFound, "the account has no such bucket in this zone")
	}
	if storage.Backend == cloud.ObjectStorageBackendSingleNode {
		return cloud.ObjectStorageKey{}, cloud.NewError(http.StatusConflict, "the zone has no keys to one bucket")
	}
	if opened, exists := api.bucketKeys[zone+"/"+name]; exists && opened != bucket {
		return cloud.ObjectStorageKey{}, cloud.NewError(http.StatusConflict, "the name is a key to another bucket")
	}
	if _, exists := api.bucketKeys[zone+"/"+name]; !exists {
		api.bucketKeys[zone+"/"+name] = bucket
		api.bucketKeysCreatedAt[zone+"/"+name] = api.clock.Now()
	}
	if failure := api.failAfterCreate; failure != nil {
		api.failAfterCreate = nil
		return cloud.ObjectStorageKey{}, failure
	}
	return bucketKey(name), nil
}

func (api *fakeAPI) RevokeObjectStorageBucketKey(_ context.Context, zone string, name string) error {
	api.mutex.Lock()
	defer api.mutex.Unlock()
	if failure := api.record("RevokeObjectStorageBucketKey"); failure != nil {
		return failure
	}
	if _, exists := api.bucketKeys[zone+"/"+name]; !exists {
		return cloud.NewError(http.StatusNotFound, "the account has no such bucket key in this zone")
	}
	delete(api.bucketKeys, zone+"/"+name)
	delete(api.bucketKeysCreatedAt, zone+"/"+name)
	return nil
}

// fakeAccesses is the cluster's BucketAccesses.
type fakeAccesses struct {
	mutex   sync.Mutex
	states  map[string]BucketAccessState
	failure error
	calls   int
}

func newFakeAccesses() *fakeAccesses {
	return &fakeAccesses{states: map[string]BucketAccessState{}}
}

func (accesses *fakeAccesses) ListBucketAccesses(_ context.Context) ([]BucketAccessState, error) {
	accesses.mutex.Lock()
	defer accesses.mutex.Unlock()
	accesses.calls++
	if accesses.failure != nil {
		return nil, accesses.failure
	}
	states := make([]BucketAccessState, 0, len(accesses.states))
	for _, state := range accesses.states {
		states = append(states, state)
	}
	return states, nil
}

func (accesses *fakeAccesses) set(uid string, isDeleting bool) {
	accesses.mutex.Lock()
	defer accesses.mutex.Unlock()
	accesses.states[uid] = BucketAccessState{UID: uid, IsDeleting: isDeleting}
}

func (accesses *fakeAccesses) remove(uid string) {
	accesses.mutex.Lock()
	defer accesses.mutex.Unlock()
	delete(accesses.states, uid)
}

// fakeBuckets is an in-memory S3 server shared by every zone: buckets with their object counts, and bucket names
// other accounts hold.
type fakeBuckets struct {
	mutex   sync.Mutex
	objects map[string]int
	// foreign are bucket names another account owns.
	foreign map[string]bool
	// answerExistsToOwner makes CreateBucket answer BucketAlreadyExists, not BucketAlreadyOwnedByYou, for an own bucket.
	answerExistsToOwner bool
	connections         []cloud.ObjectStorage
	created             []string
	deleted             []string
}

func newFakeBuckets() *fakeBuckets {
	return &fakeBuckets{objects: map[string]int{}, foreign: map[string]bool{}}
}

func (buckets *fakeBuckets) factory(storage cloud.ObjectStorage, key cloud.ObjectStorageKey) (Buckets, error) {
	buckets.mutex.Lock()
	defer buckets.mutex.Unlock()
	if key.AccessKeyID != testAccessKeyID || key.SecretAccessKey != testSecretAccessKey {
		return nil, fmt.Errorf("unexpected key %+v", key)
	}
	buckets.connections = append(buckets.connections, storage)
	return buckets, nil
}

func (buckets *fakeBuckets) CreateBucket(_ context.Context, name string) error {
	buckets.mutex.Lock()
	defer buckets.mutex.Unlock()
	if buckets.foreign[name] {
		return fmt.Errorf("%w: BucketAlreadyExists", ErrBucketAlreadyExists)
	}
	if _, exists := buckets.objects[name]; exists {
		if buckets.answerExistsToOwner {
			return fmt.Errorf("%w: BucketAlreadyExists", ErrBucketAlreadyExists)
		}
		return fmt.Errorf("%w: BucketAlreadyOwnedByYou", ErrBucketAlreadyOwned)
	}
	buckets.objects[name] = 0
	buckets.created = append(buckets.created, name)
	return nil
}

func (buckets *fakeBuckets) DeleteBucket(_ context.Context, name string) error {
	buckets.mutex.Lock()
	defer buckets.mutex.Unlock()
	count, exists := buckets.objects[name]
	if !exists {
		return fmt.Errorf("%w: NoSuchBucket", ErrBucketNotFound)
	}
	if count > 0 {
		return fmt.Errorf("%w: BucketNotEmpty", ErrBucketNotEmpty)
	}
	delete(buckets.objects, name)
	buckets.deleted = append(buckets.deleted, name)
	return nil
}

func (buckets *fakeBuckets) HeadBucket(_ context.Context, name string) error {
	buckets.mutex.Lock()
	defer buckets.mutex.Unlock()
	if buckets.foreign[name] {
		return fmt.Errorf("%w: Forbidden", ErrAccessDenied)
	}
	if _, exists := buckets.objects[name]; !exists {
		return fmt.Errorf("%w: NotFound", ErrBucketNotFound)
	}
	return nil
}

// testInstallationTag is the installation tag of a driver that reaps keys in a test.
const testInstallationTag = "0123456789ab"

// newReapingDriver is a driver that tags its keys and reads the cluster's BucketAccesses, on the fake API's clock.
func newReapingDriver(t *testing.T, api *fakeAPI, accesses *fakeAccesses) *Driver {
	t.Helper()
	cosiDriver, driverError := New(Options{API: api, Buckets: newFakeBuckets().factory, InstallationTag: testInstallationTag,
		BucketAccesses: accesses, Now: api.clock.Now, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if driverError != nil {
		t.Fatalf("New: %v", driverError)
	}
	return cosiDriver
}

func newTestDriver(t *testing.T, api *fakeAPI, buckets *fakeBuckets) *Driver {
	t.Helper()
	cosiDriver, driverError := New(Options{API: api, Buckets: buckets.factory, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if driverError != nil {
		t.Fatalf("New: %v", driverError)
	}
	return cosiDriver
}
