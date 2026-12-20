package mods

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"dont/internal/backups"
	"dont/internal/moddistribution"
	"dont/internal/operationprogress"
	"dont/internal/requesttiming"
	"dont/internal/roomops"
	"dont/internal/rooms"
	"dont/internal/runtimeguard"
)

type RoomCatalog interface {
	List() ([]rooms.Room, error)
	Room(string) (rooms.Room, error)
	World(string, string) (rooms.World, error)
	Worlds(string) ([]rooms.World, error)
}

type Runtime interface {
	IsRunning(context.Context, string, string) (bool, error)
}

type BackupCreator interface {
	Create(context.Context, string, string, backups.Kind, string) (backups.Backup, error)
}

type Config struct {
	SaveRoot            string
	ServerRoot          string
	WorkshopContentRoot string
	UGCRoot             string
	AppID               string
}

type Service struct {
	config    Config
	rooms     RoomCatalog
	runtime   Runtime
	backups   BackupCreator
	metadata  MetadataProvider
	parser    ModInfoParser
	runner    DownloadRunner
	now       func() time.Time
	locksMu   sync.Mutex
	locks     map[string]*sync.Mutex
	libraryMu sync.RWMutex
	guard     runtimeguard.MutationGuard
}

func (s *Service) ConfigureMutationGuard(guard runtimeguard.MutationGuard) {
	s.guard = guard
}

type modAggregate struct {
	configured []string
	enabled    []string
	installed  []string
	loaded     []string
}

func NewService(config Config, roomCatalog RoomCatalog, runtime Runtime, backupCreator BackupCreator, metadata MetadataProvider, parser ModInfoParser, runner DownloadRunner) (*Service, error) {
	if roomCatalog == nil || runtime == nil || backupCreator == nil || metadata == nil || parser == nil || runner == nil {
		return nil, errors.New("rooms, runtime, backups, metadata, parser, and runner are required")
	}
	if strings.TrimSpace(config.AppID) == "" {
		config.AppID = "322330"
	}
	var err error
	for _, item := range []struct {
		name string
		path *string
	}{
		{"save root", &config.SaveRoot}, {"server root", &config.ServerRoot},
		{"workshop content root", &config.WorkshopContentRoot}, {"UGC root", &config.UGCRoot},
	} {
		*item.path, err = absolutePath(*item.path)
		if err != nil {
			return nil, fmt.Errorf("resolve %s: %w", item.name, err)
		}
	}
	return &Service{
		config: config, rooms: roomCatalog, runtime: runtime, backups: backupCreator,
		metadata: metadata, parser: parser, runner: runner, now: time.Now, locks: make(map[string]*sync.Mutex),
	}, nil
}

func (s *Service) Search(ctx context.Context, options SearchOptions) (SearchResult, error) {
	result, err := s.metadata.Search(ctx, options)
	for index := range result.Items {
		normalizeSteamModCollections(&result.Items[index])
	}
	return result, err
}

func (s *Service) roomLock(roomID string) *sync.Mutex {
	s.locksMu.Lock()
	defer s.locksMu.Unlock()
	if s.locks[roomID] == nil {
		s.locks[roomID] = &sync.Mutex{}
	}
	return s.locks[roomID]
}

func (s *Service) acquireRoom(ctx context.Context, roomID string) (context.Context, func(), error) {
	ctx, releaseRoom, err := roomops.Acquire(ctx, roomID)
	if err != nil {
		return ctx, nil, err
	}
	lock := s.roomLock(roomID)
	lock.Lock()
	var once sync.Once
	return ctx, func() {
		once.Do(func() {
			lock.Unlock()
			releaseRoom()
		})
	}, nil
}

func (s *Service) List(ctx context.Context, roomID string) (ModList, error) {
	ctx, release, err := s.acquireRoom(ctx, roomID)
	if err != nil {
		return ModList{}, err
	}
	defer release()
	s.libraryMu.RLock()
	defer s.libraryMu.RUnlock()
	room, roomPath, err := s.resolveRoom(roomID)
	if err != nil {
		return ModList{}, err
	}
	worlds, err := s.rooms.Worlds(roomID)
	if err != nil {
		return ModList{}, err
	}
	aggregates := make(map[string]*modAggregate)
	ensure := func(id string) *modAggregate {
		if aggregates[id] == nil {
			aggregates[id] = &modAggregate{}
		}
		return aggregates[id]
	}
	for _, world := range worlds {
		document, loadErr := loadModOverride(filepath.Join(roomPath, world.DirectoryName, "modoverrides.lua"))
		if loadErr != nil {
			return ModList{}, fmt.Errorf("read %s modoverrides.lua: %w", world.Name, loadErr)
		}
		for _, entry := range document.root.entries {
			ref, valid := configuredReference(entry)
			if !valid {
				continue
			}
			id := ref.ID
			item := ensure(id)
			item.configured = append(item.configured, world.ID)
			if modEnabled(entry.value) {
				item.enabled = append(item.enabled, world.ID)
			}
		}
		running, _ := s.runtime.IsRunning(ctx, roomID, world.ID)
		for _, id := range scanInstalledIDs(s.ugcCandidates(room, world)) {
			item := aggregates[id]
			if item == nil {
				continue
			}
			item.installed = append(item.installed, world.ID)
			if running && logContainsMod(filepath.Join(roomPath, world.DirectoryName, "server_log.txt"), id) {
				item.loaded = append(item.loaded, world.ID)
			}
		}
	}
	manifest, manifestErr := loadWorkshopManifest(s.workshopManifestPath())
	return s.buildModList(ctx, aggregates, manifest, manifestErr)
}

// ListFromOverrides builds the room-level Mod view from placement-aware
// modoverrides.lua bytes. Installed/loaded state remains empty because those
// observations belong to each runtime target, not the controller filesystem.
// Workshop metadata is optional enrichment and must not delay these facts.
func (s *Service) ListFromOverrides(ctx context.Context, roomID string, contents map[string][]byte) (ModList, error) {
	room, err := s.rooms.Room(roomID)
	if err != nil {
		return ModList{}, err
	}
	if !room.Managed {
		return ModList{}, ErrRoomNotManaged
	}
	finishParse := requesttiming.Start(ctx, "mods.overrides_parse")
	aggregates := make(map[string]*modAggregate)
	worldIDs := make([]string, 0, len(contents))
	for worldID := range contents {
		worldIDs = append(worldIDs, worldID)
	}
	sort.Strings(worldIDs)
	for _, worldID := range worldIDs {
		content := contents[worldID]
		document, parseErr := parseModOverrideContent(content, 0o640, len(content) > 0, "modoverrides.lua")
		if parseErr != nil {
			finishParse()
			return ModList{}, fmt.Errorf("read world %s modoverrides.lua: %w", worldID, parseErr)
		}
		for _, entry := range document.root.entries {
			ref, valid := configuredReference(entry)
			if !valid {
				continue
			}
			id := ref.ID
			item := aggregates[id]
			if item == nil {
				item = &modAggregate{}
				aggregates[id] = item
			}
			item.configured = append(item.configured, worldID)
			if modEnabled(entry.value) {
				item.enabled = append(item.enabled, worldID)
			}
		}
	}
	finishParse()
	items := make([]ModState, 0, len(aggregates))
	for id, aggregate := range aggregates {
		item := ModState{
			SteamMod: steamIdentity(id), Configured: len(aggregate.configured) > 0, Enabled: len(aggregate.enabled) > 0,
			ConfiguredWorlds: uniqueStrings(aggregate.configured), EnabledWorlds: uniqueStrings(aggregate.enabled),
			InstalledWorlds: []string{}, LoadedWorlds: []string{}, Warnings: []string{},
		}
		normalizeSteamModCollections(&item.SteamMod)
		items = append(items, item)
	}
	sort.Slice(items, func(i, j int) bool { return items[i].ID < items[j].ID })
	return ModList{Items: items, Total: len(items), CheckedAt: s.now().UTC()}, nil
}

func (s *Service) Library(ctx context.Context) (ModList, error) {
	s.libraryMu.RLock()
	defer s.libraryMu.RUnlock()
	aggregates := make(map[string]*modAggregate)
	ensure := func(id string) {
		if aggregates[id] == nil {
			aggregates[id] = &modAggregate{}
		}
	}
	for _, id := range scanNumericDirectories(s.config.WorkshopContentRoot) {
		ensure(id)
	}
	manifest, manifestErr := loadWorkshopManifest(s.workshopManifestPath())
	for id := range manifest {
		ensure(id)
	}
	setup, setupErr := loadSetup(s.setupPath())
	if setupErr != nil {
		return ModList{}, setupErr
	}
	for _, id := range setupIDs(setup.data) {
		ensure(id)
	}
	return s.buildModList(ctx, aggregates, manifest, manifestErr)
}

// Describe resolves Workshop metadata for runtime-owned content without
// assuming that the Controller has downloaded the same Mod.
func (s *Service) Describe(ctx context.Context, modIDs []string) (map[string]SteamMod, error) {
	return s.describe(ctx, modIDs, false)
}

// Metadata supplies the same localized display fields as Workshop details.
// UI callers load it separately from disk facts; runtime operations use Describe.
func (s *Service) Metadata(ctx context.Context, modIDs []string) (map[string]SteamMod, error) {
	items, err := s.describe(ctx, modIDs, true)
	var incomplete []string
	_, deferredEnrichment := s.metadata.(*Workshop)
	for _, id := range uniqueModIDs(modIDs) {
		item := items[id]
		if strings.TrimSpace(item.Name) == "" || !deferredEnrichment && strings.TrimSpace(item.Author) == "" {
			incomplete = append(incomplete, id)
		}
	}
	if len(incomplete) > 0 {
		err = errors.Join(err, fmt.Errorf("%d 个模组的工坊资料未补全 (Workshop %s)", len(incomplete), strings.Join(incomplete, ", ")))
	}
	return items, err
}

func (s *Service) CachedMetadata(ctx context.Context, modIDs []string) (map[string]SteamMod, error) {
	if len(modIDs) > 100 {
		return nil, ErrInvalidRequest
	}
	for _, id := range modIDs {
		if !validModID(id) {
			return nil, ErrInvalidModID
		}
	}
	if reader, ok := s.metadata.(interface {
		CachedMetadata(context.Context, []string) (map[string]SteamMod, error)
	}); ok {
		return reader.CachedMetadata(ctx, modIDs)
	}
	return map[string]SteamMod{}, nil
}

func (s *Service) describe(ctx context.Context, modIDs []string, displayMetadata bool) (map[string]SteamMod, error) {
	defer requesttiming.Start(ctx, "mods.metadata")()
	ids := uniqueModIDs(modIDs)
	if len(ids) > 4096 {
		return nil, ErrInvalidRequest
	}
	for _, id := range ids {
		if !validModID(id) {
			return nil, ErrInvalidModID
		}
	}
	result := make(map[string]SteamMod, len(ids))
	var failures []error
	timeout := 5 * time.Second
	if displayMetadata {
		timeout = 8 * time.Second
	}
	metadataCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	summaryProvider, summarySupported := s.metadata.(interface {
		Summaries(context.Context, []string) (map[string]SteamMod, error)
	})
	for start := 0; start < len(ids); start += 100 {
		end := start + 100
		if end > len(ids) {
			end = len(ids)
		}
		var items map[string]SteamMod
		var err error
		if summarySupported && !displayMetadata {
			items, err = summaryProvider.Summaries(metadataCtx, ids[start:end])
		} else if display, ok := s.metadata.(interface {
			DisplayMetadata(context.Context, []string) (map[string]SteamMod, error)
		}); ok && displayMetadata {
			items, err = display.DisplayMetadata(metadataCtx, ids[start:end])
		} else {
			items, err = s.metadata.Details(metadataCtx, ids[start:end])
		}
		if err != nil {
			failures = append(failures, err)
		}
		// Machine inventories use API summaries for update evidence. Keep known
		// thumbnails/names when that API omits an item, without fetching HTML or
		// treating a display cache as proof that installed files are current.
		var cached map[string]SteamMod
		if !displayMetadata {
			cached, _ = s.CachedMetadata(ctx, ids[start:end])
		}
		for _, id := range ids[start:end] {
			item := items[id]
			mergeCachedDisplay(&item, cached[id])
			item.ID = id
			normalizeSteamModCollections(&item)
			result[id] = item
		}
	}
	if displayMetadata && metadataCtx.Err() != nil {
		failures = append(failures, metadataCtx.Err())
	}
	return result, errors.Join(failures...)
}

func (s *Service) buildModList(ctx context.Context, aggregates map[string]*modAggregate, manifest map[string]workshopManifestItem, manifestErr error) (ModList, error) {
	ids := make([]string, 0, len(aggregates))
	for id := range aggregates {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	workshopIDs := make([]string, 0, len(ids))
	for _, id := range ids {
		if validModID(id) {
			workshopIDs = append(workshopIDs, id)
		}
	}
	metadata, metadataErr := s.Describe(ctx, workshopIDs)
	defer requesttiming.Start(ctx, "mods.local_files_and_merge")()
	items := make([]ModState, 0, len(ids))
	for _, id := range ids {
		aggregate := aggregates[id]
		state := ModState{
			SteamMod: metadata[id], Configured: len(aggregate.configured) > 0, Enabled: len(aggregate.enabled) > 0,
			Installed: len(aggregate.installed) > 0, Loaded: len(aggregate.loaded) > 0,
			ConfiguredWorlds: uniqueStrings(aggregate.configured), EnabledWorlds: uniqueStrings(aggregate.enabled),
			InstalledWorlds: uniqueStrings(aggregate.installed), LoadedWorlds: uniqueStrings(aggregate.loaded), Warnings: []string{},
		}
		state.ID = id
		ref, _ := ParseReference(id)
		state.Source, state.DirectoryName = ref.Source, ref.DirectoryName
		normalizeSteamModCollections(&state.SteamMod)
		state.LatestVersion = state.Version
		if manifestItem, ok := manifest[id]; ok && !moddistribution.WorkshopFilesRestored(s.config.WorkshopContentRoot, id) {
			state.WorkshopManifest = true
			if !manifestItem.UpdatedAt.IsZero() {
				updated := manifestItem.UpdatedAt
				state.ManifestUpdatedAt = &updated
			}
		}
		downloadPath := s.downloadedPath(id)
		if ref.Source == "local" {
			downloadPath = filepath.Join(s.config.ServerRoot, "mods", ref.DirectoryName)
			if info, err := os.Lstat(downloadPath); err == nil && info.IsDir() {
				state.Installed = true
				state.InstalledWorlds = append([]string(nil), state.ConfiguredWorlds...)
			}
		}
		state.Downloaded = directoryExists(downloadPath)
		modified := latestModTime(downloadPath)
		if state.ManifestUpdatedAt != nil && state.ManifestUpdatedAt.After(modified) {
			modified = *state.ManifestUpdatedAt
		}
		if !modified.IsZero() {
			modified = modified.UTC()
			state.LocalUpdatedAt = &modified
		}
		if state.WorkshopManifest && !state.Downloaded {
			state.Warnings = append(state.Warnings, "Steam 清单存在记录，但 Workshop 下载目录缺失")
		}
		modInfoPath := filepath.Join(downloadPath, "modinfo.lua")
		if state.Downloaded {
			if _, statErr := safeRegularFile(modInfoPath); statErr != nil {
				state.Warnings = append(state.Warnings, "已下载目录缺少安全可读的 modinfo.lua")
				if ref.Source == "local" {
					state.Installed, state.InstalledWorlds = false, []string{}
				}
			} else {
				mergeLocalModInfo(&state.SteamMod, literalModMetadata(modInfoPath))
			}
		}
		state.applyHealth()
		items = append(items, state)
	}
	result := ModList{Items: items, Total: len(items), CheckedAt: s.now().UTC()}
	if metadataErr != nil {
		result.MetadataWarning = metadataErr.Error()
	}
	if manifestErr != nil {
		if result.MetadataWarning != "" {
			result.MetadataWarning += "; "
		}
		result.MetadataWarning += manifestErr.Error()
	}
	for _, item := range items {
		if item.Health == HealthHealthy || item.Health == HealthDisabled {
			result.Healthy++
		} else {
			result.Attention++
		}
	}
	return result, nil
}

func (state *ModState) applyHealth() {
	state.Health, state.HealthMessage, state.RepairAction = HealthHealthy, "Mod 文件与配置状态正常", ""
	if state.Source == "local" {
		switch {
		case state.Configured && !state.Enabled:
			state.Health, state.HealthMessage = HealthDisabled, "所有已配置分片均已禁用"
		case !state.Installed:
			state.Health, state.HealthMessage = HealthNotInstalled, "运行节点缺少完整的本地模组目录，请检查 modinfo.lua"
		}
		return
	}
	if state.Downloaded && len(state.Warnings) > 0 && strings.Contains(state.Warnings[0], "缺少") {
		state.Health, state.HealthMessage, state.RepairAction = HealthCorrupt, "下载目录不完整", "repair"
		return
	}
	if state.Configured && !state.Downloaded && !state.Installed {
		state.Health, state.HealthMessage, state.RepairAction = HealthNotDownloaded, "已配置但尚未下载", "repair"
		return
	}
	if state.Configured && state.Downloaded && !state.Installed {
		state.Health, state.HealthMessage, state.RepairAction = HealthNotInstalled, "Workshop 已下载，UGC 尚未安装；启动分片后由 DST 完成安装", "restart"
		return
	}
	if state.LocalUpdatedAt != nil && !state.UpdatedAt.IsZero() && state.UpdatedAt.After(state.LocalUpdatedAt.Add(time.Second)) {
		state.Health, state.HealthMessage, state.RepairAction = HealthUpdateAvailable, "Steam Workshop 有更新", "update"
		return
	}
	if len(state.Warnings) > 0 {
		state.Health, state.HealthMessage, state.RepairAction = HealthParseWarning, "modinfo.lua 需要 Lua fallback", "configure"
		return
	}
	if state.Configured && !state.Enabled {
		state.Health, state.HealthMessage = HealthDisabled, "所有已配置分片均已禁用"
	}
}

func mergeLocalModInfo(item *SteamMod, values map[string]interface{}) {
	for key, target := range map[string]*string{
		"name": &item.Name, "author": &item.Author, "version": &item.Version, "description": &item.Description,
	} {
		if value, ok := values[key].(string); ok && strings.TrimSpace(value) != "" {
			*target = strings.TrimSpace(value)
		}
	}
}

func (s *Service) Install(ctx context.Context, jobID, roomID string, request InstallRequest, output io.Writer) (ActionResult, error) {
	if err := s.requireLocalRoom(roomID); err != nil {
		return ActionResult{}, err
	}
	if _, err := s.Download(ctx, DownloadRequest{ModID: request.ModID, IncludeDependencies: request.IncludeDependencies}, output); err != nil {
		return ActionResult{}, err
	}
	return s.AddToRoom(ctx, jobID, roomID, request.ModID, AddToRoomRequest{
		WorldIDs: request.WorldIDs, Enabled: request.Enabled, IncludeDependencies: request.IncludeDependencies,
	})
}

func (s *Service) Download(ctx context.Context, request DownloadRequest, output io.Writer) (ActionResult, error) {
	if !validModID(request.ModID) {
		return ActionResult{}, &FieldError{Fields: map[string]string{"modId": "Workshop ID 必须为数字"}}
	}
	operationprogress.Report(ctx, operationprogress.Update{Stage: operationprogress.StageModInspect, Percent: 0, Message: "正在检查模组及依赖"})
	ids, err := s.resolveDependencies(ctx, request.ModID, request.IncludeDependencies)
	if err != nil {
		return ActionResult{}, err
	}
	operationprogress.Report(ctx, operationprogress.Update{Stage: operationprogress.StageModInspect, Percent: 100, Message: fmt.Sprintf("已确认 %d 个待下载模组", len(ids))})
	return s.downloadLibraryMods(ctx, ids, output, "下载")
}

// DownloadLibraryMods downloads all requested Workshop items in one SteamCMD
// request. It is the direct path used by installation-scoped user actions.
func (s *Service) DownloadLibraryMods(ctx context.Context, modIDs []string, output io.Writer) (ActionResult, error) {
	ids := uniqueModIDs(modIDs)
	if len(ids) == 0 {
		return ActionResult{}, ErrInvalidModID
	}
	for _, id := range ids {
		if !validModID(id) {
			return ActionResult{}, ErrInvalidModID
		}
	}
	return s.downloadLibraryMods(ctx, ids, output, "更新")
}

func (s *Service) rememberWorkshopFiles(ctx context.Context, ids []string, output io.Writer) {
	if warn := moddistribution.RememberWorkshopFiles(ctx, s.config.ServerRoot, s.config.WorkshopContentRoot, ids); warn != nil && output != nil {
		_, _ = fmt.Fprintln(output, warn)
	}
}

func (s *Service) downloadLibraryMods(ctx context.Context, ids []string, output io.Writer, action string) (ActionResult, error) {
	ctx, release, err := roomops.Acquire(ctx, "workshop:"+s.config.WorkshopContentRoot)
	if err != nil {
		return ActionResult{}, err
	}
	defer release()
	operationprogress.Report(ctx, operationprogress.Update{Stage: operationprogress.StageModCache, Percent: 1, Message: "正在通过 SteamCMD 直接" + action + "模组文件"})
	s.rememberWorkshopFiles(ctx, ids, output)
	validate := moddistribution.ValidateRestoredWorkshop(s.config.WorkshopContentRoot, ids)
	if sessionRunner, ok := s.runner.(SessionDownloadRunner); ok {
		err = sessionRunner.DownloadSession(ctx, ids, validate, output)
	} else {
		err = s.runner.Download(ctx, ids, validate, output)
	}
	if err != nil {
		return ActionResult{}, err
	}
	moddistribution.ClearWorkshopRestore(s.config.WorkshopContentRoot, ids)
	if err := s.LinkLibraryMods(ctx, ids); err != nil {
		return ActionResult{}, err
	}
	operationprogress.Report(ctx, operationprogress.Update{Stage: operationprogress.StageModDone, Percent: 100, Message: fmt.Sprintf("%d 个模组已%s到当前节点", len(ids), action)})
	return ActionResult{ModIDs: ids, Message: fmt.Sprintf("%d 个 Workshop 模组已%s到当前节点", len(ids), action)}, nil
}

func (s *Service) LinkLibraryMods(ctx context.Context, ids []string) error {
	ctx, release, err := roomops.Acquire(ctx, "workshop:"+s.config.WorkshopContentRoot)
	if err != nil {
		return err
	}
	defer release()
	server, err := filepath.EvalSymlinks(s.config.ServerRoot)
	if err != nil {
		return err
	}
	content, err := filepath.EvalSymlinks(s.config.WorkshopContentRoot)
	if err != nil {
		return err
	}
	return moddistribution.LinkWorkshopMods(ctx, server, content, ids)
}

func (s *Service) ResolveDependencies(ctx context.Context, modID string, include bool) ([]string, error) {
	return s.resolveDependencies(ctx, modID, include)
}

// EnsureLibrarySetup registers already-downloaded Workshop items without
// rewriting any room's modoverrides.lua.
func (s *Service) EnsureLibrarySetup(modIDs []string) error {
	ids := uniqueModIDs(modIDs)
	for _, id := range ids {
		if !validModID(id) {
			return ErrInvalidModID
		}
	}
	if len(ids) == 0 {
		return nil
	}
	s.libraryMu.Lock()
	defer s.libraryMu.Unlock()
	mutation, err := s.setupMutation(ids, nil)
	if err != nil {
		return err
	}
	mutations := changedMutations([]fileMutation{mutation})
	if len(mutations) == 0 {
		return nil
	}
	return applyFileMutations(mutations)
}

func (s *Service) AddToRoom(ctx context.Context, _ string, roomID, modID string, request AddToRoomRequest) (ActionResult, error) {
	if !validModID(modID) {
		return ActionResult{}, ErrInvalidModID
	}
	ids, err := s.resolveDependencies(ctx, modID, request.IncludeDependencies)
	if err != nil {
		return ActionResult{}, err
	}
	ctx, release, err := s.acquireRoom(ctx, roomID)
	if err != nil {
		return ActionResult{}, err
	}
	defer release()
	worlds, err := s.selectWorlds(roomID, request.WorldIDs)
	if err != nil {
		return ActionResult{}, err
	}
	if err := s.requireLocalWorlds(roomID, worlds); err != nil {
		return ActionResult{}, err
	}
	s.libraryMu.Lock()
	defer s.libraryMu.Unlock()
	if err := s.verifyDownloads(ids); err != nil {
		return ActionResult{}, ErrModNotDownloaded
	}
	_, roomPath, err := s.resolveRoom(roomID)
	if err != nil {
		return ActionResult{}, err
	}
	mutations, err := s.modMutations(roomPath, worlds, func(document *modOverrideDocument) error {
		for _, id := range ids {
			ensureModEntry(document, id, request.Enabled)
		}
		return nil
	})
	if err != nil {
		return ActionResult{}, err
	}
	mutations = changedMutations(mutations)
	if len(mutations) == 0 {
		return ActionResult{}, ErrNoChanges
	}
	if err := applyFileMutations(mutations); err != nil {
		return ActionResult{}, err
	}
	return ActionResult{
		ModIDs: ids, Message: "Mod 已写入所选世界的 modoverrides.lua；运行中的世界将在下次重启后生效",
	}, nil
}

func (s *Service) UpdateLibrary(ctx context.Context, modID string, output io.Writer) (ActionResult, error) {
	if !validModID(modID) {
		return ActionResult{}, ErrInvalidModID
	}
	operationprogress.Report(ctx, operationprogress.Update{Stage: operationprogress.StageModInspect, Percent: 100, Message: "正在准备模组更新"})
	return s.DownloadLibraryMods(ctx, []string{modID}, output)
}

func (s *Service) Close() error {
	if closer, ok := s.runner.(interface{ Close() error }); ok {
		return closer.Close()
	}
	return nil
}

func (s *Service) Update(ctx context.Context, roomID, modID string, output io.Writer) (ActionResult, error) {
	if err := s.requireLocalRoom(roomID); err != nil {
		return ActionResult{}, err
	}
	if _, _, err := s.resolveRoom(roomID); err != nil {
		return ActionResult{}, err
	}
	return s.UpdateLibrary(ctx, modID, output)
}

func (s *Service) Enable(ctx context.Context, _ string, roomID, modID string, request EnableRequest) (ActionResult, error) {
	if !validModID(modID) {
		return ActionResult{}, ErrInvalidModID
	}
	ctx, release, err := s.acquireRoom(ctx, roomID)
	if err != nil {
		return ActionResult{}, err
	}
	defer release()
	_, roomPath, err := s.resolveRoom(roomID)
	if err != nil {
		return ActionResult{}, err
	}
	worlds, err := s.selectWorlds(roomID, request.WorldIDs)
	if err != nil {
		return ActionResult{}, err
	}
	if err := s.requireLocalWorlds(roomID, worlds); err != nil {
		return ActionResult{}, err
	}
	found := false
	changed := false
	mutations, err := s.modMutations(roomPath, worlds, func(document *modOverrideDocument) error {
		entry, ok := document.mod(modID)
		if !ok {
			return nil
		}
		found = true
		if modEnabled(entry) == request.Enabled {
			return nil
		}
		changed = true
		entry.setStringEntry("enabled", boolNode(request.Enabled))
		return nil
	})
	if err != nil {
		return ActionResult{}, err
	}
	if !found {
		return ActionResult{}, ErrModNotConfigured
	}
	if !changed {
		return ActionResult{}, ErrNoChanges
	}
	mutations = changedMutations(mutations)
	if len(mutations) == 0 {
		return ActionResult{}, ErrNoChanges
	}
	if err := applyFileMutations(mutations); err != nil {
		return ActionResult{}, err
	}
	message := "Mod 已禁用"
	if request.Enabled {
		message = "Mod 已启用"
	}
	return ActionResult{ModIDs: []string{modID}, Message: message + "；运行中的世界将在下次重启后生效"}, nil
}

func (s *Service) Uninstall(ctx context.Context, jobID, roomID, modID string, request ModActionRequest) (ActionResult, error) {
	if !validModID(modID) {
		return ActionResult{}, ErrInvalidModID
	}
	if err := s.requireLocalRoom(roomID); err != nil {
		return ActionResult{}, err
	}
	ctx, release, err := s.acquireRoom(ctx, roomID)
	if err != nil {
		return ActionResult{}, err
	}
	defer release()
	ctx, releaseFiles, err := roomops.Acquire(ctx, "workshop:"+s.config.WorkshopContentRoot)
	if err != nil {
		return ActionResult{}, err
	}
	defer releaseFiles()
	s.libraryMu.Lock()
	defer s.libraryMu.Unlock()
	room, roomPath, err := s.resolveRoom(roomID)
	if err != nil {
		return ActionResult{}, err
	}
	if request.Confirmation != room.Name {
		return ActionResult{}, ErrConfirmationNeeded
	}
	worlds, err := s.selectWorlds(roomID, request.WorldIDs)
	if err != nil {
		return ActionResult{}, err
	}
	mutations, err := s.modMutations(roomPath, worlds, func(document *modOverrideDocument) error {
		document.root.setStringEntry("workshop-"+modID, nil)
		return nil
	})
	if err != nil {
		return ActionResult{}, err
	}
	stillConfigured, err := s.configuredOutside(roomPath, roomID, worlds, modID)
	if err != nil {
		return ActionResult{}, err
	}
	if !stillConfigured {
		setupMutation, setupErr := s.setupMutation(nil, []string{modID})
		if setupErr != nil {
			return ActionResult{}, setupErr
		}
		mutations = append(mutations, setupMutation)
		stillConfigured = containsString(setupIDs(setupMutation.data), modID)
	}
	mutations = changedMutations(mutations)
	removeFiles := request.RemoveFiles && !stillConfigured
	filesChanged := false
	if removeFiles {
		filesChanged, err = s.modFilesExist(room, worlds, modID)
		if err != nil {
			return ActionResult{}, err
		}
	}
	if len(mutations) == 0 && !filesChanged {
		return ActionResult{}, ErrNoChanges
	}
	result := ActionResult{ModIDs: []string{modID}, Message: "Mod 已从所选分片移除"}
	if len(mutations) > 0 {
		backup, backupErr := s.protectionBackup(ctx, room, "Mod 卸载", jobID)
		if backupErr != nil {
			return ActionResult{}, backupErr
		}
		if err := applyFileMutations(mutations); err != nil {
			return ActionResult{}, err
		}
		result.ProtectionBackupID = backup.ID
	}
	if filesChanged {
		if err := s.removeModFiles(room, worlds, modID); err != nil {
			return ActionResult{}, fmt.Errorf("configuration was removed but files could not be deleted: %w", err)
		}
	}
	return result, nil
}

func (s *Service) Repair(ctx context.Context, roomID, modID string, request ModActionRequest, output io.Writer) (ActionResult, error) {
	if !validModID(modID) {
		return ActionResult{}, ErrInvalidModID
	}
	if err := s.requireLocalRoom(roomID); err != nil {
		return ActionResult{}, err
	}
	ctx, release, err := s.acquireRoom(ctx, roomID)
	if err != nil {
		return ActionResult{}, err
	}
	defer release()
	ctx, releaseFiles, err := roomops.Acquire(ctx, "workshop:"+s.config.WorkshopContentRoot)
	if err != nil {
		return ActionResult{}, err
	}
	defer releaseFiles()
	s.libraryMu.Lock()
	defer s.libraryMu.Unlock()
	room, _, err := s.resolveRoom(roomID)
	if err != nil {
		return ActionResult{}, err
	}
	if request.Confirmation != room.Name {
		return ActionResult{}, ErrConfirmationNeeded
	}
	worlds, err := s.selectWorlds(roomID, request.WorldIDs)
	if err != nil {
		return ActionResult{}, err
	}
	targets := s.modFileTargets(room, worlds, modID)
	staged, err := snapshotDirectories(targets[:1])
	if err != nil {
		return ActionResult{}, err
	}
	ugcStaged, err := stageDirectories(targets[1:])
	if err != nil {
		return ActionResult{}, errors.Join(err, restoreDirectories(staged))
	}
	staged = append(staged, ugcStaged...)
	s.rememberWorkshopFiles(ctx, []string{modID}, output)
	downloadErr := s.runner.Download(ctx, []string{modID}, true, output)
	if downloadErr == nil {
		downloadErr = s.verifyDownloads([]string{modID})
	}
	if downloadErr != nil {
		return ActionResult{}, errors.Join(downloadErr, restoreDirectories(staged))
	}
	moddistribution.ClearWorkshopRestore(s.config.WorkshopContentRoot, []string{modID})
	if err := discardDirectories(staged); err != nil {
		return ActionResult{}, fmt.Errorf("remove staged Mod cache: %w", err)
	}
	return ActionResult{ModIDs: []string{modID}, Message: "损坏缓存已清理并重新下载；运行中的分片需要重启后重新安装 UGC"}, nil
}

func (s *Service) CheckUpdates(ctx context.Context, roomID string) (ActionResult, error) {
	list, err := s.List(ctx, roomID)
	if err != nil {
		return ActionResult{}, err
	}
	updates := make([]string, 0)
	for _, item := range list.Items {
		if item.Health == HealthUpdateAvailable {
			updates = append(updates, item.ID)
		}
	}
	return ActionResult{ModIDs: updates, Message: fmt.Sprintf("更新检查完成：%d 个 Mod 可更新", len(updates))}, nil
}

func (s *Service) resolveDependencies(ctx context.Context, root string, include bool) ([]string, error) {
	result := []string{root}
	if !include {
		return result, nil
	}
	seen := map[string]bool{root: true}
	for index := 0; index < len(result); index++ {
		if len(result) > 100 {
			return nil, errors.New("Mod dependency graph exceeds 100 items")
		}
		details, err := s.DescribeForDownload(ctx, []string{result[index]})
		if err != nil {
			return nil, err
		}
		item, ok := details[result[index]]
		if !ok {
			return nil, fmt.Errorf("Steam Workshop item %s was not found", result[index])
		}
		for _, dependency := range item.Dependencies {
			if !seen[dependency] {
				seen[dependency] = true
				result = append(result, dependency)
			}
		}
	}
	return result, nil
}

func (s *Service) requireLocalRoom(roomID string) error {
	if s.guard == nil {
		return nil
	}
	return s.guard.RequireRoom(roomID)
}

func (s *Service) requireLocalWorld(roomID, worldID string) error {
	if s.guard == nil {
		return nil
	}
	return s.guard.RequireWorld(roomID, worldID)
}

func (s *Service) requireLocalWorlds(roomID string, worlds []rooms.World) error {
	for _, world := range worlds {
		if err := s.requireLocalWorld(roomID, world.ID); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) verifyDownloads(ids []string) error {
	for _, id := range ids {
		if !directoryExists(s.downloadedPath(id)) {
			return fmt.Errorf("%w: item %s was not found at %s", ErrWorkshopItemMissing, id, s.downloadedPath(id))
		}
		if _, err := safeRegularFile(filepath.Join(s.downloadedPath(id), "modinfo.lua")); err != nil {
			return fmt.Errorf("%w: Workshop item %s has no safe modinfo.lua: %v", ErrModInfoUnavailable, id, err)
		}
	}
	return nil
}

func (s *Service) modMutations(roomPath string, worlds []rooms.World, update func(*modOverrideDocument) error) ([]fileMutation, error) {
	mutations := make([]fileMutation, 0, len(worlds))
	for _, world := range worlds {
		path := filepath.Join(roomPath, world.DirectoryName, "modoverrides.lua")
		document, err := loadModOverride(path)
		if err != nil {
			return nil, err
		}
		if err := update(&document); err != nil {
			return nil, err
		}
		next, err := renderModOverride(document)
		if err != nil {
			return nil, err
		}
		mutations = append(mutations, fileMutation{path: path, data: next, previous: fileSnapshot{data: document.data, mode: document.mode, exists: document.exists}})
	}
	return mutations, nil
}

func (s *Service) setupMutation(add, remove []string) (fileMutation, error) {
	path := s.setupPath()
	previous, err := loadSetup(path)
	if err != nil {
		return fileMutation{}, err
	}
	managed := managedSetupIDs(previous.data)
	existing := make(map[string]bool)
	for _, id := range setupIDs(previous.data) {
		existing[id] = true
	}
	removeSet := make(map[string]bool, len(remove))
	for _, id := range remove {
		removeSet[id] = true
	}
	nextIDs := make([]string, 0, len(managed)+len(add))
	for _, id := range managed {
		if !removeSet[id] {
			nextIDs = append(nextIDs, id)
		}
	}
	for _, id := range add {
		if !existing[id] && !removeSet[id] {
			nextIDs = append(nextIDs, id)
		}
	}
	next, err := renderManagedSetup(previous.data, nextIDs)
	return fileMutation{path: path, data: next, previous: previous}, err
}

func managedSetupIDs(data []byte) []string {
	source := string(data)
	begin, end := strings.Index(source, managedSetupBegin), strings.Index(source, managedSetupEnd)
	if begin < 0 || end < begin {
		return []string{}
	}
	return setupIDs([]byte(source[begin:end]))
}

func changedMutations(values []fileMutation) []fileMutation {
	result := make([]fileMutation, 0, len(values))
	for _, value := range values {
		if value.previous.exists && string(value.previous.data) == string(value.data) {
			continue
		}
		result = append(result, value)
	}
	return result
}

func (s *Service) configuredOutside(roomPath, roomID string, selected []rooms.World, modID string) (bool, error) {
	selectedIDs := make(map[string]bool, len(selected))
	for _, world := range selected {
		selectedIDs[world.ID] = true
	}
	worlds, err := s.rooms.Worlds(roomID)
	if err != nil {
		return false, err
	}
	for _, world := range worlds {
		if selectedIDs[world.ID] {
			continue
		}
		document, err := loadModOverride(filepath.Join(roomPath, world.DirectoryName, "modoverrides.lua"))
		if err != nil {
			return false, err
		}
		if _, ok := document.mod(modID); ok {
			return true, nil
		}
	}
	roomItems, err := s.rooms.List()
	if err != nil {
		return false, err
	}
	for _, room := range roomItems {
		if room.ID == roomID || !room.Managed {
			continue
		}
		otherPath, pathErr := safeDirectory(s.config.SaveRoot, room.DirectoryName)
		if pathErr != nil {
			return false, pathErr
		}
		otherWorlds, worldsErr := s.rooms.Worlds(room.ID)
		if worldsErr != nil {
			return false, worldsErr
		}
		for _, world := range otherWorlds {
			document, loadErr := loadModOverride(filepath.Join(otherPath, world.DirectoryName, "modoverrides.lua"))
			if loadErr != nil {
				return false, loadErr
			}
			if _, ok := document.mod(modID); ok {
				return true, nil
			}
		}
	}
	return false, nil
}

func (s *Service) removeModFiles(room rooms.Room, worlds []rooms.World, modID string) error {
	var result error
	for _, target := range s.modFileTargets(room, worlds, modID) {
		result = errors.Join(result, safeRemoveDirectory(target.root, target.path))
	}
	return result
}

func (s *Service) modFileTargets(room rooms.Room, worlds []rooms.World, modID string) []directoryTarget {
	downloadPath := s.downloadedPath(modID)
	targets := []directoryTarget{{root: s.config.WorkshopContentRoot, path: downloadPath}}
	seen := map[string]bool{downloadPath: true}
	for _, world := range worlds {
		for _, candidate := range s.ugcCandidates(room, world) {
			path := filepath.Join(candidate, modID)
			if !seen[path] {
				targets = append(targets, directoryTarget{root: s.config.UGCRoot, path: path})
				seen[path] = true
			}
		}
	}
	return targets
}

func (s *Service) modFilesExist(room rooms.Room, worlds []rooms.World, modID string) (bool, error) {
	for _, target := range s.modFileTargets(room, worlds, modID) {
		path, err := safeDirectoryTarget(target.root, target.path)
		if err != nil {
			return false, err
		}
		info, err := os.Lstat(path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return false, err
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return false, errors.New("refusing to inspect an unsafe Mod path")
		}
		return true, nil
	}
	return false, nil
}

func (s *Service) protectionBackup(ctx context.Context, room rooms.Room, scope, jobID string) (backups.Backup, error) {
	value, err := s.backups.Create(ctx, room.ID, scope+"前保护备份 "+s.now().Format("2006-01-02 15:04:05"), backups.KindProtection, jobID)
	if err != nil {
		return backups.Backup{}, fmt.Errorf("create protection backup: %w", err)
	}
	return value, nil
}

func (s *Service) resolveRoom(roomID string) (rooms.Room, string, error) {
	room, err := s.rooms.Room(roomID)
	if err != nil {
		return rooms.Room{}, "", err
	}
	if !room.Managed {
		return rooms.Room{}, "", ErrRoomNotManaged
	}
	path, err := safeDirectory(s.config.SaveRoot, room.DirectoryName)
	return room, path, err
}

func (s *Service) selectWorlds(roomID string, worldIDs []string) ([]rooms.World, error) {
	worlds, err := s.rooms.Worlds(roomID)
	if err != nil {
		return nil, err
	}
	if len(worldIDs) == 0 {
		return worlds, nil
	}
	wanted := make(map[string]bool, len(worldIDs))
	for _, id := range worldIDs {
		wanted[id] = true
	}
	result := make([]rooms.World, 0, len(wanted))
	for _, world := range worlds {
		if wanted[world.ID] {
			result = append(result, world)
			delete(wanted, world.ID)
		}
	}
	if len(wanted) > 0 {
		return nil, &FieldError{Fields: map[string]string{"worldIds": "包含不属于当前房间的世界"}}
	}
	return result, nil
}

func (s *Service) setupPath() string {
	return filepath.Join(s.config.ServerRoot, "mods", "dedicated_server_mods_setup.lua")
}

func (s *Service) downloadedPath(modID string) string {
	return filepath.Join(s.config.WorkshopContentRoot, modID)
}

func (s *Service) workshopManifestPath() string {
	workshopRoot := filepath.Dir(filepath.Dir(s.config.WorkshopContentRoot))
	return filepath.Join(workshopRoot, "appworkshop_"+s.config.AppID+".acf")
}

func (s *Service) ugcCandidates(room rooms.Room, world rooms.World) []string {
	return []string{
		filepath.Join(s.config.UGCRoot, room.DirectoryName, world.DirectoryName, "content", s.config.AppID),
		filepath.Join(s.config.UGCRoot, room.DirectoryName, "content", s.config.AppID),
		filepath.Join(s.config.UGCRoot, "content", s.config.AppID),
	}
}

func scanInstalledIDs(roots []string) []string {
	values := make([]string, 0)
	for _, root := range roots {
		values = append(values, scanNumericDirectories(root)...)
	}
	return uniqueModIDs(values)
}

func scanNumericDirectories(root string) []string {
	entries, err := os.ReadDir(root)
	if err != nil {
		return []string{}
	}
	result := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() && entry.Type()&os.ModeSymlink == 0 && validModID(entry.Name()) {
			result = append(result, entry.Name())
		}
	}
	return result
}

func logContainsMod(path, modID string) bool {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return false
	}
	file, err := os.Open(path)
	if err != nil {
		return false
	}
	defer file.Close()
	const tailBytes int64 = 2 * 1024 * 1024
	if info.Size() > tailBytes {
		_, _ = file.Seek(info.Size()-tailBytes, io.SeekStart)
	}
	data, _ := io.ReadAll(io.LimitReader(file, tailBytes))
	text := strings.ToLower(string(data))
	return strings.Contains(text, "workshop-"+modID) && (strings.Contains(text, "loading mod") || strings.Contains(text, "modindex"))
}

func latestModTime(root string) time.Time {
	var latest time.Time
	for _, name := range []string{"modinfo.lua", "modmain.lua"} {
		info, err := os.Lstat(filepath.Join(root, name))
		if err == nil && info.Mode().IsRegular() && info.ModTime().After(latest) {
			latest = info.ModTime()
		}
	}
	return latest
}

func directoryExists(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.IsDir() && info.Mode()&os.ModeSymlink == 0
}

func uniqueStrings(values []string) []string {
	seen := make(map[string]bool, len(values))
	result := make([]string, 0, len(values))
	for _, value := range values {
		if !seen[value] {
			seen[value] = true
			result = append(result, value)
		}
	}
	sort.Strings(result)
	return result
}

func containsString(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

func normalizeSteamModCollections(value *SteamMod) {
	if value.Dependencies == nil {
		value.Dependencies = []string{}
	}
	if value.Tags == nil {
		value.Tags = []string{}
	}
}

func absolutePath(value string) (string, error) {
	if strings.TrimSpace(value) == "" {
		return "", errors.New("path is required")
	}
	return filepath.Abs(value)
}

func safeDirectory(root, name string) (string, error) {
	if name == "" || filepath.Base(name) != name || strings.ContainsAny(name, "/\\\x00\r\n") {
		return "", errors.New("unsafe room or world directory")
	}
	path := filepath.Join(root, name)
	relative, err := filepath.Rel(root, path)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(os.PathSeparator)) {
		return "", errors.New("path escapes its root")
	}
	info, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return "", errors.New("directory is unsafe")
	}
	return path, nil
}
