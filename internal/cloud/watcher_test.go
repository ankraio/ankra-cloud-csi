package cloud_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/ankraio/ankra-cloud-csi/internal/cloud"
	"github.com/ankraio/ankra-cloud-csi/internal/cloud/cloudfake"
)

func running(identifier string) cloud.Operation {
	return cloud.Operation{ID: identifier, Status: cloud.OperationStatusRunning}
}

func TestOneListAnswersForEveryWaitAndEachFinishedOperationIsReadOnce(t *testing.T) {
	api := cloudfake.New()
	watcher := cloud.NewOperationWatcher(api, 2*time.Millisecond, nil)
	const waits = 20
	results := make(chan error, waits)
	for index := range waits {
		operation := running(fmt.Sprintf("op-%02d", index))
		api.SetOperation(operation)
		go func() {
			_, waitError := watcher.Wait(context.Background(), operation)
			results <- waitError
		}()
	}
	time.Sleep(40 * time.Millisecond)
	if reads := api.Calls("GetOperation"); reads != 0 {
		t.Fatalf("%d operation reads while every operation was still on the active list, want none", reads)
	}
	if lists := api.Calls("ListActiveOperations"); lists == 0 {
		t.Fatal("no list of the active operations while twenty operations were waited for")
	}
	for index := range waits {
		operation := running(fmt.Sprintf("op-%02d", index))
		operation.Status = cloud.OperationStatusSucceeded
		if index == 7 {
			operation.Status, operation.Error = cloud.OperationStatusFailed, "the disk could not be plugged"
		}
		api.SetOperation(operation)
	}
	failures := 0
	for range waits {
		select {
		case waitError := <-results:
			if waitError != nil {
				if !errors.Is(waitError, cloud.ErrOperationFailed) {
					t.Fatalf("Wait: %v", waitError)
				}
				failures++
			}
		case <-time.After(5 * time.Second):
			t.Fatal("a wait did not end after its operation finished")
		}
	}
	if failures != 1 {
		t.Fatalf("%d failed waits, want the one failed operation", failures)
	}
	if reads := api.Calls("GetOperation"); reads != waits {
		t.Fatalf("%d operation reads for %d finished operations, want one each", reads, waits)
	}
}

func TestWaitReadsEachOperationWhenTheAPIDoesNotListThem(t *testing.T) {
	api := cloudfake.New()
	api.FailWith("ListActiveOperations", http.StatusNotFound)
	watcher := cloud.NewOperationWatcher(api, time.Millisecond, nil)
	operation := running("op-1")
	api.SetOperation(operation)
	done := make(chan error, 1)
	waited := operation
	go func() {
		_, waitError := watcher.Wait(context.Background(), waited)
		done <- waitError
	}()
	time.Sleep(10 * time.Millisecond)
	operation.Status = cloud.OperationStatusSucceeded
	api.SetOperation(operation)
	select {
	case waitError := <-done:
		if waitError != nil {
			t.Fatalf("Wait: %v", waitError)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the wait did not end")
	}
	if api.Calls("GetOperation") == 0 {
		t.Fatal("the operation was never read")
	}
}

func TestWaitKeepsWaitingThroughAFailedList(t *testing.T) {
	api := cloudfake.New()
	api.FailWith("ListActiveOperations", http.StatusBadGateway)
	// Two or three failed rounds in 10 ms, fewer than the rounds that end a wait.
	watcher := cloud.NewOperationWatcher(api, 4*time.Millisecond, nil)
	operation := running("op-1")
	api.SetOperation(operation)
	done := make(chan error, 1)
	waited := operation
	go func() {
		_, waitError := watcher.Wait(context.Background(), waited)
		done <- waitError
	}()
	time.Sleep(10 * time.Millisecond)
	select {
	case waitError := <-done:
		t.Fatalf("the wait ended while the API could not be asked: %v", waitError)
	default:
	}
	api.FailWith("ListActiveOperations", 0)
	operation.Status = cloud.OperationStatusSucceeded
	api.SetOperation(operation)
	if waitError := <-done; waitError != nil {
		t.Fatalf("Wait: %v", waitError)
	}
}

func TestWaitEndsWithTheCallersContext(t *testing.T) {
	api := cloudfake.New()
	watcher := cloud.NewOperationWatcher(api, time.Millisecond, nil)
	operation := running("op-1")
	api.SetOperation(operation)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, waitError := watcher.Wait(ctx, operation); !errors.Is(waitError, context.DeadlineExceeded) {
		t.Fatalf("Wait: %v, want the context's deadline", waitError)
	}
}

func TestWaitForAnOperationTheAPIDoesNotKnowFails(t *testing.T) {
	watcher := cloud.NewOperationWatcher(cloudfake.New(), time.Millisecond, nil)
	if _, waitError := watcher.Wait(context.Background(), running("op-gone")); !cloud.IsNotFound(waitError) {
		t.Fatalf("Wait: %v, want the API's 404", waitError)
	}
}

func TestWaitForAFinishedOperationAsksNothing(t *testing.T) {
	api := cloudfake.New()
	watcher := cloud.NewOperationWatcher(api, time.Millisecond, nil)
	if _, waitError := watcher.Wait(context.Background(), cloud.Operation{ID: "op-1", Status: cloud.OperationStatusSucceeded}); waitError != nil {
		t.Fatalf("Wait: %v", waitError)
	}
	failed, failedError := watcher.Wait(context.Background(), cloud.Operation{ID: "op-2", Status: cloud.OperationStatusFailed, Error: "boom"})
	if !errors.Is(failedError, cloud.ErrOperationFailed) || failed.Error != "boom" {
		t.Fatalf("failed operation: %v", failedError)
	}
	if _, noneError := watcher.Wait(context.Background(), cloud.Operation{}); noneError != nil {
		t.Fatalf("no operation: %v", noneError)
	}
	if api.Calls("ListActiveOperations")+api.Calls("GetOperation") != 0 {
		t.Fatal("a finished operation was polled")
	}
}

func TestWaitEndsWithTheAPIErrorWhenTheAPIKeepsFailing(t *testing.T) {
	for _, method := range []string{"ListActiveOperations", "GetOperation"} {
		t.Run(method, func(t *testing.T) {
			api := cloudfake.New()
			api.FailWith(method, http.StatusBadGateway)
			if method == "GetOperation" {
				api.FailWith("ListActiveOperations", http.StatusNotFound)
			}
			watcher := cloud.NewOperationWatcher(api, time.Millisecond, nil)
			operation := running("op-1")
			api.SetOperation(operation)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_, waitError := watcher.Wait(ctx, operation)
			if cloud.StatusCode(waitError) != http.StatusBadGateway {
				t.Fatalf("Wait: %v, want the API's 502 once the rounds kept failing", waitError)
			}
		})
	}
}

func TestAWaitAfterTheWatcherGaveUpGetsRoundsOfItsOwn(t *testing.T) {
	api := cloudfake.New()
	api.FailWith("ListActiveOperations", http.StatusBadGateway)
	watcher := cloud.NewOperationWatcher(api, time.Millisecond, nil)
	first := running("op-first")
	api.SetOperation(first)
	if _, waitError := watcher.Wait(context.Background(), first); waitError == nil {
		t.Fatal("the first wait ended without an error while every list failed")
	}
	afterFirst := api.Calls("ListActiveOperations")
	second := running("op-second")
	api.SetOperation(second)
	if _, waitError := watcher.Wait(context.Background(), second); waitError == nil {
		t.Fatal("the second wait ended without an error while every list failed")
	}
	if rounds := api.Calls("ListActiveOperations") - afterFirst; rounds < 5 {
		t.Fatalf("the second wait gave up after %d failed lists, want five of its own", rounds)
	}
}
