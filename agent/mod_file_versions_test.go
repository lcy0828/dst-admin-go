package agent

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"dont/internal/agents"
	"dont/internal/moddistribution"
	"dont/internal/runtimedriver"
	"dont/shared"
)

// Exercise the actual node request validator, fencing/idempotency, handler
// and driver receipt checks. Only the transport is replaced.
type fileVersionLoopback struct{ node *Agent }

func (l fileVersionLoopback) ExecuteShard(context.Context, string, shared.ShardOperationRequest, int) (agents.ShardExecutionResult, error) {
	panic("no shard operation expected")
}
func (l fileVersionLoopback) ExecuteRuntime(ctx context.Context, _ string, r shared.RuntimeOperationRequest, timeout int) (agents.RuntimeExecutionResult, error) {
	value, err := l.node.executeRuntimeOperationContext(ctx, string(r.Action), &r, timeout)
	return agents.RuntimeExecutionResult{Result: value}, err
}

func TestAgentModFileVersions(t *testing.T) {
	a, installation := newModOperationAgent(t)
	driver, err := runtimedriver.NewAgent(fileVersionLoopback{a})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	target := runtimedriver.Target{TargetID: "agent:test", InstallationID: installation.ID}
	id := "local:sample"
	get := func() shared.ModFileVersions {
		t.Helper()
		v, err := driver.ModFileOperation(ctx, target, runtimedriver.Operation{}, shared.RuntimeActionModFileVersions, shared.RuntimeModRequest{ModID: id})
		if err != nil {
			t.Fatal(err)
		}
		return *v.FileVersions
	}
	if get().CurrentRevision != "missing" {
		t.Fatal("expected missing")
	}
	seq := 0
	until := time.Now().Add(5 * time.Minute)
	send := func(action shared.RuntimeAction, m shared.RuntimeModRequest) (shared.RuntimeModResult, error) {
		seq++
		o := runtimedriver.Operation{ID: fmt.Sprintf("file-op-%04d", seq), Key: fmt.Sprintf("file-key-%04d", seq), LeaseID: "mod-file-test-lease", FencingToken: 1, LeaseExpiresAt: &until}
		return driver.ModFileOperation(ctx, target, o, action, m)
	}
	upload := func(version, expected string) (shared.RuntimeModResult, error) {
		t.Helper()
		var buf bytes.Buffer
		z := zip.NewWriter(&buf)
		info, _ := z.Create("modinfo.lua")
		fmt.Fprintf(info, "version='%s'", version)
		main, _ := z.CreateHeader(&zip.FileHeader{Name: "modmain.lua", Method: zip.Store})
		_, _ = main.Write(bytes.Repeat([]byte(" "), shared.MaxChunkBytes+1))
		if err := z.Close(); err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(buf.Bytes())
		m := shared.RuntimeModRequest{ModID: id, ExpectedTreeSHA256: expected, SHA256: hex.EncodeToString(sum[:]), Size: int64(buf.Len())}
		for offset := 0; offset < buf.Len(); offset += shared.MaxChunkBytes {
			chunk := m
			chunk.Offset = int64(offset)
			chunk.Data = buf.Bytes()[offset:min(buf.Len(), offset+shared.MaxChunkBytes)]
			result, err := send(shared.RuntimeActionModFileWrite, chunk)
			if err != nil || result.NextOffset != int64(offset+len(chunk.Data)) {
				t.Fatal(err, result)
			}
		}
		return send(shared.RuntimeActionModFileApply, m)
	}
	v1, err := upload("one", "missing")
	if err != nil || v1.FileVersions.CurrentVersion != "one" {
		t.Fatal(err, v1)
	}
	confirmed, err := send(shared.RuntimeActionModFilePreserve, shared.RuntimeModRequest{ModID: id, ExpectedTreeSHA256: v1.FileVersions.CurrentRevision})
	if err != nil || confirmed.FileVersions.ConfirmedRevision != v1.FileVersions.CurrentRevision {
		t.Fatal(confirmed, err)
	}
	v2, err := upload("two", v1.FileVersions.CurrentRevision)
	if err != nil || v2.FileVersions.CurrentVersion != "two" || len(get().Versions) != 1 {
		t.Fatal(err, v2)
	}
	req := shared.RuntimeModRequest{ModID: id, ExpectedTreeSHA256: "missing", SHA256: v1.FileVersions.CurrentRevision}
	if _, err = send(shared.RuntimeActionModFileApply, req); !errors.Is(err, moddistribution.ErrVersionChanged) {
		t.Fatal(err)
	}
	req.ExpectedTreeSHA256 = v2.FileVersions.CurrentRevision
	restored, err := send(shared.RuntimeActionModFileApply, req)
	if err != nil || restored.FileVersions.CurrentRevision != v1.FileVersions.CurrentRevision || get().CurrentVersion != "one" {
		t.Fatal(err, restored)
	}
	if _, err := os.Lstat(filepath.Join(installation.ServerPath, "mods", ".dst-admin-versions", "upload.part")); !os.IsNotExist(err) {
		t.Fatal(err)
	}
}

func TestModFileOperationsRejectInvalidChunks(t *testing.T) {
	a, _ := newModOperationAgent(t)
	var seq int
	s := shared.RuntimeModRequest{ModID: "local:sample", ExpectedTreeSHA256: "missing", SHA256: fmt.Sprintf("%064x", 1), Size: 5}
	for _, f := range []func(*shared.RuntimeModRequest){
		func(m *shared.RuntimeModRequest) { m.Size = shared.MaxModZIPBytes + 1 },
		func(m *shared.RuntimeModRequest) { m.ModID = "123" },
		func(m *shared.RuntimeModRequest) { m.ExpectedTreeSHA256 = "" },
		func(m *shared.RuntimeModRequest) { m.ModID = "local:../unsafe" },
		func(m *shared.RuntimeModRequest) { m.RoomDirectory = "abc" },
		func(m *shared.RuntimeModRequest) { m.Offset = 3 },
	} {
		chunk := s
		chunk.Data = []byte("hello")
		f(&chunk)
		if _, err := executeModRequest(t, a, &seq, shared.RuntimeActionModFileWrite, chunk); err == nil {
			t.Fatal("invalid chunk accepted", chunk)
		}
	}
	chunk := s
	chunk.Data = []byte("hello")
	if _, err := executeModRequest(t, a, &seq, shared.RuntimeActionModFileWrite, chunk); err != nil {
		t.Fatal(err)
	}
	if result, err := executeModRequest(t, a, &seq, shared.RuntimeActionModFileApply, s); err == nil || result.FileError != "MOD_ARCHIVE_INVALID" {
		t.Fatal("bad transfer digest", result, err)
	}
}
