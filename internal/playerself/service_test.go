package playerself

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"dont/internal/chatlogs"
	"dont/internal/configuration"
	"dont/internal/logstream"
	"dont/internal/rooms"
	"github.com/jinzhu/gorm"
	_ "github.com/mattn/go-sqlite3"
)

var alice, bob = strings.Repeat("a", 64), strings.Repeat("b", 64)

type fixture struct {
	now      time.Time
	chat     chatlogs.List
	chatRead func()
	lists    configuration.AccessLists
	apply    func(configuration.AccessUpdateRequest) error
	writes   int
}

func (f *fixture) Room(room string) (rooms.Room, error) {
	return rooms.Room{ID: room, Name: "Demo", Managed: true, DirectoryName: "Demo", WorldCount: 2}, nil
}

func (f *fixture) List(_ context.Context, _ string, filter chatlogs.Filter) (chatlogs.List, error) {
	if f.chatRead != nil {
		f.chatRead()
	}
	if filter.Kind != chatlogs.KindSay || filter.Query == "" || filter.Limit != 50 {
		return chatlogs.List{}, errors.New("unbounded chat request")
	}
	return f.chat, nil
}

func (f *fixture) ConsistentAccessListsContext(context.Context, string) (configuration.AccessLists, error) {
	return f.lists, nil
}

func (f *fixture) ApplyAccess(_ context.Context, _ string, _ string, req configuration.AccessUpdateRequest) (configuration.ApplyResult, error) {
	f.writes++
	if f.apply != nil {
		if err := f.apply(req); err != nil {
			return configuration.ApplyResult{}, err
		}
	}
	f.lists.Whitelist, f.lists.Revision = req.Whitelist, "new"
	return configuration.ApplyResult{Revision: "new", Sync: configuration.SyncState{Status: "synced", ObservedRevision: "new"}}, nil
}

func setup(t *testing.T) (*Service, *fixture) {
	t.Helper()
	db, err := gorm.Open("sqlite3", filepath.Join(t.TempDir(), "self.db"))
	if err != nil {
		t.Fatal(err)
	}
	db.DB().SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	f := &fixture{now: time.Now().UTC().Truncate(time.Second), lists: configuration.AccessLists{Revision: "original", Admins: []string{"KU_ADMIN"}, Blocked: []string{"KU_BLOCKED"}, Whitelist: []string{"KU_ORIGINAL"}}}
	s, err := New(db, "fixture_", nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	s.ConfigureSources(f, f, f)
	s.now = func() time.Time { return f.now }
	return s, f
}

func activate(t *testing.T, s *Service, room string) {
	t.Helper()
	saved, err := s.Configure(room, true, true, 0)
	if err != nil || saved.Revision != 1 || !saved.Enabled || !saved.SelfOnly {
		t.Fatal(saved, err)
	}
}

func issue(t *testing.T, s *Service, room, actor string) Challenge {
	t.Helper()
	v, err := s.Challenge(room, actor)
	if err != nil || !regexp.MustCompile(`^DSTB-[A-F0-9]{16}$`).MatchString(v.Code) || v.ExpiresAt.Sub(s.now()) != 5*time.Minute {
		t.Fatal("challenge not issued", err)
	}
	return v
}

func say(id, code string) chatlogs.Entry {
	return chatlogs.Entry{Kind: chatlogs.KindSay, PlayerID: id, PlayerName: "Demo", Content: code}
}

func bind(t *testing.T, s *Service, f *fixture, room, actor, id string) Binding {
	t.Helper()
	c := issue(t, s, room, actor)
	f.chat = chatlogs.List{Items: []chatlogs.Entry{say(id, c.Code), say(id, c.Code)}}
	b, err := s.Verify(t.Context(), room, actor)
	if err != nil || b.ID == "" || b.PlayerID != id {
		t.Fatal(b, err)
	}
	return b
}

func TestPrivateCodeAndRoomOwnership(t *testing.T) {
	s, f := setup(t)
	if _, err := New(s.db, "unsafe;", nil, nil, nil); err != ErrInvalid {
		t.Fatal(err)
	}
	if d, err := s.Dashboard("a"); err != nil || d.Settings.Enabled || !d.Settings.SelfOnly || d.Settings.Revision != 0 || d.Bindings == nil || d.Applications == nil {
		t.Fatal(d, err)
	}
	if _, err := s.Challenge("a", alice); err != ErrDisabled {
		t.Fatal(err)
	}
	if _, ids, err := s.RoomPolicies(); err != nil || ids == nil || len(ids) != 0 {
		t.Fatal(ids, err)
	}
	if _, err := s.Apply("a", alice, "KU_EXAMPLE", ""); err != ErrDisabled {
		t.Fatal(err)
	}
	activate(t, s, "a")
	if _, err := s.Configure("a", true, false, 0); err != ErrConflict {
		t.Fatal(err)
	}
	if _, err := s.Configure("b", true, false, 0); err != nil {
		t.Fatal(err)
	}
	if enabled, got, err := s.RoomPolicies(); err != nil || !slices.Equal(enabled, []string{"a", "b"}) || !slices.Equal(got, []string{"a"}) {
		t.Fatal(got, err)
	}
	if _, err := s.Challenge("a", "raw-platform-identity"); err != ErrInvalid {
		t.Fatal(err)
	}
	code := issue(t, s, "a", alice)
	if _, err := s.Challenge("a", alice); err != ErrRateLimited {
		t.Fatal(err)
	}
	status, err := s.Status("a", alice)
	if err != nil || status.ChallengeExpiresAt == nil || !status.ChallengeExpiresAt.Equal(code.ExpiresAt) {
		t.Fatal(status, err)
	}
	if raw, _ := json.Marshal(status); strings.Contains(string(raw), code.Code) {
		t.Fatal("active secret in status")
	}
	for _, scope := range [][2]string{{"a", bob}, {"b", alice}} {
		if _, err := s.Verify(t.Context(), scope[0], scope[1]); err != ErrNotFound {
			t.Fatal(err)
		}
	}
	f.now = f.now.Add(newCodeDelay)
	rotated := issue(t, s, "a", alice)
	if rotated.Code == code.Code {
		t.Fatal("code reused")
	}
	f.chat.Items = []chatlogs.Entry{
		say("KU_EXAMPLE", code.Code), say("KU_EXAMPLE", "message "+rotated.Code), say("system", rotated.Code),
		{Kind: chatlogs.KindAnnouncement, PlayerID: "KU_EXAMPLE", Content: rotated.Code},
		{Kind: chatlogs.KindWhisper, PlayerID: "KU_EXAMPLE", Content: rotated.Code},
	}
	if _, err := s.Verify(t.Context(), "a", alice); err != ErrNoEvidence {
		t.Fatal(err)
	}
	if _, err := s.Verify(t.Context(), "a", alice); err != ErrRateLimited {
		t.Fatal(err)
	}
	f.now = f.now.Add(verifyDelay)
	f.chat.Items = append(f.chat.Items, say("KU_FIRST", rotated.Code), say("KU_SECOND", rotated.Code))
	if _, err := s.Verify(t.Context(), "a", alice); err != ErrAmbiguous {
		t.Fatal(err)
	}
	if _, err := s.Verify(t.Context(), "a", alice); err != ErrNotFound {
		t.Fatal(err)
	}
	f.now = f.now.Add(time.Minute)
	b := bind(t, s, f, "a", alice, "KU_FIRST")
	if repeat, err := s.Verify(t.Context(), "a", alice); err != nil || repeat.ID != b.ID {
		t.Fatal(repeat, err)
	}
	if _, err := s.Challenge("a", alice); err != ErrConflict {
		t.Fatal(err)
	}
	other := issue(t, s, "a", bob)
	f.chat.Items = []chatlogs.Entry{say("KU_FIRST", other.Code)}
	if _, err := s.Verify(t.Context(), "a", bob); err != ErrConflict {
		t.Fatal(err)
	}
	if _, err := s.Apply("a", bob, b.PlayerID, ""); err != ErrConflict {
		t.Fatal(err)
	}
	if _, err := s.Apply("a", alice, "KU_OTHER", ""); err != ErrConflict {
		t.Fatal(err)
	}
	if err := s.Unlink("a", bob, b.ID); err != ErrNotFound {
		t.Fatal(err)
	}
	if err := s.Revoke("b", b.ID); err != ErrNotFound {
		t.Fatal(err)
	}
	bind(t, s, f, "b", bob, "KU_FIRST")
	req, err := s.Apply("a", alice, "", "request")
	if err != nil || !req.Verified || req.PlayerID != b.PlayerID {
		t.Fatal(req, err)
	}
	d, err := s.Dashboard("a")
	if err != nil || len(d.Bindings) != 1 || len(d.Applications) != 1 || d.Applications[0].ActorHint != d.Bindings[0].ActorHint {
		t.Fatal(d, err)
	}
	if raw, _ := json.Marshal(d); strings.Contains(string(raw), alice) || strings.Contains(string(raw), other.Code) {
		t.Fatal("private data leaked")
	}
	otherService, err := New(s.db, "fixture_", f, f, f)
	if err != nil {
		t.Fatal(err)
	}
	recovered, err := otherService.Status("a", alice)
	if err != nil || recovered.Binding == nil || recovered.Binding.ID != b.ID || recovered.Application == nil || recovered.Application.ID != req.ID {
		t.Fatal(recovered, err)
	}
	if _, err := s.Configure("a", false, true, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Review(t.Context(), "a", req.ID, true); err != ErrDisabled {
		t.Fatal(err)
	}
	if err := s.Unlink("a", alice, b.ID); err != nil {
		t.Fatal(err)
	}
	unlinked, err := s.Status("a", alice)
	if err != nil || unlinked.Binding != nil || unlinked.Application.Status != rejected || f.writes != 0 {
		t.Fatal(unlinked, err)
	}
}

func TestExpiryAndCancellationDuringChatRead(t *testing.T) {
	s, f := setup(t)
	activate(t, s, "a")
	c := issue(t, s, "a", alice)
	f.chat.Items = []chatlogs.Entry{say("KU_FIRST", c.Code)}
	f.now = c.ExpiresAt
	if _, err := s.Verify(t.Context(), "a", alice); err != ErrNotFound {
		t.Fatal(err)
	}
	c = issue(t, s, "a", alice)
	f.chat.Items = []chatlogs.Entry{say("KU_FIRST", c.Code)}
	f.chat.Partial = true
	if _, err := s.Verify(t.Context(), "a", alice); err != ErrUnavailable {
		t.Fatal(err)
	}
	f.chat.Partial = false
	f.now = f.now.Add(verifyDelay)
	started, done := make(chan struct{}), make(chan struct{})
	f.chatRead = func() { close(started); <-done }
	errs := make(chan error, 1)
	go func() { _, err := s.Verify(t.Context(), "a", alice); errs <- err }()
	<-started
	if err := s.Cancel("a", alice); err != nil {
		t.Fatal(err)
	}
	close(done)
	if err := <-errs; err != ErrNotFound {
		t.Fatal(err)
	}
	if status, err := s.Status("a", alice); err != nil || status.Binding != nil || status.ChallengeExpiresAt != nil {
		t.Fatal(status, err)
	}
}

func TestForgetRoomTransactionalAndNoCodeReuse(t *testing.T) {
	s, f := setup(t)
	activate(t, s, "a")
	b := bind(t, s, f, "a", alice, "KU_PLAYER")
	if _, err := s.Apply("a", alice, "", ""); err != nil {
		t.Fatal(err)
	}
	c := issue(t, s, "a", bob)
	err := s.db.Transaction(func(tx *gorm.DB) error {
		if err := s.RemoveRoom(tx, "a"); err != nil {
			return err
		}
		return ErrConflict
	})
	if err != ErrConflict {
		t.Fatal(err)
	}
	if v, err := s.Status("a", alice); err != nil || v.Binding == nil || v.Binding.ID != b.ID || v.Application == nil {
		t.Fatal(v, err)
	}
	if err := s.db.Transaction(func(tx *gorm.DB) error { return s.RemoveRoom(tx, "a") }); err != nil {
		t.Fatal(err)
	}
	if d, err := s.Dashboard("a"); err != nil || d.Settings.Enabled || len(d.Bindings)+len(d.Applications) != 0 {
		t.Fatal(d, err)
	}
	activate(t, s, "a")
	f.chat.Items = []chatlogs.Entry{say("KU_PLAYER", c.Code)}
	if _, err := s.Verify(t.Context(), "a", bob); err != ErrNotFound {
		t.Fatal(err)
	}
}

type liveChat struct {
	*fixture
	lines []logstream.Line
}

func (c liveChat) RoomChatSnapshot(_ context.Context, room string, _ int, _ string) (logstream.RoomSnapshot, error) {
	return logstream.RoomSnapshot{RoomID: room, Available: 2, Worlds: []logstream.WorldSnapshot{
		{WorldID: "surface", WorldRole: rooms.WorldRoleMaster, Snapshot: &logstream.Snapshot{Lines: c.lines}},
		{WorldID: "caves", WorldRole: rooms.WorldRoleCaves, Snapshot: &logstream.Snapshot{Lines: c.lines}},
	}}, nil
}

func TestBindingReadsRoomChatAcrossShards(t *testing.T) {
	s, f := setup(t)
	activate(t, s, "room")
	c := issue(t, s, "room", alice)
	logs := liveChat{fixture: f, lines: []logstream.Line{
		{Cursor: 1, Text: "[00:00:01]: [Whisper] (KU_PRIVATE) Example: " + c.Code},
		{Cursor: 2, Text: "[00:00:02]: [Say] (KU_PUBLIC) Example: " + c.Code},
	}}
	chat, err := chatlogs.NewService(logs, logs)
	if err != nil {
		t.Fatal(err)
	}
	s.ConfigureSources(chat, f, f)
	if b, err := s.Verify(t.Context(), "room", alice); err != nil || b.PlayerID != "KU_PUBLIC" {
		t.Fatal(b, err)
	}
}

func TestVerifyMissingChatFileVersusUnavailableShard(t *testing.T) {
	s, f := setup(t)
	activate(t, s, "room")
	c := issue(t, s, "room", alice)
	f.chat = chatlogs.List{AvailableWorlds: 1, UnavailableWorlds: 1, Partial: true,
		Problems: []chatlogs.Problem{{Code: "LOG_READ_FAILED"}}, Items: []chatlogs.Entry{say("KU_EXAMPLE", c.Code)}}
	if _, err := s.Verify(t.Context(), "room", alice); err != ErrUnavailable {
		t.Fatal(err)
	}
	f.chat.Problems[0].Code = "LOG_NOT_FOUND"
	f.now = f.now.Add(verifyDelay)
	if b, err := s.Verify(t.Context(), "room", alice); err != nil || b.PlayerID != "KU_EXAMPLE" {
		t.Fatal(b, err)
	}
}

func TestOrphanedReviewOffersVerificationWithoutRestart(t *testing.T) {
	s, f := setup(t)
	activate(t, s, "manual")
	row, err := s.Apply("manual", alice, "KU_SYNTHETIC", "")
	if err != nil {
		t.Fatal(err)
	}
	if err = s.db.Table(s.requests).Where("id = ?", row.ID).UpdateColumn("status", processing).Error; err != nil {
		t.Fatal(err)
	}
	dashboard, err := s.Dashboard("manual")
	if err != nil || len(dashboard.Applications) != 1 || dashboard.Applications[0].Status != uncertain {
		t.Fatal("interrupted decision still processing", err)
	}
	st, err := s.Status("manual", alice)
	if err != nil || st.Application == nil || st.Application.Status != uncertain {
		t.Fatal("applicant cannot see interrupted review", err)
	}
	if _, err = s.Review(t.Context(), "manual", row.ID, true); err != ErrUncertain || f.writes != 0 {
		t.Fatal("interrupted publish retried", err)
	}
}
