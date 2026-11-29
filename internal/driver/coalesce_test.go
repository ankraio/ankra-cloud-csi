package driver

import (
	"context"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"

	"github.com/ankraio/ankra-cloud-csi/internal/cloud"
	"github.com/ankraio/ankra-cloud-csi/internal/cloud/cloudfake"
)

func publishInBackground(csiDriver *Driver, volumeID string) chan error {
	done := make(chan error, 1)
	go func() {
		_, publishError := csiDriver.ControllerPublishVolume(context.Background(), &csi.ControllerPublishVolumeRequest{
			VolumeId: volumeID, NodeId: testServerID, VolumeCapability: mountCapability()})
		done <- publishError
	}()
	return done
}

func expectStillWaiting(t *testing.T, done chan error, what string) {
	t.Helper()
	time.Sleep(30 * time.Millisecond)
	select {
	case callError := <-done:
		t.Fatalf("%s answered before the operation ended: %v", what, callError)
	default:
	}
}

func expectDone(t *testing.T, done chan error, what string) {
	t.Helper()
	select {
	case callError := <-done:
		if callError != nil {
			t.Fatalf("%s: %v", what, callError)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("%s did not answer after the operation ended", what)
	}
}

// The storage names its server as soon as an attach is accepted, before the disk is plugged in. A publish that comes
// back for it (the first one timed out) waits for that attach instead of sending the node looking for a disk that is
// not there yet.
func TestControllerPublishWaitsForTheAttachAlreadyWorkingOnTheStorage(t *testing.T) {
	api := cloudfake.New()
	csiDriver := newTestDriver(t, api, newFakeHost())
	attach := cloud.Operation{ID: "0e-attach", Kind: "storage.attach", Status: cloud.OperationStatusRunning,
		ServerID: testServerID, StorageID: "01a0d058-e588-7fff-8000-000000000301"}
	api.SetOperation(attach)
	api.AddVolume(cloud.Volume{ID: attach.StorageID, Zone: testZone, Title: "pvc-attaching", Tier: "standard",
		State: cloud.StorageStateOnline, SizeGibibytes: 1, ServerID: testServerID, ActiveOperationID: attach.ID})
	done := publishInBackground(csiDriver, attach.StorageID)
	expectStillWaiting(t, done, "ControllerPublishVolume")
	attach.Status = cloud.OperationStatusSucceeded
	api.SetOperation(attach)
	expectDone(t, done, "ControllerPublishVolume")
	if attaches := api.Calls("AttachVolume"); attaches != 0 {
		t.Fatalf("%d attach calls for a storage whose attach was already running, want none", attaches)
	}
}

// The API runs one operation on a server at a time and answers 409 to an attach meanwhile. The attach waits for the
// other operation and is asked again, instead of going back to the attacher's growing back-off.
func TestControllerPublishWaitsOutAnotherOperationOnTheServer(t *testing.T) {
	api := cloudfake.New()
	csiDriver := newTestDriver(t, api, newFakeHost())
	created, createError := csiDriver.CreateVolume(context.Background(), createRequest("pvc-busy-server", gibibyte, nil))
	if createError != nil {
		t.Fatalf("CreateVolume: %v", createError)
	}
	busy := cloud.Operation{ID: "0e-other", Kind: "server.start", Status: cloud.OperationStatusRunning, ServerID: testServerID}
	api.SetOperation(busy)
	done := publishInBackground(csiDriver, created.GetVolume().GetVolumeId())
	expectStillWaiting(t, done, "ControllerPublishVolume")
	busy.Status = cloud.OperationStatusSucceeded
	api.SetOperation(busy)
	expectDone(t, done, "ControllerPublishVolume")
	if attaches := api.Calls("AttachVolume"); attaches != 2 {
		t.Fatalf("%d attach calls, want the refused one and the one after the server's operation", attaches)
	}
	if volume, _ := api.Volume(created.GetVolume().GetVolumeId()); volume.ServerID != testServerID {
		t.Fatalf("attached to %q", volume.ServerID)
	}
}

// gatedListAPI holds every listing of the account's storages until the gate opens, and counts them.
type gatedListAPI struct {
	*cloudfake.API
	gate     chan struct{}
	listings atomic.Int32
}

func (api *gatedListAPI) ListVolumes(ctx context.Context) ([]cloud.Volume, error) {
	api.listings.Add(1)
	<-api.gate
	return api.API.ListVolumes(ctx)
}

func TestCreatesShareTheRunningListingOrTheOneAfterIt(t *testing.T) {
	fake := cloudfake.New()
	fake.AddServer(cloud.Server{ID: testServerID, Zone: testZone, State: "running"})
	api := &gatedListAPI{API: fake, gate: make(chan struct{})}
	csiDriver, newError := New(Options{Mode: ModeController, API: api, DefaultZone: testZone,
		OperationPollInterval: time.Millisecond, OperationTimeout: 5 * time.Second})
	if newError != nil {
		t.Fatalf("New: %v", newError)
	}
	var group sync.WaitGroup
	list := func(since time.Time) {
		group.Go(func() {
			if _, listError := csiDriver.listVolumesSince(context.Background(), since); listError != nil {
				t.Errorf("listVolumesSince: %v", listError)
			}
		})
	}
	since := csiDriver.now()
	for range 5 {
		list(since)
	}
	for api.listings.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	// Calls that began after that listing started may miss a storage created meanwhile: they share the one listing
	// that starts once it ends.
	for range 5 {
		time.Sleep(time.Millisecond)
		list(csiDriver.now())
	}
	time.Sleep(5 * time.Millisecond)
	if listings := api.listings.Load(); listings != 1 {
		t.Fatalf("%d listings while the first one runs, want one", listings)
	}
	close(api.gate)
	group.Wait()
	if listings := api.listings.Load(); listings != 2 {
		t.Fatalf("%d listings for ten calls, want the first and the one after it", listings)
	}
}

// slowListAPI makes every listing of the account's storages take a while, and counts them.
type slowListAPI struct {
	*cloudfake.API
	listings atomic.Int32
}

func (api *slowListAPI) ListVolumes(ctx context.Context) ([]cloud.Volume, error) {
	api.listings.Add(1)
	time.Sleep(300 * time.Millisecond)
	return api.API.ListVolumes(ctx)
}

func TestCreatesArrivingOneAfterAnotherMakeAtMostTwoListings(t *testing.T) {
	fake := cloudfake.New()
	api := &slowListAPI{API: fake}
	csiDriver, newError := New(Options{Mode: ModeController, API: api, DefaultZone: testZone,
		OperationPollInterval: time.Millisecond, OperationTimeout: 5 * time.Second})
	if newError != nil {
		t.Fatalf("New: %v", newError)
	}
	var group sync.WaitGroup
	for range 20 {
		since := csiDriver.now()
		group.Go(func() { _, _ = csiDriver.listVolumesSince(context.Background(), since) })
		time.Sleep(time.Millisecond)
	}
	group.Wait()
	if listings := api.listings.Load(); listings > 2 {
		t.Fatalf("%d listings for 20 calls arriving within one listing, want at most two", listings)
	}
}

// When the attach on the storage cannot be watched to its end, the storage that already names the server is not
// trusted: the publish answers UNAVAILABLE, and the attacher asks again.
func TestControllerPublishDoesNotAnswerWhileAnAttachItCannotWatchRuns(t *testing.T) {
	api := cloudfake.New()
	csiDriver := newTestDriver(t, api, newFakeHost())
	attach := cloud.Operation{ID: "0e-attach", Kind: "storage.attach", Status: cloud.OperationStatusRunning,
		ServerID: testServerID, StorageID: "01a0d058-e588-7fff-8000-000000000301"}
	api.SetOperation(attach)
	api.AddVolume(cloud.Volume{ID: attach.StorageID, Zone: testZone, Title: "pvc-attaching", Tier: "standard",
		State: cloud.StorageStateOnline, SizeGibibytes: 1, ServerID: testServerID, ActiveOperationID: attach.ID})
	api.FailWith("ListActiveOperations", http.StatusBadGateway)
	_, publishError := csiDriver.ControllerPublishVolume(context.Background(), &csi.ControllerPublishVolumeRequest{
		VolumeId: attach.StorageID, NodeId: testServerID, VolumeCapability: mountCapability()})
	expectCode(t, publishError, codes.Unavailable)
	if attaches := api.Calls("AttachVolume"); attaches != 0 {
		t.Fatalf("%d attach calls, want none", attaches)
	}
}

// An API that does not list the account's operations cannot say what keeps a server busy: the attach's 409 is the
// answer, not the list's 404.
func TestControllerPublishAnswersTheConflictWhenTheServerCannotBeRead(t *testing.T) {
	api := cloudfake.New()
	csiDriver := newTestDriver(t, api, newFakeHost())
	created, createError := csiDriver.CreateVolume(context.Background(), createRequest("pvc-unlisted", gibibyte, nil))
	if createError != nil {
		t.Fatalf("CreateVolume: %v", createError)
	}
	api.SetOperation(cloud.Operation{ID: "0e-other", Kind: "server.start", Status: cloud.OperationStatusRunning,
		ServerID: testServerID})
	api.FailWith("ListActiveOperations", http.StatusNotFound)
	_, publishError := csiDriver.ControllerPublishVolume(context.Background(), &csi.ControllerPublishVolumeRequest{
		VolumeId: created.GetVolume().GetVolumeId(), NodeId: testServerID, VolumeCapability: mountCapability()})
	expectCode(t, publishError, codes.FailedPrecondition)
}

func TestServerQueuesAreDroppedOnceNobodyUsesThem(t *testing.T) {
	csiDriver := newTestDriver(t, cloudfake.New(), newFakeHost())
	release, queueError := csiDriver.queueOnServer(context.Background(), testServerID)
	if queueError != nil {
		t.Fatalf("queueOnServer: %v", queueError)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	if _, waitError := csiDriver.queueOnServer(ctx, testServerID); waitError == nil {
		t.Fatal("a second call got the server's turn while the first held it")
	}
	release()
	if queues := len(csiDriver.serverQueues.slots); queues != 0 {
		t.Fatalf("%d server queues left after every call ended, want none", queues)
	}
}
