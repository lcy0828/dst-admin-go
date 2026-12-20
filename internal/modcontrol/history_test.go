package modcontrol

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"dont/internal/apicontract"
	"dont/internal/moddistribution"
	"dont/internal/modpublication"
	"dont/internal/mods"
	"dont/internal/rooms"
	"dont/internal/topology"
	"dont/shared"
	"github.com/google/jsonschema-go/jsonschema"
	"github.com/jinzhu/gorm"
)

func checkHistoryContract(t *testing.T, id string, result any) {
	t.Helper()
	catalog, err := apicontract.Default()
	if err != nil {
		t.Fatal(err)
	}
	op, ok := catalog.Operation(id)
	if !ok {
		t.Fatal(id)
	}
	contract, err := op.ResultSchema()
	if err != nil || contract.Responses["200"].DataSchema == nil {
		t.Fatal(id, err)
	}
	roundTrip := func(src, dst any) {
		t.Helper()
		raw, err := json.Marshal(src)
		if err != nil {
			t.Fatal(err)
		}
		if err = json.Unmarshal(raw, dst); err != nil {
			t.Fatal(err)
		}
	}
	var schema jsonschema.Schema
	roundTrip(contract.Responses["200"].DataSchema, &schema)
	validator, err := schema.Resolve(nil)
	if err != nil {
		t.Fatal(id, err)
	}
	var data any
	roundTrip(result, &data)
	if err = validator.Validate(data); err != nil {
		t.Fatal(id, err)
	}
}

func historyFixture(t *testing.T) (snapshotFixture, *Service, *modConfigurationPublisherFixture) {
	t.Helper()
	f := newSnapshotFixture(t)
	service, err := NewService(f.source, f.mods, &snapshotCoordinator{source: f.source})
	if err != nil {
		t.Fatal(err)
	}
	db, err := gorm.Open("sqlite3", filepath.Join(t.TempDir(), "history.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := service.ConfigureHistory(db, "test_"); err != nil {
		t.Fatal(err)
	}
	publisher := &modConfigurationPublisherFixture{}
	if err := service.ConfigureConfigurationPublisher(publisher); err != nil {
		t.Fatal(err)
	}
	return f, service, publisher
}

func saveMaster(t *testing.T, f snapshotFixture, content []byte) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(f.root, f.room.DirectoryName, f.master.DirectoryName, "modoverrides.lua"), content, 0640); err != nil {
		t.Fatal(err)
	}
}

func TestHistoryConfigChangeReviewAndRestore(t *testing.T) {
	ctx := context.Background()
	f, s, p := historyFixture(t)
	original := append([]byte("-- comment\n"), f.local...)
	saveMaster(t, f, original)
	state, err := mods.InspectModOverride(original)
	if err != nil {
		t.Fatal(err)
	}
	result, err := s.ApplyConfigurationFile(ctx, f.room.ID, f.master.ID, mods.ConfigurationFileApplyRequest{Content: strings.Replace(string(original), "easy", "hard", 1), ExpectedRevision: state.Revision})
	if err != nil || result.PublishedTargets != 1 {
		t.Fatal(result, err)
	}
	saveMaster(t, f, p.writes[f.room.ID+"/"+f.master.ID])
	if err := s.ConfigureHistory(s.history.db, "test_"); err != nil {
		t.Fatal(err)
	}
	history, err := s.ModHistory(f.room.ID)
	if err != nil || len(history.Items) != 1 {
		t.Fatalf("history=%+v err=%v", history, err)
	}
	entry := history.Items[0]
	checkHistoryContract(t, "listRoomModHistory", history)
	if entry.Status != "applied" || entry.Action != "configure" || len(entry.Worlds) != 1 || len(entry.Worlds[0].Changes) != 1 || !slices.Equal(entry.Worlds[0].Changes[0].ChangedKeys, []string{"mode"}) {
		t.Fatalf("wrong diff: %#v", entry)
	}
	raw, _ := json.Marshal(history)
	if bytes.Contains(raw, []byte("easy")) || bytes.Contains(raw, []byte("comment")) {
		t.Fatal("source leaked in summary")
	}
	input := RestoreRequest{WorldMapping: map[string]string{f.master.ID: f.master.ID}}
	preview, err := s.PreviewModRestore(ctx, f.room.ID, entry.ID, input)
	if err != nil || len(preview.Worlds) != 1 || !preview.Worlds[0].Changed || !preview.Worlds[0].Unverified {
		t.Fatal(preview, err)
	}
	if _, err = s.ApplyModRestore(ctx, f.room.ID, entry.ID, input); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("missing revision: %v", err)
	}
	input.ExpectedRevisions = preview.Revisions
	input.ExpectedTopologyRevision = "stale"
	if _, err = s.ApplyModRestore(ctx, f.room.ID, entry.ID, input); !errors.Is(err, ErrTopologyChanged) {
		t.Fatalf("stale placement: %v", err)
	}
	input.ExpectedTopologyRevision = preview.TopologyRevision
	applied, err := s.ApplyModRestore(ctx, f.room.ID, entry.ID, input)
	if err != nil || applied.PublishedTargets != 1 || !bytes.Equal(p.writes[f.room.ID+"/"+f.master.ID], original) {
		t.Fatalf("restore lost source: %v %v", applied, err)
	}
	saveMaster(t, f, original)
	var conflict *mods.RevisionConflictError
	if _, err = s.ApplyModRestore(ctx, f.room.ID, entry.ID, input); !errors.As(err, &conflict) {
		t.Fatalf("external change ignored: %v", err)
	}
	history, err = s.ModHistory(f.room.ID)
	if err != nil || len(history.Items) != 2 || history.Items[0].Action != "restore" {
		t.Fatal(history, err)
	}
	if _, err = s.DeleteModPreset(entry.ID); !errors.Is(err, ErrHistoryNotFound) {
		t.Fatalf("history deleted as preset: %v", err)
	}
	if _, err = s.PreviewModRestore(ctx, f.room.ID, entry.ID, RestoreRequest{WorldMapping: map[string]string{f.caves.ID: f.master.ID}}); !errors.Is(err, ErrInvalidRequest) {
		t.Fatal("history crossed worlds", err)
	}
}

func addHistoryRoom(f snapshotFixture) rooms.Room {
	other := rooms.Room{ID: "room-2", Name: "Second", DirectoryName: "Cluster_2", Managed: true}
	target := f.master
	target.RoomID = other.ID
	f.rooms.rooms = append(f.rooms.rooms, other)
	f.rooms.worlds[other.ID] = []rooms.World{target}
	f.placements.executions[other.ID] = []topology.ExecutionPlacement{testExecution(other, target, "second", "local", "local", "default")}
	return other
}

func TestHistorySharedPresetSourceAndPlacement(t *testing.T) {
	f, s, p := historyFixture(t)
	ctx := context.Background()
	for _, name := range []string{" ", "unsafe\nname", strings.Repeat("模", 41)} {
		if _, err := s.SaveModPreset(ctx, f.room.ID, name); err == nil {
			t.Fatal("invalid name")
		}
	}
	preset, err := s.SaveModPreset(ctx, f.room.ID, "  方案  ")
	if err != nil || len(preset.Worlds) != 2 || preset.Name != "方案" {
		t.Fatal(preset, err)
	}
	checkHistoryContract(t, "saveRoomModPreset", preset)
	other := addHistoryRoom(f)
	if err = os.MkdirAll(filepath.Join(f.root, other.DirectoryName, f.master.DirectoryName), 0750); err != nil {
		t.Fatal(err)
	}
	if err = s.ConfigureRuntimeFileObserver(&configFileRuntimeObserver{}); err != nil {
		t.Fatal(err)
	}
	input := RestoreRequest{WorldMapping: map[string]string{f.master.ID: f.caves.ID}}
	preview, err := s.PreviewModRestore(ctx, other.ID, preset.ID, input)
	if err != nil || len(preview.Worlds) != 1 || !slices.Equal(preview.Worlds[0].MissingModIDs, []string{"200"}) || preview.Worlds[0].Unverified || len(p.writes) > 0 {
		t.Fatal(preview, err)
	}
	input.ExpectedRevisions, input.ExpectedTopologyRevision = preview.Revisions, preview.TopologyRevision
	_, err = s.ApplyModRestore(ctx, other.ID, preset.ID, input)
	if err != nil || len(p.writes) != 1 || !bytes.Equal(p.writes[other.ID+"/"+f.master.ID], f.remote) {
		t.Fatal("wrong placement", p.writes, err)
	}
	history, err := s.ModHistory(other.ID)
	if err != nil || len(history.Presets) != 1 || len(history.Items) != 1 || history.Items[0].Action != "apply" {
		t.Fatal(history, err)
	}
	if _, err = s.PreviewModRestore(ctx, f.room.ID, history.Items[0].ID, input); !errors.Is(err, ErrHistoryNotFound) {
		t.Fatal("leaked other room", err)
	}
	if _, err = s.DeleteModPreset(preset.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = s.ApplyModRestore(ctx, other.ID, preset.ID, input); !errors.Is(err, ErrHistoryNotFound) {
		t.Fatal("deleted preset reused", err)
	}
}

func TestHistoryPublicationFailureAndBudget(t *testing.T) {
	f, s, p := historyFixture(t)
	ctx := context.Background()
	request := Request{Action: "remove", WorldIDs: []string{f.master.ID}, ModID: "100"}
	plan, err := s.Preview(ctx, f.room.ID, request)
	if err != nil {
		t.Fatal(err)
	}
	request.PlanHash, request.Confirmation = plan.PlanHash, plan.PlanHash
	pub, err := s.Publish(ctx, "job", f.room.ID, request)
	if err != nil || pub.Status != modpublication.StatusSucceeded {
		t.Fatal(err)
	}
	p.err = errors.New("receipt lost")
	state, _ := mods.InspectModOverride(f.remote)
	if _, err = s.SetEnabled(ctx, f.room.ID, "200", mods.EnableRequest{WorldIDs: []string{f.caves.ID}, Enabled: true, ExpectedRevision: state.Revision}); err == nil {
		t.Fatal("receipt was lost")
	}
	l, err := s.ModHistory(f.room.ID)
	if err != nil || len(l.Items) != 2 || l.Items[0].Status != "uncertain" || l.Items[1].Action != "remove" {
		t.Fatal(l, err)
	}
	old := l.Items[0]
	for i := 0; i < maxHistoryEntries; i++ {
		if _, err = s.history.save(old, map[string][]byte{f.caves.ID: f.remote}); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err = s.history.load(f.room.ID, old.ID); !errors.Is(err, ErrHistoryNotFound) {
		t.Fatal("not pruned", err)
	}
	old.Kind = "preset"
	for i := 0; i < maxModPresets; i++ {
		if _, err = s.history.save(old, map[string][]byte{f.caves.ID: f.remote}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = s.SaveModPreset(ctx, f.room.ID, "over"); !errors.Is(err, ErrPresetLimit) {
		t.Fatal("preset overflow", err)
	}
	l, err = s.ModHistory(f.room.ID)
	if err != nil || len(l.Presets) != maxModPresets || len(l.Items) != maxHistoryEntries {
		t.Fatal("retention", err)
	}
	if err := s.history.db.Table(s.history.table).Where("entry_id = ?", l.Items[0].ID).UpdateColumn("documents", []byte{1, 2}).Error; err != nil {
		t.Fatal(err)
	}
	if _, _, err = s.history.load(f.room.ID, l.Items[0].ID); !errors.Is(err, ErrHistoryUnavailable) {
		t.Fatalf("corruption: %v", err)
	}
}

type historyFiles struct {
	installationContentFetcherFixture
	version       shared.ModFileVersions
	saved, writes int
	fail          bool
}

func (f *historyFiles) InstallationModVersions(context.Context, string, string, string) (shared.ModFileVersions, error) {
	return f.version, nil
}
func (f *historyFiles) PreserveInstallationModVersion(_ context.Context, _, _, _, expected string) error {
	if expected != f.version.CurrentRevision {
		return errors.New("changed")
	}
	f.saved++
	return nil
}
func (f *historyFiles) ApplyInstallationModVersion(_ context.Context, _, _, _, expected, revision string, _ io.ReaderAt, _ int64) (shared.ModFileVersions, error) {
	f.writes++
	if f.fail || expected != f.version.CurrentRevision {
		return shared.ModFileVersions{}, errors.New("unknown")
	}
	f.version.CurrentRevision = revision
	return f.version, nil
}

func TestHistoryReadyRestartAndFileScope(t *testing.T) {
	ctx := context.Background()
	f, s, p := historyFixture(t)
	latest := strings.Repeat("a", 64)
	old := strings.Repeat("b", 64)
	files := &historyFiles{version: shared.ModFileVersions{ModID: "100", CurrentRevision: old}}
	s.installer = files
	finish := s.PrepareRestartHistory(ctx, f.room.ID, []string{f.master.ID})
	if finish == nil {
		t.Fatal("capture not prepared")
	}
	saveMaster(t, f, f.remote)
	finish(ctx)
	l, err := s.ModHistory(f.room.ID)
	if err != nil || len(l.Items) != 0 || files.saved != 0 {
		t.Fatal("drift labeled verified", err)
	}
	saveMaster(t, f, f.local)
	s.PrepareRestartHistory(ctx, f.room.ID, []string{f.master.ID})(ctx)
	l, err = s.ModHistory(f.room.ID)
	if err != nil || len(l.Items) != 1 || l.Items[0].Kind != "verified" || files.saved != 1 {
		t.Fatal(l, err)
	}
	id := l.Items[0].ID
	input := RestoreRequest{WorldMapping: map[string]string{f.master.ID: f.master.ID}}
	files.version.CurrentRevision = latest
	v, err := s.PreviewModRestore(ctx, f.room.ID, id, input)
	if err != nil || v.FilePlanRevision != "" || len(v.Files) != 1 || v.Files[0].State != "missing" {
		t.Fatal(v, err)
	}
	files.version.Versions = []shared.ModFileVersion{{Revision: old}}
	v, err = s.PreviewModRestore(ctx, f.room.ID, id, input)
	if err != nil || v.FilePlanRevision == "" || len(v.Files) != 1 || v.Files[0].State != "available" {
		t.Fatal(v, err)
	}
	input.ExpectedRevisions, input.ExpectedTopologyRevision = v.Revisions, v.TopologyRevision
	if _, err = s.ApplyModRestore(ctx, f.room.ID, id, input); !errors.Is(err, mods.ErrNoChanges) || files.writes > 0 {
		t.Fatal("file restore must be explicit", err)
	}
	input.FilePlanRevision = v.FilePlanRevision
	checkHistoryContract(t, "previewRoomModRestore", v)
	addHistoryRoom(f)
	if _, err = s.ApplyModRestore(ctx, f.room.ID, id, input); !errors.Is(err, ErrRestoreChanged) || files.writes > 0 {
		t.Fatal("scope change not caught", err)
	}
	v, err = s.PreviewModRestore(ctx, f.room.ID, id, input)
	if err != nil || len(v.Files[0].AffectedRoomIDs) != 2 {
		t.Fatal(v, err)
	}
	input.FilePlanRevision = v.FilePlanRevision
	files.fail = true
	if _, err = s.ApplyModRestore(ctx, f.room.ID, id, input); !errors.Is(err, ErrFileRestoreUncertain) || files.writes != 1 {
		t.Fatal("missing receipt retried", err)
	}
	files.fail = false
	result, err := s.ApplyModRestore(ctx, f.room.ID, id, input)
	if err != nil || result.RestoredFiles != 1 || result.PublishedTargets != 0 || files.version.CurrentRevision != old || len(p.writes) > 0 {
		t.Fatal(result, err)
	}
	checkHistoryContract(t, "applyRoomModRestore", result)
}

type batchFiles struct {
	*historyFiles
	protected [][]string
}

func (b *batchFiles) ApplyInstallationModVersion(ctx context.Context, _, _, id, _, revision string, _ io.ReaderAt, _ int64) (shared.ModFileVersions, error) {
	protected, err := moddistribution.ProtectedRevisions(ctx)
	b.protected = append(b.protected, protected)
	return shared.ModFileVersions{ModID: id, CurrentRevision: revision}, err
}

func TestHistoryBatchProtectsNextTargetAndPreviousOriginal(t *testing.T) {
	a, b := strings.Repeat("a", 64), strings.Repeat("b", 64)
	c, d := strings.Repeat("c", 64), strings.Repeat("d", 64)
	r := fileRestore{files: []RestoreFile{
		{RetainedMod: RetainedMod{ModID: "100", TargetID: "local", Revision: a}, State: "available", CurrentRevision: b},
		{RetainedMod: RetainedMod{ModID: "200", TargetID: "local", Revision: c}, State: "available", CurrentRevision: d},
		{RetainedMod: RetainedMod{ModID: "300", TargetID: "agent:test", Revision: b}, State: "available", CurrentRevision: shared.MissingModRevision},
	}}
	store := &batchFiles{historyFiles: &historyFiles{}}
	if err := r.run(context.Background(), store); err != nil {
		t.Fatal(err)
	}
	if r.restored != 3 || !slices.Equal(store.protected[0], []string{c}) || !slices.Equal(store.protected[1], []string{b}) || len(store.protected[2]) != 0 {
		t.Fatal(store.protected)
	}
}

type retryPreview struct {
	*snapshotCoordinator
	planner *modpublication.Planner
}

func (r retryPreview) Preview(ctx context.Context, roomID string) (modpublication.Plan, error) {
	return r.planner.Preview(ctx, roomID)
}

type historyRuntime struct{ modpublication.Runtime }

func (historyRuntime) Observe(_ context.Context, p modpublication.AppliedPlacement) (modpublication.RuntimeObservation, error) {
	return modpublication.RuntimeObservation{TargetID: p.TargetID, NodeID: p.NodeID, InstallationID: p.InstallationID, Online: true, Capabilities: []string{modpublication.RequiredCapability}, AvailableBytes: 1 << 30}, nil
}

func TestHistoryRejectsTerminalRetryAfterDiskEdit(t *testing.T) {
	f, s, _ := historyFixture(t)
	ctx := context.Background()
	f.driver.overrides[f.room.DirectoryName+"\x00"+f.caves.DirectoryName] = []byte("return {}\n")
	planner, err := modpublication.NewPlanner(f.source, f.source, &installationContentFixture{}, historyRuntime{}, "")
	if err != nil {
		t.Fatal(err)
	}
	c := retryPreview{snapshotCoordinator: &snapshotCoordinator{source: f.source}, planner: planner}
	s.coordinator = c
	req := Request{Action: "remove", ModID: "100", WorldIDs: []string{f.master.ID}}
	plan, err := s.Preview(ctx, f.room.ID, req)
	if err != nil || !plan.Ready {
		t.Fatal(plan, err)
	}
	c.current = modpublication.Publication{RoomID: f.room.ID, Plan: plan, Status: modpublication.StatusRolledBack}
	saveMaster(t, f, append([]byte("-- edited since failure\n"), f.local...))
	if _, err := s.Retry(ctx, "job", "test"); !errors.Is(err, modpublication.ErrPlanChanged) || len(c.published) > 0 {
		t.Fatal("manual changes lost", err)
	}
	saveMaster(t, f, f.local)
	if _, err := s.Retry(ctx, "job", "test"); err != nil || len(c.published) != 1 {
		t.Fatal("unchanged retry should work", err)
	}
	l, err := s.ModHistory(f.room.ID)
	if err != nil || len(l.Items) != 1 || len(l.Items[0].Worlds) != 1 || l.Items[0].Worlds[0].WorldID != f.master.ID {
		t.Fatal(l, err)
	}
}

func TestHistoryRejectsInvalidPresetAndAllowsLargeDiff(t *testing.T) {
	f, s, _ := historyFixture(t)
	saveMaster(t, f, []byte("return { location='forest', overrides={} }"))
	if _, err := s.SaveModPreset(context.Background(), f.room.ID, "bad"); err == nil {
		t.Fatal("world settings accepted as mods")
	}
	many := make([]mods.ConfigurationFileModChange, 5000)
	entry, err := s.history.save(HistoryEntry{Kind: "history", RoomID: f.room.ID, Worlds: []HistoryWorld{{WorldID: f.master.ID, Changes: many}}}, map[string][]byte{f.master.ID: f.local})
	if err != nil || !entry.Worlds[0].ChangesTruncated || len(entry.Worlds[0].Changes) >= len(many) {
		t.Fatal("summary not bounded", err)
	}
	_, docs, err := s.history.load(f.room.ID, entry.ID)
	if err != nil || !bytes.Equal(docs[f.master.ID], f.local) {
		t.Fatal("summary truncation affected restore data", err)
	}
}
