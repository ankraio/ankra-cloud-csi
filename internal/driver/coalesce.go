package driver

import (
	"context"
	"errors"
	"fmt"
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

// volumeListing shares listings of the account's storages between concurrent CreateVolume calls. At most two exist at
// a time: the one running, and the one every caller that arrived while it ran waits for.
type volumeListing struct {
	mutex   sync.Mutex
	current *listingCall
	next    *listingCall
}

type listingCall struct {
	started time.Time
	done    chan struct{}
	volumes []cloud.Volume
	err     error
}

func (call *listingCall) finished() bool {
	select {
	case <-call.done:
		return true
	default:
		return false
	}
}

// listVolumesSince returns the account's storages as a listing that started at or after since. CreateVolume passes
// the moment it took the volume's name lock: every storage an earlier call for the name created existed by then, so
// such a listing holds it. A caller that arrives while a listing that started too early for it runs waits for the one
// listing that starts when that one ends, so a burst of CreateVolume calls pages through the account's storages twice,
// not once per call (with hundreds of CI volumes, several requests each).
func (driver *Driver) listVolumesSince(ctx context.Context, since time.Time) ([]cloud.Volume, error) {
	listing := &driver.listing
	listing.mutex.Lock()
	call := listing.current
	switch {
	case call != nil && !call.started.Before(since) && (!call.finished() || call.err == nil):
		// Running or done, and it started late enough.
	case call != nil && !call.finished():
		if listing.next == nil {
			listing.next = &listingCall{done: make(chan struct{})}
		}
		call = listing.next
	default:
		call = &listingCall{started: driver.now(), done: make(chan struct{})}
		listing.current = call
		go driver.runListing(call)
	}
	listing.mutex.Unlock()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-call.done:
		return call.volumes, call.err
	}
}

func (driver *Driver) runListing(call *listingCall) {
	ctx, cancel := context.WithTimeout(context.Background(), listingTimeout)
	volumes, listError := driver.options.API.ListVolumes(ctx)
	cancel()
	listing := &driver.listing
	listing.mutex.Lock()
	defer listing.mutex.Unlock()
	call.volumes, call.err = volumes, listError
	// Closed under the lock, so that no caller sees this listing finished while the next one is still waiting to start.
	close(call.done)
	if next := listing.next; next != nil {
		listing.next = nil
		next.started = driver.now()
		listing.current = next
		go driver.runListing(next)
	}
}

// serverCache remembers servers a read proved to exist.
type serverCache struct {
	mutex sync.Mutex
	seen  map[string]time.Time
}

// requireServer reads the server unless a read younger than serverCacheTTL found it.
func (driver *Driver) requireServer(ctx context.Context, serverID string) error {
	cache := &driver.servers
	cache.mutex.Lock()
	seenAt, isSeen := cache.seen[serverID]
	cache.mutex.Unlock()
	if isSeen && driver.now().Sub(seenAt) < serverCacheTTL {
		return nil
	}
	if _, getError := driver.options.API.GetServer(ctx, serverID); getError != nil {
		return getError
	}
	now := driver.now()
	cache.mutex.Lock()
	defer cache.mutex.Unlock()
	for known, at := range cache.seen {
		if now.Sub(at) >= serverCacheTTL {
			delete(cache.seen, known)
		}
	}
	cache.seen[serverID] = now
	return nil
}

// serverQueues serialises the attaches and detaches of one server. The API runs one operation on a server at a time
// and answers 409 to the next; a pod that mounts three volumes made three attaches race, two of them were refused and
// went back to the attacher, which tries again only after a back-off that grows to minutes. Queued here, each starts
// the moment the one before it ends.
type serverQueues struct {
	mutex sync.Mutex
	slots map[string]*serverSlot
}

// serverSlot is one server's queue; users counts the calls holding or waiting for it, and the slot goes when none do.
type serverSlot struct {
	turn  chan struct{}
	users int
}

func (driver *Driver) queueOnServer(ctx context.Context, serverID string) (func(), error) {
	queues := &driver.serverQueues
	queues.mutex.Lock()
	slot, isKnown := queues.slots[serverID]
	if !isKnown {
		slot = &serverSlot{turn: make(chan struct{}, 1)}
		queues.slots[serverID] = slot
	}
	slot.users++
	queues.mutex.Unlock()
	leave := func() {
		queues.mutex.Lock()
		defer queues.mutex.Unlock()
		slot.users--
		if slot.users == 0 {
			delete(queues.slots, serverID)
		}
	}
	select {
	case slot.turn <- struct{}{}:
		return func() {
			<-slot.turn
			leave()
		}, nil
	case <-ctx.Done():
		leave()
		return nil, ctx.Err()
	}
}

// maximumServerConflicts is how many times one attach or detach waits for another operation on the server and asks
// again before the 409 is the answer.
const maximumServerConflicts = 10

// awaitServer waits for an operation the API is running on the server, if there is one, and reports whether it found
// one: the caller's attach or detach was refused because of it and can be asked again. When the active operations
// cannot be listed, it finds none, and the API's 409 is the caller's answer (FAILED_PRECONDITION, which the sidecar
// retries) rather than the list's error.
func (driver *Driver) awaitServer(ctx context.Context, serverID string) (bool, error) {
	operation, isBusy, listError := driver.watcher.ActiveOperationOnServer(ctx, serverID)
	if listError != nil {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		driver.logger.Debug("could not list the active operations to find what keeps the server busy", "server", serverID,
			"error", listError)
		return false, nil
	}
	if !isBusy {
		return false, nil
	}
	driver.logger.Info("the server is busy with another operation; waiting for it", "server", serverID,
		"operation", operation.ID, "kind", operation.Kind)
	if _, waitError := driver.watcher.Wait(ctx, operation); waitError != nil && ctx.Err() != nil {
		return false, waitError
	}
	return true, nil
}

// settleActiveOperation waits until no operation works on the storage, whatever it was (an attach or detach a
// timed-out call left running, a create, a resize), and returns the storage as it is then. A storage with no operation
// is returned as it is.
//
// The storage names its server when an attach starts and drops it when a detach starts, before the device is plugged
// in or released. So the storage is only trusted once its operation is over: when the wait for it ends any other way
// than with the operation's own outcome (the API could not be asked, or does not know the operation), that error is
// the answer and the sidecar calls again.
func (driver *Driver) settleActiveOperation(ctx context.Context, volume cloud.Volume) (cloud.Volume, error) {
	for volume.ActiveOperationID != "" {
		operationID := volume.ActiveOperationID
		_, waitError := driver.watcher.Wait(ctx, cloud.Operation{ID: operationID, Status: cloud.OperationStatusRunning})
		// A failed operation is over too, and one the API no longer knows left a stale reference: the storage is read
		// again either way.
		if waitError != nil && !errors.Is(waitError, cloud.ErrOperationFailed) && !cloud.IsNotFound(waitError) {
			return volume, fmt.Errorf("wait for operation %s on the storage: %w", operationID, waitError)
		}
		current, getError := driver.options.API.GetVolume(ctx, volume.ID)
		if getError != nil {
			return volume, getError
		}
		volume = current
		if current.ActiveOperationID == operationID {
			// That operation is over; a storage that still points at it lags behind it.
			break
		}
	}
	return volume, nil
}
