package distributedbackup

import (
	"context"
	"errors"
	"fmt"

	"dont/internal/roomops"

	"github.com/google/uuid"
)

// Recover resumes or rolls back operations left active by a controller crash.
// The application calls it once after startup; further recovery is explicit.
func (c *Coordinator) Recover(ctx context.Context) error {
	if err := c.recoverDeletions(ctx); err != nil {
		return err
	}
	operations, err := c.store.ActiveOperations()
	if err != nil {
		return err
	}
	var failures error
	for _, operation := range operations {
		if err := c.recoverOperation(ctx, operation); err != nil {
			failures = errors.Join(failures, fmt.Errorf("recover backup operation %s: %w", operation.ID, err))
		}
	}
	return failures
}

func (c *Coordinator) RecoverOperation(ctx context.Context, operationID string) (Operation, error) {
	operation, err := c.store.Operation(operationID)
	if err != nil {
		return Operation{}, err
	}
	if operation.Status != OperationRunning && operation.Status != OperationRecoveryRequired {
		return operation, nil
	}
	if err := c.recoverOperation(ctx, operation); err != nil {
		return Operation{}, err
	}
	return c.store.Operation(operationID)
}

func (c *Coordinator) recoverOperation(ctx context.Context, operation Operation) error {
	ctx, releaseRoom, err := roomops.Acquire(ctx, operation.RoomID)
	if err != nil {
		return err
	}
	defer releaseRoom()
	lease, err := c.leases.Acquire(ctx, operation.RoomID, "backup-set.recover:"+uuid.NewString(), leaseTTL)
	if err != nil {
		return err
	}
	defer c.leases.Release(lease)
	operation.LeaseID, operation.FencingToken = lease.LeaseID, lease.FencingToken
	_, current, revision, _, err := c.plan(ctx, operation.RoomID)
	if err != nil {
		return c.markRecoveryRequired(&operation, err)
	}
	if revision != operation.TopologyRevision {
		return c.markRecoveryRequired(&operation, ErrTopologyChanged)
	}
	if operation.Kind == "create" {
		value, loadErr := c.store.GetSet(operation.SetID)
		if loadErr != nil {
			return c.markRecoveryRequired(&operation, loadErr)
		}
		if operation.Phase == "notifying" {
			// No world was stopped yet. A controller restart must not turn a
			// canceled warning into an implicit start of the previously seen set.
			value.Status, value.UpdatedAt = StatusFailed, c.now().UTC()
			value.FailurePhase, value.FailureCode = "notifying", "CONTROLLER_RESTARTED"
			value.Failure = "备份前通知已中断，请重新创建备份"
			if _, err := c.store.SaveSet(value); err != nil {
				return c.markRecoveryRequired(&operation, err)
			}
			return c.saveOperationPhase(&operation, "failed", OperationFailed, value.Failure)
		}
		if value.Mode == ModeHot && value.BarrierID != "" && value.BarrierReleaseState != "released" {
			cleanupErr := c.cancelHotBarriers(current, operation, &lease, value.BarrierID, value.BarrierAttempts)
			value.BarrierReleaseState = "released"
			if cleanupErr != nil {
				value.BarrierReleaseState = "unconfirmed"
			}
			if _, saveErr := c.store.SaveSet(value); cleanupErr != nil || saveErr != nil {
				return c.markRecoveryRequired(&operation, errors.Join(cleanupErr, saveErr))
			}
		}
		if value.Mode == ModeHot && value.Status == StatusVerified {
			byWorld := runtimePartsByWorld(current)
			for index, part := range value.Parts {
				runtime, exists := byWorld[part.WorldID]
				if !exists {
					return c.markRecoveryRequired(&operation, ErrTopologyChanged)
				}
				if err := runtime.driver.ReleaseBackup(ctx, runtime.target, c.runtimeOperation(lease, operation.ID, "recover-release", index, 0), part.ID); err != nil {
					return c.markRecoveryRequired(&operation, err)
				}
			}
			return c.saveOperationPhase(&operation, "completed", OperationSucceeded, "")
		}
		if (operation.Phase == "completed" || operation.Phase == "resuming") && value.Status == StatusVerified {
			if value.Mode != ModeHot {
				if err := c.restartWorlds(ctx, current, operation.OriginalRunningWorlds, &operation, &lease); err != nil {
					return c.markRecoveryRequired(&operation, err)
				}
			}
			return c.saveOperationPhase(&operation, "completed", OperationSucceeded, "")
		}
		byWorld := runtimePartsByWorld(current)
		var cleanup error
		for index, part := range value.Parts {
			runtime, exists := byWorld[part.WorldID]
			if !exists {
				cleanup = errors.Join(cleanup, ErrTopologyChanged)
				continue
			}
			cleanup = errors.Join(cleanup, runtime.driver.ReleaseBackup(ctx, runtime.target, c.runtimeOperation(lease, operation.ID, "recover-release", index, 0), part.ID))
		}
		if value.Mode != ModeHot {
			cleanup = errors.Join(cleanup, c.restartWorlds(ctx, current, operation.OriginalRunningWorlds, &operation, &lease))
		}
		// Recovery also runs after a known backup failure with an unconfirmed
		// release. Finishing that cleanup must not erase the original diagnosis.
		if value.FailureCode == "" {
			value.FailurePhase, value.FailureCode = operation.Phase, "CONTROLLER_RESTARTED"
			value.Failure = "控制器重启中断了备份创建"
		}
		value.Status, value.UpdatedAt = StatusFailed, c.now().UTC()
		verified := 0
		for _, part := range value.Parts {
			if part.Status == PartVerified {
				verified++
			}
		}
		if verified > 0 {
			value.Status = StatusPartial
		}
		_, saveErr := c.store.SaveSet(value)
		if cleanup != nil || saveErr != nil {
			return c.markRecoveryRequired(&operation, errors.Join(cleanup, saveErr))
		}
		return c.saveOperationPhase(&operation, "recovered", OperationFailed, value.Failure)
	}
	if operation.Kind != "restore" {
		return c.markRecoveryRequired(&operation, errors.New("unknown backup operation kind"))
	}
	if operation.Phase == "rollback_completed" {
		if err := c.restartWorlds(ctx, current, operation.OriginalRunningWorlds, &operation, &lease); err != nil {
			return c.markRecoveryRequired(&operation, err)
		}
		return c.saveOperationPhase(&operation, "recovered", OperationRolledBack, operation.Failure)
	}
	value, err := c.store.GetSet(operation.SetID)
	if err != nil {
		return c.markRecoveryRequired(&operation, err)
	}
	plans, err := c.restorePlans(value, current, operation.ID)
	if err != nil {
		return c.markRecoveryRequired(&operation, err)
	}
	if operation.Phase == "published" || operation.Phase == "completed" || operation.Phase == "resuming" {
		var cleanup error
		for index, plan := range plans {
			_, stepErr := plan.driver.CompleteRestore(ctx, plan.target, c.runtimeOperation(lease, operation.ID, "recover-complete", index, 0), plan.restoreID)
			cleanup = errors.Join(cleanup, stepErr)
		}
		cleanup = errors.Join(cleanup, c.restartWorlds(ctx, current, operation.OriginalRunningWorlds, &operation, &lease))
		if cleanup != nil {
			return c.markRecoveryRequired(&operation, cleanup)
		}
		return c.saveOperationPhase(&operation, "completed", OperationSucceeded, "")
	}
	// Older controllers may have restarted partially restored worlds. Always
	// stop writers before attempting rollback, and never resume a failed rollback.
	if err := c.stopAll(ctx, current, operation, &lease); err != nil {
		return c.markRecoveryRequired(&operation, err)
	}
	if err := c.rollbackRestore(ctx, plans, operation, &lease); err != nil {
		return c.markRecoveryRequired(&operation, err)
	}
	if err := c.saveOperationPhase(&operation, "rollback_completed", OperationRunning, "控制器重启后已回滚未完成的恢复"); err != nil {
		return err
	}
	return c.resumeOperationWorlds(ctx, current, &operation, &lease)
}

func (c *Coordinator) markRecoveryRequired(operation *Operation, cause error) error {
	saveErr := c.saveOperationPhase(operation, operation.Phase, OperationRecoveryRequired, cause.Error())
	return errors.Join(ErrRecoveryIncomplete, cause, saveErr)
}

func runtimePartsByWorld(values []runtimePart) map[string]runtimePart {
	result := make(map[string]runtimePart, len(values))
	for _, value := range values {
		result[value.part.WorldID] = value
	}
	return result
}
