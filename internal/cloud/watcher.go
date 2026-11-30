package cloud

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"
)

// OperationWatcher waits for the API's operations with one poll for all of them. Every interval it lists the
// account's operations that are still pending or running (list_operations with active=true) and reads each watched
// operation that is no longer on that list once, to learn how it ended.
//
// The driver used to poll every operation it waited for on its own (get_operation every 2 s): forty volumes attaching
// at once were twenty requests a second, all from one credential. With the watcher the cost of waiting no longer
// grows with the number of waits: one list per interval and one read per operation that finished.
//
// An API without the list (404, 405 or 501) or a token that may not read it (403) is waited for with one read per
// watched operation and interval, as before.
//
// A failed list or read is a blip until maximumFailedRounds rounds in a row fail: then the waits end with the API's
// error, so a call does not sit out its whole deadline while the API cannot be asked.
type OperationWatcher struct {
	api      API
	interval time.Duration
	logger   *slog.Logger

	mutex   sync.Mutex
	watched map[string]*watchedOperation
	running bool
	perEach bool
	// failedLists counts the rounds in a row whose list failed.
	failedLists int
}

type watchedOperation struct {
	waiters int
	done    chan struct{}
	result  Operation
	err     error
	// failedReads counts the rounds in a row whose read of the operation failed.
	failedReads int
}

const (
	// roundTimeout bounds one round of reads.
	roundTimeout = 30 * time.Second
	// maximumFailedRounds is how many rounds in a row may fail before the waits end with the API's error.
	maximumFailedRounds = 5
)

// NewOperationWatcher builds a watcher that polls every interval (2 s when zero or less).
func NewOperationWatcher(api API, interval time.Duration, logger *slog.Logger) *OperationWatcher {
	if interval <= 0 {
		interval = 2 * time.Second
	}
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &OperationWatcher{api: api, interval: interval, logger: logger, watched: map[string]*watchedOperation{}}
}

// Wait returns once the operation finished: with no error when it succeeded, with ErrOperationFailed when it failed or
// was cancelled, with ctx's error when ctx ends first, and with the API's error when the API does not know the
// operation. A read that fails for another reason is tried again in the next round.
func (watcher *OperationWatcher) Wait(ctx context.Context, operation Operation) (Operation, error) {
	if operation.ID == "" {
		return operation, nil
	}
	if operation.IsFinished() {
		return finishedOperation(operation)
	}
	entry := watcher.watch(operation.ID)
	defer watcher.unwatch(operation.ID)
	select {
	case <-ctx.Done():
		return operation, ctx.Err()
	case <-entry.done:
		if entry.err != nil {
			return operation, entry.err
		}
		return finishedOperation(entry.result)
	}
}

// OperationHoldingServer lists the account's active operations now and returns one that has the server to itself
// (Operation.HoldsServer). The server's attaches and detaches are not among them: they run beside each other.
func (watcher *OperationWatcher) OperationHoldingServer(ctx context.Context, serverID string) (Operation, bool, error) {
	watcher.mutex.Lock()
	perEach := watcher.perEach
	watcher.mutex.Unlock()
	if perEach {
		return Operation{}, false, ErrListUnsupported
	}
	active, listError := watcher.api.ListActiveOperations(ctx)
	if listError != nil {
		return Operation{}, false, listError
	}
	for _, operation := range active {
		if operation.ServerID == serverID && operation.HoldsServer() {
			return operation, true, nil
		}
	}
	return Operation{}, false, nil
}

func finishedOperation(operation Operation) (Operation, error) {
	if operation.Status != OperationStatusSucceeded {
		return operation, fmt.Errorf("%w: operation %s %s at step %q: %s", ErrOperationFailed, operation.ID, operation.Status,
			operation.Step, operation.Error)
	}
	return operation, nil
}

func (watcher *OperationWatcher) watch(operationID string) *watchedOperation {
	watcher.mutex.Lock()
	defer watcher.mutex.Unlock()
	entry, isWatched := watcher.watched[operationID]
	if !isWatched {
		entry = &watchedOperation{done: make(chan struct{})}
		watcher.watched[operationID] = entry
	}
	entry.waiters++
	if !watcher.running {
		watcher.running = true
		go watcher.run()
	}
	return entry
}

func (watcher *OperationWatcher) unwatch(operationID string) {
	watcher.mutex.Lock()
	defer watcher.mutex.Unlock()
	entry, isWatched := watcher.watched[operationID]
	if !isWatched {
		return
	}
	entry.waiters--
	if entry.waiters <= 0 {
		delete(watcher.watched, operationID)
	}
}

// pending returns the operations someone waits for and no round has settled yet; the loop ends when there are none.
func (watcher *OperationWatcher) pending() []string {
	watcher.mutex.Lock()
	defer watcher.mutex.Unlock()
	identifiers := make([]string, 0, len(watcher.watched))
	for identifier, entry := range watcher.watched {
		select {
		case <-entry.done:
		default:
			identifiers = append(identifiers, identifier)
		}
	}
	if len(identifiers) == 0 {
		watcher.running = false
	}
	return identifiers
}

func (watcher *OperationWatcher) settle(operationID string, operation Operation, settleError error) {
	watcher.mutex.Lock()
	defer watcher.mutex.Unlock()
	entry, isWatched := watcher.watched[operationID]
	if !isWatched {
		return
	}
	select {
	case <-entry.done:
	default:
		entry.result, entry.err = operation, settleError
		close(entry.done)
	}
}

func (watcher *OperationWatcher) run() {
	timer := time.NewTimer(watcher.interval)
	defer timer.Stop()
	for {
		<-timer.C
		identifiers := watcher.pending()
		if len(identifiers) == 0 {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), roundTimeout)
		watcher.round(ctx, identifiers)
		cancel()
		timer.Reset(watcher.interval)
	}
}

// round settles every watched operation that finished.
func (watcher *OperationWatcher) round(ctx context.Context, identifiers []string) {
	toRead := identifiers
	watcher.mutex.Lock()
	perEach := watcher.perEach
	watcher.mutex.Unlock()
	if !perEach {
		active, listError := watcher.api.ListActiveOperations(ctx)
		switch {
		case listError == nil:
			isActive := make(map[string]bool, len(active))
			for _, operation := range active {
				isActive[operation.ID] = true
			}
			toRead = toRead[:0:0]
			for _, identifier := range identifiers {
				if !isActive[identifier] {
					toRead = append(toRead, identifier)
				}
			}
		case listUnsupported(listError):
			watcher.logger.Warn("the API does not list the account's operations for this token; each operation is polled on its own",
				"error", listError)
			watcher.mutex.Lock()
			watcher.perEach = true
			watcher.mutex.Unlock()
		default:
			// Nothing is learnt this round; a failed list says nothing about the operations.
			watcher.mutex.Lock()
			watcher.failedLists++
			giveUp := watcher.failedLists >= maximumFailedRounds
			if giveUp {
				// The waits that end here had their rounds; a wait that starts later gets rounds of its own.
				watcher.failedLists = 0
			}
			watcher.mutex.Unlock()
			if giveUp {
				for _, identifier := range identifiers {
					watcher.settle(identifier, Operation{ID: identifier}, fmt.Errorf("list the active operations: %w", listError))
				}
			}
			return
		}
		watcher.mutex.Lock()
		watcher.failedLists = 0
		watcher.mutex.Unlock()
	}
	for _, identifier := range toRead {
		// An operation that left the active list ended, or was not on it yet: one read tells which.
		operation, getError := watcher.api.GetOperation(ctx, identifier)
		switch {
		case IsNotFound(getError):
			watcher.settle(identifier, Operation{ID: identifier}, fmt.Errorf("get operation %s: %w", identifier, getError))
		case getError != nil:
			if watcher.failedRead(identifier) {
				watcher.settle(identifier, Operation{ID: identifier}, fmt.Errorf("get operation %s: %w", identifier, getError))
			}
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return
			}
		case operation.IsFinished():
			watcher.settle(identifier, operation, nil)
		}
	}
}

// failedRead counts a failed read of the operation and reports whether the waits for it should end.
func (watcher *OperationWatcher) failedRead(operationID string) bool {
	watcher.mutex.Lock()
	defer watcher.mutex.Unlock()
	entry, isWatched := watcher.watched[operationID]
	if !isWatched {
		return false
	}
	entry.failedReads++
	return entry.failedReads >= maximumFailedRounds
}

// ErrListUnsupported is OperationHoldingServer's answer when the API does not list the account's operations for this
// token.
var ErrListUnsupported = errors.New("the API does not list the account's operations for this token")

func listUnsupported(listError error) bool {
	switch StatusCode(listError) {
	case http.StatusNotFound, http.StatusMethodNotAllowed, http.StatusNotImplemented, http.StatusForbidden:
		return true
	}
	return false
}
