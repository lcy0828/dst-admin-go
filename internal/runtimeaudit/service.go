package runtimeaudit

import (
	"context"
	"errors"
	"log"
	"strings"
	"sync"
	"time"

	"dont/internal/rooms"
	"dont/internal/shards"
)

var ErrInvalidFilter = errors.New("runtime audit filter is invalid")

type RoomCatalog interface {
	List() ([]rooms.Room, error)
	Room(string) (rooms.Room, error)
	Worlds(string) ([]rooms.World, error)
	World(string, string) (rooms.World, error)
}

type Runtime interface {
	Status(context.Context, string, string) (shards.RuntimeStatus, error)
}

type IdentifiedRuntime interface {
	StatusFor(context.Context, string, string) (shards.RuntimeStatus, error)
}

type observedRuntime struct {
	state         shards.RuntimeState
	sessionExists bool
}

// Protection consumes the same status reads as the short post-operation watch.
// Each revision fences observations made before an operator changed intent.
type Protection interface {
	ActiveRooms() map[string]uint64
	Observe(context.Context, rooms.Room, []rooms.World, map[string]shards.RuntimeStatus, uint64)
}

type Service struct {
	protection Protection
	observer   func(Event)
	rooms      RoomCatalog
	runtime    Runtime
	store      *Store
	now        func() time.Time
	wake       chan struct{}
	watchMu    sync.Mutex
	fastUntil  time.Time
}

const fastPollingWindow = 2 * time.Minute

func NewService(roomCatalog RoomCatalog, runtime Runtime, store *Store) (*Service, error) {
	if roomCatalog == nil || runtime == nil || store == nil {
		return nil, errors.New("runtime audit dependencies are required")
	}
	return &Service{rooms: roomCatalog, runtime: runtime, store: store, now: time.Now, wake: make(chan struct{}, 1)}, nil
}

func (s *Service) RecordAction(request ActionRequest) error {
	room, err := s.rooms.Room(request.RoomID)
	if err != nil {
		return err
	}
	worlds, err := s.rooms.Worlds(room.ID)
	if err != nil {
		return err
	}
	selected := make(map[string]bool, len(request.WorldIDs))
	for _, worldID := range request.WorldIDs {
		selected[worldID] = true
	}
	eventType, expectedExit := actionEvent(request.Action)
	for _, world := range worlds {
		if len(selected) > 0 && !selected[world.ID] {
			continue
		}
		_, err = s.appendEvent(Event{
			RoomID: room.ID, WorldID: world.ID, RoomDirectory: room.DirectoryName, WorldDirectory: world.DirectoryName,
			Type: eventType, Action: request.Action, Source: request.Source,
			JobID: request.JobID, RequestID: request.RequestID, ExpectedExit: expectedExit, OccurredAt: s.now().UTC(),
		})
		if err != nil {
			return err
		}
	}
	s.requestFastPolling()
	return nil
}

// WithdrawExit prevents a rejected shutdown or canceled countdown from
// masking a real crash in the next ten minutes. Never match by room alone.
func (s *Service) WithdrawExit(roomID, worldID, jobID, requestID string) {
	if jobID == "" && requestID == "" {
		return
	}
	db := s.store.db.Table(s.store.table).Where("room_id = ? AND world_id = ? AND expected_exit = ? AND expected_observed = ?", roomID, worldID, true, false)
	if jobID != "" {
		db = db.Where("job_id = ?", jobID)
	} else {
		db = db.Where("request_id = ?", requestID)
	}
	if err := db.UpdateColumn("expected_exit", false).Error; err != nil {
		log.Printf("[RuntimeAudit] withdraw failed stop: %v", err)
	}
}

func (s *Service) List(roomID string, filter ListFilter) (List, error) {
	if filter.Limit < 1 || filter.Limit > 200 {
		return List{}, ErrInvalidFilter
	}
	if _, err := s.rooms.Room(roomID); err != nil {
		return List{}, err
	}
	if filter.WorldID != "" {
		if _, err := s.rooms.World(roomID, filter.WorldID); err != nil {
			return List{}, err
		}
	}
	return s.store.List(roomID, filter)
}

func (s *Service) LatestExit(roomID, worldID string) (*Event, error) {
	return s.store.LatestExit(roomID, worldID)
}

func (s *Service) FirstSuccessfulStart() (*Event, error) {
	return s.store.FirstSuccessfulStart()
}

func (s *Service) ObserveOperation(_ context.Context, audit shards.OperationAudit) error {
	err := s.store.AnnotateAction(Event{
		RoomID: audit.RoomID, WorldID: audit.WorldID, Action: string(audit.Action), Source: Source(audit.Source),
		JobID: audit.JobID, RequestID: audit.RequestID, TargetID: audit.TargetID, AgentID: audit.AgentID,
		OperationID: audit.OperationID, OperationKey: audit.OperationKey, LeaseID: audit.LeaseID,
		FencingToken: audit.FencingToken, TopologyRevision: audit.TopologyRevision,
	})
	if err == nil {
		s.requestFastPolling()
	}
	return err
}

func (s *Service) ConfigureProtection(p Protection) { s.protection = p }

func (s *Service) Wake() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *Service) Watch(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = 5 * time.Second
	}
	previous := s.observe(ctx, nil, false)
	var timer *time.Timer
	var timerC <-chan time.Time
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	schedule := func() {
		delay := s.pollDelay(interval)
		if delay <= 0 {
			if timer != nil {
				timer.Stop()
			}
			timerC = nil
			return
		}
		if timer == nil {
			timer = time.NewTimer(delay)
		} else {
			resetTimer(timer, delay)
		}
		timerC = timer.C
	}
	schedule()
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.wake:
			previous = s.observe(ctx, previous, true)
			schedule()
		case <-timerC:
			previous = s.observe(ctx, previous, true)
			schedule()
		}
	}
}

func (s *Service) requestFastPolling() {
	now := s.now().UTC()
	s.watchMu.Lock()
	until := now.Add(fastPollingWindow)
	if until.After(s.fastUntil) {
		s.fastUntil = until
	}
	s.watchMu.Unlock()
	s.Wake()
}

func (s *Service) pollDelay(interval time.Duration) time.Duration {
	if interval <= 0 {
		interval = 5 * time.Second
	}
	s.watchMu.Lock()
	fastUntil := s.fastUntil
	s.watchMu.Unlock()
	remaining := fastUntil.Sub(s.now().UTC())
	if remaining <= 0 {
		if s.protection != nil && len(s.protection.ActiveRooms()) > 0 {
			return 15 * time.Second
		}
		return 0
	}
	if remaining < interval {
		return remaining
	}
	return interval
}

func resetTimer(timer *time.Timer, delay time.Duration) {
	if !timer.Stop() {
		select {
		case <-timer.C:
		default:
		}
	}
	timer.Reset(delay)
}

func (s *Service) observe(ctx context.Context, previous map[string]observedRuntime, emit bool) map[string]observedRuntime {
	current := make(map[string]observedRuntime)
	var active map[string]uint64
	if s.protection != nil {
		active = s.protection.ActiveRooms()
	}
	var roomItems []rooms.Room
	s.watchMu.Lock()
	fast := s.now().Before(s.fastUntil)
	s.watchMu.Unlock()
	if len(active) > 0 && !fast {
		for id := range active {
			room, err := s.rooms.Room(id)
			if err == nil {
				roomItems = append(roomItems, room)
			}
		}
	} else {
		var err error
		roomItems, err = s.rooms.List()
		if err != nil {
			log.Printf("[RuntimeAudit] list rooms: %v", err)
			return previous
		}
	}
	for _, room := range roomItems {
		if !room.Managed {
			continue
		}
		worlds, worldsErr := s.rooms.Worlds(room.ID)
		if worldsErr != nil {
			continue
		}
		revision, protected := active[room.ID]
		var samples map[string]shards.RuntimeStatus
		if protected {
			samples = make(map[string]shards.RuntimeStatus, len(worlds))
		}
		for _, world := range worlds {
			if ctx.Err() != nil {
				return current
			}
			readCtx := ctx
			cancel := func() {}
			if protected {
				readCtx, cancel = context.WithTimeout(ctx, 5*time.Second)
			}
			status, statusErr := s.status(readCtx, room, world)
			cancel()
			if statusErr != nil {
				continue
			}
			if protected {
				samples[world.ID] = status
			}
			if status.State == shards.RuntimeUnknown || status.State == "" {
				continue
			}
			key := room.ID + "\x00" + world.ID
			next := observedRuntime{state: status.State, sessionExists: status.SessionExists}
			current[key] = next
			before, existed := previous[key]
			if !emit || !existed {
				continue
			}
			s.recordTransition(room, world, before, next, status)
		}
		if protected && ctx.Err() == nil {
			s.protection.Observe(ctx, room, worlds, samples, revision)
		}
	}
	return current
}

func (s *Service) status(ctx context.Context, room rooms.Room, world rooms.World) (shards.RuntimeStatus, error) {
	if runtime, ok := s.runtime.(IdentifiedRuntime); ok {
		return runtime.StatusFor(ctx, room.ID, world.ID)
	}
	return s.runtime.Status(ctx, room.DirectoryName, world.DirectoryName)
}

func (s *Service) recordTransition(room rooms.Room, world rooms.World, before, current observedRuntime, status shards.RuntimeStatus) {
	now := s.now().UTC()
	base := Event{
		RoomID: room.ID, WorldID: world.ID, RoomDirectory: room.DirectoryName, WorldDirectory: world.DirectoryName,
		PreviousState: string(before.state), RuntimeState: string(current.state), Source: SourceSystemMonitor, OccurredAt: now,
	}
	if before.sessionExists && !current.sessionExists {
		expected, err := s.store.ConsumeExpectedExit(room.ID, world.ID, now.Add(-10*time.Minute))
		if err != nil {
			log.Printf("[RuntimeAudit] consume expected exit room=%s world=%s: %v", room.ID, world.ID, err)
			return
		}
		if expected != nil {
			base.Type, base.Action, base.Source = EventStopped, expected.Action, expected.Source
			base.JobID, base.RequestID = expected.JobID, expected.RequestID
			base.TargetID, base.AgentID = expected.TargetID, expected.AgentID
			base.OperationID, base.OperationKey = expected.OperationID, expected.OperationKey
			base.LeaseID, base.FencingToken, base.TopologyRevision = expected.LeaseID, expected.FencingToken, expected.TopologyRevision
			base.ReasonCode, base.Message = "EXPECTED_EXIT", "分片在停止、重启或清理请求后退出"
		} else if guard, ok := s.protection.(interface{ MaintenanceStopPending(string, string) bool }); ok && guard.MaintenanceStopPending(room.ID, world.ID) {
			// A backup or update may call the driver directly without a job
			// action. Use the same pending intent as the recovery decision.
			base.Type, base.Action = EventStopped, "stop"
			base.ExpectedExit, base.ExpectedObserved = true, true
			base.ReasonCode, base.Message = "EXPECTED_EXIT", "世界因维护操作停止"
		} else if status.Code == "CONTAINER_EXIT_CLEAN" {
			base.Type, base.Action, base.Source = EventStopped, "external_shutdown", SourceExternal
			base.ReasonCode, base.Message = status.Code, status.Message
			base.ExpectedExit, base.ExpectedObserved = true, true
		} else if status.Code == "CONTAINER_CREATED" {
			base.Type, base.Action, base.Source = EventStopped, "external_recreate", SourceExternal
			base.ReasonCode = "CONTAINER_REPLACED"
			base.Message = "检测到分片容器已重新创建；旧实例的退出状态未被观测，不能判定为异常退出"
		} else {
			base.Type, base.Source = EventUnexpectedExit, SourceExternal
			base.ReasonCode, base.Message = "SESSION_DISAPPEARED", "未发现对应的停止、重启或清理请求，tmux 会话已消失"
		}
		if _, err := s.appendEvent(base); err != nil {
			log.Printf("[RuntimeAudit] append exit room=%s world=%s: %v", room.ID, world.ID, err)
		}
		return
	}
	if !before.sessionExists && current.sessionExists {
		base.Type, base.ReasonCode, base.Message = EventSessionStarted, "SESSION_CREATED", "检测到 tmux 会话已创建"
		_, _ = s.appendEvent(base)
	}
	if before.state == current.state {
		return
	}
	switch current.state {
	case shards.RuntimeRunning:
		base.Type, base.ReasonCode, base.Message = EventRunning, "DST_READY", "DST 已完成世界加载和服务注册"
	case shards.RuntimeFailed:
		base.Type, base.ReasonCode, base.Message = EventFailed, status.Code, status.Message
	default:
		return
	}
	if _, err := s.appendEvent(base); err != nil {
		log.Printf("[RuntimeAudit] append transition room=%s world=%s: %v", room.ID, world.ID, err)
	}
}

func actionEvent(action string) (EventType, bool) {
	switch strings.ToLower(strings.TrimSpace(action)) {
	case "stop":
		return EventStopRequested, true
	case "restart":
		return EventRestartRequested, true
	case "save":
		return EventSaveRequested, false
	case "cleanup":
		return EventCleanupRequested, true
	default:
		return EventStartRequested, false
	}
}

func (s *Service) ConfigureObserver(observer func(Event)) { s.observer = observer }
func (s *Service) appendEvent(event Event) (Event, error) {
	saved, err := s.store.Append(event)
	if err == nil && s.observer != nil {
		s.observer(saved)
	}
	return saved, err
}
