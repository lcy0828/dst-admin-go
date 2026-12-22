package roomshare

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"dont/internal/dstruntime"
	"dont/internal/roomops"
	"dont/internal/rooms"
	"dont/shared"
	"github.com/jinzhu/gorm"
	_ "github.com/mattn/go-sqlite3"
)

type fixture struct {
	room             rooms.Room
	worlds           []rooms.World
	state            dstruntime.CurrentWorldState
	players          dstruntime.Snapshot
	reads            atomic.Int32
	started, release chan struct{}
}

func (f *fixture) RoomInvitation(context.Context, string, string) (string, int, bool, error) {
	return f.room.Name, f.room.MaxPlayers, f.room.PasswordProtected, nil
}
func (f *fixture) CheckRoomPresence(id string) error {
	if f.room.ID != id {
		return rooms.ErrRoomNotFound
	}
	return nil
}
func (f *fixture) WithRoomPresence(id string, insert func() error) error {
	if err := f.CheckRoomPresence(id); err != nil {
		return err
	}
	return insert()
}
func (f *fixture) Worlds(string) ([]rooms.World, error) { return f.worlds, nil }
func (f *fixture) ReadCurrentWorldState(ctx context.Context, _, _ string) (dstruntime.CurrentWorldState, error) {
	if f.reads.Add(1) == 1 && f.started != nil {
		close(f.started)
		select {
		case <-ctx.Done():
			return dstruntime.CurrentWorldState{}, ctx.Err()
		case <-f.release:
		}
	}
	return f.state, nil
}
func (f *fixture) ReadPlayers(context.Context, string, string) (dstruntime.Snapshot, error) {
	return f.players, nil
}

func setup(t *testing.T) (*Service, *fixture) {
	t.Helper()
	root := t.TempDir()
	db, err := gorm.Open("sqlite3", filepath.Join(root, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	store, err := NewStore(db, "test_")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	local, away, cycles := true, false, 4
	f := &fixture{
		room:   rooms.Room{ID: "room", Name: "Public name", DirectoryName: "private-directory", Description: "private-description", MaxPlayers: 6, PasswordProtected: true, Managed: true},
		worlds: []rooms.World{{ID: "a", IsMaster: true}, {ID: "b"}},
		state: dstruntime.CurrentWorldState{Runtime: shared.ShardRuntimeStatus{State: "running"}, Snapshot: dstruntime.WorldStateSnapshot{
			CapturedAt: now, Complete: true, Cycles: &cycles, Season: "winter", ProducerInstanceID: "private-process", SessionID: "private-session", ShardID: "private-shard"}},
		players: dstruntime.Snapshot{CapturedAt: now, Complete: true, LocalityKnown: true, ProducerInstanceID: "private-process", SessionID: "private-session", ShardID: "private-shard",
			Players: []dstruntime.SnapshotPlayer{{ID: "private-player", Name: "private-name", LocalEntity: &local}, {ID: "private-remote", LocalEntity: &away}}},
	}
	s := New(store, filepath.Join(root, "keys"), f, f, f)
	s.now = func() time.Time { return now }
	return s, f
}

func publish(t *testing.T, s *Service) Settings {
	t.Helper()
	hours := 24
	initial, err := s.Get("room")
	if err != nil || initial.Revision == "" {
		t.Fatalf("get settings: %v", err)
	}
	v, err := s.Save("room", SaveRequest{Revision: initial.Revision, ValidHours: &hours, Details: Details{Announcement: "welcome", Rules: "play fair", Maintenance: "Sunday"}})
	if err != nil || !v.Active || len(v.Token) != 43 {
		t.Fatalf("publish error %v", err)
	}
	return v
}

func TestSharePersistenceEditingAndRevocation(t *testing.T) {
	s, f := setup(t)
	if _, err := os.Stat(s.keyPath); !os.IsNotExist(err) {
		t.Fatal("key generated before first share")
	}
	v := publish(t, s)
	info, err := os.Stat(s.keyPath)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("unsafe key permissions")
	}
	r, err := s.lookup("room")
	raw, _ := json.Marshal(r)
	if err != nil || strings.Contains(string(raw), v.Token) || r.Digest != digest(v.Token) {
		t.Fatal("unexpected storage of link secret")
	}
	restored := New(s.Store, filepath.Dir(s.keyPath), f, f, f)
	got, err := restored.Get("room")
	if err != nil || got.Token != v.Token {
		t.Fatal("link lost on restart")
	}
	edited, err := s.Save("room", SaveRequest{Revision: v.Revision, Details: Details{Host: "friends.example", Port: 10999}})
	if err != nil || edited.Token != v.Token || !edited.ExpiresAt.Equal(*v.ExpiresAt) || edited.Announcement != "" {
		t.Fatalf("edit failed: %v", err)
	}
	if _, err = s.Revoke("room", v.Revision); !errors.Is(err, ErrConflict) {
		t.Fatal("stale revoke")
	}
	hours := 1
	changed, err := s.Save("room", SaveRequest{Revision: edited.Revision, Rotate: true, ValidHours: &hours})
	if err != nil || changed.Token == v.Token {
		t.Fatalf("rotation failed: %v", err)
	}
	if _, err = s.Visit(t.Context(), v.Token); !errors.Is(err, ErrUnavailable) {
		t.Fatal("old token accepted")
	}
	revoked, err := s.Revoke("room", changed.Revision)
	if err != nil || revoked.Active || revoked.Token != "" || revoked.ExpiresAt != nil {
		t.Fatal("revoke failed")
	}
	if _, err = s.Visit(t.Context(), changed.Token); !errors.Is(err, ErrUnavailable) {
		t.Fatal("revoked link accepted")
	}
	renewed, err := s.Save("room", SaveRequest{Revision: revoked.Revision, ValidHours: &hours})
	if err != nil || renewed.Token == changed.Token {
		t.Fatal("reissue reused revoked secret")
	}
	s.now = func() time.Time { return *renewed.ExpiresAt }
	if _, err = s.Visit(t.Context(), renewed.Token); !errors.Is(err, ErrUnavailable) {
		t.Fatal("expired link accepted")
	}
	if expired, _ := s.Get("room"); expired.Active || expired.Token != "" {
		t.Fatal("expired secret disclosed")
	}
}

func TestShareKeyLossAndRoomReuse(t *testing.T) {
	s, f := setup(t)
	v := publish(t, s)
	if err := os.Remove(s.keyPath); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Visit(t.Context(), v.Token); !errors.Is(err, ErrUnavailable) {
		t.Fatal("accepted after key loss")
	}
	if stale, _ := s.Get("room"); stale.Active || stale.Token != "" {
		t.Fatal("missing key silently replaced")
	}
	hours := 1
	current, err := s.Save("room", SaveRequest{Revision: v.Revision, Rotate: true, ValidHours: &hours})
	if err != nil || !current.Active {
		t.Fatal("could not replace key")
	}
	store := rooms.NewStore(s.db, "test_")
	if err = store.Migrate(); err != nil {
		t.Fatal(err)
	}
	store.RemoveRoomShare = s.Remove
	if err = store.Adopt(f.room); err != nil {
		t.Fatal(err)
	}
	if err = store.Unadopt(f.room.ID); err != nil {
		t.Fatal(err)
	}
	if err = store.Adopt(f.room); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Visit(t.Context(), current.Token); !errors.Is(err, ErrUnavailable) {
		t.Fatal("new room inherited previous link")
	}
	if got, err := s.Get("room"); err != nil || got.Active || got.Revision == "" || got.Revision == current.Revision || got.Announcement != "" {
		t.Fatal("new room inherited private settings")
	}
}

func TestShareBoundedInput(t *testing.T) {
	for _, host := range []string{"localhost", "127.0.0.1", "127.1", "::1", "::ffff:127.0.0.1", "169.254.1.2", "::", "fe80::1%eth0", "0.0.0.1", "224.1.1.1", "255.255.255.255", "https://example.org", "name.localhost", "evil.example\n", "x.1", "x;print(1)", "a.example/path", "-example.org", "player@example.org"} {
		if validAddress(host, 10999) {
			t.Errorf("accepted %q", host)
		}
	}
	for _, host := range []string{"game.example.org", "192.0.2.1", "192.168.0.10", "2001:db8::1"} {
		if !validAddress(host, 10999) {
			t.Errorf("rejected %q", host)
		}
	}
	s, _ := setup(t)
	draft, err := s.Get("room")
	if err != nil {
		t.Fatal(err)
	}
	for _, hours := range []int{0, -1, 721} {
		if _, err := s.Save("room", SaveRequest{Revision: draft.Revision, ValidHours: &hours}); !errors.Is(err, ErrInvalid) {
			t.Fatal("duration not checked")
		}
	}
	n := 1
	for _, d := range []Details{{Host: "game.example"}, {Port: 10999}, {Host: "game.example", Port: 65536}, {Announcement: strings.Repeat("字", 501)}, {Rules: strings.Repeat("a", 1501)}, {Maintenance: "\x00"}} {
		if _, err := s.Save("room", SaveRequest{Revision: draft.Revision, ValidHours: &n, Details: d}); !errors.Is(err, ErrInvalid) {
			t.Fatal("invalid details accepted")
		}
	}
}

func TestPublicProjectionAndIncompleteTelemetry(t *testing.T) {
	s, f := setup(t)
	v := publish(t, s)
	result, err := s.Visit(t.Context(), v.Token)
	if err != nil || result.Status != "running" || result.Online == nil || *result.Online != 1 || result.Day == nil || *result.Day != 5 || result.Season != "winter" || result.PasswordProtected == nil || !*result.PasswordProtected {
		t.Fatalf("incomplete public card: %v", err)
	}
	raw, _ := json.Marshal(result)
	if strings.Contains(string(raw), "private-") || strings.Contains(string(raw), v.Token) {
		t.Fatal("visitor received private data")
	}
	if _, err = s.Visit(t.Context(), v.Token); err != nil || f.reads.Load() != 2 {
		t.Fatal("summary not cached")
	}
	original := f.players
	for _, modify := range []func(*dstruntime.Snapshot){
		func(p *dstruntime.Snapshot) { p.LocalityKnown = false },
		func(p *dstruntime.Snapshot) { p.SessionID = "another" },
		func(p *dstruntime.Snapshot) { p.ShardID = "another" },
		func(p *dstruntime.Snapshot) { p.ProducerInstanceID = "another" },
		func(p *dstruntime.Snapshot) { p.CapturedAt = p.CapturedAt.Add(-time.Minute) },
		func(p *dstruntime.Snapshot) { p.Complete = false },
		func(p *dstruntime.Snapshot) { p.Players = []dstruntime.SnapshotPlayer{{ID: "missing-locality"}} },
	} {
		f.players = original
		modify(&f.players)
		if r := s.collect(t.Context(), "room"); r.Online != nil {
			t.Fatal("unconfirmed player data reported as a count")
		}
	}
	f.state.Snapshot.CapturedAt = f.state.Snapshot.CapturedAt.Add(-time.Hour)
	if r := s.collect(t.Context(), "room"); r.Status != "unknown" || r.Online != nil || r.Day != nil || r.Season != "" {
		t.Fatal("stale sample treated as live")
	}
	f.state.Runtime.State = "stopped"
	if r := s.collect(t.Context(), "room"); r.Status != "stopped" || r.Online == nil || *r.Online != 0 {
		t.Fatal("stopped room not recognized")
	}
}

func TestRevocationDuringConcurrentVisits(t *testing.T) {
	s, f := setup(t)
	f.started = make(chan struct{})
	f.release = make(chan struct{})
	v := publish(t, s)
	var group sync.WaitGroup
	for range 8 {
		group.Go(func() {
			_, err := s.Visit(t.Context(), v.Token)
			if !errors.Is(err, ErrUnavailable) {
				t.Errorf("stale visit result: %v", err)
			}
		})
	}
	<-f.started
	_, err := s.Revoke("room", v.Revision)
	close(f.release)
	group.Wait()
	if err != nil || f.reads.Load() != 2 {
		t.Fatalf("concurrent visits duplicated reads or could not revoke: %v, reads %d", err, f.reads.Load())
	}
}

func TestPublicMissingConfigurationDoesNotPublishDirectoryOrInventDefaults(t *testing.T) {
	s, f := setup(t)
	f.room.Name = f.room.DirectoryName
	s.profile = nil
	v := publish(t, s)
	result, err := s.Visit(t.Context(), v.Token)
	if err != nil || result.Name != "" || result.MaxPlayers != 0 || result.PasswordProtected != nil {
		t.Fatal("published fallback settings")
	}
}

func TestEditDuringVisitUsesLatestSettings(t *testing.T) {
	s, f := setup(t)
	f.started, f.release = make(chan struct{}), make(chan struct{})
	v := publish(t, s)
	var got Public
	var readErr error
	done := make(chan struct{})
	go func() {
		defer close(done)
		got, readErr = s.Visit(t.Context(), v.Token)
	}()
	<-f.started
	hours := 1
	saved, err := s.Save("room", SaveRequest{Revision: v.Revision, Details: Details{Announcement: "updated"}, ValidHours: &hours})
	close(f.release)
	<-done
	if err != nil || readErr != nil || saved.Token != v.Token || got.Announcement != "updated" || !got.ExpiresAt.Equal(*saved.ExpiresAt) {
		t.Fatalf("link lost or stale while editing, save=%v visit=%v", err, readErr)
	}
}

func TestShareReplacementAndRecovery(t *testing.T) {
	s, _ := setup(t)
	store := rooms.NewStore(s.db, "test_")
	if err := store.Migrate(); err != nil {
		t.Fatal(err)
	}
	store.RemoveRoomShare = s.Remove
	root := t.TempDir()
	catalog, err := rooms.NewCatalog(root, store)
	if err != nil {
		t.Fatal(err)
	}
	svc := rooms.NewService(catalog, store)
	svc.AddRoomResetLifecycle(s.ForgetRoom)
	s.catalog = svc
	req := rooms.CreateRequest{DirectoryName: "shared", Name: "First Room", GameMode: "survival", MaxPlayers: 6}
	first, err := svc.Create(req)
	if err != nil {
		t.Fatal(err)
	}
	id := first.ID
	draft, err := s.Get(id)
	if err != nil {
		t.Fatal(err)
	}
	hours := 24
	oldForm := SaveRequest{Revision: draft.Revision, ValidHours: &hours, Details: Details{Announcement: "First room rules"}}
	_, err = svc.DeleteRoom(id, rooms.DeleteRoomRequest{Confirmation: first.Name})
	if err != nil {
		t.Fatal(err)
	}
	req.Name = "Second Room"
	if _, err = svc.Create(req); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Save(id, oldForm); !errors.Is(err, ErrConflict) {
		t.Fatalf("old form applied to new room: %v", err)
	}
	fresh, err := s.Get(id)
	if err != nil || fresh.Revision == draft.Revision {
		t.Fatalf("draft reused: %v", err)
	}
	v, err := s.Save(id, SaveRequest{Revision: fresh.Revision, ValidHours: &hours, Details: Details{Announcement: "Private settings"}})
	if err != nil {
		t.Fatal(err)
	}
	// Losing a directory before the next catalog scan must not leave the
	// cached old link accessible or transfer its settings to its successor.
	if _, err = s.Visit(t.Context(), v.Token); err != nil {
		t.Fatal(err)
	}
	if err = os.Rename(filepath.Join(root, req.DirectoryName), filepath.Join(root, ".moved")); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Visit(t.Context(), v.Token); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("missing room still shared: %v", err)
	}
	req.Name = "Third Room"
	if _, err = svc.Create(req); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Visit(t.Context(), v.Token); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("reused room inherited link: %v", err)
	}
	third, err := s.Get(id)
	if err != nil || third.Active || third.Announcement != "" {
		t.Fatalf("old settings leaked: %v", err)
	}
	link, err := s.Save(id, SaveRequest{Revision: third.Revision, ValidHours: &hours})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Visit(t.Context(), link.Token); err != nil {
		t.Fatal(err)
	}
	// Cached public reads and revocation do not require successful parsing
	// of every world configuration.
	server := filepath.Join(root, req.DirectoryName, "Master", "server.ini")
	data, err := os.ReadFile(server)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(server, []byte("[broken"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = svc.Room(id); err == nil {
		t.Fatal("fixture must fail full room parsing")
	}
	if _, err = s.Visit(t.Context(), link.Token); err != nil {
		t.Fatalf("cached visit unnecessarily parsed settings: %v", err)
	}
	settings, err := s.Get(id)
	if err != nil || !settings.Active {
		t.Fatalf("cannot read revocation revision: %v", err)
	}
	if _, err = s.Revoke(id, settings.Revision); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(server, data, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Visit(t.Context(), link.Token); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("revoked link revived: %v", err)
	}
}

func TestShareCannotPublishDuringReplacement(t *testing.T) {
	s, _ := setup(t)
	draft, err := s.Get("room")
	if err != nil {
		t.Fatal(err)
	}
	_, release, err := roomops.Acquire(t.Context(), "room")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	hours := 1
	if _, err = s.Save("room", SaveRequest{Revision: draft.Revision, ValidHours: &hours}); !errors.Is(err, roomops.ErrBusy) {
		t.Fatalf("save while replacing room: %v", err)
	}
}
