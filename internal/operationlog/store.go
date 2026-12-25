// Package operationlog keeps a bounded owner-visible history of administrative
// actions. It never persists HTTP headers, bodies, URLs, or job result data.
package operationlog

import (
	"errors"
	"regexp"
	"time"

	"github.com/jinzhu/gorm"
)

type Record struct {
	ID          int64     `gorm:"primary_key;auto_increment" json:"id"`
	CreatedAt   time.Time `json:"createdAt"`
	Actor       string    `json:"actor"`
	ActorID     string    `json:"actorId"`
	Role        string    `json:"role"`
	Source      string    `json:"source"`
	RoomID      string    `gorm:"index" json:"roomId,omitempty"`
	OperationID string    `json:"operationId"`
	Action      string    `json:"action,omitempty"`
	Target      string    `json:"target,omitempty"`
	Status      int       `json:"status"`
	RequestID   string    `json:"requestId"`
	Code        string    `json:"code,omitempty"`
	Replayed    bool      `json:"replayed,omitempty"`
	JobID       string    `gorm:"index" json:"jobId,omitempty"`
	JobStatus   string    `gorm:"-" json:"jobStatus,omitempty"`
	JobOutcome  string    `gorm:"-" json:"jobOutcome,omitempty"`
}

type Store struct {
	db    *gorm.DB
	table string
	jobs  string
}

var tablePrefix = regexp.MustCompile("^[A-Za-z0-9_]*$")

func New(db *gorm.DB, prefix string) (*Store, error) {
	if db == nil || !tablePrefix.MatchString(prefix) {
		return nil, errors.New("invalid operation log database or prefix")
	}
	s := &Store{db: db, table: prefix + "panel_operation", jobs: prefix + "job"}
	if err := db.Table(s.table).AutoMigrate(&Record{}).Error; err != nil {
		return nil, err
	}
	return s, nil
}

const retention = 10000

func (s *Store) Add(r Record) error {
	r.ID = 0
	r.CreatedAt = time.Now().UTC()
	if err := s.db.Table(s.table).Create(&r).Error; err != nil {
		return err
	}
	// No timer, no cleanup work on ordinary room/status reads.
	if r.ID%128 == 0 && r.ID > retention {
		return s.db.Table(s.table).Where("id <= ?", r.ID-retention).Delete(&Record{}).Error
	}
	return nil
}

type Filter struct {
	Actor  string
	Source string
	RoomID string
	Limit  int
	Offset int
}

func (s *Store) List(f Filter) ([]Record, int, error) {
	q := s.db.Table(s.table)
	if f.Actor != "" {
		q = q.Where("(instr(lower(actor), lower(?)) > 0 OR instr(lower(actor_id), lower(?)) > 0)", f.Actor, f.Actor)
	}
	if f.Source != "" {
		q = q.Where("source = ?", f.Source)
	}
	if f.RoomID != "" {
		q = q.Where("room_id = ?", f.RoomID)
	}
	var total int
	if err := q.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	rows := []Record{}
	if err := q.Order("id DESC").Offset(f.Offset).Limit(f.Limit).Find(&rows).Error; err != nil {
		return nil, 0, err
	}
	// Read current outcomes on demand. A 202 means accepted, never completed.
	var ids []string
	for _, r := range rows {
		if r.JobID != "" {
			ids = append(ids, r.JobID)
		}
	}
	if len(ids) > 0 {
		type jobState struct{ ID, Status, Outcome string }
		var status []jobState
		if err := s.db.Table(s.jobs).Select("id, status, outcome").Where("id IN (?)", ids).Scan(&status).Error; err != nil {
			return nil, 0, err
		}
		byID := make(map[string]jobState, len(status))
		for _, v := range status {
			byID[v.ID] = v
		}
		for i := range rows {
			v := byID[rows[i].JobID]
			rows[i].JobStatus, rows[i].JobOutcome = v.Status, v.Outcome
		}
	}
	return rows, total, nil
}

// Submitted finds only a job identifier taken from a typed service response.
// Client-provided request IDs, job parameters and replayed responses are never
// proof of ownership.
func (s *Store) Submitted(source, actorID, jobID string) (Record, bool) {
	var r Record
	if jobID == "" || actorID == "" {
		return r, false
	}
	// A bot can submit through its recipe and follow the receipt via the
	// native MCP job tool. The authenticated key must still be identical.
	sources := []string{source}
	if source == "mcp" || source == "astrbot" {
		sources = []string{"mcp", "astrbot"}
	}
	err := s.db.Table(s.table).Where("job_id = ? AND source IN (?) AND actor_id = ? AND status = 202 AND replayed = ?", jobID, sources, actorID, false).First(&r).Error
	return r, err == nil
}
