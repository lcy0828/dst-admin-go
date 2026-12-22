package roomcheck

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"dont/internal/gameupdate"
	"dont/internal/logstream"
	"dont/internal/mods"
	"dont/internal/rooms"
	"dont/internal/runtimeaudit"
	"dont/internal/runtimedriver"
	"dont/internal/runtimefiles"
	"dont/internal/topology"
	"dont/shared"
)

const (
	primaryID   = "surface"
	secondaryID = "cave"
	configText  = "[NETWORK]\ncluster_name=Example\ncluster_password=private-room\n[SHARD]\nshard_enabled=true\nbind_ip=0.0.0.0\nmaster_ip=192.0.2.10\ncluster_key=private-key\n"
)

type fixture struct {
	runtimedriver.Driver
	runtimedriver.GameVersionDriver
	root                                string
	worlds                              []rooms.World
	placements                          map[string]runtimedriver.Target
	versions                            map[string]shared.RuntimeGameVersionResult
	states                              map[string]shared.ShardRuntimeStatus
	snapshots                           map[string]logstream.Snapshot
	events                              []runtimeaudit.Event
	modList                             mods.ModList
	links                               []topology.ShardLink
	release                             gameupdate.OfficialRelease
	start                               time.Time
	versionCalls, modsCalls, tokenCalls atomic.Int32
	calls                               map[string]int
	move, offline                       string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{
		root: t.TempDir(), start: time.Now().Add(-10 * time.Minute).Truncate(time.Second),
		calls: map[string]int{}, placements: map[string]runtimedriver.Target{},
		worlds:   []rooms.World{{ID: primaryID, Name: "Master", IsMaster: true}, {ID: secondaryID, Name: "Caves"}},
		versions: map[string]shared.RuntimeGameVersionResult{"default": {Installed: true, GameVersion: "1234", SteamBuild: "90000", Log: "private-log"}},
		release:  gameupdate.OfficialRelease{Version: "1234"},
		states:   map[string]shared.ShardRuntimeStatus{}, snapshots: map[string]logstream.Snapshot{},
	}
	for i, w := range f.worlds {
		f.placements[w.ID] = runtimedriver.Target{TargetID: "local", InstallationID: "default", RoomID: "room", WorldID: w.ID, Cluster: "default", Shard: w.ID, TopologyRevision: "1"}
		f.states[w.ID] = shared.ShardRuntimeStatus{State: "running", Message: "private-message"}
		f.write(t, "default", w.ID+"/server.ini", server(i, 10999+i))
		f.write(t, "default", w.ID+"/leveldataoverride.lua", "return {}")
		f.snapshots[w.ID] = logstream.Snapshot{StartedAt: f.start, Lines: []logstream.Line{{Text: "[00:00:00]: Current time: " + f.start.Format("Mon Jan 2 15:04:05 2006")}}}
	}
	f.write(t, "default", "cluster.ini", configText)
	f.write(t, "default", "cluster_token.txt", "fixture-only")
	f.lines(primaryID, "Server registered via geo DNS in 1s", "Client authenticated: (KU_TEST) private-player")
	f.lines(secondaryID, "[Shard] Connected to master")
	return f
}
func server(id, port int) string {
	return fmt.Sprintf("[NETWORK]\nserver_port=%d\n[STEAM]\nauthentication_port=%d\nmaster_server_port=%d\n[SHARD]\nis_master=%t\nid=%d\n", port, 8766+id, 27016+id, id == 0, id)
}
func (f *fixture) write(t *testing.T, cluster, file, data string) {
	t.Helper()
	name := filepath.Join(f.root, cluster, file)
	if err := os.MkdirAll(filepath.Dir(name), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
}
func (f *fixture) lines(id string, lines ...string) {
	snapshot := f.snapshots[id]
	for _, line := range lines {
		snapshot.Lines = append(snapshot.Lines, logstream.Line{Text: "[00:00:05]: " + line})
	}
	f.snapshots[id] = snapshot
}
func (f *fixture) Sources() Sources {
	return Sources{Catalog: f, Router: f, Mods: f, Versions: f, Topology: f, Logs: f, Events: f}
}
func (f *fixture) Room(id string) (rooms.Room, error)   { return rooms.Room{ID: id}, nil }
func (f *fixture) Worlds(string) ([]rooms.World, error) { return f.worlds, nil }
func (f *fixture) EndpointTarget(_ context.Context, roomID, id string) (runtimedriver.RuntimeEndpoint, runtimedriver.Target, error) {
	f.calls[id]++
	target, ok := f.placements[id]
	if !ok || f.offline == id {
		return runtimedriver.RuntimeEndpoint{}, runtimedriver.Target{}, errors.New("private-agent-information")
	}
	if f.move == id && f.calls[id] > 1 {
		target.TopologyRevision = "2"
	}
	return runtimedriver.RuntimeEndpoint{Driver: f, GameVersion: f, ConfigReader: f}, target, nil
}
func (f *fixture) Capabilities() []runtimedriver.Capability { return nil }
func (f *fixture) Status(_ context.Context, target runtimedriver.Target) (shared.ShardRuntimeStatus, error) {
	return f.states[target.WorldID], nil
}
func (f *fixture) ObserveGameVersion(_ context.Context, target runtimedriver.Target) (shared.RuntimeGameVersionResult, error) {
	f.versionCalls.Add(1)
	return f.versions[target.InstallationID], nil
}
func (f *fixture) ReadConfiguration(ctx context.Context, target runtimedriver.Target, scope string) (shared.RuntimeConfigurationResult, error) {
	if scope == runtimefiles.ConfigurationScopeTokenStatus {
		f.tokenCalls.Add(1)
	}
	return runtimefiles.ReadConfiguration(ctx, f.root, target.Cluster, target.Shard, scope)
}
func (f *fixture) RoomCompatibilityFacts(context.Context, string) (mods.ModList, error) {
	f.modsCalls.Add(1)
	return f.modList, nil
}
func (f *fixture) OfficialVersion(_ context.Context, refresh bool) (gameupdate.OfficialRelease, error) {
	if refresh {
		panic("unexpected forced upstream check")
	}
	return f.release, nil
}
func (f *fixture) StoredAppliedShardLinks(string) ([]topology.ShardLink, error) {
	return f.links, nil
}
func (f *fixture) List(room string, filter runtimeaudit.ListFilter) (runtimeaudit.List, error) {
	if f.events != nil {
		items := append([]runtimeaudit.Event(nil), f.events...)
		for i := range items {
			items[i].RoomID = room
			items[i].WorldID = filter.WorldID
		}
		return runtimeaudit.List{Items: items}, nil
	}
	return runtimeaudit.List{Items: []runtimeaudit.Event{{RoomID: room, WorldID: filter.WorldID, TargetID: f.placements[filter.WorldID].TargetID, Type: runtimeaudit.EventStartRequested, OccurredAt: f.start}}}, nil
}
func (f *fixture) SnapshotContext(_ context.Context, _, id string, limit int, _ string) (logstream.Snapshot, error) {
	if limit > 1000 {
		panic("oversized log request")
	}
	return f.snapshots[id], nil
}

func (f *fixture) check(t *testing.T) Report {
	t.Helper()
	result, err := NewService(f.Sources()).Check(context.Background(), "room")
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"private-", "KU_TEST", "192.0.2.10", f.root, "fixture-only", "****", "cluster_password", "geo DNS"} {
		if strings.Contains(string(data), secret) {
			t.Fatalf("unexpected private data %q", secret)
		}
	}
	return result
}
func expect(t *testing.T, r Report, id, code, status string) Item {
	t.Helper()
	for _, item := range r.Checks {
		if item.Code == code && item.WorldID == id {
			if item.Status != status {
				t.Fatalf("%s %s expected %s, got %+v", id, code, status, item)
			}
			return item
		}
	}
	t.Fatalf("missing %s %s", id, code)
	return Item{}
}

func TestSingleHostChecksAreSharedAndEvidenceIsPrivate(t *testing.T) {
	f := newFixture(t)
	paused := true
	f.states[primaryID] = shared.ShardRuntimeStatus{State: "running", Paused: &paused}
	r := f.check(t)
	if r.Status != Pass || r.CheckedAt.IsZero() || r.RoomID != "room" {
		t.Fatalf("invalid report %+v", r)
	}
	for _, code := range []string{"installation", "token", "version", "visibility", "authentication", "mods", "ports"} {
		expect(t, r, primaryID, code, Pass)
	}
	if !strings.Contains(expect(t, r, primaryID, "world", Pass).Message, "暂停") {
		t.Fatal("paused world not distinguished")
	}
	expect(t, r, secondaryID, "shard_link", Pass)
	item := expect(t, r, "", "player_join", Pass)
	if item.ObservedAt == nil || !item.ObservedAt.Equal(f.start.Add(5*time.Second)) {
		t.Fatalf("incorrect join timestamp %+v", item)
	}
	if f.versionCalls.Load() != 1 || f.modsCalls.Load() != 1 || f.tokenCalls.Load() != 1 {
		t.Fatal("duplicated shared reads")
	}
}

func TestSplitPlacementChecksMappedPortAndInstalledMods(t *testing.T) {
	f := newFixture(t)
	f.placements[secondaryID] = runtimedriver.Target{TargetID: "remote", InstallationID: "agent-copy", RoomID: "room", WorldID: secondaryID, Cluster: "agent-copy", Shard: secondaryID}
	f.write(t, "agent-copy", "cluster.ini", configText+"master_port=20889\n")
	f.write(t, "agent-copy", secondaryID+"/server.ini", server(1, 10999))
	f.write(t, "agent-copy", secondaryID+"/leveldataoverride.lua", "return {}")
	f.links = []topology.ShardLink{{SourceTargetID: "remote", SourceInstallationID: "agent-copy", MasterTargetID: "local", MasterInstallationID: "default", Address: "192.0.2.10", Port: 20889}}
	f.versions["agent-copy"] = shared.RuntimeGameVersionResult{Installed: true, GameVersion: "1233"}
	f.modList.Items = []mods.ModState{{SteamMod: mods.SteamMod{ID: "5678", Name: "private-mod"}, EnabledWorlds: []string{secondaryID}, RuntimeVersions: []mods.RuntimeModVersionTarget{{TargetID: "local", InstallationID: "default", FileStatus: "ready"}, {TargetID: "remote", InstallationID: "agent-copy", FileStatus: "missing"}}}}
	r := f.check(t)
	expect(t, r, secondaryID, "shard_link", Pass)
	expect(t, r, secondaryID, "ports", Pass)
	expect(t, r, secondaryID, "token", Fail)
	expect(t, r, secondaryID, "mods", Fail)
	expect(t, r, secondaryID, "version", Warning)
	expect(t, r, primaryID, "mods", Pass)
	if f.versionCalls.Load() != 2 || f.modsCalls.Load() != 1 || r.Status != Fail {
		t.Fatalf("unexpected result %+v", r)
	}
	f.links[0].Port++
	expect(t, f.check(t), secondaryID, "shard_link", Fail)
}
func TestRuntimeFailuresAndOfflineRestrictions(t *testing.T) {
	f := newFixture(t)
	f.write(t, "default", "cluster.ini", strings.Replace(configText, "[NETWORK]", "[NETWORK]\nlan_only_cluster=true", 1))
	f.states[primaryID] = shared.ShardRuntimeStatus{State: "failed", Code: "TOKEN_EXPIRED", Message: "private-error"}
	f.states[secondaryID] = shared.ShardRuntimeStatus{State: "failed", Code: "PORT_IN_USE"}
	r := f.check(t)
	expect(t, r, primaryID, "token", Pass)
	expect(t, r, primaryID, "authentication", Fail)
	expect(t, r, primaryID, "visibility", Warning)
	expect(t, r, secondaryID, "ports", Fail)
	expect(t, r, "", "player_join", Unknown)
}

func TestWorldFailureReasonsDistinguishKleiConnectionAndSaveWarnings(t *testing.T) {
	f := newFixture(t)
	for _, tc := range []struct{ state, code, status, reason string }{
		{"running", "SAVE_WRITE_FAILED", Warning, "save_write_failed"},
		{"running", "SNAPSHOT_BARRIER_FAILED", Warning, "backup_not_resumed"},
		{"stopped", "", Warning, "stopped"},
		{"failed", "KLEI_CONNECTION_FAILED", Fail, "klei_connection_failed"},
	} {
		f.states[primaryID] = shared.ShardRuntimeStatus{State: tc.state, Code: tc.code}
		if item := expect(t, f.check(t), primaryID, "world", tc.status); item.Reason != tc.reason {
			t.Fatalf("wrong world reason for %s: %+v", tc.reason, item)
		}
	}
	for _, id := range []string{primaryID, secondaryID} {
		f.states[id] = shared.ShardRuntimeStatus{State: "failed", Code: "KLEI_CONNECTION_FAILED"}
	}
	r := f.check(t)
	expect(t, r, primaryID, "token", Pass)
	for _, id := range []string{primaryID, secondaryID} {
		item := expect(t, r, id, "authentication", Fail)
		if item.Reason != "klei_connection_failed" || item.Action != "logs" || !strings.Contains(item.Advice, "DNS") {
			t.Fatalf("Klei connection failure confused with token failure: %+v", item)
		}
	}
}

func TestSingleWorldChecksRequireAPrimaryAndReserveItsPort(t *testing.T) {
	f := newFixture(t)
	f.worlds = f.worlds[1:]
	f.states[secondaryID] = shared.ShardRuntimeStatus{State: "stopped"}
	expect(t, f.check(t), "", "shard_link", Fail)
	f.offline = secondaryID
	expect(t, f.check(t), "", "shard_link", Fail)

	f = newFixture(t)
	f.worlds[1].Role = rooms.WorldRoleMaster
	expect(t, f.check(t), "", "shard_link", Fail)
	f.worlds = f.worlds[:1]
	f.write(t, "default", "cluster.ini", configText+"master_port=10999\n")
	if item := expect(t, f.check(t), primaryID, "ports", Fail); item.Port != 10999 {
		t.Fatalf("missing conflicting port: %+v", item)
	}
	f.write(t, "default", "cluster.ini", configText+"master_port=10889\n")
	expect(t, f.check(t), primaryID, "ports", Pass)
	f.write(t, "default", primaryID+"/server.ini", server(1, 10999))
	expect(t, f.check(t), primaryID, "shard_link", Fail)
}

func TestIncompleteWorldListDoesNotClaimMissingPrimary(t *testing.T) {
	f := newFixture(t)
	primary := f.worlds[0]
	f.worlds = f.worlds[1:]
	for len(f.worlds) < maxWorlds {
		f.worlds = append(f.worlds, rooms.World{ID: fmt.Sprint(len(f.worlds))})
	}
	f.worlds = append(f.worlds, primary)
	r := f.check(t)
	expect(t, r, "", "limit", Unknown)
	for _, item := range r.Checks {
		if item.Code == "shard_link" && item.Status == Fail {
			t.Fatal("primary beyond check limit treated as missing")
		}
	}
}

func TestDuplicatePortsAndMissingDependencies(t *testing.T) {
	f := newFixture(t)
	f.write(t, "default", secondaryID+"/server.ini", server(1, 10999))
	f.modList.Items = []mods.ModState{{SteamMod: mods.SteamMod{ID: "5678", Dependencies: []string{"9876"}}, EnabledWorlds: []string{primaryID}, CachedDependenciesAvailable: true, RuntimeVersions: []mods.RuntimeModVersionTarget{{TargetID: "local", InstallationID: "default", FileStatus: "ready"}}}}
	r := f.check(t)
	expect(t, r, primaryID, "ports", Fail)
	expect(t, r, secondaryID, "ports", Fail)
	expect(t, r, primaryID, "mods", Warning)
}

func TestRestartEvidenceRequiresMatchingExpectedExitAndNewSession(t *testing.T) {
	for _, mode := range []string{"same_job", "same_request", "other_job", "other_placement", "no_id", "no_session", "unexpected", "maintenance", "old_log"} {
		t.Run(mode, func(t *testing.T) {
			f := newFixture(t)
			f.events = []runtimeaudit.Event{
				{Type: runtimeaudit.EventRunning, OccurredAt: f.start.Add(10 * time.Second)},
				{Type: runtimeaudit.EventSessionStarted, OccurredAt: f.start.Add(time.Second)},
				{Type: runtimeaudit.EventStopped, Action: "restart", ReasonCode: "EXPECTED_EXIT", JobID: "job", OccurredAt: f.start.Add(-time.Second)},
				{Type: runtimeaudit.EventRestartRequested, Action: "restart", JobID: "job", OccurredAt: f.start.Add(-5 * time.Minute)},
			}
			want := Unknown
			switch mode {
			case "same_job":
				want = Pass
			case "same_request":
				for i := 2; i < len(f.events); i++ {
					f.events[i].JobID, f.events[i].RequestID = "", "request"
				}
				want = Pass
			case "other_job":
				f.events[2].JobID = "another"
			case "other_placement":
				f.events[3].TopologyRevision = "previous"
			case "no_id":
				f.events[2].JobID, f.events[3].JobID = "", ""
			case "no_session":
				f.events = f.events[2:]
			case "unexpected":
				f.events[2].Type = runtimeaudit.EventUnexpectedExit
			case "maintenance":
				f.events[2].Action = "stop"
			case "old_log":
				for id, snapshot := range f.snapshots {
					snapshot.StartedAt = f.start.Add(-time.Minute)
					f.snapshots[id] = snapshot
				}
			}
			r := f.check(t)
			expect(t, r, primaryID, "authentication", want)
			expect(t, r, secondaryID, "shard_link", want)
			expect(t, r, "", "player_join", want)
		})
	}
}

func TestLogEvidenceMustBeCurrentAndFromServer(t *testing.T) {
	for _, mode := range []string{"previous", "chat", "stopped", "truncated"} {
		t.Run(mode, func(t *testing.T) {
			f := newFixture(t)
			log := f.snapshots[primaryID]
			switch mode {
			case "previous":
				log.StartedAt = f.start.Add(-time.Hour)
			case "chat":
				log.Lines = nil
				f.snapshots[primaryID] = log
				f.lines(primaryID, "[Say] Test: Server registered via geo DNS", "RemoteCommandInput: Client authenticated: (KU_TEST) private-player")
				log = f.snapshots[primaryID]
			case "stopped":
				f.states[primaryID] = shared.ShardRuntimeStatus{State: "stopped"}
			case "truncated":
				log.Truncated = true
			}
			f.snapshots[primaryID] = log
			r := f.check(t)
			if mode == "truncated" {
				if expect(t, r, "", "player_join", Pass).ObservedAt != nil {
					t.Fatal("tail invented join time")
				}
				return
			}
			expect(t, r, primaryID, "authentication", Unknown)
			expect(t, r, "", "player_join", Unknown)
		})
	}
}
func TestUncertainPlacementAndOldAgentDoNotUseLocalFiles(t *testing.T) {
	f := newFixture(t)
	f.move = primaryID
	f.offline = secondaryID
	r := f.check(t)
	expect(t, r, primaryID, "placement", Unknown)
	expect(t, r, secondaryID, "placement", Unknown)
	for _, item := range r.Checks {
		if item.Status != Unknown {
			t.Fatalf("mixed results %+v", item)
		}
	}
	f = newFixture(t)
	target := f.placements[primaryID]
	target.CapabilitiesKnown = true
	f.placements[primaryID] = target
	f.worlds = f.worlds[:1]
	r = f.check(t)
	expect(t, r, primaryID, "token", Unknown)
	expect(t, r, primaryID, "installation", Unknown)
	expect(t, r, primaryID, "ports", Unknown)
	if f.tokenCalls.Load() != 0 || f.versionCalls.Load() != 0 {
		t.Fatal("unsupported capability dispatched")
	}
}
func TestVersionStaleAndIncompleteWorldList(t *testing.T) {
	f := newFixture(t)
	f.release.Stale = true
	for len(f.worlds) <= maxWorlds {
		f.worlds = append(f.worlds, rooms.World{ID: fmt.Sprint(len(f.worlds))})
	}
	r := f.check(t)
	expect(t, r, "", "limit", Unknown)
	expect(t, r, primaryID, "version", Unknown)
	expect(t, r, primaryID, "mods", Unknown)
	if f.modsCalls.Load() != 0 || len(f.calls) != maxWorlds {
		t.Fatal("unbounded room scan")
	}
}

type pausedCatalog struct {
	gate  chan struct{}
	calls atomic.Int32
}

func (c *pausedCatalog) Room(id string) (rooms.Room, error) {
	c.calls.Add(1)
	<-c.gate
	return rooms.Room{ID: id}, nil
}
func (c *pausedCatalog) Worlds(string) ([]rooms.World, error) { return nil, nil }

func TestChecksShareReadsRespectCancellationAndBoundConcurrentRooms(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := &pausedCatalog{gate: make(chan struct{})}
		s := NewService(Sources{Catalog: c})
		ctx, cancel := context.WithCancel(context.Background())
		first := make(chan error, 1)
		go func() { _, err := s.Check(ctx, "room"); first <- err }()
		synctest.Wait()
		answers := make(chan Report, 3)
		for _, room := range []string{"room", "room", "another"} {
			go func() {
				r, err := s.Check(context.Background(), room)
				if err != nil {
					t.Errorf("check: %v", err)
				}
				answers <- r
			}()
		}
		synctest.Wait()
		cancel()
		if err := <-first; !errors.Is(err, context.Canceled) {
			t.Fatalf("ignored cancellation: %v", err)
		}
		if _, err := s.Check(context.Background(), "third"); !errors.Is(err, ErrCheckBusy) {
			t.Fatalf("unexpected backpressure: %v", err)
		}
		if c.calls.Load() != 2 {
			t.Fatalf("unexpected catalogue calls: %d", c.calls.Load())
		}
		close(c.gate)
		for range 3 {
			r := <-answers
			expect(t, r, "", "world", Fail)
			r.Checks[0].Status = Pass
		}
	})
}

type slowVersions struct{ calls atomic.Int32 }

func (v *slowVersions) OfficialVersion(ctx context.Context, refresh bool) (gameupdate.OfficialRelease, error) {
	v.calls.Add(1)
	<-ctx.Done()
	return gameupdate.OfficialRelease{}, ctx.Err()
}
func TestSlowVersionProviderIsBoundedAndBacksOffAcrossRooms(t *testing.T) {
	f := newFixture(t)
	f.worlds = f.worlds[:1]
	// Old Agent metadata disables local file reads inside the virtual clock.
	target := f.placements[primaryID]
	target.CapabilitiesKnown = true
	f.placements[primaryID] = target
	synctest.Test(t, func(t *testing.T) {
		versions := &slowVersions{}
		sources := f.Sources()
		sources.Versions = versions
		s := NewService(sources)
		start := time.Now()
		for _, id := range []string{"room", "next"} {
			r, err := s.Check(context.Background(), id)
			if err != nil {
				t.Fatal(err)
			}
			expect(t, r, primaryID, "version", Unknown)
		}
		if elapsed := time.Since(start); elapsed != 3*time.Second || versions.calls.Load() != 1 {
			t.Fatalf("version timeout/backoff elapsed=%v calls=%d", elapsed, versions.calls.Load())
		}
		time.Sleep(time.Minute)
		if _, err := s.Check(context.Background(), "room"); err != nil || versions.calls.Load() != 2 {
			t.Fatalf("expected a fresh lookup after backoff, got calls=%d err=%v", versions.calls.Load(), err)
		}
	})
}

func TestReportSeverityIsMonotonic(t *testing.T) {
	var r Report
	for _, status := range []string{Pass, Unknown, Warning, Fail} {
		r.Add(Item{Status: status})
		r.Add(Item{Status: Pass})
		if r.Status != status {
			t.Fatalf("expected %q, got %q", status, r.Status)
		}
	}
}

func TestGroupRestrictionAndWorldConnectionEvidence(t *testing.T) {
	f := newFixture(t)
	f.write(t, "default", "cluster.ini", configText+"[STEAM]\nsteam_group_only=true\n")
	f.snapshots[secondaryID] = logstream.Snapshot{StartedAt: f.start}
	f.lines(secondaryID, "[Shard] secondary shard is now ready!", "World 1(Master) is now connected")
	r := f.check(t)
	if item := expect(t, r, primaryID, "visibility", Warning); item.Action != "steam_settings" {
		t.Fatalf("incorrect group link %+v", item)
	}
	expect(t, r, secondaryID, "shard_link", Pass)
	f.lines(secondaryID, "World 3(Extra) is now connected")
	expect(t, f.check(t), secondaryID, "shard_link", Pass)
	f.lines(secondaryID, "World 3(Extra) is now disconnected")
	expect(t, f.check(t), secondaryID, "shard_link", Pass)
	f.lines(secondaryID, "World 1(Master) is now disconnected", "World 3(Extra) is now connected")
	expect(t, f.check(t), secondaryID, "shard_link", Unknown)
	f.lines(secondaryID, "[Shard] Connected to master", "World 3(Extra) is now disconnected")
	expect(t, f.check(t), secondaryID, "shard_link", Pass)
}

func TestCheckReturnsOnTimeIfCatalogIsBlocked(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := &pausedCatalog{gate: make(chan struct{})}
		service := NewService(Sources{Catalog: c})
		start := time.Now()
		_, err := service.Check(context.Background(), "blocked")
		close(c.gate)
		if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != 15*time.Second {
			t.Fatalf("missed hard timeout %v after %v", err, time.Since(start))
		}
	})
}

func TestActiveSaveIncidentAndWorldGenerationGuideUsersToRelevantPage(t *testing.T) {
	f := newFixture(t)
	f.states[primaryID] = shared.ShardRuntimeStatus{State: "running", Code: "SAVE_WRITE_FAILED", Message: "private-save"}
	f.states[secondaryID] = shared.ShardRuntimeStatus{State: "failed", Code: "WORLDGEN_TASK_SET_INVALID"}
	r := f.check(t)
	if expect(t, r, primaryID, "world", Warning).Action != "logs" || expect(t, r, secondaryID, "world", Fail).Action != "world_settings" {
		t.Fatal("missing contextual action")
	}
}
