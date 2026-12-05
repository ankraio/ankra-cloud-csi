package cosi

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"reflect"
	"sort"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	cosiapi "sigs.k8s.io/container-object-storage-interface/proto"
)

const (
	accessUID  = "6a1f0e2c-3b4d-4e5f-8a9b-0c1d2e3f4a5b"
	otherUID   = "7b2e1f3d-4c5e-4f60-9bac-1d2e3f4a5b6c"
	thirdUID   = "8c3f2a4e-5d6f-4a71-8cbd-2e3f4a5b6c7d"
	fourthUID  = "9d4a3b5f-6e7a-4b82-9dce-3f4a5b6c7d8e"
	fifthUID   = "ae5b4c6a-7f8b-4c93-8edf-4a5b6c7d8e9f"
	foreignTag = "ffffffffffff"
)

// taggedKey is the name a reaping test driver gives the key of a BucketAccess.
func taggedKey(uid string) string {
	return "ba-" + uid + "-" + testInstallationTag
}

func grantFor(uid string, bucket string) *cosiapi.DriverGrantBucketAccessRequest {
	return &cosiapi.DriverGrantBucketAccessRequest{BucketId: testZone + "/" + bucket, Name: "ba-" + uid,
		AuthenticationType: cosiapi.AuthenticationType_Key}
}

func revokeOf(bucket string, accountID string) *cosiapi.DriverRevokeBucketAccessRequest {
	return &cosiapi.DriverRevokeBucketAccessRequest{BucketId: testZone + "/" + bucket, AccountId: accountID}
}

func enableZone(t *testing.T, api *fakeAPI, zone string) {
	t.Helper()
	if _, _, enableError := api.EnableObjectStorage(context.Background(), zone); enableError != nil {
		t.Fatalf("EnableObjectStorage: %v", enableError)
	}
}

func expectKeys(t *testing.T, api *fakeAPI, want ...string) {
	t.Helper()
	got := api.bucketKeyNames()
	want = append([]string{}, want...)
	sort.Strings(want)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("bucket keys %v, want %v", got, want)
	}
}

type grantResult struct {
	response *cosiapi.DriverGrantBucketAccessResponse
	err      error
}

// startHeldGrant starts a grant whose key creation the API holds until the test closes the gate's release.
func startHeldGrant(t *testing.T, api *fakeAPI, cosiDriver *Driver, request *cosiapi.DriverGrantBucketAccessRequest) (*callGate, chan grantResult) {
	t.Helper()
	gate := newCallGate()
	api.mutex.Lock()
	api.createGate = gate
	api.mutex.Unlock()
	results := make(chan grantResult, 1)
	go func() {
		response, grantError := cosiDriver.DriverGrantBucketAccess(context.Background(), request)
		results <- grantResult{response: response, err: grantError}
	}()
	select {
	case <-gate.started:
	case <-time.After(5 * time.Second):
		t.Fatal("the grant never reached the API")
	}
	return gate, results
}

func finishHeldGrant(t *testing.T, api *fakeAPI, gate *callGate, results chan grantResult) grantResult {
	t.Helper()
	api.mutex.Lock()
	api.createGate = nil
	api.mutex.Unlock()
	close(gate.release)
	select {
	case result := <-results:
		return result
	case <-time.After(5 * time.Second):
		t.Fatal("the grant did not finish")
	}
	return grantResult{}
}

func TestGrantNamesTheKeyAfterTheAccessAndTheInstallation(t *testing.T) {
	api := newFakeAPI()
	enableZone(t, api, testZone)
	cosiDriver := newReapingDriver(t, api, newFakeAccesses())
	response, grantError := cosiDriver.DriverGrantBucketAccess(context.Background(), grantFor(accessUID, "objects"))
	if grantError != nil {
		t.Fatalf("DriverGrantBucketAccess: %v", grantError)
	}
	if response.GetAccountId() != taggedKey(accessUID) {
		t.Fatalf("account id %q, want %q", response.GetAccountId(), taggedKey(accessUID))
	}
	if secrets := response.GetCredentials()["s3"].GetSecrets(); secrets["accessKeyID"] != bucketKey(taggedKey(accessUID)).AccessKeyID {
		t.Fatalf("secrets %v", secrets)
	}
	expectKeys(t, api, testZone+"/"+taggedKey(accessUID))
}

func TestGrantRetriedAfterATimeoutAnswersTheKeyTheFirstAttemptMade(t *testing.T) {
	api := newFakeAPI()
	enableZone(t, api, testZone)
	cosiDriver := newReapingDriver(t, api, newFakeAccesses())
	// The API made the key, but its answer never arrived.
	api.failAfterCreate = context.DeadlineExceeded
	_, timeoutError := cosiDriver.DriverGrantBucketAccess(context.Background(), grantFor(accessUID, "objects"))
	expectCode(t, timeoutError, codes.DeadlineExceeded)
	expectKeys(t, api, testZone+"/"+taggedKey(accessUID))
	response, retryError := cosiDriver.DriverGrantBucketAccess(context.Background(), grantFor(accessUID, "objects"))
	if retryError != nil {
		t.Fatalf("the retried grant: %v", retryError)
	}
	if response.GetAccountId() != taggedKey(accessUID) ||
		response.GetCredentials()["s3"].GetSecrets()["accessKeyID"] != bucketKey(taggedKey(accessUID)).AccessKeyID {
		t.Fatalf("the retry answered %v", response)
	}
	expectKeys(t, api, testZone+"/"+taggedKey(accessUID))
}

// A revoke that arrives while the grant of the same key runs would find no key yet and leave the one the grant is
// making. It is ABORTED instead, and the sidecar's retry after the grant revokes the key.
func TestRevokeDuringAGrantWaitsForTheGrantAndLeavesNoKey(t *testing.T) {
	api := newFakeAPI()
	enableZone(t, api, testZone)
	cosiDriver := newReapingDriver(t, api, newFakeAccesses())
	gate, results := startHeldGrant(t, api, cosiDriver, grantFor(accessUID, "objects"))
	_, duringError := cosiDriver.DriverRevokeBucketAccess(context.Background(), revokeOf("objects", taggedKey(accessUID)))
	expectCode(t, duringError, codes.Aborted)
	if api.calls["RevokeObjectStorageBucketKey"] != 0 {
		t.Fatal("the revoke ran while the grant did")
	}
	if granted := finishHeldGrant(t, api, gate, results); granted.err != nil {
		t.Fatalf("DriverGrantBucketAccess: %v", granted.err)
	}
	expectKeys(t, api, testZone+"/"+taggedKey(accessUID))
	if _, retryError := cosiDriver.DriverRevokeBucketAccess(context.Background(), revokeOf("objects", taggedKey(accessUID))); retryError != nil {
		t.Fatalf("the retried revoke: %v", retryError)
	}
	expectKeys(t, api)
}

// A grant that reaches the driver after the revoke of its key would make the key again for an access that is being
// deleted. It is refused, whether the key existed when it was revoked or not.
func TestGrantAfterARevokeMakesNoKey(t *testing.T) {
	for _, isGrantedFirst := range []bool{true, false} {
		api := newFakeAPI()
		enableZone(t, api, testZone)
		cosiDriver := newReapingDriver(t, api, newFakeAccesses())
		if isGrantedFirst {
			if _, grantError := cosiDriver.DriverGrantBucketAccess(context.Background(), grantFor(accessUID, "objects")); grantError != nil {
				t.Fatalf("DriverGrantBucketAccess: %v", grantError)
			}
		}
		if _, revokeError := cosiDriver.DriverRevokeBucketAccess(context.Background(), revokeOf("objects", taggedKey(accessUID))); revokeError != nil {
			t.Fatalf("DriverRevokeBucketAccess: %v", revokeError)
		}
		createCalls := api.calls["CreateObjectStorageBucketKey"]
		_, lateError := cosiDriver.DriverGrantBucketAccess(context.Background(), grantFor(accessUID, "objects"))
		expectCode(t, lateError, codes.FailedPrecondition)
		if api.calls["CreateObjectStorageBucketKey"] != createCalls {
			t.Fatalf("granted first %t: the late grant made a key", isGrantedFirst)
		}
		expectKeys(t, api)
	}
}

func TestRevokeOfAKeyThatIsGoneSucceedsAndTakesItsUntaggedTwin(t *testing.T) {
	api := newFakeAPI()
	enableZone(t, api, testZone)
	// A grant that failed under a driver that did not tag its keys, retried by one that does.
	api.addBucketKey(testZone, "objects", "ba-"+accessUID)
	api.addBucketKey(testZone, "objects", taggedKey(accessUID))
	api.addBucketKey(testZone, "objects", taggedKey(otherUID))
	cosiDriver := newReapingDriver(t, api, newFakeAccesses())
	for attempt := range 2 {
		if _, revokeError := cosiDriver.DriverRevokeBucketAccess(context.Background(), revokeOf("objects", taggedKey(accessUID))); revokeError != nil {
			t.Fatalf("DriverRevokeBucketAccess, attempt %d: %v", attempt, revokeError)
		}
	}
	expectKeys(t, api, testZone+"/"+taggedKey(otherUID))
}

// The sidecar sends no account id when the BucketAccess was deleted after the sidecar put its finalizer on it but before
// it recorded the account id. The access's key is among its bucket's keys, and the BucketAccess is being deleted.
func TestRevokeWithoutAnAccountIDRevokesTheBucketKeysOfAccessesBeingDeleted(t *testing.T) {
	api := newFakeAPI()
	enableZone(t, api, testZone)
	accesses := newFakeAccesses()
	cosiDriver := newReapingDriver(t, api, accesses)
	for _, uid := range []string{accessUID, otherUID} {
		accesses.set(uid, false)
		if _, grantError := cosiDriver.DriverGrantBucketAccess(context.Background(), grantFor(uid, "objects")); grantError != nil {
			t.Fatalf("DriverGrantBucketAccess: %v", grantError)
		}
	}
	accesses.set(thirdUID, true)
	api.addBucketKey(testZone, "logs", taggedKey(thirdUID))
	accesses.set(accessUID, true)
	if _, revokeError := cosiDriver.DriverRevokeBucketAccess(context.Background(), revokeOf("objects", "")); revokeError != nil {
		t.Fatalf("DriverRevokeBucketAccess: %v", revokeError)
	}
	// The other access of the bucket keeps its key; a key to another bucket waits for its own revoke or the reaper.
	expectKeys(t, api, testZone+"/"+taggedKey(otherUID), testZone+"/"+taggedKey(thirdUID))
	_, lateError := cosiDriver.DriverGrantBucketAccess(context.Background(), grantFor(accessUID, "objects"))
	expectCode(t, lateError, codes.FailedPrecondition)
}

func TestRevokeWithoutAnAccountIDIsRetriedWhenTheAccessesCannotBeListed(t *testing.T) {
	api := newFakeAPI()
	enableZone(t, api, testZone)
	accesses := newFakeAccesses()
	accesses.failure = errors.New("bucketaccesses.objectstorage.k8s.io is forbidden")
	api.addBucketKey(testZone, "objects", taggedKey(accessUID))
	cosiDriver := newReapingDriver(t, api, accesses)
	_, revokeError := cosiDriver.DriverRevokeBucketAccess(context.Background(), revokeOf("objects", ""))
	if revokeError == nil {
		t.Fatal("the revoke succeeded without knowing which key was the access's")
	}
	expectKeys(t, api, testZone+"/"+taggedKey(accessUID))
}

// The race the reaper is for: the BucketAccess is deleted while its grant runs, before the sidecar put its finalizer on
// it, so it is gone at once and nothing ever asks for a revoke.
func TestReapBucketKeysRevokesTheKeyOfAnAccessDeletedWhileItWasGranted(t *testing.T) {
	api := newFakeAPI()
	enableZone(t, api, testZone)
	accesses := newFakeAccesses()
	accesses.set(accessUID, false)
	cosiDriver := newReapingDriver(t, api, accesses)
	gate, results := startHeldGrant(t, api, cosiDriver, grantFor(accessUID, "objects"))
	accesses.remove(accessUID)
	if revoked, reapError := cosiDriver.ReapBucketKeys(context.Background()); revoked != 0 || reapError != nil {
		t.Fatalf("a pass during the grant revoked %d: %v", revoked, reapError)
	}
	if granted := finishHeldGrant(t, api, gate, results); granted.err != nil {
		t.Fatalf("DriverGrantBucketAccess: %v", granted.err)
	}
	expectKeys(t, api, testZone+"/"+taggedKey(accessUID))
	if revoked, reapError := cosiDriver.ReapBucketKeys(context.Background()); revoked != 0 || reapError != nil {
		t.Fatalf("a key younger than %s was revoked (%d): %v", orphanMinimumAge, revoked, reapError)
	}
	api.clock.advance(orphanMinimumAge)
	if revoked, reapError := cosiDriver.ReapBucketKeys(context.Background()); revoked != 1 || reapError != nil {
		t.Fatalf("ReapBucketKeys revoked %d: %v", revoked, reapError)
	}
	expectKeys(t, api)
	_, lateError := cosiDriver.DriverGrantBucketAccess(context.Background(), grantFor(accessUID, "objects"))
	expectCode(t, lateError, codes.FailedPrecondition)
}

func TestReapBucketKeysLeavesAKeyWhoseGrantIsRunningForTheNextPass(t *testing.T) {
	api := newFakeAPI()
	enableZone(t, api, testZone)
	accesses := newFakeAccesses()
	cosiDriver := newReapingDriver(t, api, accesses)
	// A grant timed out after the key was made; the access was deleted, and the retry still runs.
	api.addBucketKey(testZone, "objects", taggedKey(accessUID))
	api.clock.advance(orphanMinimumAge)
	gate, results := startHeldGrant(t, api, cosiDriver, grantFor(accessUID, "objects"))
	if revoked, reapError := cosiDriver.ReapBucketKeys(context.Background()); revoked != 0 || reapError != nil {
		t.Fatalf("a pass during the grant revoked %d: %v", revoked, reapError)
	}
	if api.calls["RevokeObjectStorageBucketKey"] != 0 {
		t.Fatal("the reaper revoked a key while its grant ran")
	}
	finishHeldGrant(t, api, gate, results)
	if revoked, reapError := cosiDriver.ReapBucketKeys(context.Background()); revoked != 1 || reapError != nil {
		t.Fatalf("ReapBucketKeys revoked %d: %v", revoked, reapError)
	}
	expectKeys(t, api)
}

func TestReapBucketKeysRevokesOnlyTheKeysNoAccessNeeds(t *testing.T) {
	api := newFakeAPI()
	enableZone(t, api, testZone)
	api.bucketPrefixes["nbg1"] = "a1b2c3-"
	enableZone(t, api, "nbg1")
	accesses := newFakeAccesses()
	cosiDriver := newReapingDriver(t, api, accesses)
	accesses.set(accessUID, false)
	api.addBucketKey(testZone, "objects", taggedKey(accessUID))
	// Another cluster on the same account: its access is not in this cluster.
	api.addBucketKey(testZone, "objects", "ba-"+otherUID+"-"+foreignTag)
	// Untagged: nothing says which cluster made it.
	api.addBucketKey(testZone, "objects", "ba-"+thirdUID)
	// Not a BucketAccess's key at all.
	api.addBucketKey(testZone, "objects", "backup-reader")
	// Being deleted in this cluster: the UID is this cluster's, whichever installation made the key.
	accesses.set(fourthUID, true)
	api.addBucketKey(testZone, "objects", "ba-"+fourthUID+"-"+foreignTag)
	// This installation's, and its access is gone.
	api.addBucketKey(testZone, "objects", taggedKey(fifthUID))
	api.clock.advance(orphanMinimumAge)
	revoked, reapError := cosiDriver.ReapBucketKeys(context.Background())
	if revoked != 2 || reapError != nil {
		t.Fatalf("ReapBucketKeys revoked %d: %v", revoked, reapError)
	}
	expectKeys(t, api, testZone+"/backup-reader", testZone+"/ba-"+otherUID+"-"+foreignTag, testZone+"/ba-"+thirdUID,
		testZone+"/"+taggedKey(accessUID))
	if api.calls["ListObjectStorageBucketKeys"] != 1 {
		t.Fatalf("listed the keys of %d zones; the single-node zone has none", api.calls["ListObjectStorageBucketKeys"])
	}
}

func TestReapBucketKeysRevokesNothingWhenTheAccessesCannotBeListed(t *testing.T) {
	api := newFakeAPI()
	enableZone(t, api, testZone)
	accesses := newFakeAccesses()
	accesses.failure = errors.New("bucketaccesses.objectstorage.k8s.io is forbidden")
	cosiDriver := newReapingDriver(t, api, accesses)
	api.addBucketKey(testZone, "objects", taggedKey(accessUID))
	api.clock.advance(orphanMinimumAge)
	if revoked, reapError := cosiDriver.ReapBucketKeys(context.Background()); revoked != 0 || reapError == nil {
		t.Fatalf("ReapBucketKeys revoked %d: %v", revoked, reapError)
	}
	expectKeys(t, api, testZone+"/"+taggedKey(accessUID))
	if api.calls["RevokeObjectStorageBucketKey"] != 0 {
		t.Fatal("revoked a key without the list of BucketAccesses")
	}
}

func TestReapBucketKeysReadsTheAccessesOnlyForKeysItListed(t *testing.T) {
	api := newFakeAPI()
	enableZone(t, api, testZone)
	accesses := newFakeAccesses()
	cosiDriver := newReapingDriver(t, api, accesses)
	// No keys: the BucketAccesses are not even listed.
	if revoked, reapError := cosiDriver.ReapBucketKeys(context.Background()); revoked != 0 || reapError != nil || accesses.calls != 0 {
		t.Fatalf("revoked %d, listed BucketAccesses %d times: %v", revoked, accesses.calls, reapError)
	}
	api.failures["ListObjectStorageBucketKeys"] = 503
	if _, reapError := cosiDriver.ReapBucketKeys(context.Background()); reapError == nil || accesses.calls != 0 {
		t.Fatalf("a zone whose keys cannot be listed: %v, BucketAccesses listed %d times", reapError, accesses.calls)
	}
}

func TestRunReaperReapsAtOnceAndStopsWithItsContext(t *testing.T) {
	api := newFakeAPI()
	enableZone(t, api, testZone)
	accesses := newFakeAccesses()
	accesses.set(accessUID, true)
	api.addBucketKey(testZone, "objects", taggedKey(accessUID))
	cosiDriver := newReapingDriver(t, api, accesses)
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() {
		cosiDriver.RunReaper(ctx, time.Hour)
		close(stopped)
	}()
	deadline := time.Now().Add(5 * time.Second)
	for len(api.bucketKeyNames()) != 0 {
		if time.Now().After(deadline) {
			t.Fatal("the first pass did not revoke the key")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("RunReaper did not stop with its context")
	}
	// A driver that cannot list BucketAccesses does not reap at all.
	newTestDriver(t, api, newFakeBuckets()).RunReaper(context.Background(), time.Hour)
}

func TestNewRefusesAMalformedInstallationTag(t *testing.T) {
	for _, tag := range []string{"0123456789AB", "0123", "0123456789abc", "0123456789az"} {
		if _, newError := New(Options{API: newFakeAPI(), InstallationTag: tag, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}); newError == nil {
			t.Errorf("New accepted the installation tag %q", tag)
		}
	}
}

func TestInstallationTagIsTwelveHexDigitsOfTheUID(t *testing.T) {
	tag := InstallationTag("3f0c8a52-1d2e-4f30-9a4b-5c6d7e8f9a0b")
	if !installationTagPattern.MatchString(tag) || tag != InstallationTag("3f0c8a52-1d2e-4f30-9a4b-5c6d7e8f9a0b") ||
		tag == InstallationTag("3f0c8a52-1d2e-4f30-9a4b-5c6d7e8f9a0c") {
		t.Fatalf("InstallationTag = %q", tag)
	}
}

func TestKeyNamesHoldTheAccessAndTheInstallation(t *testing.T) {
	tagged := newReapingDriver(t, newFakeAPI(), newFakeAccesses())
	untagged := newTestDriver(t, newFakeAPI(), newFakeBuckets())
	for _, test := range []struct {
		accountName string
		tagged      string
		untagged    string
	}{
		{accountName: "ba-" + accessUID, tagged: taggedKey(accessUID), untagged: "ba-" + accessUID},
		// Not the sidecar's shape: named as it is.
		{accountName: "ba-6a1f0e2c", tagged: "ba-6a1f0e2c", untagged: "ba-6a1f0e2c"},
		{accountName: "uploads-reader", tagged: "uploads-reader", untagged: "uploads-reader"},
	} {
		if got := tagged.keyName(test.accountName); got != test.tagged {
			t.Errorf("tagged keyName(%q) = %q, want %q", test.accountName, got, test.tagged)
		}
		if got := untagged.keyName(test.accountName); got != test.untagged {
			t.Errorf("untagged keyName(%q) = %q, want %q", test.accountName, got, test.untagged)
		}
	}
	if len(taggedKey(accessUID)) > 63 {
		t.Fatalf("the key name %q is longer than the API takes", taggedKey(accessUID))
	}
	for _, test := range []struct {
		name        string
		uid         string
		tag         string
		isAccessKey bool
	}{
		{name: taggedKey(accessUID), uid: accessUID, tag: testInstallationTag, isAccessKey: true},
		{name: "ba-" + accessUID, uid: accessUID, isAccessKey: true},
		{name: "ba-" + accessUID + "-0123", isAccessKey: false},
		{name: "ba-6a1f0e2c", isAccessKey: false},
		{name: "backup-reader", isAccessKey: false},
	} {
		uid, tag, isAccessKey := parseKeyName(test.name)
		if uid != test.uid || tag != test.tag || isAccessKey != test.isAccessKey {
			t.Errorf("parseKeyName(%q) = %q, %q, %t", test.name, uid, tag, isAccessKey)
		}
	}
}
