package roomprotection

import (
	"context"
	"errors"
	"testing"
	"time"

	"dont/internal/console"
	"dont/internal/dstruntime"
)

type receiptSource struct {
	err   error
	calls int
}

func (*receiptSource) Send(context.Context, string, string, string) error {
	panic("unexpected legacy command")
}
func (r *receiptSource) ExecuteCommand(_ context.Context, _, _ string, req dstruntime.CommandRequest) (dstruntime.CommandReceipt, error) {
	r.calls++
	if req.Action != "console.execute" {
		panic("protection must not probe")
	}
	if r.err != nil {
		return dstruntime.CommandReceipt{}, errors.Join(dstruntime.ErrRuntimeCommandUnconfirmed, dstruntime.ErrRuntimeResultAbsent, r.err)
	}
	return dstruntime.CommandReceipt{RequestID: req.RequestID, Action: req.Action, OK: false, Code: "COMMAND_EXECUTION_FAILED", CompletedAt: time.Now().UTC()}, nil
}

func TestProtectionConsoleTimeoutUsesExistingReceiptPath(t *testing.T) {
	f := newFixture(t)
	f.setup(Settings{Alerts: true})
	store := console.NewStore(f.db, "p_")
	if err := store.Migrate(); err != nil {
		t.Fatal(err)
	}
	store.ConfigureObserver(f.service.Command)
	src := &receiptSource{}
	s, err := console.NewService(f.catalog, src, store, src)
	if err != nil {
		t.Fatal(err)
	}
	run := func(world string, cause error) {
		t.Helper()
		src.err = cause
		before := src.calls
		out, err := s.Execute(context.Background(), "r", world, console.ExecuteRequest{CommandID: "world_info"})
		if err != nil || src.calls != before+1 || out.ReceiptTimedOut || cause != nil && out.Status != console.RunUncertain {
			t.Fatalf("unexpected execution %+v %v calls=%d", out, err, src.calls-before)
		}
	}
	run("Master", context.Canceled)
	run("Master", context.Canceled)
	run("Master", errors.New("artifact unavailable"))
	run("Master", context.DeadlineExceeded)
	run("Caves", context.DeadlineExceeded)
	if len(f.notices) != 0 {
		t.Fatalf("mixed unrelated outcomes: %+v", f.notices)
	}
	run("Master", context.DeadlineExceeded)
	if len(f.notices) != 1 || f.notices[0].Code != "console_unresponsive" || f.notices[0].WorldID != "Master" {
		t.Fatal(f.notices)
	}
	run("Master", nil) // An explicit rejection is also evidence of a responsive console.
	if len(f.notices) != 2 || f.notices[1].Severity != "info" {
		t.Fatalf("response did not clear alert: %+v", f.notices)
	}
}

func TestProtectionConsoleRequiresIndependentRecentTimeouts(t *testing.T) {
	f := newFixture(t)
	f.setup(Settings{Alerts: true})
	r := console.Run{RoomID: "r", WorldID: "Master", ID: "one", CreatedAt: f.now, Status: console.RunUncertain, TransportOutcome: "sent", ExecutionOutcome: "unknown", MayHaveExecuted: true, ReceiptTimedOut: true}
	f.service.Command(r)
	f.service.Command(r)
	r.ID, r.CreatedAt = "two", f.now.Add(6*time.Minute)
	f.service.Command(r)
	r.ID, r.CreatedAt = "late", f.now.Add(time.Minute)
	f.service.Command(r)
	if len(f.notices) != 0 {
		t.Fatal(f.notices)
	}
	r.ID, r.CreatedAt = "three", f.now.Add(7*time.Minute)
	f.service.Command(r)
	f.service.Command(r)
	old := console.Run{RoomID: "r", WorldID: "Master", ID: r.ID, CreatedAt: r.CreatedAt, Status: console.RunSucceeded}
	r.ID, r.CreatedAt = "four", f.now.Add(8*time.Minute)
	f.service.Command(r)
	if len(f.notices) != 1 {
		t.Fatal(f.notices)
	}
	f.service.Command(old)
	if len(f.notices) != 1 {
		t.Fatal("old receipt cleared a newer alert")
	}
	observed := f.now.Add(9 * time.Minute)
	f.service.Command(console.Run{RoomID: "r", WorldID: "Master", ID: "five", CreatedAt: observed, ObservedAt: &observed, Status: console.RunUncertain, RecoveryOutcome: "succeeded"})
	if len(f.notices) != 2 || f.notices[1].Severity != "info" {
		t.Fatal(f.notices)
	}
}
