package backupvault

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"dont/agent"
	"dont/internal/agents"
	"dont/internal/operationlease"
	"dont/internal/shardtransfer"
	"dont/server"
	"dont/shared"

	"github.com/google/uuid"
)

// Exercise the real controller transport, WebSocket gateway and Agent, including
// the actual base64-encoded response. No game installation or room is needed.
func TestBackupTransferGatewayRoundTrip(t *testing.T) {
	root := t.TempDir()
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		t.Fatal(err)
	}
	key := base64.StdEncoding.EncodeToString(raw)
	conf := filepath.Join(root, "agent.conf")
	if err := os.WriteFile(conf, []byte("[server]\nSECURITY_KEY = "+key+"\n[agent]\nSECURITY_KEY = "+key+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	gateway, err := server.NewServer(&server.Config{KeyFile: conf, SecurityKey: key})
	if err != nil {
		t.Fatal(err)
	}
	defer gateway.Stop()
	httpServer := httptest.NewServer(gateway.Handler())
	defer httpServer.Close()
	endpoint := "ws" + strings.TrimPrefix(httpServer.URL, "http") + "/agent"
	t.Setenv("DST_ADMIN_AGENT_SERVER_URL", endpoint)
	installation := agent.RuntimeInstallation{ID: "default", SavePath: filepath.Join(root, "saves"), ServerPath: filepath.Join(root, "server"), ServerMode: "64"}
	other := agent.RuntimeInstallation{ID: "secondary", SavePath: filepath.Join(root, "other-saves"), ServerPath: filepath.Join(root, "other-server"), ServerMode: "64"}
	for _, name := range []string{installation.SavePath, installation.ServerPath, other.SavePath, other.ServerPath} {
		if err := os.Mkdir(name, 0700); err != nil {
			t.Fatal(err)
		}
	}
	node, err := agent.NewAgent(&agent.Config{
		ServerURL: endpoint, AgentID: "test-backup-node", KeyFile: conf, SecurityKey: key,
		OperationStateFile:   filepath.Join(root, "runtime-state.json"),
		RuntimeInstallations: []agent.RuntimeInstallation{installation, other},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err = node.Start(); err != nil {
		t.Fatal(err)
	}
	defer node.Stop()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	var agentID string
	for agentID == "" {
		for id := range gateway.GetAllAgentInfo() {
			agentID = id
		}
		select {
		case <-ctx.Done():
			t.Fatal("test Agent did not register")
		case <-time.After(10 * time.Millisecond):
		}
	}
	transport := agents.NewLegacyTransport(func() *server.Server { return gateway })

	vault := newVault(t)
	store := agents.NewStore(vault.db, "test_")
	leases := operationlease.NewService(vault.db, "test_")
	for _, migrate := range []func() error{store.Migrate, leases.Migrate} {
		if err := migrate(); err != nil {
			t.Fatal(err)
		}
	}
	service, err := agents.NewService(store, vault.jobs, transport)
	if err != nil {
		t.Fatal(err)
	}
	for {
		target, err := service.RuntimeTarget(agentID)
		if err != nil {
			t.Fatal(err)
		}
		if len(target.Installations) == 2 {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("Agent did not advertise both installations")
		case <-time.After(30 * time.Millisecond):
		}
	}
	if _, err = service.SaveRuntimeConfig(agentID, agents.RuntimeConfig{InstallationID: installation.ID}); err != nil {
		t.Fatal(err)
	}
	gatewayRuntime := &checkedRuntime{Service: service, server: gateway, t: t}
	remote := NewAgentStorage(gatewayRuntime, leases)
	dest := Destination{Kind: "agent", TargetID: "agent:" + agentID, InstallationID: other.ID}
	content := bytes.Repeat([]byte{1, 2, 3, 4}, shardtransfer.MaxChunkBytes+3)
	file, err := os.CreateTemp(root, "payload")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if _, err = file.Write(content); err != nil {
		t.Fatal(err)
	}
	name := uuid.NewString() + ".age"
	if err := remote.put(ctx, dest, name, file, int64(len(content))); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := remote.get(ctx, dest, name, &out); err != nil || !bytes.Equal(out.Bytes(), content) || gatewayRuntime.chunks != 10 {
		t.Fatalf("gateway returned %d bytes after %d chunks: %v", out.Len(), gatewayRuntime.chunks, err)
	}
	if _, err := os.Stat(filepath.Join(node.Config.OperationStateFile+".vault", installation.ID)); !os.IsNotExist(err) {
		t.Fatal("default installation received backup data")
	}
	dest.InstallationID = installation.ID
	if err := remote.get(ctx, dest, name, &out); err == nil {
		t.Fatal("default installation exposed a different installation's archive")
	}
}

type checkedRuntime struct {
	*agents.Service
	server *server.Server
	t      *testing.T
	chunks int
}

func (r *checkedRuntime) ExecuteRuntime(ctx context.Context, target string, request shared.RuntimeOperationRequest, timeout int) (agents.RuntimeExecutionResult, error) {
	result, err := r.Service.ExecuteRuntime(ctx, target, request, timeout)
	if result.RemoteID != "" {
		r.chunks++
		if _, lookupErr := r.server.GetCommandResult(result.RemoteID); lookupErr == nil {
			r.t.Fatal("gateway retained a consumed backup chunk")
		}
	}
	return result, err
}
