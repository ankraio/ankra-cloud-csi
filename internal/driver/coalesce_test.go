package driver

import (
	"context"
	"fmt"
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

func unpublishInBackground(csiDriver *Driver, volumeID string) chan error {
	done := make(chan error, 1)
	go func() {
		_, unpublishError := csiDriver.ControllerUnpublishVolume(context.Background(), &csi.ControllerUnpublishVolumeRequest{
			VolumeId: volumeID, NodeId: testServerID})
		done <- unpublishError
	}()
	return done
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

// An operation that has the server to itself (a start here; also a stop, reboot, resize, ...) makes the API answer 409
// to an attach meanwhile. The attach waits for that operation and is asked again, instead of going back to the
// attacher's growing back-off.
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

// heldMovesAPI leaves every attach and detach running, as the API's hot-plug does, until the test lets them end.
type heldMovesAPI struct {
	*cloudfake.API
	mutex sync.Mutex
	held  []cloud.Operation
}

func (api *heldMovesAPI) hold(operation cloud.Operation, kind string, volumeID string, serverID string) cloud.Operation {
	operation.Kind, operation.Status, operation.ServerID, operation.StorageID = kind, cloud.OperationStatusRunning, serverID, volumeID
	api.SetOperation(operation)
	api.mutex.Lock()
	defer api.mutex.Unlock()
	api.held = append(api.held, operation)
	return operation
}

func (api *heldMovesAPI) AttachVolume(ctx context.Context, volumeID string, serverID string) (cloud.Operation, error) {
	operation, attachError := api.API.AttachVolume(ctx, volumeID, serverID)
	if attachError != nil {
		return operation, attachError
	}
	return api.hold(operation, cloud.OperationKindStorageAttach, volumeID, serverID), nil
}

func (api *heldMovesAPI) DetachVolume(ctx context.Context, volumeID string) (cloud.Operation, error) {
	volume, _ := api.Volume(volumeID)
	operation, detachError := api.API.DetachVolume(ctx, volumeID)
	if detachError != nil {
		return operation, detachError
	}
	return api.hold(operation, cloud.OperationKindStorageDetach, volumeID, volume.ServerID), nil
}

func (api *heldMovesAPI) running() int {
	api.mutex.Lock()
	defer api.mutex.Unlock()
	return len(api.held)
}

// finish ends every attach and detach that is running.
func (api *heldMovesAPI) finish() {
	api.mutex.Lock()
	held := api.held
	api.held = nil
	api.mutex.Unlock()
	for _, operation := range held {
		operation.Status = cloud.OperationStatusSucceeded
		api.SetOperation(operation)
	}
}

func waitUntilRunning(t *testing.T, api *heldMovesAPI, want int, what string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for api.running() < want {
		if time.Now().After(deadline) {
			t.Fatalf("%d of %d operations running: %s", api.running(), want, what)
		}
		time.Sleep(time.Millisecond)
	}
}

// The API runs any number of attaches and detaches on one server at once (ankra-cloud migration 0201). A CI node that
// mounts the volumes of a new pod while the volume of a finished one is unplugged sends all of them, instead of each
// one waiting out the hot-plug before it.
func TestTheAttachesAndDetachesOfOneServerRunAtOnce(t *testing.T) {
	fake := cloudfake.New()
	fake.AddServer(cloud.Server{ID: testServerID, Zone: testZone, State: "running"})
	api := &heldMovesAPI{API: fake}
	csiDriver, newError := New(Options{Mode: ModeController, API: api, DefaultZone: testZone,
		OperationPollInterval: time.Millisecond, OperationTimeout: 5 * time.Second})
	if newError != nil {
		t.Fatalf("New: %v", newError)
	}
	volumes := make([]string, 3)
	for index := range volumes {
		created, createError := csiDriver.CreateVolume(context.Background(),
			createRequest(fmt.Sprintf("pvc-move-%d", index), gibibyte, nil))
		if createError != nil {
			t.Fatalf("CreateVolume: %v", createError)
		}
		volumes[index] = created.GetVolume().GetVolumeId()
	}
	attached := publishInBackground(csiDriver, volumes[2])
	waitUntilRunning(t, api, 1, "the attach of the volume detached next")
	api.finish()
	expectDone(t, attached, "ControllerPublishVolume")

	calls := []chan error{publishInBackground(csiDriver, volumes[0]), publishInBackground(csiDriver, volumes[1]),
		unpublishInBackground(csiDriver, volumes[2])}
	waitUntilRunning(t, api, 3, "two attaches and a detach of one server")
	for _, call := range calls {
		expectStillWaiting(t, call, "an attach or detach")
	}
	api.finish()
	for _, call := range calls {
		expectDone(t, call, "an attach or detach")
	}
	if attaches, detaches := fake.Calls("AttachVolume"), fake.Calls("DetachVolume"); attaches != 3 || detaches != 1 {
		t.Fatalf("%d attach and %d detach calls, want 3 and 1: none refused", attaches, detaches)
	}
}

// The API never refuses an attach because of another volume's attach or detach, so a 409 is not waited out on one:
// the refusal is the answer at once (FAILED_PRECONDITION, which the attacher retries).
func TestControllerPublishDoesNotWaitForAnotherVolumesAttach(t *testing.T) {
	api := cloudfake.New()
	csiDriver := newTestDriver(t, api, newFakeHost())
	created, createError := csiDriver.CreateVolume(context.Background(), createRequest("pvc-beside", gibibyte, nil))
	if createError != nil {
		t.Fatalf("CreateVolume: %v", createError)
	}
	api.SetOperation(cloud.Operation{ID: "0e-beside", Kind: cloud.OperationKindStorageAttach,
		Status: cloud.OperationStatusRunning, ServerID: testServerID, StorageID: "01a0d058-e588-7fff-8000-000000000399"})
	api.FailWith("AttachVolume", http.StatusConflict)
	_, publishError := csiDriver.ControllerPublishVolume(context.Background(), &csi.ControllerPublishVolumeRequest{
		VolumeId: created.GetVolume().GetVolumeId(), NodeId: testServerID, VolumeCapability: mountCapability()})
	expectCode(t, publishError, codes.FailedPrecondition)
	if attaches := api.Calls("AttachVolume"); attaches != 1 {
		t.Fatalf("%d attach calls, want the one refused", attaches)
	}
}
