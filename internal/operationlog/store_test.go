package operationlog

import (
	"dont/internal/jobs"
	"github.com/jinzhu/gorm"
	_ "github.com/mattn/go-sqlite3"
	"path/filepath"
	"testing"
)

func TestRecordsAndJobVisibility(t *testing.T) {
	db, err := gorm.Open("sqlite3", filepath.Join(t.TempDir(), "log.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	j := jobs.NewStore(db, "ops_")
	if err := j.Migrate(); err != nil {
		t.Fatal(err)
	}
	job, _, err := j.Create("room.save", "room", "", []jobs.TargetSpec{{ID: "world", Name: "World"}})
	if err != nil {
		t.Fatal(err)
	}
	s, err := New(db, "ops_")
	if err != nil {
		t.Fatal(err)
	}
	record := Record{ActorID: "2", Actor: "Assistant", RoomID: "room", Source: "panel", OperationID: "runRoomAction", Action: "save", Status: 202, JobID: job.ID}
	if err := s.Add(record); err != nil {
		t.Fatal(err)
	}
	for _, source := range []string{"mcp", "astrbot", "ai"} {
		row := record
		row.Source = source
		row.Status = 403
		if err := s.Add(row); err != nil {
			t.Fatal(err)
		}
		if _, ok := s.Submitted(source, "2", job.ID); ok {
			t.Fatal("denied request cannot own a job")
		}
	}
	if _, ok := s.Submitted("panel", "3", job.ID); ok {
		t.Fatal("wrong owner")
	}
	if r, ok := s.Submitted("panel", "2", job.ID); !ok || r.RoomID != "room" {
		t.Fatal(r)
	}
	rows, total, err := s.List(Filter{Actor: "assi", RoomID: "room", Limit: 2, Offset: 2})
	if err != nil || len(rows) != 2 || total != 4 || rows[1].JobStatus != string(job.Status) || rows[1].JobOutcome != string(job.Outcome) || rows[0].ID <= rows[1].ID {
		t.Fatal(rows, total, err)
	}
	if _, total, err := s.List(Filter{Actor: "%", Limit: 1}); err != nil || total != 0 {
		t.Fatal(total, err)
	}
	if _, err := New(db, "x;"); err == nil {
		t.Fatal("invalid prefix accepted")
	}
}
