package roomcheck

import (
	"context"
	"errors"
	"slices"
	"time"

	"dont/internal/gameupdate"
	"dont/internal/mods"
	"dont/internal/rooms"
	"dont/internal/runtimedriver"
	"dont/internal/runtimefiles"
	"dont/internal/topology"
	"dont/shared"
	"golang.org/x/sync/singleflight"
)

const (
	maxWorlds    = 16
	checkTimeout = 15 * time.Second
)

var ErrCheckBusy = errors.New("正在检查其他房间，请稍后重试")

type Service struct {
	Sources
	pending           singleflight.Group
	releases          singleflight.Group
	retryReleaseAfter time.Time // Accessed only by the single "official" flight.
	permits           chan struct{}
}

func NewService(s Sources) *Service {
	return &Service{Sources: s, permits: make(chan struct{}, 2)}
}

func (s *Service) Check(ctx context.Context, roomID string) (Report, error) {
	if err := ctx.Err(); err != nil {
		return Report{}, err
	}
	// Catalog and event readers do not take contexts. Keep a hard deadline
	// for the HTTP caller even if storage blocks beyond the read budget.
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	pending := s.pending.DoChan(roomID, func() (any, error) {
		read, cancel := context.WithTimeout(context.WithoutCancel(ctx), checkTimeout-time.Second)
		defer cancel()
		select {
		case s.permits <- struct{}{}:
			defer func() { <-s.permits }()
		default:
			return Report{}, ErrCheckBusy
		}
		return s.collect(read, roomID)
	})
	select {
	case <-ctx.Done():
		return Report{}, ctx.Err()
	case result := <-pending:
		if result.Err != nil {
			return Report{}, result.Err
		}
		// A caller may add its own network checks to the shared snapshot.
		report := result.Val.(Report)
		report.Checks = slices.Clone(report.Checks)
		return report, nil
	}
}

type location struct{ target, installation string }
type installation struct {
	version *shared.RuntimeGameVersionResult
	token   *bool
	config  *clusterConfig
}
type world struct {
	rooms.World
	endpoint     runtimedriver.RuntimeEndpoint
	target       runtimedriver.Target
	installation *installation
	config       *worldConfig
	state        shared.ShardRuntimeStatus
	log          evidence
}

func (w world) at() location { return location{w.target.TargetID, w.target.InstallationID} }
func (w world) item(code, title, status, message, advice, action string) Item {
	return Item{Code: code, Title: title, Status: status, Message: message, Advice: advice, Action: action, WorldID: w.ID, WorldName: w.Name, TargetID: w.target.TargetID, InstallationID: w.target.InstallationID}
}

func (s *Service) collect(ctx context.Context, roomID string) (Report, error) {
	if _, err := s.Catalog.Room(roomID); err != nil {
		return Report{}, err
	}
	list, err := s.Catalog.Worlds(roomID)
	if err != nil {
		return Report{}, err
	}
	r := Report{RoomID: roomID, CheckedAt: time.Now().UTC()}
	if len(list) == 0 {
		r.Add(Item{Code: "world", Title: "世界", Status: Fail, Message: "这个房间还没有可启动的世界。", Advice: "请先添加一个主世界。", Action: "world_settings"})
		return r, nil
	}
	limited := len(list) > maxWorlds
	if limited {
		list = list[:maxWorlds]
		r.Add(Item{Code: "limit", Title: "检查范围", Status: Unknown, Message: "本次只检查前 16 个世界，其他世界的情况尚未确认。"})
	}
	worlds := make([]world, len(list))
	for i, entry := range list {
		w := &worlds[i]
		w.World = entry
		if ctx.Err() != nil {
			r.Add(w.item("placement", "运行机器", Unknown, "暂时无法确认运行机器。", "请稍后重新检查。", "topology"))
			continue
		}
		ep, target, err := s.Router.EndpointTarget(ctx, roomID, entry.ID)
		if err != nil || target.TargetID == "" || target.InstallationID == "" {
			r.Add(w.item("placement", "运行机器", Unknown, "暂时无法连接这个世界的运行机器。", "请确认机器在线，且世界已分配到可用的游戏安装。", "topology"))
			continue
		}
		w.endpoint, w.target = ep, target
	}
	primary := checkPrimary(&r, worlds, limited)
	if !slices.ContainsFunc(worlds, func(w world) bool { return w.target.TargetID != "" }) {
		return r, nil
	}
	// The normal checker caches successful lookups for 15 minutes. Share
	// failures across all rooms as well, so retries cannot flood upstream.
	versionCtx, cancelVersion := context.WithTimeout(ctx, 3*time.Second)
	defer cancelVersion()
	official := s.releases.DoChan("official", func() (any, error) {
		if s.Versions == nil || time.Now().Before(s.retryReleaseAfter) {
			return gameupdate.OfficialRelease{}, nil
		}
		release, err := s.Versions.OfficialVersion(versionCtx, false)
		if err != nil || release.Stale {
			s.retryReleaseAfter = time.Now().Add(time.Minute)
			return gameupdate.OfficialRelease{}, nil
		}
		return release, nil
	})
	var facts *mods.ModList
	// Room-wide mod discovery must also respect the world limit.
	if s.Mods != nil && !limited {
		sub, cancel := context.WithTimeout(ctx, 4*time.Second)
		if f, err := s.Mods.RoomCompatibilityFacts(sub, roomID); err == nil {
			facts = &f
		}
		cancel()
	}
	var links []topology.ShardLink
	if s.Topology != nil && !limited && slices.ContainsFunc(worlds, func(w world) bool {
		return w.target.TargetID != "" && w.target.TargetID != worlds[0].target.TargetID
	}) {
		if result, err := s.Topology.StoredAppliedShardLinks(roomID); err == nil {
			links = append([]topology.ShardLink{}, result...)
		}
	}
	installs := map[location]*installation{}
	for i := range worlds {
		w := &worlds[i]
		if w.target.TargetID == "" || ctx.Err() != nil {
			continue
		}
		read, cancel := context.WithTimeout(ctx, 5*time.Second)
		if installs[w.at()] == nil {
			installs[w.at()] = readInstallation(read, *w)
		}
		w.installation = installs[w.at()]
		if w.endpoint.Driver != nil {
			if state, err := w.endpoint.Driver.Status(read, w.target); err == nil {
				w.state = state
			}
		}
		w.config = readWorld(read, *w)
		w.log = s.readLog(read, roomID, *w, primary)
		cancel()
	}
	var release gameupdate.OfficialRelease
	select {
	case result := <-official:
		release = result.Val.(gameupdate.OfficialRelease)
	case <-versionCtx.Done():
		// A cached result may have arrived before slower Agent reads ended.
		select {
		case result := <-official:
			release = result.Val.(gameupdate.OfficialRelease)
		default:
		}
	}
	// All subsystems resolve the actual placement independently. Re-check
	// after collecting to avoid presenting data from a previous machine.
	for i := range worlds {
		w := &worlds[i]
		if w.target.TargetID == "" {
			continue
		}
		if !s.unchanged(ctx, roomID, *w) {
			w.installation = nil
			r.Add(w.item("placement", "运行机器", Unknown, "检查超时或世界的运行位置发生变化。", "请等机器连接稳定后重新检查。", "topology"))
		}
	}
	visited := map[location]bool{}
	for _, w := range worlds {
		if w.installation == nil {
			continue
		}
		if !visited[w.at()] {
			w.addInstallation(&r, release)
			visited[w.at()] = true
		}
		w.addState(&r)
		w.addMods(&r, facts)
	}
	addNetwork(&r, worlds, primary, links, limited)
	addJoin(&r, worlds)
	r.CheckedAt = time.Now().UTC()
	return r, nil
}

func (s *Service) unchanged(ctx context.Context, roomID string, w world) bool {
	if ctx.Err() != nil {
		return false
	}
	_, after, err := s.Router.EndpointTarget(ctx, roomID, w.ID)
	return err == nil && after.TargetID == w.target.TargetID && after.InstallationID == w.target.InstallationID && after.TopologyRevision == w.target.TopologyRevision
}

func readInstallation(ctx context.Context, w world) *installation {
	inst := &installation{}
	if w.endpoint.GameVersion != nil && runtimedriver.HasEndpointCapability(w.endpoint, w.target, runtimedriver.CapabilityGameUpdate) {
		if v, err := w.endpoint.GameVersion.ObserveGameVersion(ctx, w.target); err == nil {
			inst.version = &v
		}
	}
	if w.endpoint.ConfigReader != nil && runtimedriver.HasEndpointCapability(w.endpoint, w.target, runtimedriver.CapabilityConfigRead) {
		result, err := w.endpoint.ConfigReader.ReadConfiguration(ctx, w.target, runtimefiles.ConfigurationScopeTokenStatus)
		if err == nil && runtimefiles.ValidateConfiguration(runtimefiles.ConfigurationScopeTokenStatus, result) == nil {
			configured := result.TokenStatus.Configured
			inst.token = &configured
		}
		inst.config = readCluster(ctx, w)
	}
	return inst
}
