package modcontrol

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
	"time"

	"dont/internal/mods"
	"github.com/google/uuid"
	"github.com/jinzhu/gorm"
)

const (
	maxHistoryDocuments = 16 << 20
	maxHistoryEntries   = 30
	maxModPresets       = 30
	maxHistoryWorlds    = 64
)

var (
	ErrHistoryNotFound    = errors.New("没有找到该模组记录，请刷新列表")
	ErrPresetLimit        = errors.New("模组方案已达上限，请先删除不用的方案")
	ErrHistoryTooLarge    = errors.New("所选模组配置过大，无法保留完整副本，请减少单次修改的世界数")
	ErrHistoryUnavailable = errors.New("无法读写模组历史，请检查面板存储空间和权限")
)

type HistoryWorld struct {
	ChangesTruncated bool                              `json:"changesTruncated,omitempty"`
	WorldID          string                            `json:"worldId"`
	WorldName        string                            `json:"worldName"`
	DirectoryName    string                            `json:"directoryName"`
	ModCount         int                               `json:"modCount"`
	EnabledCount     int                               `json:"enabledCount"`
	Changes          []mods.ConfigurationFileModChange `json:"changes"`
}

type HistoryEntry struct {
	Retained  []RetainedMod  `json:"retained,omitempty"`
	ID        string         `json:"id"`
	Kind      string         `json:"kind"`
	Name      string         `json:"name"`
	RoomID    string         `json:"roomId"`
	RoomName  string         `json:"roomName"`
	Action    string         `json:"action"`
	Status    string         `json:"status"`
	CreatedAt time.Time      `json:"createdAt"`
	Worlds    []HistoryWorld `json:"worlds"`
}

type HistoryList struct {
	Items   []HistoryEntry `json:"items"`
	Presets []HistoryEntry `json:"presets"`
}

// Keep source bytes out of list queries, HTTP responses and AI discovery.
// The database stores the literal document (including comments) per world.
type historyRecord struct {
	Seq       uint64 `gorm:"primary_key;AUTO_INCREMENT"`
	EntryID   string `gorm:"type:varchar(36);unique_index;not null"`
	RoomID    string `gorm:"type:varchar(255);not null"`
	Kind      string `gorm:"type:varchar(16);not null"`
	Status    string `gorm:"type:varchar(16);not null"`
	Summary   []byte `gorm:"type:blob;not null"`
	Documents []byte `gorm:"type:blob;not null"`
	SizeBytes int64
}

type HistoryStore struct {
	db    *gorm.DB
	table string
	mu    sync.Mutex
}

func (s *Service) ConfigureHistory(db *gorm.DB, prefix string) error {
	store := &HistoryStore{db: db, table: strings.TrimSpace(prefix) + "mod_history"}
	if err := db.Table(store.table).AutoMigrate(&historyRecord{}).Error; err != nil {
		return err
	}
	s.history = store
	return nil
}

func (r historyRecord) entry() (HistoryEntry, error) {
	var e HistoryEntry
	if json.Unmarshal(r.Summary, &e) != nil || e.ID != r.EntryID || e.Kind != r.Kind || e.RoomID != r.RoomID || len(e.Worlds) == 0 {
		return HistoryEntry{}, ErrHistoryUnavailable
	}
	e.Status = r.Status
	return e, nil
}

func (h *HistoryStore) save(entry HistoryEntry, documents map[string][]byte) (HistoryEntry, error) {
	if len(documents) == 0 || len(documents) != len(entry.Worlds) {
		return HistoryEntry{}, ErrInvalidRequest
	}
	if len(documents) > maxHistoryWorlds {
		return HistoryEntry{}, ErrHistoryTooLarge
	}
	size := 0
	for _, content := range documents {
		size += len(content)
	}
	if size > maxHistoryDocuments {
		return HistoryEntry{}, ErrHistoryTooLarge
	}
	entry.ID = uuid.NewString()
	// Bound the overview separately from the restorable documents.
	remaining := 128 << 10
	for i := range entry.Worlds {
		w := &entry.Worlds[i]
		for j, change := range w.Changes {
			raw, _ := json.Marshal(change)
			remaining -= len(raw) + 1
			if remaining < 0 {
				w.Changes = w.Changes[:j]
				w.ChangesTruncated = true
				break
			}
		}
	}
	summary, err := json.Marshal(entry)
	if err != nil || len(summary) > 256<<10 {
		return HistoryEntry{}, ErrHistoryTooLarge
	}
	var buf bytes.Buffer
	enc, _ := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
	if json.NewEncoder(enc).Encode(documents) != nil || enc.Close() != nil {
		return HistoryEntry{}, ErrHistoryUnavailable
	}
	row := historyRecord{EntryID: entry.ID, RoomID: entry.RoomID, Kind: entry.Kind, Status: entry.Status, Summary: summary, Documents: buf.Bytes(), SizeBytes: int64(len(summary) + buf.Len())}
	h.mu.Lock()
	defer h.mu.Unlock()
	err = h.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Table(h.table).Create(&row).Error; err != nil {
			return err
		}
		// A preset is never evicted. Automatic history is bounded even if rooms
		// are continually imported and later removed.
		var records []historyRecord
		query := tx.Table(h.table).Select("seq, room_id, size_bytes, kind")
		if entry.Kind == "preset" {
			query = query.Where("kind = ?", "preset")
		} else {
			query = query.Where("kind <> ?", "preset")
		}
		if err := query.Order("seq desc").Find(&records).Error; err != nil {
			return err
		}
		var remove []uint64
		var total, roomBytes int64
		var count, roomCount int
		var keptVerified bool
		for _, record := range records {
			if entry.Kind == "preset" {
				total += record.SizeBytes
				count++
				if total > 64<<20 || count > maxModPresets {
					return ErrPresetLimit
				}
				continue
			}
			if record.RoomID == entry.RoomID {
				if record.Kind == "verified" && !keptVerified {
					// Preserve the latest confirmed restart independently of routine edits.
					keptVerified = true
				} else {
					roomBytes += record.SizeBytes
					roomCount++
					if roomCount > maxHistoryEntries || roomBytes > 32<<20 {
						remove = append(remove, record.Seq)
						continue
					}
				}
			}
			total += record.SizeBytes
			count++
			if total > 128<<20 || count > 512 {
				remove = append(remove, record.Seq)
			}
		}
		if len(remove) > 0 {
			return tx.Table(h.table).Where("seq IN (?)", remove).Delete(&historyRecord{}).Error
		}
		return nil
	})
	if errors.Is(err, ErrPresetLimit) {
		return HistoryEntry{}, err
	}
	if err != nil {
		return HistoryEntry{}, ErrHistoryUnavailable
	}
	return entry, nil
}

func (h *HistoryStore) list(roomID string) (HistoryList, error) {
	out := HistoryList{Items: []HistoryEntry{}, Presets: []HistoryEntry{}}
	var rows []historyRecord
	if err := h.db.Table(h.table).Select("entry_id, room_id, kind, status, summary").Where("room_id = ? OR kind = ?", roomID, "preset").Order("seq desc").Find(&rows).Error; err != nil {
		return out, ErrHistoryUnavailable
	}
	for _, r := range rows {
		e, err := r.entry()
		if err != nil {
			return HistoryList{}, err
		}
		if e.Kind == "preset" {
			out.Presets = append(out.Presets, e)
		} else {
			out.Items = append(out.Items, e)
		}
	}
	return out, nil
}

func (h *HistoryStore) load(roomID, id string) (HistoryEntry, map[string][]byte, error) {
	var row historyRecord
	err := h.db.Table(h.table).Where("entry_id = ? AND (room_id = ? OR kind = ?)", id, roomID, "preset").First(&row).Error
	if gorm.IsRecordNotFoundError(err) {
		return HistoryEntry{}, nil, ErrHistoryNotFound
	}
	if err != nil {
		return HistoryEntry{}, nil, ErrHistoryUnavailable
	}
	entry, err := row.entry()
	if err != nil {
		return HistoryEntry{}, nil, err
	}
	rd, err := gzip.NewReader(bytes.NewReader(row.Documents))
	if err != nil {
		return HistoryEntry{}, nil, ErrHistoryUnavailable
	}
	defer rd.Close()
	// JSON encodes []byte as base64. Leave room for keys, and read through
	// EOF to verify the gzip checksum before allowing a restore.
	const maxEncoded = maxHistoryDocuments*4/3 + 128<<10
	data, err := io.ReadAll(io.LimitReader(rd, maxEncoded+1))
	var docs map[string][]byte
	if err != nil || len(data) > maxEncoded || json.Unmarshal(data, &docs) != nil || len(docs) != len(entry.Worlds) {
		return HistoryEntry{}, nil, ErrHistoryUnavailable
	}
	for _, w := range entry.Worlds {
		if len(docs[w.WorldID]) == 0 {
			return HistoryEntry{}, nil, ErrHistoryUnavailable
		}
	}
	return entry, docs, nil
}

func (s *Service) DeleteModPreset(id string) (HistoryEntry, error) {
	if s.history == nil {
		return HistoryEntry{}, ErrHistoryUnavailable
	}
	h := s.history
	h.mu.Lock()
	defer h.mu.Unlock()
	var row historyRecord
	err := h.db.Table(h.table).Select("entry_id, room_id, kind, status, summary").Where("entry_id = ? AND kind = ?", id, "preset").First(&row).Error
	if gorm.IsRecordNotFoundError(err) {
		return HistoryEntry{}, ErrHistoryNotFound
	}
	if err != nil {
		return HistoryEntry{}, ErrHistoryUnavailable
	}
	entry, err := row.entry()
	if err != nil {
		return HistoryEntry{}, err
	}
	if err = h.db.Table(h.table).Where("entry_id = ? AND kind = ?", id, "preset").Delete(&historyRecord{}).Error; err != nil {
		return HistoryEntry{}, ErrHistoryUnavailable
	}
	return entry, nil
}
