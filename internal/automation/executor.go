package automation

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"dont/internal/agents"
	"dont/internal/backups"
	"dont/internal/console"
	"dont/internal/distributedbackup"
	"dont/internal/gameupdate"
	"dont/internal/jobs"
	"dont/internal/logstream"
	"dont/internal/maintenance"
	"dont/internal/players"
	"dont/internal/rooms"
	"dont/internal/runtimeaudit"
	"dont/internal/runtimeobservation"
	"dont/internal/shards"
	"dont/internal/structuredlogs"
	"dont/internal/topology"
	"dont/internal/worldstate"
	"dont/shared"
)

type ActionExecutor interface {
	Validate(Task) error
	Execute(context.Context, Task, string) (ExecutionResult, error)
}

type RoomActionPlanner interface {
	Plan(shards.Action, string, []string) ([]jobs.TargetSpec, jobs.Runner, error)
}

type BackupExecutor interface {
	Create(context.Context, string, string, backups.Kind, string) (backups.Backup, error)
	PruneSnapshots(context.Context, string, int) (int64, int, error)
}

type ModeBackupExecutor interface {
	CreateWithMode(context.Context, string, string, backups.Kind, string, string) (backups.Backup, error)
}

type CommandExecutor interface {
	Definitions() []console.Definition
	ExecuteScheduled(context.Context, string, string, console.ExecuteRequest, string) (console.Run, error)
}

type PlayerRefresher interface {
	WorldTargets(string) ([]players.WorldTarget, error)
	RefreshWorld(context.Context, string, string) (players.RefreshResult, error)
}

type playerBatchRefresher interface {
	RefreshWorlds(context.Context, string, []string) ([]players.RefreshOutcome, error)
}

type playerScheduledRefresher interface {
	RefreshScheduledWorlds(context.Context, string, []string) ([]players.RefreshOutcome, error)
}

type playerRuntimePreflight interface {
	PrepareScheduledRefresh(context.Context, string, []string) (bool, error)
}

type StructuredLogRefresher interface {
	WorldTargets(string) ([]rooms.World, error)
	RefreshWorld(context.Context, string, string) (structuredlogs.RefreshResult, error)
}

type RuntimeLogInspector interface {
	Snapshot(string, string, int, string) (logstream.Snapshot, error)
}

type WorldStateRefresher interface {
	WorldTargets(string) ([]rooms.World, error)
	SampleWorld(context.Context, string, string) (worldstate.RefreshResult, error)
}

type NotificationSender interface {
	SendAutomation(context.Context, string, string, string) (int, int, int, error)
}

type DomainExecutor struct {
	observer    func(jobs.Job)
	gameUpdates interface {
		UpdateRoomWhenEmpty(context.Context, string, string) (bool, error)
	}
	roomActions    RoomActionPlanner
	backups        BackupExecutor
	commands       CommandExecutor
	players        PlayerRefresher
	structuredLogs StructuredLogRefresher
	logInspector   RuntimeLogInspector
	worldStates    WorldStateRefresher
	notifications  NotificationSender
	audit          interface {
		RecordAction(runtimeaudit.ActionRequest) error
	}
}

func (e *DomainExecutor) ConfigureObserver(observer func(jobs.Job)) { e.observer = observer }

func (e *DomainExecutor) ConfigureLogInspector(inspector RuntimeLogInspector) {
	e.logInspector = inspector
}

func (e *DomainExecutor) ConfigureGameUpdates(updater interface {
	UpdateRoomWhenEmpty(context.Context, string, string) (bool, error)
}) {
	e.gameUpdates = updater
}

func (e *DomainExecutor) ConfigureNotifications(sender NotificationSender) error {
	if sender == nil {
		return errors.New("automation notification sender is required")
	}
	e.notifications = sender
	return nil
}

func NewDomainExecutor(roomActions RoomActionPlanner, backupService BackupExecutor, commands CommandExecutor, playerService PlayerRefresher, logs StructuredLogRefresher, states WorldStateRefresher, audits ...interface {
	RecordAction(runtimeaudit.ActionRequest) error
}) (*DomainExecutor, error) {
	if roomActions == nil || backupService == nil || commands == nil || playerService == nil || logs == nil || states == nil {
		return nil, errors.New("automation domain executors are required")
	}
	executor := &DomainExecutor{roomActions: roomActions, backups: backupService, commands: commands, players: playerService, structuredLogs: logs, worldStates: states}
	if inspector, ok := logs.(RuntimeLogInspector); ok {
		executor.logInspector = inspector
	}
	if len(audits) > 0 {
		executor.audit = audits[0]
	}
	return executor, nil
}

func (e *DomainExecutor) Validate(task Task) error {
	switch task.Action {
	case ActionGameUpdateEmpty:
		if len(task.Parameters) != 0 || len(task.WorldIDs) != 0 || task.RetryTimes != 0 {
			return &FieldError{Fields: map[string]string{"parameters": "无人更新作用于整个房间，不接受世界筛选、额外参数或立即重试"}}
		}
	case ActionRoomStart, ActionRoomRestart:
		for key, value := range task.Parameters {
			mode, ok := value.(string)
			if key != "runtimeMode" {
				return &FieldError{Fields: map[string]string{"parameters": "此动作仅接受 runtimeMode 参数"}}
			}
			if _, valid := shared.NormalizeRuntimePerformanceMode(shared.RuntimePerformanceMode(mode)); !ok || !valid || mode == "" {
				return &FieldError{Fields: map[string]string{"parameters.runtimeMode": "启动方式必须是 game、luajit 或 arena-gc；省略时沿用设置"}}
			}
		}
	case ActionRoomStop, ActionPlayerRefresh, ActionStructuredLogRefresh, ActionWorldStateRefresh:
		if len(task.Parameters) > 0 {
			return &FieldError{Fields: map[string]string{"parameters": "此动作不接受额外参数"}}
		}
	case ActionBackupCreate:
		if mode, exists := task.Parameters["mode"]; exists {
			value, ok := mode.(string)
			if !ok || !validBackupMode(value) {
				return &FieldError{Fields: map[string]string{"parameters.mode": "请选择自动、不停服或停服后备份"}}
			}
		}
		if _, exists := task.Parameters["keep"]; exists {
			if _, err := integerParameter(task.Parameters, "keep", 1, 100); err != nil {
				return &FieldError{Fields: map[string]string{"parameters.keep": "保留数量必须在 1-100 之间"}}
			}
		}
		if name, exists := task.Parameters["name"]; exists {
			value, ok := name.(string)
			if !ok || len([]rune(strings.TrimSpace(value))) > 80 {
				return &FieldError{Fields: map[string]string{"parameters.name": "备份名称不能超过 80 个字符"}}
			}
		}
	case ActionBackupPrune:
		if _, err := integerParameter(task.Parameters, "keep", 1, 100); err != nil {
			return &FieldError{Fields: map[string]string{"parameters.keep": "保留数量必须在 1-100 之间"}}
		}
	case ActionNotificationSend:
		message, ok := task.Parameters["message"].(string)
		message = strings.TrimSpace(message)
		if !ok || message == "" || !utf8.ValidString(message) || utf8.RuneCountInString(message) > 500 || strings.ContainsRune(message, '\x00') {
			return &FieldError{Fields: map[string]string{"parameters.message": "游戏通知必须是 1-500 个字符的有效文本"}}
		}
		if e.notifications == nil {
			return ErrDependencies
		}
	case ActionCommandExecute:
		if len(task.WorldIDs) != 1 {
			return &FieldError{Fields: map[string]string{"worldIds": "控制台命令必须且只能选择一个世界"}}
		}
		commandID, _ := task.Parameters["commandId"].(string)
		if raw, exists := task.Parameters["rawCommand"]; exists {
			command, ok := raw.(string)
			if !ok || strings.TrimSpace(command) == "" || len(command) > 4096 || !utf8.ValidString(command) || strings.ContainsRune(command, '\x00') {
				return &FieldError{Fields: map[string]string{"parameters.rawCommand": "命令必须是 1-4096 字节的有效文本"}}
			}
			if strings.TrimSpace(commandID) != "" {
				return &FieldError{Fields: map[string]string{"parameters.commandId": "自定义脚本不能同时指定命令模板"}}
			}
		} else if _, exists := e.commandDefinition(commandID); !exists {
			return &FieldError{Fields: map[string]string{"parameters.commandId": "请选择已有命令或填写自定义 Lua 脚本"}}
		}
		if arguments, exists := task.Parameters["arguments"]; exists {
			if _, ok := arguments.(map[string]interface{}); !ok {
				return &FieldError{Fields: map[string]string{"parameters.arguments": "命令参数必须是对象"}}
			}
		}
	default:
		return ErrUnsafeAction
	}
	return nil
}

func (e *DomainExecutor) ShouldRunScheduled(ctx context.Context, task Task) (bool, error) {
	if task.Action != ActionPlayerRefresh {
		return true, nil
	}
	preflight, ok := e.players.(playerRuntimePreflight)
	if !ok {
		return true, nil
	}
	running, err := preflight.PrepareScheduledRefresh(ctx, task.RoomID, task.WorldIDs)
	if scheduledRuntimeUnavailable(err) {
		return running, nil
	}
	return running, err
}

func scheduledRuntimeUnavailable(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, runtimeobservation.ErrObservationUnavailable) ||
		errors.Is(err, agents.ErrUnavailable) ||
		errors.Is(err, agents.ErrAgentOffline) ||
		errors.Is(err, agents.ErrRuntimeNotConfigured) ||
		errors.Is(err, agents.ErrRuntimeInstallationNotRegistered) {
		return true
	}
	var execution *topology.ExecutionError
	if !errors.As(err, &execution) {
		return false
	}
	switch execution.Code {
	case "APPLIED_TARGET_MISSING", "APPLIED_TARGET_OFFLINE", "APPLIED_TARGET_INVALID",
		"APPLIED_INVENTORY_MISSING", "APPLIED_INVENTORY_STALE", "APPLIED_SHARD_MISSING",
		"AGENT_CAPABILITY_MISSING":
		return true
	default:
		return false
	}
}

func (e *DomainExecutor) Execute(ctx context.Context, task Task, jobID string) (ExecutionResult, error) {
	return e.execute(ctx, task, jobID, false)
}

func (e *DomainExecutor) ExecuteScheduled(ctx context.Context, task Task, jobID string) (ExecutionResult, error) {
	return e.execute(ctx, task, jobID, true)
}

func (e *DomainExecutor) execute(ctx context.Context, task Task, jobID string, scheduled bool) (result ExecutionResult, resultErr error) {
	if err := e.Validate(task); err != nil {
		return ExecutionResult{}, err
	}
	if e.observer != nil && (task.Action == ActionRoomStart || task.Action == ActionRoomStop || task.Action == ActionRoomRestart || task.Action == ActionBackupCreate) {
		job := jobs.Job{ID: jobID, Kind: string(task.Action), RoomID: task.RoomID, Status: jobs.StatusRunning, CreatedAt: time.Now().UTC()}
		for _, world := range task.WorldIDs {
			job.Targets = append(job.Targets, jobs.Target{TargetID: world, Status: jobs.StatusRunning})
		}
		e.observer(job)
		defer func() {
			if result.Skipped {
				return
			}
			job.Status = jobs.StatusSucceeded
			job.Outcome = jobs.OutcomeFull
			if resultErr != nil {
				job.Status = jobs.StatusFailed
				job.Outcome = jobs.OutcomeNone
			}
			for i := range job.Targets {
				job.Targets[i].Status = job.Status
			}
			if result.targets != nil {
				job.Targets = result.targets
				completed := 0
				for _, target := range job.Targets {
					if target.Status == jobs.StatusSucceeded {
						completed++
					}
				}
				if completed > 0 && completed < len(job.Targets) {
					job.Outcome = jobs.OutcomePartial
				}
			}
			finished := time.Now().UTC()
			job.FinishedAt = &finished
			e.observer(job)
		}()
	}
	if baseline := e.captureRuntimeErrorBaseline(task); len(baseline) > 0 {
		defer func() {
			if result.Skipped {
				return
			}
			if runtimeErr := e.detectNewRuntimeErrors(task, baseline, &result); runtimeErr != nil && resultErr == nil {
				resultErr = runtimeErr
			}
		}()
	}
	switch task.Action {
	case ActionGameUpdateEmpty:
		if e.gameUpdates == nil {
			return ExecutionResult{}, ErrDependencies
		}
		updated, err := e.gameUpdates.UpdateRoomWhenEmpty(ctx, task.RoomID, jobID)
		if ctx.Err() != nil {
			return ExecutionResult{}, ctx.Err()
		}
		if errors.Is(err, gameupdate.ErrReleaseRecoveryNeeded) {
			return ExecutionResult{}, err
		}
		switch {
		case errors.Is(err, maintenance.ErrPlayersOnline):
			return ExecutionResult{Message: err.Error(), Skipped: true, SkipReason: "players_online"}, nil
		case errors.Is(err, maintenance.ErrPresenceUnavailable):
			return ExecutionResult{Message: err.Error(), Skipped: true, SkipReason: "presence_unknown"}, nil
		case errors.Is(err, gameupdate.ErrReleasePreviewBlocked):
			return ExecutionResult{Message: err.Error(), Skipped: true, SkipReason: "blocked"}, nil
		}
		if err != nil {
			return ExecutionResult{}, err
		}
		if !updated {
			return ExecutionResult{Message: "游戏服务端已是最新版本，无需重启", Skipped: true, SkipReason: "up_to_date"}, nil
		}
		return ExecutionResult{Message: "游戏服务端已更新，原本运行的世界已恢复"}, nil
	case ActionRoomStart, ActionRoomStop, ActionRoomRestart:
		return e.executeRoomAction(ctx, task, jobID)
	case ActionBackupCreate:
		name, _ := task.Parameters["name"].(string)
		name = strings.TrimSpace(name)
		if name == "" {
			name = "自动化快照 " + time.Now().Format("2006-01-02 15:04")
		}
		mode, _ := task.Parameters["mode"].(string)
		var backup backups.Backup
		var err error
		if executor, ok := e.backups.(ModeBackupExecutor); ok {
			if mode == "" {
				mode = distributedbackup.ModeAutomatic
			}
			backup, err = executor.CreateWithMode(ctx, task.RoomID, name, backups.KindSnapshot, jobID, mode)
		} else if mode == "" || mode == distributedbackup.ModeAutomatic {
			backup, err = e.backups.Create(ctx, task.RoomID, name, backups.KindSnapshot, jobID)
		} else {
			return ExecutionResult{}, ErrDependencies
		}
		if err != nil {
			return ExecutionResult{}, err
		}
		if _, exists := task.Parameters["keep"]; exists {
			keep, _ := integerParameter(task.Parameters, "keep", 1, 100)
			if _, _, err := e.backups.PruneSnapshots(ctx, task.RoomID, keep); err != nil {
				return ExecutionResult{}, fmt.Errorf("快照 %s 已创建，但清理旧快照失败: %w", backup.Name, err)
			}
		}
		return ExecutionResult{Message: "已创建快照 " + backup.Name}, nil
	case ActionBackupPrune:
		keep, _ := integerParameter(task.Parameters, "keep", 1, 100)
		_, removed, err := e.backups.PruneSnapshots(ctx, task.RoomID, keep)
		if err != nil {
			return ExecutionResult{}, err
		}
		return ExecutionResult{Message: fmt.Sprintf("已清理 %d 个旧快照", removed)}, nil
	case ActionNotificationSend:
		message := strings.TrimSpace(task.Parameters["message"].(string))
		success, failure, skipped, err := e.notifications.SendAutomation(ctx, task.RoomID, message, jobID)
		result := ExecutionResult{Message: fmt.Sprintf("游戏通知：已提交 %d，未完成 %d，未单独发送 %d；执行确认请查看通知记录", success, failure, skipped)}
		if err != nil {
			return result, err
		}
		if failure > 0 {
			return result, fmt.Errorf("%d 次通知发送未完成，请查看通知记录", failure)
		}
		return result, nil
	case ActionCommandExecute:
		commandID, _ := task.Parameters["commandId"].(string)
		raw, _ := task.Parameters["rawCommand"].(string)
		arguments, _ := task.Parameters["arguments"].(map[string]interface{})
		if arguments == nil {
			arguments = map[string]interface{}{}
		}
		run, err := e.commands.ExecuteScheduled(ctx, task.RoomID, task.WorldIDs[0], console.ExecuteRequest{CommandID: strings.TrimSpace(commandID), Arguments: arguments}, raw)
		if err != nil {
			return ExecutionResult{}, err
		}
		return ExecutionResult{Message: "已执行 " + run.Name}, nil
	case ActionPlayerRefresh:
		targets, err := e.players.WorldTargets(task.RoomID)
		if err != nil {
			return ExecutionResult{}, err
		}
		available := make([]string, 0, len(targets))
		for _, target := range targets {
			available = append(available, target.ID)
		}
		selected, err := selectWorldIDs(task.WorldIDs, available)
		if err != nil {
			return ExecutionResult{}, err
		}
		if batch, supported := e.players.(playerBatchRefresher); supported {
			refresh := batch.RefreshWorlds
			if sampler, ok := e.players.(playerScheduledRefresher); scheduled && ok {
				refresh = sampler.RefreshScheduledWorlds
			}
			outcomes, refreshErr := refresh(ctx, task.RoomID, selected)
			if refreshErr != nil {
				return ExecutionResult{}, refreshErr
			}
			messages := make([]string, 0, len(outcomes))
			var resultErr error
			for _, outcome := range outcomes {
				if outcome.Err != nil {
					resultErr = errors.Join(resultErr, outcome.Err)
					continue
				}
				messages = append(messages, outcome.Result.Message)
			}
			return ExecutionResult{Message: strings.Join(messages, "；")}, resultErr
		}
		return executeRefresh(ctx, selected, available, func(worldID string) (string, error) {
			result, refreshErr := e.players.RefreshWorld(ctx, task.RoomID, worldID)
			return result.Message, refreshErr
		})
	case ActionStructuredLogRefresh:
		targets, err := e.structuredLogs.WorldTargets(task.RoomID)
		if err != nil {
			return ExecutionResult{}, err
		}
		available := make([]string, 0, len(targets))
		for _, target := range targets {
			available = append(available, target.ID)
		}
		return executeRefresh(ctx, task.WorldIDs, available, func(worldID string) (string, error) {
			result, refreshErr := e.structuredLogs.RefreshWorld(ctx, task.RoomID, worldID)
			return result.Message, refreshErr
		})
	case ActionWorldStateRefresh:
		targets, err := e.worldStates.WorldTargets(task.RoomID)
		if err != nil {
			return ExecutionResult{}, err
		}
		available := make([]string, 0, len(targets))
		for _, target := range targets {
			available = append(available, target.ID)
		}
		return executeRefresh(ctx, task.WorldIDs, available, func(worldID string) (string, error) {
			result, refreshErr := e.worldStates.SampleWorld(ctx, task.RoomID, worldID)
			return result.Message, refreshErr
		})
	default:
		return ExecutionResult{}, ErrUnsafeAction
	}
}

func (e *DomainExecutor) executeRoomAction(ctx context.Context, task Task, jobID string) (ExecutionResult, error) {
	action := shards.Action(strings.TrimPrefix(string(task.Action), "room."))
	if e.audit != nil {
		if err := e.audit.RecordAction(runtimeaudit.ActionRequest{
			RoomID: task.RoomID, WorldIDs: task.WorldIDs, Action: string(action), Source: runtimeaudit.SourceAutomation, JobID: jobID,
		}); err != nil {
			log.Printf("[RuntimeAudit] record automation action room=%s action=%s: %v", task.RoomID, action, err)
		}
	}
	ctx = shards.WithOperationAudit(ctx, shards.OperationAuditMetadata{
		JobID: jobID, Source: string(runtimeaudit.SourceAutomation),
	})
	var targets []jobs.TargetSpec
	var runner jobs.Runner
	var err error
	if planner, ok := e.roomActions.(interface {
		PlanWithOptions(shards.Action, string, []string, shards.PlanOptions) ([]jobs.TargetSpec, jobs.Runner, error)
	}); ok {
		mode, _ := task.Parameters["runtimeMode"].(string)
		targets, runner, err = planner.PlanWithOptions(action, task.RoomID, task.WorldIDs, shards.PlanOptions{RuntimeMode: shared.RuntimePerformanceMode(mode)})
	} else if len(task.Parameters) > 0 {
		return ExecutionResult{}, errors.New("当前运行控制器不支持指定启动方式")
	} else {
		targets, runner, err = e.roomActions.Plan(action, task.RoomID, task.WorldIDs)
	}
	if err != nil {
		return ExecutionResult{}, err
	}
	var resultsMu sync.Mutex
	latest := make(map[string]jobs.TargetResult, len(targets))
	runnerErr := runner(ctx, func(result jobs.TargetResult) {
		resultsMu.Lock()
		defer resultsMu.Unlock()
		latest[result.TargetID] = result
	})
	results := make([]jobs.TargetResult, 0, len(targets))
	observed := make([]jobs.Target, 0, len(targets))
	for _, target := range targets {
		result, ok := latest[target.ID]
		if !ok || (result.Status != jobs.StatusSucceeded && result.Status != jobs.StatusFailed && result.Status != jobs.StatusCanceled) {
			result = jobs.TargetResult{TargetID: target.ID, Status: jobs.StatusFailed, Error: &jobs.Error{Code: "RESULT_UNCONFIRMED", Message: "尚未确认分片动作结果"}}
		}
		results = append(results, result)
		observed = append(observed, jobs.Target{TargetID: target.ID, Name: target.Name, Status: result.Status, Error: result.Error, Warning: result.Warning})
	}
	var executionErr error
	var warnings []string
	for _, result := range results {
		if result.Warning != nil {
			warnings = append(warnings, result.Warning.Message)
		}
		if result.Status == jobs.StatusFailed || result.Status == jobs.StatusCanceled {
			if result.Error != nil {
				executionErr = errors.Join(executionErr, errors.New(result.Error.Message))
			} else {
				executionErr = errors.Join(executionErr, errors.New("分片动作失败"))
			}
		}
	}
	executionErr = errors.Join(executionErr, runnerErr)
	if executionErr != nil {
		return ExecutionResult{targets: observed}, executionErr
	}
	message := fmt.Sprintf("已完成 %d 个分片动作", len(results))
	if len(warnings) > 0 {
		message += "；提醒：" + strings.Join(warnings, "；")
	}
	return ExecutionResult{Message: message, targets: observed}, nil
}

func (e *DomainExecutor) commandDefinition(commandID string) (console.Definition, bool) {
	for _, definition := range e.commands.Definitions() {
		if definition.ID == commandID {
			return definition, true
		}
	}
	return console.Definition{}, false
}

func executeRefresh(ctx context.Context, selected, available []string, refresh func(string) (string, error)) (ExecutionResult, error) {
	ids, err := selectWorldIDs(selected, available)
	if err != nil {
		return ExecutionResult{}, err
	}
	messages := make([]string, 0, len(ids))
	var resultErr error
	for _, worldID := range ids {
		if err := ctx.Err(); err != nil {
			return ExecutionResult{}, errors.Join(resultErr, err)
		}
		message, refreshErr := refresh(worldID)
		if refreshErr != nil {
			resultErr = errors.Join(resultErr, refreshErr)
			continue
		}
		if message != "" {
			messages = append(messages, message)
		}
	}
	if resultErr != nil {
		return ExecutionResult{}, resultErr
	}
	return ExecutionResult{Message: strings.Join(messages, "; ")}, nil
}

func selectWorldIDs(selected, available []string) ([]string, error) {
	if len(available) == 0 {
		return nil, rooms.ErrWorldNotFound
	}
	if len(selected) == 0 {
		return append([]string(nil), available...), nil
	}
	allowed := make(map[string]bool, len(available))
	for _, id := range available {
		allowed[id] = true
	}
	seen := make(map[string]bool, len(selected))
	for _, id := range selected {
		if !allowed[id] || seen[id] {
			return nil, rooms.ErrWorldNotFound
		}
		seen[id] = true
	}
	result := append([]string(nil), selected...)
	sort.Strings(result)
	return result, nil
}

func integerParameter(parameters map[string]interface{}, name string, minimum, maximum int) (int, error) {
	value, exists := parameters[name]
	if !exists {
		return 0, ErrInvalidInput
	}
	var integer int
	switch typed := value.(type) {
	case float64:
		integer = int(typed)
		if typed != float64(integer) {
			return 0, ErrInvalidInput
		}
	case int:
		integer = typed
	default:
		return 0, ErrInvalidInput
	}
	if integer < minimum || integer > maximum {
		return 0, ErrInvalidInput
	}
	return integer, nil
}

func ActionDefinitions() []ActionDefinition {
	return []ActionDefinition{
		{ID: ActionGameUpdateEmpty, Name: "无人时更新游戏并重启", Description: "检查游戏更新；所有共用安装的房间均无人时更新并恢复原运行世界", Parameters: []string{}},
		{ID: ActionRoomStart, Name: "启动分片", Description: "启动选中的分片；省略 runtimeMode 时沿用各世界的启动方式", Parameters: []string{"runtimeMode"}},
		{ID: ActionRoomStop, Name: "停止分片", Description: "停止选中的分片；未选择时停止全部分片", Parameters: []string{}},
		{ID: ActionRoomRestart, Name: "重启分片", Description: "重启选中的分片；省略 runtimeMode 时保留各世界的运行方式", Parameters: []string{"runtimeMode"}},
		{ID: ActionBackupCreate, Name: "创建快照", Description: "备份整个房间；mode 可选 automatic、hot-consistent 或 cold-consistent，省略时自动选择", Parameters: []string{"name", "keep", "mode"}},
		{ID: ActionBackupPrune, Name: "清理快照", Description: "按保留数量清理旧快照", Parameters: []string{"keep"}},
		{ID: ActionCommandExecute, Name: "执行游戏命令", Description: "执行管理员选择的命令模板或自定义 Lua 脚本", NeedsWorld: true, Parameters: []string{"commandId", "arguments", "rawCommand"}},
		{ID: ActionNotificationSend, Name: "发送游戏通知", Description: "向房间内当前运行中的所有分片发送游戏内消息", Parameters: []string{"message"}},
		{ID: ActionPlayerRefresh, Name: "刷新玩家", Description: "采样分片玩家状态", Parameters: []string{}},
		{ID: ActionStructuredLogRefresh, Name: "刷新结构化日志", Description: "刷新分片结构化日志快照", Parameters: []string{}},
		{ID: ActionWorldStateRefresh, Name: "刷新世界状态", Description: "采样分片世界状态", Parameters: []string{}},
	}
}

type worldRuntimeErrorBaseline struct {
	worldID   string
	worldName string
	available bool
	startedAt time.Time
	maxCursor int64
	count     int
}

func (e *DomainExecutor) captureRuntimeErrorBaseline(task Task) []worldRuntimeErrorBaseline {
	if e.logInspector == nil || task.Action == ActionBackupPrune {
		return nil
	}
	worlds := e.resolveTaskWorlds(task)
	if len(worlds) == 0 {
		return nil
	}
	baselines := make([]worldRuntimeErrorBaseline, 0, len(worlds))
	for _, world := range worlds {
		snapshot, err := e.logInspector.Snapshot(task.RoomID, world.ID, 200, "[DST-ADMIN-RUNTIME ERROR]")
		maxCursor, count, _ := inspectRuntimeErrorLines(snapshot.Lines, -1)
		name := strings.TrimSpace(world.Name)
		if name == "" {
			name = world.ID
		}
		baselines = append(baselines, worldRuntimeErrorBaseline{
			worldID:   world.ID,
			worldName: name,
			available: err == nil,
			startedAt: snapshot.StartedAt,
			maxCursor: maxCursor,
			count:     count,
		})
	}
	return baselines
}

func (e *DomainExecutor) detectNewRuntimeErrors(task Task, baselines []worldRuntimeErrorBaseline, result *ExecutionResult) error {
	if e.logInspector == nil || len(baselines) == 0 {
		return nil
	}
	var messages []string
	failedWorlds := make(map[string]string)
	for _, base := range baselines {
		snapshot, err := e.logInspector.Snapshot(task.RoomID, base.worldID, 200, "[DST-ADMIN-RUNTIME ERROR]")
		if err != nil {
			continue
		}
		minCursor := base.maxCursor
		logReset := !base.available || (!base.startedAt.IsZero() && !snapshot.StartedAt.IsZero() && !snapshot.StartedAt.Equal(base.startedAt))
		if logReset {
			minCursor = -1
		}
		maxCursor, count, latestLine := inspectRuntimeErrorLines(snapshot.Lines, minCursor)
		hasNewError := false
		if logReset {
			hasNewError = count > 0
		} else if maxCursor > base.maxCursor {
			hasNewError = true
		} else if maxCursor == 0 && base.maxCursor == 0 && count > base.count {
			hasNewError = true
		}
		if !hasNewError {
			continue
		}
		summary := fmt.Sprintf("分片 %s 输出了运行时错误: %s", base.worldName, latestLine)
		messages = append(messages, summary)
		failedWorlds[base.worldID] = summary
	}
	if len(messages) == 0 {
		return nil
	}
	if result != nil && len(result.targets) > 0 {
		for index := range result.targets {
			if detail, failed := failedWorlds[result.targets[index].TargetID]; failed {
				result.targets[index].Status = jobs.StatusFailed
				result.targets[index].Error = &jobs.Error{
					Code:    "RUNTIME_ERROR_DETECTED",
					Message: detail,
				}
			}
		}
	}
	joined := strings.Join(messages, "；")
	return &jobs.ResultError{
		Result: jobs.Error{
			Code:    "RUNTIME_ERROR_DETECTED",
			Message: joined,
		},
		Cause: errors.New(joined),
	}
}

func (e *DomainExecutor) resolveTaskWorlds(task Task) []rooms.World {
	var worlds []rooms.World
	if e.structuredLogs != nil {
		worlds, _ = e.structuredLogs.WorldTargets(task.RoomID)
	}
	if len(worlds) == 0 && e.worldStates != nil {
		worlds, _ = e.worldStates.WorldTargets(task.RoomID)
	}
	if len(task.WorldIDs) == 0 || task.Action == ActionBackupCreate || task.Action == ActionGameUpdateEmpty {
		return worlds
	}
	selected := make(map[string]bool, len(task.WorldIDs))
	for _, id := range task.WorldIDs {
		selected[id] = true
	}
	filtered := make([]rooms.World, 0, len(task.WorldIDs))
	for _, world := range worlds {
		if selected[world.ID] {
			filtered = append(filtered, world)
		}
	}
	if len(filtered) == 0 {
		for _, id := range task.WorldIDs {
			filtered = append(filtered, rooms.World{ID: id, Name: id})
		}
	}
	return filtered
}

func inspectRuntimeErrorLines(lines []logstream.Line, afterCursor int64) (int64, int, string) {
	var maxCursor int64
	count := 0
	latestLine := ""
	for _, line := range lines {
		if !isRuntimeErrorLogLine(line.Text) {
			continue
		}
		count++
		if line.Cursor > maxCursor {
			maxCursor = line.Cursor
		}
		if line.Cursor > afterCursor || (line.Cursor == 0 && afterCursor <= 0) {
			latestLine = strings.TrimSpace(line.Text)
		}
	}
	return maxCursor, count, latestLine
}

func isRuntimeErrorLogLine(text string) bool {
	if strings.Contains(text, "RemoteCommandInput:") {
		return false
	}
	return strings.Contains(text, "[DST-ADMIN-RUNTIME ERROR]")
}
