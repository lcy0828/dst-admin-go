package shared

import "time"

const (
	ModFileVersionsCapability                  = "runtime.mods.versions.v1"
	RuntimeActionModFilePreserve RuntimeAction = "runtime.mods.versions.preserve"
	RuntimeActionModFileVersions RuntimeAction = "runtime.mods.versions.list"
	RuntimeActionModFileWrite    RuntimeAction = "runtime.mods.versions.chunk"
	RuntimeActionModFileApply    RuntimeAction = "runtime.mods.versions.apply"
	MaxModZIPBytes                             = 64 << 20
	MissingModRevision                         = "missing"
)

type ModFileVersion struct {
	Revision  string    `json:"revision"`
	Version   string    `json:"version"`
	CreatedAt time.Time `json:"createdAt"`
	SizeBytes int64     `json:"sizeBytes"`
}

type ModFileVersions struct {
	ModID             string           `json:"modId"`
	ConfirmedRevision string           `json:"confirmedRevision,omitempty"`
	CurrentRevision   string           `json:"currentRevision"`
	CurrentVersion    string           `json:"currentVersion"`
	Versions          []ModFileVersion `json:"versions"`
	Message           string           `json:"message"`
}
