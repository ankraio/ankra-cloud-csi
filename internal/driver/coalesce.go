package driver

import (
	"context"
	"sync"
	"time"

	"github.com/ankraio/ankra-cloud-csi/internal/cloud"
)

// The API counts every request against one per-credential limit, and a busy CI cluster asks for the same answers
// many times at once. The helpers here make one request serve many callers.

// listingTimeout bounds one shared listing of the account's storages; it runs on its own context so that a caller who
// gives up does not take the answer away from the others.
const listingTimeout = 2 * time.Minute

// serverCacheTTL is how long a server read proves the server exists for ControllerPublishVolume. Servers come and go
// with nodes, far more slowly; an attach to a server that is gone is refused by the API anyway.
const serverCacheTTL = 5 * time.Minute

// volumeListing shares listings of the account's storages between concurrent CreateVolume calls.
type volumeListing struct {
	mutex   sync.Mutex
	current *listingCall
}

type listingCall struct {
	started time.Time
	done    chan struct{}
	volumes []cloud.Volume
	err     error
}

func (call *listingCall) failed() bool {
	select {
	case <-call.done:
		return call.err != nil
	default:
		return false
	}
}

// listVolumesSince returns the account's storages as a listing that started at or after since. CreateVolume passes
// the moment it took the volume's name lock: every storage an earlier call for the name created existed by then, so
// such a listing holds it, while every CreateVolume of a burst shares one listing instead of each paging through every
// storage of the account (with hundreds of CI volumes, several requests per call).
func (driver *Driver) listVolumesSince(ctx context.Context, since time.Time) ([]cloud.Volume, error) {
	driver.listing.mutex.Lock()
	call := driver.listing.current
	if call == nil || call.started.Before(since) || call.failed() {
		call = &listingCall{started: driver.now(), done: make(chan struct{})}
		driver.listing.current = call
		go driver.runListing(call)
	}
	driver.listing.mutex.Unlock()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-call.done:
		return call.volumes, call.err
	}
}

func (driver *Driver) runListing(call *listingCall) {
	ctx, cancel := context.WithTimeout(context.Background(), listingTimeout)
	defer cancel()
	call.volumes, call.err = driver.options.API.ListVolumes(ctx)
	close(call.done)
}

// serverCache remembers servers a read proved to exist.
type serverCache struct {
	mutex sync.Mutex
	seen  map[string]time.Time
}

// requireServer reads the server unless a read younger than serverCacheTTL found it.
func (driver *Driver) requireServer(ctx context.Context, serverID string) error {
	driver.servers.mutex.Lock()
	seenAt, isSeen := driver.servers.seen[serverID]
	driver.servers.mutex.Unlock()
	if isSeen && driver.now().Sub(seenAt) < serverCacheTTL {
		return nil
	}
	if _, getError := driver.options.API.GetServer(ctx, serverID); getError != nil {
		return getError
	}
	driver.servers.mutex.Lock()
	driver.servers.seen[serverID] = driver.now()
	driver.servers.mutex.Unlock()
	return nil
}

// serverQueues serialises the attaches and detaches of one server. The API runs one operation on a server at a time
// and answers 409 to the next; a pod that mounts three volumes made three attaches race, two of them were refused and
// went back to the attacher, which tries again only after a back-off that grows to minutes. Queued here, each starts
// the moment the one before it ends.
type serverQueues struct {
	mutex sync.Mutex
	slots map[string]chan struct{}
}

func (driver *Driver) queueOnServer(ctx context.Context, serverID string) (func(), error) {
	driver.serverQueues.mutex.Lock()
	slot, isKnown := driver.serverQueues.slots[serverID]
	if !isKnown {
		slot = make(chan struct{}, 1)
		driver.serverQueues.slots[serverID] = slot
	}
	driver.serverQueues.mutex.Unlock()
	select {
	case slot <- struct{}{}:
		return func() { <-slot }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// maximumServerConflicts is how many times one attach or detach waits for another operation on the server and asks
// again before the 409 is the answer.
const maximumServerConflicts = 10

// awaitServer waits for an operation the API is running on the server, if there is one, and reports whether it found
// one: the caller's attach or detach was refused because of it and can be asked again.
func (driver *Driver) awaitServer(ctx context.Context, serverID string) (bool, error) {
	operation, isBusy, listError := driver.watcher.ActiveOperationOnServer(ctx, serverID)
	if listError != nil || !isBusy {
		return false, listError
	}
	driver.logger.Info("the server is busy with another operation; waiting for it", "server", serverID,
		"operation", operation.ID, "kind", operation.Kind)
	if _, waitError := driver.watcher.Wait(ctx, operation); waitError != nil && ctx.Err() != nil {
		return false, waitError
	}
	return true, nil
}

// settleActiveOperation waits for an operation still working on the storage, whatever it was (an attach or detach a
// timed-out call left running, a create, a resize), and reads the storage again once it is over. A storage with no
// operation is returned as it is.
func (driver *Driver) settleActiveOperation(ctx context.Context, volume cloud.Volume) (cloud.Volume, error) {
	if volume.ActiveOperationID == "" {
		return volume, nil
	}
	if _, waitError := driver.watcher.Wait(ctx, cloud.Operation{ID: volume.ActiveOperationID, Status: cloud.OperationStatusRunning}); waitError != nil && ctx.Err() != nil {
		return volume, waitError
	}
	return driver.options.API.GetVolume(ctx, volume.ID)
}
