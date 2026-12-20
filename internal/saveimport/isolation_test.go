package saveimport

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-ini/ini"
)

type forbiddenSetup struct{ *applyModDownloader }

func (forbiddenSetup) EnsureLibrarySetup([]string) error {
	return errors.New("test room touched the shared installation")
}

func TestIsolatedBackupRoom(t *testing.T) {
	app := newApplyTestApp(t)
	app.service.mods = forbiddenSetup{app.downloader}
	original := createManagedRoom(t, app, "Source", "Source", "placeholder-for-test", 10999, "original")
	entries := importSaveEntries()
	entries[0].content = strings.Replace(clusterINI("Source"), "[NETWORK]", "[NETWORK]\ncluster_password = former\noffline_cluster = false", 1) + "cluster_key = former\nmaster_ip = example.invalid\n"
	entries = append(entries,
		archiveTestEntry{name: "Master/save/shardindex", content: `return {session_id="ACTIVE"}`},
		archiveTestEntry{name: "Master/modoverrides.lua", content: `return { ["workshop-100"]={enabled=true} }`},
		archiveTestEntry{name: "Caves/server.ini", content: strings.Replace(serverINI(false, 2, 11000), "[SHARD]", "[SHARD]\nmaster_ip = example.invalid\nmaster_port = 19191\ncluster_key = former", 1)},
	)
	if err := os.Mkdir(filepath.Join(app.workshopRoot, "100"), 0700); err != nil {
		t.Fatal(err)
	}
	archive := createZIP(t, entries)
	session, err := app.service.UploadForNewRoom(t.Context(), "", bytes.NewReader(archive), int64(len(archive)))
	if err != nil {
		t.Fatal(err)
	}
	session, err = app.service.Analyze(t.Context(), session.ID)
	if err != nil {
		t.Fatal(err)
	}
	request := ApplyRequest{
		Mode: ApplyModeNew, DirectoryName: "ModTest_" + strings.ReplaceAll(session.ID, "-", ""),
		RoomName: "Test copy", CandidateID: session.Manifest.Candidates[0].ID,
		NetworkPolicy: NetworkIsolated, TokenPolicy: TokenNone, AllowMissingToken: true, ModPolicy: ModsPreserve,
	}
	for _, tamper := range []func(*ApplyRequest){
		func(r *ApplyRequest) { r.Mode = ApplyModeReplace },
		func(r *ApplyRequest) { r.TargetRoomID = original.ID },
		func(r *ApplyRequest) { r.DirectoryName = "Other" },
		func(r *ApplyRequest) { r.TokenPolicy = TokenSource },
		func(r *ApplyRequest) { r.AllowMissingToken = false },
		func(r *ApplyRequest) { r.ModPolicy = ModsInstallMissing },
		func(r *ApplyRequest) { r.AllowPartial = true },
	} {
		bad := request
		tamper(&bad)
		if _, err := app.service.Apply(t.Context(), session.ID, "bad", bad); !errors.Is(err, ErrInvalidRequest) {
			t.Fatalf("unsafe test policy accepted: %+v (%v)", bad, err)
		}
	}
	ordinary, err := app.service.Upload(t.Context(), "ordinary", "ordinary.zip", bytes.NewReader(archive))
	if err != nil {
		t.Fatal(err)
	}
	invalid := request
	invalid.DirectoryName = "ModTest_" + strings.ReplaceAll(ordinary.ID, "-", "")
	if _, err := app.service.Apply(t.Context(), ordinary.ID, "ordinary", invalid); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("ordinary import accepted: %v", err)
	}
	result, err := app.service.Apply(t.Context(), session.ID, "copy", request)
	if err != nil {
		t.Fatal(err)
	}
	if result.RoomID == original.ID || len(app.downloader.downloads) != 0 {
		t.Fatal("touched original room or shared install")
	}
	root := filepath.Join(app.saveRoot, result.DirectoryName)
	if _, err := os.Stat(filepath.Join(root, "cluster_token.txt")); !os.IsNotExist(err) {
		t.Fatal("token inherited")
	}
	cfg, err := ini.Load(filepath.Join(root, "cluster.ini"))
	if err != nil {
		t.Fatal(err)
	}
	network, shard := cfg.Section("NETWORK"), cfg.Section("SHARD")
	if !network.Key("offline_cluster").MustBool() || !network.Key("lan_only_cluster").MustBool() ||
		shard.Key("master_ip").String() != "127.0.0.1" || shard.Key("bind_ip").String() != "127.0.0.1" ||
		shard.Key("master_port").MustInt() <= 0 {
		t.Fatal("room is not offline with local shards")
	}
	for _, key := range []string{network.Key("cluster_password").String(), shard.Key("cluster_key").String()} {
		if key == "" || key == "former" {
			t.Fatal("test room reused credentials")
		}
	}
	caves, err := ini.Load(filepath.Join(root, "Caves", "server.ini"))
	if err != nil {
		t.Fatal(err)
	}
	if caves.Section("SHARD").HasKey("master_ip") || caves.Section("SHARD").HasKey("cluster_key") || caves.Section("SHARD").HasKey("master_port") {
		t.Fatal("test shard could still use the previous master")
	}
	if _, err := app.service.Apply(t.Context(), session.ID, "repeat", request); !errors.Is(err, ErrTargetExists) {
		t.Fatalf("duplicate deployment: %v", err)
	}
	for name, want := range map[string]string{
		"Source/Master/save/session/old/0000000001":                     "original",
		result.DirectoryName + "/Master/save/session/ACTIVE/0000000001": "world-snapshot",
	} {
		data, err := os.ReadFile(filepath.Join(app.saveRoot, name))
		if err != nil || string(data) != want {
			t.Fatalf("%s got %q, %v", name, data, err)
		}
	}
}
