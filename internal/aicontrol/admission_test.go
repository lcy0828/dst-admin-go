package aicontrol

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func waitFor(t *testing.T, what string, done func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !done() {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for", what)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestToolAdmissionQueuesBurstsWithoutRaisingConcurrency(t *testing.T) {
	release := make(chan struct{})
	var running, peak atomic.Int32
	s, _ := fixture(t, backendFunc(func(context.Context, string, Arguments, string) (json.RawMessage, error) {
		now := running.Add(1)
		for old := peak.Load(); now > old && !peak.CompareAndSwap(old, now); old = peak.Load() {
		}
		<-release
		running.Add(-1)
		return json.RawMessage(`{"ok":true}`), nil
	}))
	s.admission = 5 * time.Second
	results := make(chan error, 4)
	for i := 0; i < 4; i++ {
		go func() {
			_, err := s.Invoke(context.Background(), principal(), "room_status", json.RawMessage(`{"roomId":"room-a"}`))
			results <- err
		}()
	}
	waitFor(t, "two running reads", func() bool { return running.Load() == 2 })
	close(release)
	for i := 0; i < 4; i++ {
		if err := <-results; err != nil {
			t.Fatal("queued burst was rejected", err)
		}
	}
	if peak.Load() != 2 {
		t.Fatal("execution concurrency changed", peak.Load())
	}
}

func TestToolAdmissionRejectsSustainedSaturationBeforeReserving(t *testing.T) {
	s, store := fixture(t, nil)
	s.admission = 40 * time.Millisecond
	s.toolSlots <- struct{}{}
	s.toolSlots <- struct{}{}
	started := time.Now()
	if _, err := s.Invoke(context.Background(), principal(), "room_control", mutation("saturated-write")); !errors.Is(err, ErrBusy) {
		t.Fatal(err)
	}
	if waited := time.Since(started); waited < s.admission {
		t.Fatal("rejected without queueing", waited)
	}
	// A caller that gives up stops queueing; it is never dispatched later.
	s.admission = 5 * time.Second
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := s.Invoke(ctx, principal(), "room_control", mutation("abandoned-write")); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	var count int
	store.db.Table(store.callTable).Count(&count)
	if count != 0 {
		t.Fatal("rejected call reserved a record", count)
	}
}

func TestQueuedDuplicateMutationReturnsOriginalWithoutSecondDispatch(t *testing.T) {
	hold := make(chan struct{})
	var saves atomic.Int32
	s, _ := fixture(t, backendFunc(func(_ context.Context, name string, _ Arguments, _ string) (json.RawMessage, error) {
		if name == "room_status" {
			<-hold
			return json.RawMessage(`{"ok":true}`), nil
		}
		saves.Add(1)
		return json.RawMessage(`{"id":"job-1"}`), nil
	}))
	s.admission = 5 * time.Second
	var readers sync.WaitGroup
	for i := 0; i < 2; i++ {
		readers.Add(1)
		go func() {
			defer readers.Done()
			_, _ = s.Invoke(context.Background(), principal(), "room_status", json.RawMessage(`{"roomId":"room-a"}`))
		}()
	}
	waitFor(t, "saturated slots", func() bool { return len(s.toolSlots) == 2 })
	results := make(chan Invocation, 2)
	for i := 0; i < 2; i++ {
		go func() {
			value, err := s.Invoke(context.Background(), principal(), "room_control", mutation("queued-duplicate"))
			if err != nil {
				t.Error(err)
			}
			results <- value
		}()
	}
	time.Sleep(50 * time.Millisecond) // both copies queue behind the readers
	close(hold)
	first, second := <-results, <-results
	readers.Wait()
	if saves.Load() != 1 || first.CallID == "" || first.CallID != second.CallID {
		t.Fatal("duplicate dispatched or lost its original", saves.Load(), first.CallID, second.CallID)
	}
}
