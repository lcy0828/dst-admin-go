package modcontrol

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"slices"
	"sort"
	"time"

	"dont/internal/moddistribution"
	"dont/internal/mods"
	"dont/internal/roomops"
	"dont/shared"
)

var (
	ErrRestoreChanged       = errors.New("模组文件、配置或共用房间已改变，请重新预览")
	ErrFileRestoreUncertain = errors.New("文件恢复未全部确认，请重新读取各机器的模组版本，避免重复提交")
)

type retainedFiles interface {
	InstallationModVersions(context.Context, string, string, string) (shared.ModFileVersions, error)
	PreserveInstallationModVersion(context.Context, string, string, string, string) error
	ApplyInstallationModVersion(context.Context, string, string, string, string, string, io.ReaderAt, int64) (shared.ModFileVersions, error)
}

type RetainedMod struct {
	TargetID       string   `json:"targetId"`
	InstallationID string   `json:"installationId"`
	ModID          string   `json:"modId"`
	Version        string   `json:"version"`
	Revision       string   `json:"revision"`
	WorldIDs       []string `json:"worldIds"`
}

type RestoreFile struct {
	RetainedMod
	CurrentRevision string   `json:"currentRevision"`
	State           string   `json:"state"`
	AffectedRoomIDs []string `json:"affectedRoomIds"`
}

// Only the explicit mod-update restarter invokes this hook. Ordinary room
// starts never enumerate, hash or copy mod files. No timer or retry is added.
func (s *Service) PrepareRestartHistory(ctx context.Context, roomID string, worldIDs []string) func(context.Context) {
	if s.history == nil || len(worldIDs) == 0 || len(worldIDs) > maxHistoryWorlds {
		return nil
	}
	selected := map[string]bool{}
	for _, id := range worldIDs {
		selected[id] = true
	}
	p := proposal{roomID: roomID, roomOnly: true, readOnly: true, worldIDs: selected}
	beforeCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	before, err := s.source.load(withPublicationSnapshot(beforeCtx, p))
	if err != nil {
		log.Printf("[ModHistory] room=%s unable to capture pre-restart configuration: %v", roomID, err)
		return nil
	}
	files := s.restartFiles(beforeCtx, before)
	return func(ctx context.Context) {
		afterCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		after, err := s.source.load(withPublicationSnapshot(afterCtx, p))
		if err != nil || before.placements.TopologyRevision != after.placements.TopologyRevision {
			return
		}
		for id, data := range before.before {
			if !bytes.Equal(data, after.before[id]) {
				return
			}
		}
		if store, ok := s.installer.(retainedFiles); ok {
			for i, file := range files {
				if file.Revision == "" {
					continue
				}
				if err := store.PreserveInstallationModVersion(afterCtx, file.TargetID, file.InstallationID, file.ModID, file.Revision); err != nil {
					log.Printf("[ModHistory] room=%s mod=%s restart file could not be retained: %v", roomID, file.ModID, err)
					files[i].Revision = ""
				}
			}
		}
		_, err = s.saveSnapshot(before, HistoryEntry{Kind: "verified", Action: "restart", Name: "模组更新后已确认启动", Status: "saved", Retained: files})
		if err != nil {
			log.Printf("[ModHistory] room=%s could not save restart history: %v", roomID, err)
		}
	}
}

func (s *Service) restartFiles(ctx context.Context, snapshot runtimeSnapshot) []RetainedMod {
	files := map[string]*RetainedMod{}
	for _, placement := range snapshot.placements.Placements {
		state, err := mods.InspectModOverride(snapshot.before[placement.WorldID])
		if err != nil {
			return nil
		}
		for _, item := range state.Mods {
			if !item.Enabled {
				continue
			}
			key := placement.TargetID + "\x00" + placement.InstallationID + "\x00" + item.ModID
			if files[key] == nil {
				if len(files) >= 100 {
					return nil
				}
				files[key] = &RetainedMod{TargetID: placement.TargetID, InstallationID: placement.InstallationID, ModID: item.ModID}
			}
			files[key].WorldIDs = append(files[key].WorldIDs, placement.WorldID)
		}
	}
	keys := make([]string, 0, len(files))
	for key := range files {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	store, _ := s.installer.(retainedFiles)
	result := make([]RetainedMod, 0, len(keys))
	for _, key := range keys {
		f := files[key]
		sort.Strings(f.WorldIDs)
		if store != nil && ctx.Err() == nil {
			v, err := store.InstallationModVersions(ctx, f.TargetID, f.InstallationID, f.ModID)
			if err == nil && v.ModID == f.ModID && validModArtifactDigest(v.CurrentRevision) {
				f.Revision, f.Version = v.CurrentRevision, v.CurrentVersion
			}
		}
		result = append(result, *f)
	}
	return result
}

func (s *Service) restoreFilePlan(ctx context.Context, entry HistoryEntry, snapshot runtimeSnapshot) ([]RestoreFile, string) {
	store, ok := s.installer.(retainedFiles)
	if !ok || len(entry.Retained) == 0 {
		return nil, ""
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	canApply, changed := true, false
	scopes := map[string][]string{}
	var files []RestoreFile
	for _, file := range entry.Retained {
		selected, matched := false, true
		for _, pl := range snapshot.placements.Placements {
			if !slices.Contains(file.WorldIDs, pl.WorldID) {
				continue
			}
			selected = true
			if pl.TargetID != file.TargetID || pl.InstallationID != file.InstallationID {
				matched = false
			}
		}
		if !selected {
			continue
		}
		item := RestoreFile{RetainedMod: file, State: "unknown", AffectedRoomIDs: []string{}}
		key := file.TargetID + "\x00" + file.InstallationID
		if _, seen := scopes[key]; !seen {
			ids, err := s.InstallationRoomIDs(ctx, file.TargetID, file.InstallationID)
			scopes[key] = []string{}
			if err == nil && slices.Contains(ids, entry.RoomID) {
				scopes[key] = ids
			}
		}
		item.AffectedRoomIDs = scopes[key]
		if matched && len(scopes[key]) > 0 && validModArtifactDigest(file.Revision) && ctx.Err() == nil {
			current, err := store.InstallationModVersions(ctx, file.TargetID, file.InstallationID, file.ModID)
			if err == nil && current.ModID == file.ModID && (validModArtifactDigest(current.CurrentRevision) || current.CurrentRevision == shared.MissingModRevision) {
				item.CurrentRevision = current.CurrentRevision
				item.State = "missing"
				if current.CurrentRevision == file.Revision {
					item.State = "current"
				} else if slices.ContainsFunc(current.Versions, func(v shared.ModFileVersion) bool { return v.Revision == file.Revision }) {
					item.State = "available"
					changed = true
				}
			}
		}
		if item.State != "available" && item.State != "current" {
			canApply = false
		}
		files = append(files, item)
	}
	if !canApply || !changed || ctx.Err() != nil {
		return files, ""
	}
	reviewed, _ := json.Marshal([]any{entry.ID, snapshot.placements.TopologyRevision, snapshot.selectedIDs(), files})
	return files, shaHex(reviewed)
}

func (s runtimeSnapshot) selectedIDs() []string {
	ids := make([]string, 0, len(s.selected))
	for id := range s.selected {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

type fileRestore struct {
	entry       HistoryEntry
	expected    string
	files       []RestoreFile
	restored    int
	lockedRooms map[string]bool
}

// Always lock rooms before installations, matching the maintenance path.
// Re-enumerate all shared rooms and file revisions under these locks before
// any write. The caller keeps both sets of locks through configuration writes.
func (s *Service) lockRestore(ctx context.Context, r *fileRestore, p proposal) (context.Context, func(), error) {
	ids := []string{p.roomID}
	var installations []string
	for _, f := range r.entry.Retained {
		if !slices.ContainsFunc(f.WorldIDs, func(id string) bool { return p.worldIDs[id] }) {
			continue
		}
		key := installationResource(f.TargetID, f.InstallationID)
		if slices.Contains(installations, key) {
			continue
		}
		rooms, err := s.InstallationRoomIDs(ctx, f.TargetID, f.InstallationID)
		if err != nil || !slices.Contains(rooms, p.roomID) {
			return ctx, nil, ErrRestoreChanged
		}
		ids = append(ids, rooms...)
		installations = append(installations, key)
	}
	ctx, releaseRooms, err := roomops.AcquireMany(ctx, ids)
	if err != nil {
		return ctx, nil, err
	}
	ctx, releaseFiles, err := roomops.AcquireMany(ctx, installations)
	if err != nil {
		releaseRooms()
		return ctx, nil, err
	}
	r.lockedRooms = make(map[string]bool, len(ids))
	for _, id := range ids {
		r.lockedRooms[id] = true
	}
	return ctx, func() { releaseFiles(); releaseRooms() }, nil
}

// Keep the rest of the batch recoverable while this installation prunes
// old versions. Later entries still need their target, earlier entries need
// the copy of the original files should the user decide to undo the change.
func (r *fileRestore) protectedRevisions(index int) []string {
	var revisions []string
	for i, other := range r.files {
		if i == index || other.State != "available" || other.TargetID != r.files[index].TargetID {
			continue
		}
		revision := other.Revision
		if i < index {
			revision = other.CurrentRevision
		}
		if validModArtifactDigest(revision) {
			revisions = append(revisions, revision)
		}
	}
	return revisions
}

func (r *fileRestore) run(ctx context.Context, store retainedFiles) error {
	for i, f := range r.files {
		if f.State != "available" {
			continue
		}
		writeCtx := moddistribution.WithProtectedRevisions(ctx, r.protectedRevisions(i))
		result, err := store.ApplyInstallationModVersion(writeCtx, f.TargetID, f.InstallationID, f.ModID, f.CurrentRevision, f.Revision, nil, 0)
		if err != nil || result.ModID != f.ModID || result.CurrentRevision != f.Revision {
			log.Printf("[ModHistory] room=%s target=%s installation=%s mod=%s file recovery not confirmed: %v", r.entry.RoomID, f.TargetID, f.InstallationID, f.ModID, err)
			return ErrFileRestoreUncertain
		}
		r.restored++
	}
	return nil
}
