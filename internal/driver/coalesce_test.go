package driver

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"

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

func TestConcurrentCreatesShareAListingThatStartedAfterThem(t *testing.T) {
	fake := cloudfake.New()
	fake.AddServer(cloud.Server{ID: testServerID, Zone: testZone, State: "running"})
	api := &gatedListAPI{API: fake, gate: make(chan struct{})}
	csiDriver, newError := New(Options{Mode: ModeController, API: api, DefaultZone: testZone,
		OperationPollInterval: time.Millisecond, OperationTimeout: 5 * time.Second})
	if newError != nil {
		t.Fatalf("New: %v", newError)
	}
	since := csiDriver.now()
	var group sync.WaitGroup
	for range 5 {
		group.Go(func() {
			if _, listError := csiDriver.listVolumesSince(context.Background(), since); listError != nil {
				t.Errorf("listVolumesSince: %v", listError)
			}
		})
	}
	for api.listings.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	time.Sleep(5 * time.Millisecond)
	if listings := api.listings.Load(); listings != 1 {
		t.Fatalf("%d listings for five calls that began before the first listing, want one", listings)
	}
	// A call that began after that listing started may miss a storage created meanwhile: it gets a listing of its own.
	time.Sleep(time.Millisecond)
	later := csiDriver.now()
	group.Go(func() {
		if _, listError := csiDriver.listVolumesSince(context.Background(), later); listError != nil {
			t.Errorf("listVolumesSince: %v", listError)
		}
	})
	for api.listings.Load() < 2 {
		time.Sleep(time.Millisecond)
	}
	close(api.gate)
	group.Wait()
	if listings := api.listings.Load(); listings != 2 {
		t.Fatalf("%d listings, want two", listings)
	}
}
