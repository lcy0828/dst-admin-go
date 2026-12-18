// Package roomprotection observes managed worlds and recovers only confirmed
// unintended exits. It never issues a stop, cleanup, restart or console command.
package roomprotection

import "time"

type Settings struct {
	AutoRecover   bool `json:"autoRecover"`
	RestoreOnBoot bool `json:"restoreOnBoot"`
	Alerts        bool `json:"alerts"`
}

type View struct {
	RoomID           string `json:"roomId"`
	SettingsRevision string `json:"settingsRevision"`
	Settings
	Worlds       []World `json:"worlds"`
	AlertsActive []Alert `json:"alertsActive"`
}

type World struct {
	FirstError     string     `json:"firstError,omitempty"`
	WorldID        string     `json:"worldId"`
	WorldName      string     `json:"worldName"`
	State          string     `json:"state"`
	Attempts       int        `json:"attempts"`
	LastIncidentAt *time.Time `json:"lastIncidentAt,omitempty"`
	NextAttemptAt  *time.Time `json:"nextAttemptAt,omitempty"`
	Reason         string     `json:"reason,omitempty"`
	Message        string     `json:"message,omitempty"`
}
type Alert struct {
	Code    string    `json:"code"`
	WorldID string    `json:"worldId,omitempty"`
	Message string    `json:"message"`
	Since   time.Time `json:"since"`
}
