package runtimedriver

import (
	"context"
	"strings"
	"testing"

	"dont/internal/agents"
	"dont/shared"
)

type fileReceiptExecutor struct {
	downloadReceiptExecutor
	revision string
}

func (e *fileReceiptExecutor) ExecuteRuntime(ctx context.Context, target string, request shared.RuntimeOperationRequest, seconds int) (agents.RuntimeExecutionResult, error) {
	r, err := e.downloadReceiptExecutor.ExecuteRuntime(ctx, target, request, seconds)
	if r.Result.Mod != nil {
		r.Result.Mod.FileVersions = &shared.ModFileVersions{ModID: request.Mod.ModID, CurrentRevision: e.revision}
		if e.scenario == "contradiction" {
			r.Result.Mod.FileError = "MOD_FILE_CHANGED"
		}
	}
	return r, err
}

func TestModFileReplacementRequiresConfirmedVersion(t *testing.T) {
	for _, scenario := range []string{"complete", "sent", "timeout", "missing", "incomplete", "wrong-operation", "absent-version", "contradiction"} {
		t.Run(scenario, func(t *testing.T) {
			executor := &fileReceiptExecutor{downloadReceiptExecutor{scenario}, strings.Repeat("a", 64)}
			if scenario == "absent-version" {
				executor.revision = shared.MissingModRevision
			}
			driver, err := NewAgent(executor)
			if err != nil {
				t.Fatal(err)
			}
			req := shared.RuntimeModRequest{ModID: "local:example", ExpectedTreeSHA256: shared.MissingModRevision, Size: 123, SHA256: strings.Repeat("b", 64)}
			_, err = driver.ModFileOperation(context.Background(), Target{TargetID: "agent:test", InstallationID: "default"}, Operation{ID: "replace"}, shared.RuntimeActionModFileApply, req)
			if (err == nil) != (scenario == "complete") {
				t.Fatal("unexpected replacement result", err)
			}
		})
	}
}
