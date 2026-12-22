package roomshare

import (
	"context"
	"testing"

	"dont/internal/dstruntime"
)

type pendingReader struct{ *fixture }

func (r pendingReader) ReadCurrentWorldState(context.Context, string, string) (dstruntime.CurrentWorldState, error) {
	return r.state, dstruntime.ErrWorldStatePending
}

func TestPendingTelemetryOnlyShowsStartingForStartingRuntime(t *testing.T) {
	s, f := setup(t)
	s.reader = pendingReader{f}
	for _, test := range []struct{ state, want string }{
		{"running", "unknown"},
		{"starting", "starting"},
	} {
		f.state.Runtime.State = test.state
		result := s.collect(t.Context(), f.room.ID)
		if result.Status != test.want || result.Day != nil || result.Online != nil || result.Season != "" {
			t.Fatalf("pending telemetry for %s yielded %s or stale statistics", test.state, result.Status)
		}
	}
}

func TestSummaryRejectsMultilineProfileName(t *testing.T) {
	s, f := setup(t)
	f.room.Name = "Camp\ncluster_password=synthetic"
	if result := s.collect(t.Context(), f.room.ID); result.Name != "" {
		t.Fatal("multiline name reached the public summary")
	}
}
