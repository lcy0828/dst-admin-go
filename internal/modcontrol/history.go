package modcontrol

import (
	"bytes"
	"context"
	"log"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"dont/internal/mods"
	"dont/internal/roomops"
	"dont/internal/rooms"
)

func (s *Service) ModHistory(roomID string) (HistoryList, error) {
	if s.history == nil {
		return HistoryList{}, ErrHistoryUnavailable
	}
	if _, err := s.source.rooms.Room(roomID); err != nil {
		return HistoryList{}, err
	}
	return s.history.list(roomID)
}

func (s *Service) SaveModPreset(ctx context.Context, roomID, name string) (HistoryEntry, error) {
	if s.history == nil {
		return HistoryEntry{}, ErrHistoryUnavailable
	}
	name = strings.TrimSpace(name)
	if name == "" || utf8.RuneCountInString(name) > 40 || strings.IndexFunc(name, unicode.IsControl) >= 0 {
		return HistoryEntry{}, mods.ErrInvalidRequest
	}
	ctx, release, err := roomops.Acquire(ctx, roomID)
	if err != nil {
		return HistoryEntry{}, err
	}
	defer release()
	worlds, err := s.source.rooms.Worlds(roomID)
	if err != nil {
		return HistoryEntry{}, err
	}
	selected := make(map[string]bool, len(worlds))
	for _, w := range worlds {
		selected[w.ID] = true
	}
	snapshot, err := s.source.load(withPublicationSnapshot(ctx, proposal{roomID: roomID, roomOnly: true, action: "reconcile", readOnly: true, worldIDs: selected}))
	if err != nil {
		return HistoryEntry{}, err
	}
	if len(worlds) == 0 || len(worlds) != len(snapshot.before) || len(worlds) != len(snapshot.placements.Placements) {
		return HistoryEntry{}, ErrTopologyChanged
	}
	return s.saveSnapshot(snapshot, HistoryEntry{Kind: "preset", Action: "save", Status: "saved", Name: name})
}

func (s *Service) saveSnapshot(snapshot runtimeSnapshot, e HistoryEntry) (HistoryEntry, error) {
	e.RoomID, e.RoomName, e.CreatedAt = snapshot.room.ID, snapshot.room.Name, s.now().UTC()
	docs := make(map[string][]byte, len(snapshot.before))
	for id, original := range snapshot.before {
		w := snapshot.selected[id]
		var state mods.OverrideSnapshot
		var err error
		changes := []mods.ConfigurationFileModChange{}
		if e.Kind == "history" {
			next, exists := snapshot.contents[e.RoomID+"\x00"+id]
			if !exists {
				return HistoryEntry{}, ErrTopologyChanged
			}
			if bytes.Equal(original, next) {
				continue
			}
			state, _, changes, err = mods.CompareOverrideDocuments(original, next)
		} else if e.Kind == "preset" && len(original) > 0 {
			_, state, _, err = mods.NormalizeAndInspectModOverrides(string(original), false)
		} else {
			state, err = mods.InspectModOverride(original)
		}
		if err != nil {
			return HistoryEntry{}, err
		}
		world := HistoryWorld{WorldID: id, WorldName: w.Name, DirectoryName: w.DirectoryName, ModCount: len(state.Mods), Changes: changes}
		for _, item := range state.Mods {
			if item.Enabled {
				world.EnabledCount++
			}
		}
		e.Worlds = append(e.Worlds, world)
		if original == nil {
			original = []byte("return {}\n")
		}
		docs[id] = original
	}
	if len(docs) == 0 {
		return HistoryEntry{}, nil
	}
	sort.Slice(e.Worlds, func(i, j int) bool { return e.Worlds[i].WorldID < e.Worlds[j].WorldID })
	return s.history.save(e, docs)
}

// Save before the first write. An interrupted or partially completed publication
// remains restorable but must never be described as a successful operation.
func (s *Service) protectModConfiguration(p proposal, snapshot runtimeSnapshot) (string, error) {
	if s.history == nil || len(snapshot.before) == 0 {
		return "", nil
	}
	entry, err := s.saveSnapshot(snapshot, HistoryEntry{Kind: "history", Action: string(p.action), Status: "uncertain"})
	return entry.ID, err
}

func (s *Service) markHistoryApplied(id string) {
	if id == "" {
		return
	}
	if err := s.history.db.Table(s.history.table).Where("entry_id = ? AND kind = ?", id, "history").UpdateColumn("status", "applied").Error; err != nil {
		log.Printf("[ModHistory] cannot confirm configuration entry %s: %v", id, err)
	}
}

type RestoreRequest struct {
	WorldMapping             map[string]string `json:"worldMapping"`
	ExpectedRevisions        map[string]string `json:"expectedRevisions"`
	ExpectedTopologyRevision string            `json:"expectedTopologyRevision"`
	FilePlanRevision         string            `json:"filePlanRevision,omitempty"`
}

type RestoreWorld struct {
	WorldID       string                            `json:"worldId"`
	WorldName     string                            `json:"worldName"`
	SourceWorldID string                            `json:"sourceWorldId"`
	Changed       bool                              `json:"changed"`
	Changes       []mods.ConfigurationFileModChange `json:"changes"`
	MissingModIDs []string                          `json:"missingModIds"`
	Unverified    bool                              `json:"unverified"`
}
type RestorePreview struct {
	Worlds           []RestoreWorld    `json:"worlds"`
	Revisions        map[string]string `json:"revisions"`
	TopologyRevision string            `json:"topologyRevision"`
	Files            []RestoreFile     `json:"files,omitempty"`
	FilePlanRevision string            `json:"filePlanRevision,omitempty"`
}
type RestoreResult struct {
	mods.ConfigApplyResult
	RestoredFiles int `json:"restoredFiles"`
}

func (s *Service) restoreProposal(roomID, id string, input RestoreRequest, apply bool) (HistoryEntry, proposal, error) {
	if s.history == nil {
		return HistoryEntry{}, proposal{}, ErrHistoryUnavailable
	}
	if roomID == "" || len(input.WorldMapping) == 0 || len(input.WorldMapping) > maxHistoryWorlds {
		return HistoryEntry{}, proposal{}, ErrInvalidRequest
	}
	if apply && (len(input.WorldMapping) != len(input.ExpectedRevisions) || strings.TrimSpace(input.ExpectedTopologyRevision) == "") {
		return HistoryEntry{}, proposal{}, ErrInvalidRequest
	}
	room, err := s.source.rooms.Room(roomID)
	if err != nil {
		return HistoryEntry{}, proposal{}, err
	}
	if !room.Managed {
		return HistoryEntry{}, proposal{}, mods.ErrRoomNotManaged
	}
	entry, docs, err := s.history.load(roomID, id)
	if err != nil {
		return HistoryEntry{}, proposal{}, err
	}
	p := proposal{roomID: roomID, roomOnly: true, action: "restore", readOnly: !apply, worldIDs: map[string]bool{}, overrides: map[string][]byte{}}
	if entry.Kind == "preset" {
		p.action = "apply"
	}
	if input.FilePlanRevision != "" && entry.Kind != "verified" {
		return HistoryEntry{}, proposal{}, ErrInvalidRequest
	}
	if apply {
		p.revisions = input.ExpectedRevisions
	}
	size := 0
	for target, source := range input.WorldMapping {
		raw, ok := docs[source]
		if !ok || target == "" || entry.Kind != "preset" && source != target || apply && strings.TrimSpace(p.revisions[target]) == "" {
			return HistoryEntry{}, proposal{}, ErrInvalidRequest
		}
		size += len(raw)
		if size > maxHistoryDocuments {
			return HistoryEntry{}, proposal{}, ErrHistoryTooLarge
		}
		if entry.Kind == "preset" {
			if _, _, _, err := mods.NormalizeAndInspectModOverrides(string(raw), false); err != nil {
				return HistoryEntry{}, proposal{}, err
			}
		}
		p.worldIDs[target] = true
		p.overrides[roomID+"\x00"+target] = raw
	}
	return entry, p, nil
}

func (s *Service) PreviewModRestore(ctx context.Context, roomID, id string, input RestoreRequest) (RestorePreview, error) {
	entry, p, err := s.restoreProposal(roomID, id, input, false)
	if err != nil {
		return RestorePreview{}, err
	}
	snapshotCtx := withPublicationSnapshot(ctx, p)
	snapshot, err := s.source.load(snapshotCtx)
	if err != nil {
		return RestorePreview{}, err
	}
	result := RestorePreview{TopologyRevision: snapshot.placements.TopologyRevision, Revisions: map[string]string{}}
	items := mods.ModList{}
	var worlds []rooms.World
	for wid, src := range input.WorldMapping {
		w := snapshot.selected[wid]
		worlds = append(worlds, w)
		raw := snapshot.before[wid]
		next := p.overrides[roomID+"\x00"+wid]
		before, after, changes, err := mods.CompareOverrideDocuments(raw, next)
		if err != nil {
			return RestorePreview{}, err
		}
		result.Revisions[wid] = before.Revision
		result.Worlds = append(result.Worlds, RestoreWorld{WorldID: wid, WorldName: w.Name, SourceWorldID: src, Changed: !bytes.Equal(raw, next), Changes: changes, MissingModIDs: []string{}})
		for _, item := range after.Mods {
			ref, _ := mods.ParseReference(item.ModID)
			items.Items = append(items.Items, mods.ModState{SteamMod: mods.SteamMod{ID: item.ModID, Source: ref.Source, DirectoryName: ref.DirectoryName}, ConfiguredWorlds: []string{wid}, Enabled: item.Enabled})
		}
	}
	// Reuse the same grouped installation reads as the room page, without
	// Steam lookups or log scans. Each item describes just one world.
	s.observeRoomModFiles(snapshotCtx, snapshot.room, worlds, snapshot.placements, &items, false)
	for i := range result.Worlds {
		w := &result.Worlds[i]
		names := map[string]string{}
		missing := map[string]bool{}
		for _, item := range items.Items {
			if item.ConfiguredWorlds[0] != w.WorldID {
				continue
			}
			names[item.ID] = item.Name
			if !item.RuntimeObserved {
				w.Unverified = true
			} else if !item.Installed {
				missing[item.ID] = true
				w.MissingModIDs = append(w.MissingModIDs, item.ID)
			}
		}
		for j := range w.Changes {
			ch := &w.Changes[j]
			ch.Name = names[ch.ModID]
			ch.Missing = missing[ch.ModID]
		}
	}
	sort.Slice(result.Worlds, func(i, j int) bool { return result.Worlds[i].WorldID < result.Worlds[j].WorldID })
	if entry.Kind == "verified" {
		result.Files, result.FilePlanRevision = s.restoreFilePlan(ctx, entry, snapshot)
	}
	return result, ctx.Err()
}

func (s *Service) ApplyModRestore(ctx context.Context, roomID, id string, input RestoreRequest) (RestoreResult, error) {
	entry, p, err := s.restoreProposal(roomID, id, input, true)
	if err != nil {
		return RestoreResult{}, err
	}
	var out RestoreResult
	if input.FilePlanRevision != "" {
		ctx, cancel := context.WithTimeout(ctx, 4*time.Minute)
		defer cancel()
		restore := fileRestore{entry: entry, expected: input.FilePlanRevision}
		ctx, release, lockErr := s.lockRestore(ctx, &restore, p)
		if lockErr != nil {
			return out, lockErr
		}
		defer release()
		out.ConfigApplyResult, err = s.writePreparedOverrides(ctx, p, input.ExpectedTopologyRevision, &restore)
		out.RestoredFiles = restore.restored
	} else {
		out.ConfigApplyResult, err = s.applyPreparedOverrides(ctx, p, input.ExpectedTopologyRevision)
	}
	if err != nil {
		return out, err
	}
	if out.PublishedTargets == 0 && out.RestoredFiles == 0 {
		return out, mods.ErrNoChanges
	}
	out.Changes = []mods.ConfigChange{}
	out.Warnings = []string{}
	if out.PublishedTargets > 0 {
		worlds, worldErr := s.source.rooms.Worlds(roomID)
		if worldErr == nil {
			// A full-room preset can still specify different values per world.
			identical := len(worlds) == len(p.worldIDs)
			var first []byte
			for _, data := range p.overrides {
				if first == nil {
					first = data
				} else if !bytes.Equal(first, data) {
					identical = false
					break
				}
			}
			s.syncConfigurationModesAfterFileApply(ctx, roomID, identical, len(worlds) > 1)
		}
	}
	return out, nil
}
