package roomprotection

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"

	"dont/internal/jobs"
	"dont/internal/logstream"
	"dont/internal/rooms"
	"dont/internal/runtimeaudit"
	"dont/internal/shards"
	"dont/shared"
	"github.com/google/uuid"
	"github.com/jinzhu/gorm"
)

type Operations interface {
	StatusFor(context.Context, string, string) (shards.RuntimeStatus, error)
	RequireCapacityConfirmation(context.Context, shards.Action, string, []string, bool) error
	Plan(shards.Action, string, []string) ([]jobs.TargetSpec, jobs.Runner, error)
}

type healthSource interface {
	Check(context.Context, string, map[string]shards.RuntimeStatus) (healthReport, error)
}
type logReader interface {
	SnapshotContext(context.Context, string, string, int, string) (logstream.Snapshot, error)
}
type Notice struct {
	RuntimeExitID                                              uint64
	RoomID, WorldID, WorldName, Code, Title, Message, Severity string
	At                                                         time.Time
}
type Service struct {
	db     *gorm.DB
	table  string
	rooms  shards.RoomCatalog
	ops    Operations
	jobs   *jobs.Service
	audit  *runtimeaudit.Service
	health healthSource
	logs   logReader
	outbox noticeOutbox
	notify func(Notice)
	now    func() time.Time

	mu       sync.Mutex
	entries  map[string]*entry
	serial   uint64
	inflight map[string]bool
}

type record struct {
	RoomID string `gorm:"type:varchar(255);primary_key"`
	Value  string `gorm:"type:longtext;not null"`
}
type state struct {
	Settings
	SettingsRevision string
	Worlds           map[string]tracking
	Active           map[string]Alert
}
type entry struct {
	state
	revision   uint64
	nextHealth time.Time
	lastSeen   map[string]time.Time
}
type tracking struct {
	World
	// A recovery claim identifies only this attempt. Like the job runner it
	// never survives a controller restart.
	Claim                                         uint64 `json:"-"`
	ConsoleMiss                                   consoleMiss
	LastMode                                      shared.RuntimePerformanceMode
	DriverStopID                                  string
	StopJob, StopCommand                          string
	Boot, Placement                               string
	Armed, Stopping, Paused                       bool
	Reboot                                        bool
	HealthySince, MissingSince, UnresponsiveSince time.Time
}

func New(db *gorm.DB, prefix string, catalog shards.RoomCatalog, ops Operations, tasks *jobs.Service, audit *runtimeaudit.Service, logs logReader, health healthSource, notify func(Notice)) (*Service, error) {
	s := &Service{db: db, table: strings.TrimSpace(prefix) + "room_protection", rooms: catalog, ops: ops, jobs: tasks, audit: audit, logs: logs, health: health, notify: notify, now: time.Now, entries: map[string]*entry{}, inflight: map[string]bool{}}
	if err := db.Table(s.table).AutoMigrate(&record{}).Error; err != nil {
		return nil, err
	}
	if err := s.initOutbox(); err != nil {
		return nil, err
	}
	var rows []record
	if err := db.Table(s.table).Find(&rows).Error; err != nil {
		return nil, err
	}
	for _, row := range rows {
		e := newEntry()
		if err := json.Unmarshal([]byte(row.Value), &e.state); err != nil || e.Worlds == nil || e.Active == nil {
			log.Printf("[RoomProtection] invalid settings for %s, automatic actions disabled", row.RoomID)
			continue
		}
		if e.SettingsRevision == "initial" || e.SettingsRevision == "" {
			e.SettingsRevision = uuid.NewString()
		}
		s.serial++
		e.revision = s.serial
		s.entries[row.RoomID] = e
	}
	return s, nil
}

func newEntry() *entry {
	return &entry{lastSeen: map[string]time.Time{}, state: state{SettingsRevision: "initial", Worlds: map[string]tracking{}, Active: map[string]Alert{}}}
}
func (s *Service) copyLocked(id string) *entry {
	e := s.entries[id]
	if e == nil {
		return newEntry()
	}
	next := *e
	next.Worlds = maps.Clone(e.Worlds)
	next.lastSeen = maps.Clone(e.lastSeen)
	next.Active = maps.Clone(e.Active)
	return &next
}

// No writes for steady samples. Persist the retry budget before a start can
// reach a Runtime, so restarting the panel never grants more attempts.
func (s *Service) saveLocked(id string, next *entry, notes ...Notice) error {
	if before := s.entries[id]; before != nil && len(notes) == 0 && reflect.DeepEqual(before.state, next.state) {
		before.nextHealth, before.lastSeen = next.nextHealth, next.lastSeen
		return nil
	}
	raw, err := json.Marshal(next.state)
	if err != nil {
		return err
	}
	if err = s.saveWithNotices(&record{RoomID: id, Value: string(raw)}, notes); err != nil {
		return err
	}
	s.serial++
	next.revision = s.serial
	s.entries[id] = next
	return nil
}

func (s *Service) Enabled(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.entries[id] != nil && s.entries[id].Settings != (Settings{})
}

func (s *Service) ActiveRooms() map[string]uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]uint64, len(s.entries))
	for id, e := range s.entries {
		if e.Settings != (Settings{}) {
			out[id] = e.revision
		}
	}
	return out
}

func (s *Service) Get(id string) (View, error) {
	worlds, err := s.rooms.Worlds(id)
	if err != nil {
		return View{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return view(id, worlds, s.entries[id]), nil
}

func view(id string, worlds []rooms.World, e *entry) View {
	if e == nil {
		e = newEntry()
	}
	v := View{RoomID: id, SettingsRevision: e.SettingsRevision, Settings: e.Settings, Worlds: []World{}, AlertsActive: []Alert{}}
	for _, world := range worlds {
		w := e.Worlds[world.ID].World
		w.WorldID, w.WorldName = world.ID, world.Name
		if w.State == "" {
			w.State = "idle"
		}
		v.Worlds = append(v.Worlds, w)
	}
	for _, a := range e.Active {
		v.AlertsActive = append(v.AlertsActive, a)
	}
	sort.Slice(v.AlertsActive, func(i, j int) bool { return alertKey(v.AlertsActive[i]) < alertKey(v.AlertsActive[j]) })
	return v
}

var ErrSettingsChanged = errors.New("运行保护设置已被修改，请刷新后重试")

func (s *Service) Update(id string, settings Settings, expected string) (View, error) {
	worlds, err := s.rooms.Worlds(id)
	if err != nil {
		return View{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.copyLocked(id)
	if expected != e.SettingsRevision {
		return View{}, ErrSettingsChanged
	}
	if e.Settings != settings {
		if settings == (Settings{}) {
			// Keep only a revision so a stale client cannot turn protection back on.
			e = newEntry()
		}
		e.SettingsRevision = uuid.NewString()
		for key, w := range e.Worlds {
			if (w.State == "pending" || w.State == "recovering") && !permitted(settings, w) {
				delete(e.Worlds, key)
				continue
			}
			if !settings.Alerts {
				w.UnresponsiveSince, w.MissingSince = time.Time{}, time.Time{}
				w.ConsoleMiss = consoleMiss{}
			}
			e.Worlds[key] = w
		}
		if !settings.Alerts {
			clear(e.Active)
		}
		e.nextHealth = time.Time{}
		e.Settings = settings
		if err = s.saveLocked(id, e); err != nil {
			return View{}, err
		}
		if s.audit != nil {
			s.audit.Wake()
		}
	}
	return view(id, worlds, s.entries[id]), nil
}

func permitted(cfg Settings, w tracking) bool {
	if w.Reboot {
		return cfg.RestoreOnBoot
	}
	return cfg.AutoRecover
}

// Disarm on an operator's intent, including the countdown before stopping.
// Driver hooks also cover maintenance workflows which bypass the API handler.
func (s *Service) Action(event runtimeaudit.Event) {
	s.observeExit(event)
	if event.Source == recoverySource {
		return
	}
	switch event.Type {
	case runtimeaudit.EventStartRequested:
		s.Lifecycle(event.RoomID, event.WorldID, false)
	case runtimeaudit.EventStopRequested, runtimeaudit.EventRestartRequested, runtimeaudit.EventCleanupRequested:
		s.lifecycle(event.RoomID, event.WorldID, true, false, event.JobID, event.RequestID)
	}
}

// DriverLifecycle runs before maintenance dispatch, including callers without a
// panel job. Only the matching driver may withdraw a rejected stop. A successful
// or uncertain stop stays disarmed until exit, or an explicit new start.
func (s *Service) DriverLifecycle(room, world string, stopping bool) func() {
	return s.lifecycle(room, world, stopping, true, "", "")
}

func (s *Service) MaintenanceStopPending(room, world string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e := s.entries[room]; e != nil {
		w := e.Worlds[world]
		return w.Stopping && w.DriverStopID != ""
	}
	return false
}

func (s *Service) Lifecycle(room, world string, stopping bool) {
	s.lifecycle(room, world, stopping, false, "", "")
}
func (s *Service) lifecycle(room, world string, stopping, driver bool, jobID, commandID string) func() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.entries[room] == nil || s.entries[room].Settings == (Settings{}) || (driver && !stopping && !s.entries[room].Worlds[world].Stopping) {
		return nil
	}
	e := s.copyLocked(room)
	var stopID string
	previous := e.Worlds[world]
	if driver && stopping {
		stopID = uuid.NewString()
		if previous.Stopping {
			jobID, commandID = previous.StopJob, previous.StopCommand
		}
	}
	e.Worlds[world] = tracking{World: World{WorldID: world, State: "idle"}, Stopping: stopping, StopJob: jobID, StopCommand: commandID, DriverStopID: stopID}
	if err := s.saveLocked(room, e); err != nil {
		// Fail closed for the current process even when storage is full.
		delete(s.entries, room)
		log.Printf("[RoomProtection] disabled room %s after intent write failure: %v", room, err)
		return nil
	}
	if stopID == "" {
		return nil
	}
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		current := s.copyLocked(room)
		w := current.Worlds[world]
		if !w.Stopping || w.DriverStopID != stopID {
			return
		}
		// Only withdraw this dispatch. Preserve an older unresolved stop
		// or a job countdown until its own terminal result is available.
		if previous.Stopping {
			w = previous
		} else {
			// Remain unarmed until a fresh running sample arrives.
			w.clearStop()
		}
		current.Worlds[world] = w
		if err := s.saveLocked(room, current); err != nil {
			log.Printf("[RoomProtection] clear failed maintenance stop: %v", err)
		}
	}
}

// Room IDs derive from directory names. A later room reusing that name must
// not inherit a deleted room's desired state, excerpts, or pending starts.
func (s *Service) ForgetRoom(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.forgetNoticesLocked(id)
	delete(s.entries, id)
	if err := s.db.Table(s.table).Where("room_id = ?", id).Delete(&record{}).Error; err != nil {
		log.Printf("[RoomProtection] failed to clear removed room %s: %v", id, err)
	}
}

func (s *Service) write(id string, e *entry, revision uint64, notes ...Notice) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if current := s.entries[id]; current == nil || current.revision != revision {
		return false
	}
	if err := s.saveLocked(id, e, notes...); err != nil {
		log.Printf("[RoomProtection] cannot save observation for %s: %v", id, err)
		return false
	}
	return true
}
func (w *tracking) clearStop() {
	w.StopJob, w.StopCommand, w.DriverStopID, w.Stopping = "", "", "", false
}

func (w *tracking) set(status, reason, message string) {
	w.State, w.Reason, w.Message = status, reason, message
	w.NextAttemptAt = nil
}
func (w *tracking) notice(room string, now time.Time, title, severity string) Notice {
	return Notice{RoomID: room, WorldID: w.WorldID, WorldName: w.WorldName, At: now, Code: w.Reason, Title: title, Severity: severity, Message: w.Message}
}
func alertKey(a Alert) string { return fmt.Sprintf("%s/%s", a.Code, a.WorldID) }
