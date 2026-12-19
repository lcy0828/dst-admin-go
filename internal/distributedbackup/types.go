package distributedbackup

import (
	"errors"
	"time"

	"dont/shared"
)

var (
	ErrInUse                = errors.New("备份正在使用或仍被未完成的恢复操作引用")
	ErrConfirmationRequired = errors.New("请输入完整备份名称确认删除")
	ErrNotFound             = errors.New("distributed backup set not found")
	ErrInvalidInput         = errors.New("distributed backup input is invalid")
	ErrTopologyChanged      = errors.New("room topology does not match the backup set")
	ErrTargetUnavailable    = errors.New("backup runtime target is unavailable")
	ErrIntegrity            = errors.New("backup set integrity verification failed")
	ErrIncomplete           = errors.New("backup set is not complete")
	ErrSharedFilesDiffer    = errors.New("cluster shared files differ across runtime targets")
	ErrRecoveryIncomplete   = errors.New("backup recovery requires operator attention")
	ErrHotUnavailable       = errors.New("hot-consistent backup is unavailable for this room")
	ErrBarrierFailed        = errors.New("cross-shard snapshot barrier failed")
	ErrNotRestorable        = errors.New("backup set does not contain restorable game save data")
	ErrImportWorldMismatch  = errors.New("imported save worlds do not match the target room")
)

type Status string

const (
	StatusCreating Status = "creating"
	StatusVerified Status = "verified"
	StatusPartial  Status = "partial"
	StatusFailed   Status = "failed"
	StatusCorrupt  Status = "corrupt"
)

type PartStatus string

const (
	PartPending  PartStatus = "pending"
	PartStaging  PartStatus = "staging"
	PartVerified PartStatus = "verified"
	PartFailed   PartStatus = "failed"
)

type Set struct {
	ID                    string     `json:"id"`
	RoomID                string     `json:"roomId"`
	RoomName              string     `json:"roomName"`
	Name                  string     `json:"name"`
	Kind                  string     `json:"kind"`
	Mode                  string     `json:"mode"`
	ManifestVersion       int        `json:"manifestVersion"`
	TopologyRevision      string     `json:"topologyRevision"`
	BarrierID             string     `json:"barrierId,omitempty"`
	BarrierAttempts       int        `json:"barrierAttempts,omitempty"`
	BarrierReleaseState   string     `json:"barrierReleaseState,omitempty"`
	FailureCode           string     `json:"failureCode,omitempty"`
	FailurePhase          string     `json:"failurePhase,omitempty"`
	ArtifactState         string     `json:"artifactState,omitempty"`
	Snapshot              int64      `json:"snapshot,omitempty"`
	SharedSHA256          string     `json:"sharedSha256,omitempty"`
	Status                Status     `json:"status"`
	Size                  int64      `json:"size"`
	ContentSize           int64      `json:"contentSize"`
	FileCount             int        `json:"fileCount"`
	ContentKind           string     `json:"contentKind"`
	Restorable            bool       `json:"restorable"`
	ValidationError       string     `json:"validationError,omitempty"`
	OriginalRunningWorlds []string   `json:"originalRunningWorlds"`
	ManifestSHA256        string     `json:"manifestSha256,omitempty"`
	Failure               string     `json:"failure,omitempty"`
	SourceJobID           string     `json:"sourceJobId,omitempty"`
	VerifiedAt            *time.Time `json:"verifiedAt,omitempty"`
	CreatedAt             time.Time  `json:"createdAt"`
	UpdatedAt             time.Time  `json:"updatedAt"`
	Parts                 []Part     `json:"parts"`
}

type Part struct {
	ArtifactState    string     `json:"artifactState,omitempty"`
	ID               string     `json:"id"`
	SetID            string     `json:"setId"`
	RoomID           string     `json:"roomId"`
	WorldID          string     `json:"worldId"`
	WorldName        string     `json:"worldName"`
	WorldRole        string     `json:"worldRole"`
	TargetID         string     `json:"targetId"`
	InstallationID   string     `json:"installationId"`
	Cluster          string     `json:"cluster"`
	Shard            string     `json:"shard"`
	TopologyRevision string     `json:"topologyRevision"`
	BarrierSessionID string     `json:"barrierSessionId,omitempty"`
	BarrierShardID   string     `json:"barrierShardId,omitempty"`
	BarrierInstance  string     `json:"barrierInstanceId,omitempty"`
	SnapshotBefore   int64      `json:"snapshotBefore,omitempty"`
	SnapshotAfter    int64      `json:"snapshotAfter,omitempty"`
	BarrierCompleted *time.Time `json:"barrierCompletedAt,omitempty"`
	FileName         string     `json:"fileName"`
	Status           PartStatus `json:"status"`
	Size             int64      `json:"size"`
	ContentSize      int64      `json:"contentSize"`
	FileCount        int        `json:"fileCount"`
	ContentKind      string     `json:"contentKind"`
	Restorable       bool       `json:"restorable"`
	SessionID        string     `json:"sessionId,omitempty"`
	LatestSnapshot   string     `json:"latestSnapshot,omitempty"`
	HasShardIndex    bool       `json:"hasShardIndex"`
	ValidationError  string     `json:"validationError,omitempty"`
	SHA256           string     `json:"sha256,omitempty"`
	SharedSHA256     string     `json:"sharedSha256,omitempty"`
	Failure          string     `json:"failure,omitempty"`
	VerifiedAt       *time.Time `json:"verifiedAt,omitempty"`
	CreatedAt        time.Time  `json:"createdAt"`
	UpdatedAt        time.Time  `json:"updatedAt"`
}

type OperationStatus string

const (
	OperationRunning          OperationStatus = "running"
	OperationSucceeded        OperationStatus = "succeeded"
	OperationRolledBack       OperationStatus = "rolled_back"
	OperationRecoveryRequired OperationStatus = "recovery_required"
	OperationFailed           OperationStatus = "failed"
)

type Operation struct {
	StartedAt             *time.Time                               `json:"startedAt,omitempty"`
	OriginalRuntimeModes  map[string]shared.RuntimePerformanceMode `json:"originalRuntimeModes,omitempty"`
	ID                    string                                   `json:"id"`
	SetID                 string                                   `json:"setId"`
	ProtectionSetID       string                                   `json:"protectionSetId,omitempty"`
	RoomID                string                                   `json:"roomId"`
	Kind                  string                                   `json:"kind"`
	Phase                 string                                   `json:"phase"`
	Status                OperationStatus                          `json:"status"`
	TopologyRevision      string                                   `json:"topologyRevision"`
	LeaseID               string                                   `json:"leaseId,omitempty"`
	FencingToken          uint64                                   `json:"fencingToken"`
	OriginalRunningWorlds []string                                 `json:"originalRunningWorlds"`
	Failure               string                                   `json:"failure,omitempty"`
	CreatedAt             time.Time                                `json:"createdAt"`
	UpdatedAt             time.Time                                `json:"updatedAt"`
}

type CreateRequest struct {
	Name string `json:"name"`
	Mode string `json:"mode,omitempty"`
}

type RestoreRequest struct {
	Confirmation string `json:"confirmation"`
}

type RestoreResult struct {
	SetID           string   `json:"setId"`
	OperationID     string   `json:"operationId"`
	ProtectionSetID string   `json:"protectionSetId"`
	Warnings        []string `json:"warnings"`
}

type DirectoryImportWorld struct {
	// SourceRoot optionally selects a per-Placement subtree inside SourceRoot.
	// It carries node-specific cluster network settings without duplicating saves.
	SourceRoot    string
	WorldID       string
	DirectoryName string
}

type DirectoryImportRequest struct {
	RoomID      string
	SourceRoot  string
	Name        string
	Kind        string
	SourceJobID string
	Worlds      []DirectoryImportWorld
}

// FailureDetails is shared by page/MCP jobs and notification summaries. It
// deliberately excludes raw logs, file paths, credentials and player data.
func (s Set) FailureDetails() map[string]interface{} {
	if s.ID == "" {
		return nil
	}
	state := s.ArtifactState
	verified := 0
	for _, part := range s.Parts {
		if part.Status == PartVerified && (part.ArtifactState == "" || part.ArtifactState == "available") {
			verified++
		}
	}
	if state == "" {
		state = "not_generated"
		if verified > 0 {
			state = "available"
			if verified < len(s.Parts) {
				state = "partial"
			}
		}
		if s.FailureCode == "ARCHIVE_INTEGRITY_FAILED" {
			state = "corrupt"
		}
	}
	return map[string]interface{}{"backupSetId": s.ID, "failureCode": s.FailureCode, "failurePhase": s.FailurePhase, "barrierAttempts": s.BarrierAttempts, "barrierReleaseState": s.BarrierReleaseState, "artifactState": state, "verifiedWorlds": verified, "totalWorlds": len(s.Parts)}
}
