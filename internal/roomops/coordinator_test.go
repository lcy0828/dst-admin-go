package roomops

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"dont/internal/operationprogress"
)

func TestAcquireSerializesRoomOperationsAndAllowsNestedLease(t *testing.T) {
	ctx, release, err := Acquire(context.Background(), "room-one")
	if err != nil {
		t.Fatal(err)
	}
	defer release()

	_, nestedRelease, err := Acquire(ctx, "room-one")
	if err != nil {
		t.Fatal(err)
	}
	nestedRelease()

	acquired := make(chan struct{})
	go func() {
		_, nextRelease, acquireErr := Acquire(context.Background(), "room-one")
		if acquireErr == nil {
			close(acquired)
			nextRelease()
		}
	}()
	select {
	case <-acquired:
		t.Fatal("second operation acquired the same room before release")
	case <-time.After(20 * time.Millisecond):
	}
	release()
	select {
	case <-acquired:
	case <-time.After(time.Second):
		t.Fatal("second operation did not acquire the room after release")
	}
}

func TestTryAcquireDefersBusyRoomWithoutLeakingReferences(t *testing.T) {
	const roomID = "room-try-acquire"
	ctx, release, err := TryAcquire(nil, roomID)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	_, nestedRelease, err := TryAcquire(ctx, roomID)
	if err != nil {
		t.Fatal(err)
	}
	nestedRelease()
	for i := 0; i < 100; i++ {
		if _, _, err := TryAcquire(context.Background(), roomID); !errors.Is(err, ErrBusy) {
			t.Fatalf("busy room: %v", err)
		}
	}
	// Reentrant acquisition must not hide caller cancellation either.
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, err := TryAcquire(canceled, roomID); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled nested attempt: %v", err)
	}
	release()
	_, nextRelease, err := TryAcquire(context.Background(), roomID)
	if err != nil {
		t.Fatalf("room stayed busy after release: %v", err)
	}
	nextRelease()
	shared.mu.Lock()
	_, retained := shared.locks[roomID]
	shared.mu.Unlock()
	if retained {
		t.Fatal("completed and busy attempts leaked the room lock")
	}
}

func TestTryAcquireCanceledFreeRoomDoesNotAcquire(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := TryAcquire(ctx, "room-try-canceled"); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled acquisition: %v", err)
	}
}

func TestAcquireHonorsCancellation(t *testing.T) {
	_, release, err := Acquire(context.Background(), "room-cancel")
	if err != nil {
		t.Fatal(err)
	}
	defer release()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := Acquire(ctx, "room-cancel"); err == nil {
		t.Fatal("canceled acquisition unexpectedly succeeded")
	}
}

func TestAcquireReportsBlockingJobAndTimesOut(t *testing.T) {
	const roomID = "room-wait-timeout"
	_, release, err := Acquire(WithJob(context.Background(), "blocking-job", "mod.update.check"), roomID)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	var update operationprogress.Update
	ctx := operationprogress.WithReporter(context.Background(), func(value operationprogress.Update) { update = value })
	if _, _, err := acquire(ctx, roomID, 5*time.Millisecond); !errors.Is(err, ErrBusy) {
		t.Fatalf("expected busy error, got %v", err)
	}
	if update.Stage != operationprogress.StageRoomWaiting || !strings.Contains(update.Message, "blocking-job") {
		t.Fatalf("unexpected wait progress: %+v", update)
	}
	release()
	_, free, err := TryAcquire(context.Background(), roomID)
	if err != nil {
		t.Fatal(err)
	}
	free()
}

func TestAcquireManyAllowsNestedAccessToEveryLeasedRoom(t *testing.T) {
	ctx, release, err := AcquireMany(context.Background(), []string{"room-b", "room-a", "room-b"})
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	for _, roomID := range []string{"room-a", "room-b"} {
		_, nestedRelease, err := Acquire(ctx, roomID)
		if err != nil {
			t.Fatal(err)
		}
		nestedRelease()
	}
}
