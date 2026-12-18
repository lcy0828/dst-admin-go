package console

import "time"

type Risk string

const (
	RiskLow      Risk = "low"
	RiskMedium   Risk = "medium"
	RiskHigh     Risk = "high"
	RiskCritical Risk = "critical"
)

type Parameter struct {
	Name        string      `json:"name"`
	Label       string      `json:"label"`
	Type        string      `json:"type"`
	Required    bool        `json:"required"`
	Description string      `json:"description,omitempty"`
	Options     []string    `json:"options,omitempty"`
	Minimum     *int        `json:"minimum,omitempty"`
	Maximum     *int        `json:"maximum,omitempty"`
	Default     interface{} `json:"default,omitempty"`
}

type Definition struct {
	Interaction *Interaction `json:"interaction,omitempty"`
	Actions     []Action     `json:"actions,omitempty"`
	ScriptMode  string       `json:"scriptMode,omitempty"`
	ID          string       `json:"id"`
	Name        string       `json:"name"`
	Description string       `json:"description"`
	Category    string       `json:"category"`
	Risk        Risk         `json:"risk"`
	Parameters  []Parameter  `json:"parameters"`
	Script      string       `json:"script"`
	IsBuiltin   bool         `json:"isBuiltin"`
}

type RunStatus string

const (
	RunSending      RunStatus = "sending"
	RunSent         RunStatus = "sent" // Legacy transport-only records.
	RunSucceeded    RunStatus = "succeeded"
	RunFailed       RunStatus = "failed"
	RunUncertain    RunStatus = "uncertain"
	RunUnresponsive RunStatus = "unresponsive"
)

// Output contains only synchronous print calls from this exact command receipt.
// A nil Output means the Runtime did not return captured output (legacy/unknown).
type Output struct {
	Text      string `json:"text"`
	Truncated bool   `json:"truncated"`
}

// ReceiptCheck describes an explicit read of the original receipt, never a replay.
type ReceiptCheck struct {
	Status    string    `json:"status"`
	CheckedAt time.Time `json:"checkedAt"`
}

type Run struct {
	// Observer-only evidence. Cancellations and failed artifact reads may also
	// yield an uncertain outcome and must not be counted as receipt timeouts.
	ReceiptTimedOut     bool                   `json:"-"`
	Movement            *MovementResult        `json:"movement,omitempty"`
	Batch               *BatchResult           `json:"batch,omitempty"`
	SpawnAudit          *SpawnAudit            `json:"spawnAudit,omitempty"`
	ResultState         string                 `json:"resultState"`
	ReceiptRefreshUntil *time.Time             `json:"receiptRefreshUntil,omitempty"`
	ReceiptCheck        *ReceiptCheck          `json:"receiptCheck,omitempty"`
	Output              *Output                `json:"output,omitempty"`
	ID                  string                 `json:"id"`
	RoomID              string                 `json:"roomId"`
	WorldID             string                 `json:"worldId"`
	Mode                string                 `json:"mode"`
	CommandID           string                 `json:"commandId,omitempty"`
	Name                string                 `json:"name"`
	Risk                Risk                   `json:"risk"`
	Arguments           map[string]interface{} `json:"arguments,omitempty"`
	RawCommand          string                 `json:"rawCommand,omitempty"`
	Script              string                 `json:"script,omitempty"`
	Status              RunStatus              `json:"status"`
	Message             string                 `json:"message,omitempty"`
	ErrorCode           string                 `json:"errorCode,omitempty"`
	ErrorMessage        string                 `json:"errorMessage,omitempty"`
	LogQuery            string                 `json:"logQuery"`
	CreatedAt           time.Time              `json:"createdAt"`
	FinishedAt          *time.Time             `json:"finishedAt,omitempty"`
	TransportOutcome    string                 `json:"transportOutcome,omitempty"`
	ExecutionOutcome    string                 `json:"executionOutcome,omitempty"`
	MayHaveExecuted     bool                   `json:"mayHaveExecuted"`
	RecoveryOutcome     string                 `json:"recoveryOutcome,omitempty"`
	OperationID         string                 `json:"operationId,omitempty"`
	OperationKey        string                 `json:"operationKey,omitempty"`
	TargetID            string                 `json:"targetId,omitempty"`
	AgentID             string                 `json:"agentId,omitempty"`
	TopologyRevision    string                 `json:"topologyRevision,omitempty"`
	ObservedAt          *time.Time             `json:"observedAt,omitempty"`
}

type Delivery struct {
	TransportOutcome string
	ExecutionOutcome string
	Message          string
	OperationID      string
	OperationKey     string
	TargetID         string
	AgentID          string
	TopologyRevision string
	ObservedAt       *time.Time
}

type ExecutionCompletion struct {
	receiptTimedOut  bool
	Output           *Output
	Status           RunStatus
	TransportOutcome string
	ExecutionOutcome string
	Message          string
	ErrorCode        string
	ErrorMessage     string
	MayHaveExecuted  bool
	RecoveryOutcome  string
	ObservedAt       *time.Time
}

type ExecuteRequest struct {
	CommandID    string                 `json:"commandId"`
	Arguments    map[string]interface{} `json:"arguments"`
	Confirmation string                 `json:"confirmation"`
}

type RawRequest struct {
	Command      string `json:"command"`
	Confirmation string `json:"confirmation"`
}

type ListFilter struct {
	RoomID  string
	WorldID string
	Limit   int
	Offset  int
}
