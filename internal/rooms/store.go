package rooms

import (
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/jinzhu/gorm"
)

type managedRoomRecord struct {
	RoomID        string    `gorm:"primary_key;type:varchar(255)"`
	DirectoryName string    `gorm:"type:varchar(255);unique_index;not null"`
	AdoptedAt     time.Time `gorm:"not null"`
}

type Store struct {
	// Set at startup before discovery. Remove public links in the same transaction
	// as the room, even if a room later reuses this directory.
	RemoveRoomShare    func(*gorm.DB, string) error
	db                 *gorm.DB
	table              string
	catalogRoomsTable  string
	catalogWorldsTable string
	catalogMu          sync.Mutex
	now                func() time.Time
}

func NewStore(db *gorm.DB, tablePrefix string) *Store {
	prefix := strings.TrimSpace(tablePrefix)
	return &Store{
		db: db, table: prefix + "managed_room", catalogRoomsTable: prefix + "room_catalog",
		catalogWorldsTable: prefix + "world_catalog", now: time.Now,
	}
}

func (s *Store) Migrate() error {
	if err := s.db.Table(s.runtimeModesTable()).AutoMigrate(&RuntimeModePreference{}).Error; err != nil {
		return fmt.Errorf("migrate world runtime preferences: %w", err)
	}
	if err := s.db.Table(s.table).AutoMigrate(&managedRoomRecord{}).Error; err != nil {
		return fmt.Errorf("migrate managed rooms: %w", err)
	}
	if err := s.db.Table(s.catalogRoomsTable).AutoMigrate(&catalogRoomRecord{}).Error; err != nil {
		return fmt.Errorf("migrate room catalog: %w", err)
	}
	if err := s.db.Table(s.catalogWorldsTable).AutoMigrate(&catalogWorldRecord{}).Error; err != nil {
		return fmt.Errorf("migrate world catalog: %w", err)
	}
	return nil
}

func (s *Store) IsManaged(roomID string) (bool, error) {
	var count int
	if err := s.db.Table(s.table).Where("room_id = ?", roomID).Count(&count).Error; err != nil {
		return false, err
	}
	return count > 0, nil
}

func (s *Store) Adopt(room Room) error {
	record := managedRoomRecord{RoomID: room.ID, DirectoryName: room.DirectoryName, AdoptedAt: s.now().UTC()}
	var existing managedRoomRecord
	result := s.db.Table(s.table).Where("room_id = ?", room.ID).First(&existing)
	if result.Error == nil {
		return nil
	}
	if !gorm.IsRecordNotFoundError(result.Error) {
		return result.Error
	}
	if err := s.db.Table(s.table).Create(&record).Error; err != nil {
		return fmt.Errorf("adopt room: %w", err)
	}
	return nil
}

func (s *Store) Unadopt(roomID string) error {
	tx := s.db.Begin()
	if tx.Error != nil {
		return tx.Error
	}
	if err := tx.Table(s.table).Where("room_id = ?", roomID).Delete(&managedRoomRecord{}).Error; err != nil {
		tx.Rollback()
		return fmt.Errorf("unadopt room: %w", err)
	}
	if s.RemoveRoomShare != nil {
		if err := s.RemoveRoomShare(tx, roomID); err != nil {
			tx.Rollback()
			return err
		}
	}
	if err := forgetRoomRuntimeModes(tx, s.runtimeModesTable(), roomID); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit().Error
}

// A directory name can be reused without an intervening deletion event.
// The caller holds the room lease and must not publish the directory on error.
func (s *Store) prepareNewRoom(id string) error {
	if s.RemoveRoomShare == nil {
		return s.forgetRoomRuntimeModes(id)
	}
	return s.db.Transaction(func(tx *gorm.DB) error {
		if err := s.RemoveRoomShare(tx, id); err != nil {
			return err
		}
		return forgetRoomRuntimeModes(tx, s.runtimeModesTable(), id)
	})
}

func (s *Store) checkCatalogPresence(id string, localDiscovery bool) error {
	var row catalogRoomRecord
	err := s.db.Table(s.catalogRoomsTable).Select("target_ids").Where("room_id = ?", id).Take(&row).Error
	if gorm.IsRecordNotFoundError(err) {
		return ErrRoomNotFound
	}
	if err != nil || !localDiscovery {
		return err
	}
	// A stale local-only inventory cannot replace a missing directory.
	for _, target := range decodeIDs(row.TargetIDs) {
		if target != "local" {
			return nil
		}
	}
	return ErrRoomNotFound
}
