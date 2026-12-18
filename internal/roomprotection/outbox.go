package roomprotection

import (
	"encoding/json"
	"log"
	"time"

	"dont/internal/runtimeaudit"
	"github.com/jinzhu/gorm"
)

// The audit loop drains a bounded batch only when a room has unacknowledged
// events. There is no timer, background sender or idle database poll.
const (
	noticeBatch       = 8
	maxPendingNotices = 128
)

type noticeRecord struct {
	ID     uint64 `gorm:"primary_key;AUTO_INCREMENT"`
	RoomID string `gorm:"type:varchar(255);index"`
	Value  string `gorm:"type:text;not null"`
}

type noticeQueue struct {
	busy, changed bool
	retryAt       time.Time
	delay         time.Duration
}

type exitEvidence struct {
	id uint64
	at time.Time
}

// All in-memory fields are protected by Service.mu. Delivery runs outside it.
type noticeOutbox struct {
	table   string
	pending map[string]*noticeQueue
	exits   map[string]map[string]exitEvidence
	deliver func(Notice) error
}

func (s *Service) initOutbox() error {
	s.outbox = noticeOutbox{
		table:   s.table + "_notice",
		pending: make(map[string]*noticeQueue),
		exits:   make(map[string]map[string]exitEvidence),
	}
	db := s.db.Table(s.outbox.table)
	if err := db.AutoMigrate(&noticeRecord{}).Error; err != nil {
		return err
	}
	var rooms []string
	if err := db.Group("room_id").Pluck("room_id", &rooms).Error; err != nil {
		return err
	}
	for _, id := range rooms {
		s.outbox.pending[id] = &noticeQueue{}
	}
	return nil
}

func (s *Service) ConfigureDelivery(fn func(Notice) error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.outbox.deliver = fn
}

// The audit worker reports a transition immediately before observing the room.
// Only match an exit seen after the preceding observation of that same world.
func (s *Service) observeExit(event runtimeaudit.Event) {
	switch event.Type {
	case runtimeaudit.EventUnexpectedExit, runtimeaudit.EventRunning, runtimeaudit.EventSessionStarted, runtimeaudit.EventStopped:
	default:
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	id, world := event.RoomID, event.WorldID
	exits := s.outbox.exits[id]
	delete(exits, world)
	e := s.entries[id]
	if event.Type == runtimeaudit.EventUnexpectedExit && event.ID != 0 && e != nil && e.Alerts && !e.AutoRecover && e.Worlds[world].Armed {
		if exits == nil {
			exits = map[string]exitEvidence{}
			s.outbox.exits[id] = exits
		}
		exits[world] = exitEvidence{event.ID, event.OccurredAt}
	}
}

// Called with Service.mu held. A notification cannot be lost between committing
// a transition and notifying subscribers, including on a controller restart.
func (s *Service) saveWithNotices(row *record, notes []Notice) error {
	if len(notes) == 0 || (s.outbox.deliver == nil && s.notify == nil) {
		return s.db.Table(s.table).Save(row).Error
	}
	id := row.RoomID
	table := s.outbox.table
	var dropped int64
	err := s.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Table(s.table).Save(row).Error; err != nil {
			return err
		}
		for _, note := range notes {
			if note.Code == "unexpected_exit" && note.Severity == "error" {
				exit := s.outbox.exits[id][note.WorldID]
				if cur := s.entries[id]; cur != nil && exit.id != 0 && !exit.at.Before(cur.lastSeen[note.WorldID]) &&
					!note.At.Before(exit.at) && note.At.Sub(exit.at) <= time.Minute {
					note.RuntimeExitID = exit.id
				}
			}
			data, err := json.Marshal(note)
			if err != nil {
				return err
			}
			if err := tx.Table(table).Create(&noticeRecord{RoomID: id, Value: string(data)}).Error; err != nil {
				return err
			}
		}
		// A long notification outage must not exhaust disk space or disable
		// game recovery. Retain the newest state transitions for this room.
		var boundary []noticeRecord
		if err := tx.Table(table).Select("id").Where("room_id = ?", id).Order("id DESC").Offset(maxPendingNotices - 1).Limit(1).Find(&boundary).Error; err != nil {
			return err
		}
		if len(boundary) > 0 {
			res := tx.Table(table).Where("room_id = ? AND id < ?", id, boundary[0].ID).Delete(&noticeRecord{})
			dropped = res.RowsAffected
			return res.Error
		}
		return nil
	})
	if err != nil {
		return err
	}
	if dropped > 0 {
		log.Printf("[RoomProtection] %d old notifications exceeded the per-room queue limit", dropped)
	}
	if s.outbox.pending[id] == nil {
		s.outbox.pending[id] = &noticeQueue{}
	}
	s.outbox.pending[id].changed = true
	for _, n := range notes {
		if n.Code == "unexpected_exit" {
			delete(s.outbox.exits[id], n.WorldID)
		}
	}
	return nil
}

func (s *Service) noticesEnabledLocked(id string, q *noticeQueue) bool {
	return q != nil && s.outbox.pending[id] == q && s.entries[id] != nil && s.entries[id].Settings != (Settings{})
}

func (s *Service) flushNotices(id string) {
	s.mu.Lock()
	q := s.outbox.pending[id]
	send, notify := s.outbox.deliver, s.notify
	if !s.noticesEnabledLocked(id, q) || q.busy || s.now().Before(q.retryAt) || (send == nil && notify == nil) {
		s.mu.Unlock()
		return
	}
	q.busy, q.changed = true, false
	s.mu.Unlock()

	var rows []noticeRecord
	err := s.db.Table(s.outbox.table).Where("room_id = ?", id).Order("id ASC").Limit(noticeBatch + 1).Find(&rows).Error
	var ack uint64
	if err == nil {
		for _, row := range rows[:min(len(rows), noticeBatch)] {
			s.mu.Lock()
			enabled := s.noticesEnabledLocked(id, q)
			s.mu.Unlock()
			if !enabled {
				break
			}
			var n Notice
			if json.Unmarshal([]byte(row.Value), &n) != nil || n.RoomID != id {
				log.Printf("[RoomProtection] ignoring invalid pending notification %d", row.ID)
			} else if send != nil {
				if err = send(n); err != nil {
					break
				}
			} else {
				notify(n)
			}
			ack = row.ID
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.outbox.pending[id] != q {
		return
	}
	q.busy = false
	if ack != 0 {
		if removeErr := s.db.Table(s.outbox.table).Where("room_id = ? AND id <= ?", id, ack).Delete(&noticeRecord{}).Error; removeErr != nil {
			err = removeErr
		}
	}
	if err != nil {
		q.delay = min(5*time.Minute, max(15*time.Second, 2*q.delay))
		q.retryAt = s.now().Add(q.delay)
		log.Printf("[RoomProtection] retry pending notifications in %s: %v", q.delay, err)
		return
	}
	q.retryAt, q.delay = time.Time{}, 0
	if !q.changed && (len(rows) == 0 || rows[len(rows)-1].ID == ack) {
		delete(s.outbox.pending, id)
	}
}

func (s *Service) forgetNoticesLocked(id string) {
	delete(s.outbox.pending, id)
	delete(s.outbox.exits, id)
	if err := s.db.Table(s.outbox.table).Where("room_id = ?", id).Delete(&noticeRecord{}).Error; err != nil {
		log.Printf("[RoomProtection] remove pending notifications: %v", err)
	}
}
