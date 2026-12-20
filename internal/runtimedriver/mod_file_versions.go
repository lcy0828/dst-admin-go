package runtimedriver

import (
	"context"
	"errors"
	"time"

	"dont/internal/moddistribution"
	"dont/shared"
)

type ModFileVersionDriver interface {
	ModFileOperation(context.Context, Target, Operation, shared.RuntimeAction, shared.RuntimeModRequest) (shared.RuntimeModResult, error)
}

func (d *Agent) ModFileOperation(ctx context.Context, target Target, operation Operation, action shared.RuntimeAction, m shared.RuntimeModRequest) (shared.RuntimeModResult, error) {
	var empty shared.RuntimeModResult
	if !moddistribution.ValidFileOperation(action, m) {
		return empty, moddistribution.ErrInvalidInput
	}
	expected := shared.RuntimeOutcomeConfirmed
	if action == shared.RuntimeActionModFileVersions {
		operation = Operation{ID: newOperationID()}
		expected = shared.RuntimeOutcomeObserved
	}
	result, err := d.executeMod(ctx, target, operation, action, m, 3*time.Minute)
	if result.OperationID != operation.ID || result.InstallationID != target.InstallationID || result.Action != action || result.ProtocolVersion != shared.RuntimeOperationProtocolVersion || result.Mod == nil {
		return empty, errors.Join(errors.New("运行机器尚未确认模组文件状态，请重新读取核对"), err)
	}
	if result.Outcome == shared.RuntimeOutcomeFailed {
		if known := moddistribution.FileError(result.Mod.FileError); known != nil {
			return empty, known
		}
	}
	value := result.Mod
	if err != nil || result.Outcome != expected || !value.Complete || value.FileError != "" {
		return empty, errors.Join(errors.New("运行机器没有确认文件操作完成"), err)
	}
	if action == shared.RuntimeActionModFileWrite {
		if value.NextOffset != m.Offset+int64(len(m.Data)) {
			return empty, errors.New("模组上传进度不符")
		}
	} else if value.FileVersions == nil || value.FileVersions.ModID != m.ModID || !moddistribution.ValidExpectedRevision(value.FileVersions.CurrentRevision) ||
		action != shared.RuntimeActionModFileVersions && value.FileVersions.CurrentRevision == shared.MissingModRevision ||
		action == shared.RuntimeActionModFilePreserve && (value.FileVersions.CurrentRevision != m.ExpectedTreeSHA256 || value.FileVersions.ConfirmedRevision != m.ExpectedTreeSHA256) ||
		action == shared.RuntimeActionModFileApply && m.Size == 0 && value.FileVersions.CurrentRevision != m.SHA256 {
		return empty, errors.New("运行机器没有确认模组文件版本")
	}
	return *value, nil
}
