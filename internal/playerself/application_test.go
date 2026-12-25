package playerself

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"dont/internal/chatlogs"
	"dont/internal/configuration"
	"dont/internal/rooms"
	"dont/internal/runtimedriver"
	"dont/shared"
)

func TestApplicationGuardsAndRecovery(t *testing.T) {
	s, f := setup(t)
	activate(t, s, "a")
	if _, err := s.Apply("a", alice, "", ""); err != ErrUnbound {
		t.Fatal(err)
	}
	if _, err := s.Apply("a", alice, "not-a-game-id", ""); err != ErrInvalid {
		t.Fatal(err)
	}
	for _, reason := range []string{"in\nvalid", strings.Repeat("字", 161)} {
		if _, err := s.Apply("a", alice, "KU_NEW", reason); err != ErrInvalid {
			t.Fatal(err)
		}
	}
	a, err := s.Apply("a", alice, "KU_NEW", "Example request")
	if err != nil || a.Status != pending || a.Verified || f.writes != 0 {
		t.Fatal(a, err)
	}
	if repeated, err := s.Apply("a", alice, "KU_NEW", a.Reason); err != nil || repeated.ID != a.ID {
		t.Fatal(repeated, err)
	}
	if _, err := s.Apply("a", alice, "KU_OTHER", ""); err != ErrConflict {
		t.Fatal(err)
	}
	if st, err := s.Status("a", alice); err != nil || st.Binding != nil || st.Application == nil || st.Application.ID != a.ID {
		t.Fatal(st, err)
	}
	if _, err := s.Review(t.Context(), "b", a.ID, true); err != ErrNotFound {
		t.Fatal(err)
	}
	f.apply = func(req configuration.AccessUpdateRequest) error {
		if req.Confirmation != "" || req.ExpectedRevision != "original" || !slices.Equal(req.Admins, f.lists.Admins) ||
			!slices.Equal(req.Blocked, f.lists.Blocked) || !slices.Equal(req.Whitelist, []string{"KU_ORIGINAL", "KU_NEW"}) {
			t.Fatal("unexpected changed fields")
		}
		return &configuration.RevisionConflictError{}
	}
	if r, err := s.Review(t.Context(), "a", a.ID, true); err != ErrConflict || r.Status != pending {
		t.Fatal(r, err)
	}
	f.apply = func(configuration.AccessUpdateRequest) error { return context.DeadlineExceeded }
	if r, err := s.Review(t.Context(), "a", a.ID, true); err != ErrUncertain || r.Status != uncertain {
		t.Fatal(r, err)
	}
	if r, err := s.Review(t.Context(), "a", a.ID, true); err != ErrUncertain || r.Status != uncertain || f.writes != 2 {
		t.Fatal(r, err)
	}
	f.lists.Whitelist = append(f.lists.Whitelist, "KU_NEW")
	if r, err := s.Review(t.Context(), "a", a.ID, false); err != ErrUncertain || r.Status != uncertain {
		t.Fatal(r, err)
	}
	if r, err := s.Review(t.Context(), "a", a.ID, true); err != nil || r.Status != approved || f.writes != 2 {
		t.Fatal(r, err)
	}
	if _, err := s.Review(t.Context(), "a", a.ID, true); err != ErrConflict {
		t.Fatal(err)
	}
	if _, err := s.Apply("a", alice, "KU_NEW", ""); err != ErrRateLimited {
		t.Fatal(err)
	}
	f.now = f.now.Add(2 * time.Minute)
	b, err := s.Apply("a", alice, "KU_BLOCKED", "")
	if err != nil {
		t.Fatal(err)
	}
	if r, err := s.Review(t.Context(), "a", b.ID, true); err != ErrBlocked || r.Status != pending || f.writes != 2 {
		t.Fatal(r, err)
	}
	if _, err := s.Configure("a", false, true, 1); err != nil {
		t.Fatal(err)
	}
	if r, err := s.Review(t.Context(), "a", b.ID, false); err != nil || r.Status != rejected || f.writes != 2 {
		t.Fatal(r, err)
	}
}

func TestReconcileUncertainAfterUnlinkAndDisable(t *testing.T) {
	s, f := setup(t)
	activate(t, s, "a")
	b := bind(t, s, f, "a", alice, "KU_FIRST")
	a, err := s.Apply("a", alice, "", "")
	if err != nil {
		t.Fatal(err)
	}
	f.apply = func(configuration.AccessUpdateRequest) error {
		return fmt.Errorf("verification: %w", &configuration.FieldError{})
	}
	if r, err := s.Review(t.Context(), "a", a.ID, true); err != ErrUncertain || r.Status != uncertain {
		t.Fatal(r, err)
	}
	if err := s.Revoke("a", b.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Configure("a", false, true, 1); err != nil {
		t.Fatal(err)
	}
	if r, err := s.Review(t.Context(), "a", a.ID, true); err != ErrUncertain || r.Status != uncertain || f.writes != 1 {
		t.Fatal(r, err)
	}
	f.lists.Whitelist = append(f.lists.Whitelist, b.PlayerID)
	if r, err := s.Review(t.Context(), "a", a.ID, true); err != nil || r.Status != approved || f.writes != 1 {
		t.Fatal(r, err)
	}
}

func TestConcurrentReviewAndInterruptedPublish(t *testing.T) {
	s, f := setup(t)
	activate(t, s, "a")
	b := bind(t, s, f, "a", alice, "KU_FIRST")
	a, err := s.Apply("a", alice, "", "")
	if err != nil {
		t.Fatal(err)
	}
	started, done := make(chan struct{}), make(chan struct{})
	f.apply = func(req configuration.AccessUpdateRequest) error { close(started); <-done; return nil }
	errs := make(chan error, 1)
	go func() { _, err := s.Review(t.Context(), "a", a.ID, true); errs <- err }()
	<-started
	if _, err := s.Review(t.Context(), "a", a.ID, true); err != ErrBusy {
		t.Fatal(err)
	}
	if err := s.Revoke("a", b.ID); err != ErrBusy {
		t.Fatal(err)
	}
	if state, err := s.Status("a", alice); err != nil || state.Application == nil || state.Application.Status != processing {
		t.Fatal(state, err)
	}
	close(done)
	if err := <-errs; err != nil || f.writes != 1 {
		t.Fatal(err)
	}
	if err := s.Revoke("a", b.ID); err != nil {
		t.Fatal(err)
	}

	// A restart between dispatch and acknowledgement cannot replay the write.
	r, err := s.Apply("a", bob, "KU_OTHER", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.db.Table(s.requests).Where("id = ?", r.ID).UpdateColumn("status", processing).Error; err != nil {
		t.Fatal(err)
	}
	restarted, err := New(s.db, "fixture_", f, f, f)
	if err != nil {
		t.Fatal(err)
	}
	state, err := restarted.Status("a", bob)
	if err != nil || state.Application == nil || state.Application.Status != uncertain {
		t.Fatal(state, err)
	}
	if _, err := restarted.Review(t.Context(), "a", r.ID, true); err != ErrUncertain || f.writes != 1 {
		t.Fatal(err)
	}
	if row, err := restarted.Review(t.Context(), "a", r.ID, false); err != nil || row.Status != rejected {
		t.Fatal(row, err)
	}
}

func TestApprovalRechecksBindingAndBoundsRetention(t *testing.T) {
	s, f := setup(t)
	activate(t, s, "a")
	first, err := s.Apply("a", alice, "KU_NEW", "")
	if err != nil {
		t.Fatal(err)
	}
	bind(t, s, f, "a", bob, "KU_NEW")
	if _, err := s.Review(t.Context(), "a", first.ID, true); err != ErrConflict || f.writes != 0 {
		t.Fatal(err)
	}
	for n := 0; n < maxResolved+1; n++ {
		digest := fmt.Sprintf("%064x", n+1)
		f.now = f.now.Add(time.Second)
		req, err := s.Apply("a", digest, "KU_MANUAL", "")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Review(t.Context(), "a", req.ID, false); err != nil {
			t.Fatal(err)
		}
	}
	d, err := s.Dashboard("a")
	if err != nil || len(d.Applications) != maxResolved+1 {
		t.Fatal(len(d.Applications), err)
	}
	if state, err := s.Status("a", alice); err != nil || state.Application == nil || state.Application.ID != first.ID {
		t.Fatal(state, err)
	}
}

func TestReviewReconcilesInterruptedCommitWithoutRestart(t *testing.T) {
	s, f := setup(t)
	activate(t, s, "a")
	request, err := s.Apply("a", alice, "KU_NEW", "")
	if err != nil {
		t.Fatal(err)
	}
	// Simulate SQLite rejecting the final state change after a successful
	// publication. The next review must only observe, even without a restart.
	if err := s.db.Exec("CREATE TRIGGER fail_commit BEFORE UPDATE OF status ON " + s.requests + " WHEN NEW.status = 'approved' BEGIN SELECT RAISE(ABORT, 'commit failed'); END").Error; err != nil {
		t.Fatal(err)
	}
	if _, err := s.Review(t.Context(), "a", request.ID, true); err != ErrUncertain || f.writes != 1 {
		t.Fatal(err)
	}
	if err := s.db.Exec("DROP TRIGGER fail_commit").Error; err != nil {
		t.Fatal(err)
	}
	if r, err := s.Review(t.Context(), "a", request.ID, false); err != ErrUncertain || r.Status != uncertain || f.writes != 1 {
		t.Fatal(r, err)
	}
	if r, err := s.Review(t.Context(), "a", request.ID, true); err != nil || r.Status != approved || f.writes != 1 {
		t.Fatal(r, err)
	}
}

// The real configuration service compares all placements and publishes a
// single whitelist delta. No other file may be changed.
type accessRuntime struct {
	*fixture
	configuration.BackupCreator
	t                   *testing.T
	files               []shared.RuntimeConfigurationFile
	reads, publications int
	offline             bool
	caveFiles           []shared.RuntimeConfigurationFile
	partial             bool
	publishErr          error
}

func (r *accessRuntime) World(_ string, id string) (rooms.World, error) {
	return rooms.World{ID: id, IsMaster: id == "surface"}, nil
}
func (r *accessRuntime) Worlds(string) ([]rooms.World, error) {
	return []rooms.World{{ID: "cave"}, {ID: "surface", IsMaster: true}}, nil
}
func (r *accessRuntime) ReadConfiguration(_ context.Context, room, world, scope string) (runtimedriver.ConfigurationSnapshot, error) {
	r.reads++
	if room != "a" || (world != "surface" && world != "cave") || scope != string(configuration.PublicationShared) {
		r.t.Fatal("wrong placement")
	}
	files := r.files
	if world == "cave" {
		if r.offline {
			return runtimedriver.ConfigurationSnapshot{}, errors.New("offline")
		}
		files = r.caveFiles
	}
	return runtimedriver.ConfigurationSnapshot{Target: runtimedriver.Target{TargetID: "agent:" + world, RoomID: room, WorldID: world}, Result: shared.RuntimeConfigurationResult{Complete: true, Files: files}}, nil
}

func setWhitelist(files []shared.RuntimeConfigurationFile, data string) {
	for i := range files {
		if files[i].Name == "whitelist.txt" {
			files[i].Data = []byte(data)
		}
	}
}

func (r *accessRuntime) Publish(_ context.Context, req configuration.PublicationRequest) (configuration.PublicationResult, error) {
	r.publications++
	if req.RoomID != "a" || !req.IncludeLocal || req.Scope != configuration.PublicationShared || !slices.Equal(req.Files, []string{"whitelist.txt"}) ||
		len(req.Payload) != 1 || req.Payload[0].Name != "whitelist.txt" || string(req.Payload[0].Data) != "KU_NEW\nKU_ORIGINAL\n" {
		r.t.Fatal("expected only the shared whitelist")
	}
	setWhitelist(r.files, string(req.Payload[0].Data))
	if r.partial {
		return configuration.PublicationResult{PublishedCount: 1}, r.publishErr
	}
	setWhitelist(r.caveFiles, string(req.Payload[0].Data))
	return configuration.PublicationResult{PublishedCount: 2}, nil
}

func TestApprovalUsesLocalOrAppliedPlacement(t *testing.T) {
	for _, mode := range []string{"local", "split", "offline"} {
		t.Run(mode, func(t *testing.T) {
			s, f := setup(t)
			root := t.TempDir()
			dir := filepath.Join(root, "Demo")
			if err := os.Mkdir(dir, 0700); err != nil {
				t.Fatal(err)
			}
			runtime := &accessRuntime{fixture: f, t: t, offline: mode == "offline"}
			files := map[string]string{"adminlist.txt": "KU_ADMIN\n", "blocklist.txt": "KU_BLOCKED\n", "whitelist.txt": "KU_ORIGINAL\n"}
			for name, original := range files {
				runtime.files = append(runtime.files, shared.RuntimeConfigurationFile{Name: name, Exists: true, Data: []byte(original), Mode: 0600})
				if err := os.WriteFile(filepath.Join(dir, name), []byte(original), 0600); err != nil {
					t.Fatal(err)
				}
			}
			runtime.caveFiles = slices.Clone(runtime.files)
			// Equivalent CRLF files may have a different byte revision. Apply
			// must still use the Master's revision, even when Caves sorts first.
			setWhitelist(runtime.caveFiles, "KU_ORIGINAL\r\n")
			access, err := configuration.NewService(root, runtime, runtime)
			if err != nil {
				t.Fatal(err)
			}
			if mode != "local" {
				if err := access.ConfigureReader(runtime); err != nil {
					t.Fatal(err)
				}
				if err := access.ConfigurePublisher(runtime); err != nil {
					t.Fatal(err)
				}
			}
			s.ConfigureSources(f, access, runtime)
			activate(t, s, "a")
			r, err := s.Apply("a", bob, "KU_NEW", "")
			if err != nil {
				t.Fatal(err)
			}
			decision, err := s.Review(t.Context(), "a", r.ID, true)
			if mode == "offline" {
				if err != ErrUnavailable || decision.Status != pending || runtime.publications != 0 {
					t.Fatal(decision, err)
				}
			} else if err != nil || decision.Status != approved {
				t.Fatal(decision, err)
			}
			if mode == "split" && (runtime.publications != 1 || runtime.reads < 2) {
				t.Fatal("missing remote checks")
			}
			if mode == "local" {
				files["whitelist.txt"] = "KU_NEW\nKU_ORIGINAL\n"
			}
			for name, want := range files {
				if got, err := os.ReadFile(filepath.Join(dir, name)); err != nil || string(got) != want {
					t.Fatal("unexpected local change", name, err)
				}
			}
		})
	}
}

func TestApprovalNeverSettlesFromOnePlacement(t *testing.T) {
	for _, mode := range []string{"master-only", "caves-only", "partial-write", "partial-receipt"} {
		t.Run(mode, func(t *testing.T) {
			s, f := setup(t)
			r := &accessRuntime{fixture: f, t: t, files: []shared.RuntimeConfigurationFile{
				{Name: "adminlist.txt"}, {Name: "blocklist.txt"},
				{Name: "whitelist.txt", Exists: true, Mode: 0600, Data: []byte("KU_ORIGINAL\n")},
			}}
			r.caveFiles = slices.Clone(r.files)
			const present = "KU_NEW\nKU_ORIGINAL\n"
			switch mode {
			case "master-only":
				setWhitelist(r.files, present)
			case "caves-only":
				setWhitelist(r.caveFiles, present)
			case "partial-write":
				r.partial, r.publishErr = true, context.DeadlineExceeded
			case "partial-receipt":
				r.partial = true
			}
			access, err := configuration.NewService(t.TempDir(), r, r)
			if err != nil {
				t.Fatal(err)
			}
			if err := access.ConfigureReader(r); err != nil {
				t.Fatal(err)
			}
			if err := access.ConfigurePublisher(r); err != nil {
				t.Fatal(err)
			}
			s.ConfigureSources(f, access, r)
			activate(t, s, "a")
			request, err := s.Apply("a", alice, "KU_NEW", "")
			if err != nil {
				t.Fatal(err)
			}
			decision, err := s.Review(t.Context(), "a", request.ID, true)
			if !r.partial {
				if err != ErrUnavailable || decision.Status != pending || r.publications != 0 {
					t.Fatal(decision, err, r.publications)
				}
			} else {
				if err != ErrUncertain || decision.Status != uncertain || r.publications != 1 {
					t.Fatal(decision, err, r.publications)
				}
				for _, offline := range []bool{false, true} {
					r.offline = offline
					for _, approve := range []bool{true, false} {
						decision, err = s.Review(t.Context(), "a", request.ID, approve)
						if err != ErrUncertain || decision.Status != uncertain || r.publications != 1 {
							t.Fatal(decision, err, r.publications)
						}
					}
				}
			}
			r.offline = false
			setWhitelist(r.files, present)
			setWhitelist(r.caveFiles, present)
			writes := r.publications
			if v, err := s.Review(t.Context(), "a", request.ID, true); err != nil || v.Status != approved || r.publications != writes {
				t.Fatal(v, err, r.publications)
			}
		})
	}
}

func TestRoomEpochInvalidatesInFlightChallenge(t *testing.T) {
	s, f := setup(t)
	activate(t, s, "a")
	c := issue(t, s, "a", alice)
	f.chat.Items = []chatlogs.Entry{say("KU_FIRST", c.Code)}
	f.chatRead = func() {
		if _, err := s.Configure("a", false, true, 1); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Configure("a", true, true, 2); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.Verify(t.Context(), "a", alice); err != ErrConflict {
		t.Fatal(err)
	}
}
