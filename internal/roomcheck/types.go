// Package roomcheck builds an on-demand, read-only room readiness report.
package roomcheck

import (
	"context"
	"time"

	"dont/internal/gameupdate"
	"dont/internal/moddiagnostics"
	"dont/internal/mods"
	"dont/internal/rooms"
	"dont/internal/topology"
)

const (
	Pass    = "pass"
	Warning = "warning"
	Fail    = "fail"
	Unknown = "unknown"
)

type Sources struct {
	Catalog interface {
		Room(string) (rooms.Room, error)
		Worlds(string) ([]rooms.World, error)
	}
	Router moddiagnostics.RuntimeRouter
	Mods   interface {
		RoomCompatibilityFacts(context.Context, string) (mods.ModList, error)
	}
	Logs     moddiagnostics.LogReader
	Events   moddiagnostics.EventReader
	Versions interface {
		OfficialVersion(context.Context, bool) (gameupdate.OfficialRelease, error)
	}
	Topology interface {
		StoredAppliedShardLinks(string) ([]topology.ShardLink, error)
	}
}

type Report struct {
	RoomID    string    `json:"roomId"`
	CheckedAt time.Time `json:"checkedAt"`
	Status    string    `json:"status"`
	Checks    []Item    `json:"checks"`
}

type Item struct {
	Code           string     `json:"code"`
	Title          string     `json:"title"`
	Status         string     `json:"status"`
	Reason         string     `json:"reason,omitempty"`
	AttemptID      string     `json:"attemptId,omitempty"`
	Message        string     `json:"message"`
	Advice         string     `json:"advice,omitempty"`
	Action         string     `json:"action,omitempty"`
	WorldID        string     `json:"worldId,omitempty"`
	WorldName      string     `json:"worldName,omitempty"`
	TargetID       string     `json:"targetId,omitempty"`
	InstallationID string     `json:"installationId,omitempty"`
	Port           int        `json:"port,omitempty"`
	ObservedAt     *time.Time `json:"observedAt,omitempty"`
}

var priority = map[string]int{Pass: 1, Unknown: 2, Warning: 3, Fail: 4}

func (r *Report) Add(item Item) {
	if priority[item.Status] == 0 {
		item.Status = Unknown
	}
	if priority[item.Status] > priority[r.Status] {
		r.Status = item.Status
	}
	r.Checks = append(r.Checks, item)
}
