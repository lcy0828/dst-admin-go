// Package playerself owns the room-local player directory and approval queue.
// QQ identities arrive as trusted, opaque digests from the private connector.
// The game identity always comes from a matching public in-game message.
package playerself

import (
	"context"
	"errors"
	"regexp"
	"sync"
	"time"

	"dont/internal/chatlogs"
	"dont/internal/configuration"
	"dont/internal/roomops"

	"github.com/google/uuid"
	"github.com/jinzhu/gorm"
)

var (
	ErrInvalid     = errors.New("invalid player self-service request")
	ErrDisabled    = errors.New("self-service disabled for this room")
	ErrUnbound     = errors.New("no verified player binding")
	ErrConflict    = errors.New("binding, application or room settings changed")
	ErrNotFound    = errors.New("player self-service record not found")
	ErrBusy        = errors.New("player self-service busy")
	ErrRateLimited = errors.New("player self-service rate limit reached")
	ErrNoEvidence  = errors.New("no current public player chat evidence")
	ErrAmbiguous   = errors.New("multiple players used the current challenge")
	ErrBlocked     = errors.New("player is on the room blocklist")
	ErrUnavailable = errors.New("player self-service source unavailable")
	ErrUncertain   = errors.New("whitelist publication needs verification")

	actorPattern  = regexp.MustCompile(`^[a-f0-9]{64}$`)
	playerPattern = regexp.MustCompile(`^KU_[A-Za-z0-9_-]{3,64}$`)
	prefixPattern = regexp.MustCompile(`^[a-zA-Z0-9_]*$`)
)

type Settings struct {
	Enabled  bool  `json:"enabled"`
	SelfOnly bool  `json:"selfOnly"`
	Revision int64 `json:"revision"`
}

type Binding struct {
	ID         string    `json:"id"`
	PlayerID   string    `json:"playerId"`
	PlayerName string    `json:"playerName"`
	ActorHint  string    `json:"actorHint"`
	BoundAt    time.Time `json:"boundAt"`
}

type Application struct {
	ID        string    `json:"id"`
	PlayerID  string    `json:"playerId"`
	ActorHint string    `json:"actorHint"`
	Reason    string    `json:"reason"`
	Status    string    `json:"status"`
	Verified  bool      `json:"verified"`
	CreatedAt time.Time `json:"createdAt"`
	UpdatedAt time.Time `json:"updatedAt"`
}

type Status struct {
	Settings           Settings     `json:"settings"`
	Binding            *Binding     `json:"binding,omitempty"`
	Application        *Application `json:"application,omitempty"`
	ChallengeExpiresAt *time.Time   `json:"challengeExpiresAt,omitempty"`
}

type Dashboard struct {
	Settings     Settings      `json:"settings"`
	Bindings     []Binding     `json:"bindings"`
	Applications []Application `json:"applications"`
}

type Challenge struct {
	Code      string    `json:"code"`
	ExpiresAt time.Time `json:"expiresAt"`
}

type ChatReader interface {
	List(context.Context, string, chatlogs.Filter) (chatlogs.List, error)
}

type AccessManager interface {
	ConsistentAccessListsContext(context.Context, string) (configuration.AccessLists, error)
	ApplyAccess(context.Context, string, string, configuration.AccessUpdateRequest) (configuration.ApplyResult, error)
}

type Service struct {
	db                      *gorm.DB
	policy, links, requests string
	chat                    ChatReader
	access                  AccessManager
	rooms                   chatlogs.RoomCatalog
	now                     func() time.Time
	permits                 chan struct{}
	mu                      sync.Mutex
	codes                   map[identity]*attempt
}

type settingsRow struct {
	RoomID string `gorm:"primary_key"`
	// A challenge must belong to this exact incarnation of the room. A
	// disable/re-enable cycle or directory reuse invalidates it too.
	Epoch    string
	Settings `gorm:"embedded"`
}

type bindingRow struct {
	ID                                  string `gorm:"primary_key"`
	RoomID, Actor, PlayerID, PlayerName string
	BoundAt                             time.Time
}

func (b bindingRow) public() Binding {
	return Binding{ID: b.ID, ActorHint: hint(b.Actor), PlayerID: b.PlayerID, PlayerName: b.PlayerName, BoundAt: b.BoundAt}
}

type applicationRow struct {
	ID                                                 string `gorm:"primary_key"`
	RoomID, Actor, PlayerID, BindingID, Reason, Status string
	CreatedAt, UpdatedAt                               time.Time
}

func (r applicationRow) public() Application {
	// A failed database commit after a remote publish can strand this row.
	// Without an active room operation it must offer read-only reconciliation.
	if r.Status == processing {
		if _, release, err := roomops.TryAcquire(context.Background(), r.RoomID); err == nil {
			release()
			r.Status = uncertain
		}
	}
	return Application{ID: r.ID, ActorHint: hint(r.Actor), PlayerID: r.PlayerID, Verified: r.BindingID != "", Reason: r.Reason, Status: r.Status, CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt}
}

func hint(actor string) string {
	if !actorPattern.MatchString(actor) {
		return ""
	}
	return actor[:10]
}

// New can be used before room discovery. Only the lifecycle cleanup hook runs
// until ConfigureSources connects the placement-aware services at startup.
func New(db *gorm.DB, prefix string, chat ChatReader, access AccessManager, rooms chatlogs.RoomCatalog) (*Service, error) {
	if db == nil || !prefixPattern.MatchString(prefix) {
		return nil, ErrInvalid
	}
	s := &Service{db: db, policy: prefix + "self_settings", links: prefix + "self_binding", requests: prefix + "self_application",
		now: time.Now, permits: make(chan struct{}, 2), codes: make(map[identity]*attempt)}
	s.ConfigureSources(chat, access, rooms)
	for _, pair := range []struct {
		table  string
		record any
	}{
		{s.policy, &settingsRow{}}, {s.links, &bindingRow{}}, {s.requests, &applicationRow{}},
	} {
		if err := db.Table(pair.table).AutoMigrate(pair.record).Error; err != nil {
			return nil, err
		}
	}
	for _, field := range []string{"actor", "player_id"} {
		if err := db.Table(s.links).AddUniqueIndex("ux_"+s.links+"_"+field, "room_id", field).Error; err != nil {
			return nil, err
		}
	}
	if err := db.Table(s.requests).AddIndex("ix_"+s.requests+"_room", "room_id", "created_at").Error; err != nil {
		return nil, err
	}
	// An interrupted remote publish might have reached disk. Never submit it
	// again on restart. Only a read of the actual list may settle it.
	err := db.Table(s.requests).Where("status = ?", processing).UpdateColumns(map[string]any{"status": uncertain, "updated_at": s.now().UTC()}).Error
	if err != nil {
		return nil, err
	}
	return s, nil
}

func (s *Service) ConfigureSources(chat ChatReader, access AccessManager, rooms chatlogs.RoomCatalog) {
	s.chat, s.access, s.rooms = chat, access, rooms
}

// RemoveRoom runs inside the catalog transaction. Do not touch in-memory
// attempts here: rollback must retain them, commit invalidates their epoch.
func (s *Service) RemoveRoom(tx *gorm.DB, roomID string) error {
	for _, table := range []string{s.links, s.requests, s.policy} {
		if err := tx.Table(table).Where("room_id = ?", roomID).Delete(&struct{}{}).Error; err != nil {
			return err
		}
	}
	return nil
}

// RoomPolicies reads both sets in one snapshot so a newly enabled private
// room can never be advertised as public between two independent reads.
func (s *Service) RoomPolicies() ([]string, []string, error) {
	var rows []settingsRow
	if err := s.db.Table(s.policy).Select("room_id, self_only").Where("enabled = ?", true).Order("room_id").Find(&rows).Error; err != nil {
		return nil, nil, err
	}
	enabled, private := []string{}, []string{}
	for _, row := range rows {
		enabled = append(enabled, row.RoomID)
		if row.SelfOnly {
			private = append(private, row.RoomID)
		}
	}
	return enabled, private, nil
}

func (s *Service) Settings(room string) (Settings, error) {
	row, err := s.settings(s.db, room)
	return row.Settings, err
}

func (s *Service) settings(db *gorm.DB, room string) (settingsRow, error) {
	var p settingsRow
	err := db.Table(s.policy).Where("room_id = ?", room).First(&p).Error
	if gorm.IsRecordNotFoundError(err) {
		return settingsRow{RoomID: room, Settings: Settings{SelfOnly: true}}, nil
	}
	return p, err
}

func (s *Service) Configure(room string, enabled, selfOnly bool, revision int64) (Settings, error) {
	if room == "" || revision < 0 || revision >= 1<<53-1 {
		return Settings{}, ErrInvalid
	}
	next := settingsRow{RoomID: room, Epoch: uuid.NewString(), Settings: Settings{Enabled: enabled, SelfOnly: selfOnly, Revision: revision + 1}}
	err := s.db.Transaction(func(tx *gorm.DB) error {
		existing, err := s.settings(tx, room)
		if err != nil {
			return err
		}
		if existing.Revision != revision {
			return ErrConflict
		}
		if revision == 0 {
			return tx.Table(s.policy).Create(&next).Error
		}
		result := tx.Table(s.policy).Where("room_id = ? AND revision = ?", room, revision).UpdateColumns(map[string]any{
			"enabled": enabled, "self_only": selfOnly, "revision": revision + 1, "epoch": next.Epoch,
		})
		return changed(result)
	})
	if err != nil {
		return Settings{}, err
	}
	return next.Settings, nil
}

func changed(result *gorm.DB) error {
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return ErrConflict
	}
	return nil
}

func (s *Service) binding(db *gorm.DB, room, actor string) (bindingRow, error) {
	var row bindingRow
	err := db.Table(s.links).Where("room_id = ? AND actor = ?", room, actor).First(&row).Error
	if gorm.IsRecordNotFoundError(err) {
		return bindingRow{}, nil
	}
	return row, err
}

func (s *Service) Status(room, actor string) (Status, error) {
	if !actorPattern.MatchString(actor) {
		return Status{}, ErrInvalid
	}
	var result Status
	var p settingsRow
	err := s.db.Transaction(func(tx *gorm.DB) error {
		var err error
		p, err = s.settings(tx, room)
		if err != nil {
			return err
		}
		result.Settings = p.Settings
		b, err := s.binding(tx, room, actor)
		if err != nil {
			return err
		}
		if b.ID != "" {
			v := b.public()
			result.Binding = &v
		}
		var latest applicationRow
		err = tx.Table(s.requests).Where("room_id = ? AND actor = ?", room, actor).Order("created_at DESC").First(&latest).Error
		if gorm.IsRecordNotFoundError(err) {
			return nil
		}
		if err != nil {
			return err
		}
		v := latest.public()
		result.Application = &v
		return nil
	})
	if err != nil {
		return Status{}, err
	}
	if result.Binding == nil && p.Enabled {
		s.mu.Lock()
		if a := s.codes[identity{room, actor}]; a != nil && a.active(p.Epoch, s.now()) {
			expires := a.ExpiresAt
			result.ChallengeExpiresAt = &expires
		}
		s.mu.Unlock()
	}
	return result, nil
}

func (s *Service) Dashboard(room string) (Dashboard, error) {
	var d Dashboard
	err := s.db.Transaction(func(tx *gorm.DB) error {
		p, err := s.settings(tx, room)
		if err != nil {
			return err
		}
		d.Settings = p.Settings
		var links []bindingRow
		if err := tx.Table(s.links).Where("room_id = ?", room).Order("bound_at DESC").Limit(maxBindings).Find(&links).Error; err != nil {
			return err
		}
		d.Bindings = make([]Binding, 0, len(links))
		for _, b := range links {
			d.Bindings = append(d.Bindings, b.public())
		}
		var rows []applicationRow
		if err := tx.Table(s.requests).Where("room_id = ?", room).Order("created_at DESC").Limit(maxOpen + maxResolved).Find(&rows).Error; err != nil {
			return err
		}
		d.Applications = make([]Application, 0, len(rows))
		for _, r := range rows {
			d.Applications = append(d.Applications, r.public())
		}
		return nil
	})
	return d, err
}
