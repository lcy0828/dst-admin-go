package saveimport

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestNewRoomOnlySurvivesRestartAndRejectsReplacement(t *testing.T) {
	app := newApplyTestApp(t)
	target := createManagedRoom(t, app, "Existing", "Existing", "placeholder-for-test", 12000, "original")
	archive := createZIP(t, append(importSaveEntries(), archiveTestEntry{
		name: "Master/save/shardindex", content: `return {session_id="ACTIVE"}`,
	}))
	ctx := t.Context()
	session, err := app.service.UploadForNewRoom(ctx, "", bytes.NewReader(archive), int64(len(archive)))
	if err != nil || !session.NewRoomOnly {
		t.Fatalf("upload: %v / new only %v", err, session.NewRoomOnly)
	}
	session, err = app.service.Analyze(ctx, session.ID)
	if err != nil || !session.NewRoomOnly || session.Status != StatusReady {
		t.Fatalf("analysis: %v / new only %v / %s", err, session.NewRoomOnly, session.Status)
	}
	service, err := NewService(app.service.config, app.store, app.rooms, app.runtime, app.backups, app.downloader)
	if err != nil {
		t.Fatal(err)
	}
	session, err = service.Get(session.ID)
	if err != nil || !session.NewRoomOnly {
		t.Fatalf("durable restriction missing: %v", err)
	}
	replace := ApplyRequest{CandidateID: session.Manifest.Candidates[0].ID, Mode: ApplyModeReplace, TargetRoomID: target.ID, Confirmation: target.Name, TokenPolicy: TokenPreserve, NetworkPolicy: NetworkPreserve, ModPolicy: ModsPreserve}
	create := ApplyRequest{CandidateID: replace.CandidateID, Mode: ApplyModeNew, DirectoryName: "NewRoom", TokenPolicy: TokenSource, NetworkPolicy: NetworkAuto, ModPolicy: ModsPreserve}
	for _, request := range []ApplyRequest{replace, create} {
		request.TargetRoomID = target.ID
		if _, err := service.Apply(ctx, session.ID, "blocked", request); !errors.Is(err, ErrInvalidRequest) {
			t.Fatalf("mode %q accepted an existing room: %v", request.Mode, err)
		}
	}
	conflict := create
	conflict.DirectoryName = "Existing"
	if _, err := service.Apply(ctx, session.ID, "directory-conflict", conflict); err == nil {
		t.Fatal("existing directory accepted")
	}
	result, err := service.Apply(ctx, session.ID, "new-room", create)
	if err != nil || result.RoomID == target.ID || result.DirectoryName != create.DirectoryName {
		t.Fatalf("create: %v / %+v", err, result)
	}
	if _, err := service.Apply(ctx, session.ID, "replayed", replace); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("applied session was reusable for replacement: %v", err)
	}
	for path, want := range map[string]string{
		"Existing/Master/save/session/old/0000000001":   "original",
		"NewRoom/Master/save/session/ACTIVE/0000000001": "world-snapshot",
	} {
		data, err := os.ReadFile(filepath.Join(app.saveRoot, path))
		if err != nil || string(data) != want {
			t.Fatalf("%s content %q / %v", path, data, err)
		}
	}
}
