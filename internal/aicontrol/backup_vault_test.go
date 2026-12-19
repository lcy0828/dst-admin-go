package aicontrol

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"dont/internal/apicontract"
)

func TestVaultDiscoveryAndAuthorization(t *testing.T) {
	calls := 0
	s, _ := fixture(t, apiBackendFunc(func(_ context.Context, p Principal, op *apicontract.Operation, in apicontract.Input) (json.RawMessage, error) {
		calls++
		if op.ID != "getRoomBackupCoverage" || in.Path["roomId"] != "example" || p.Profile != ProfilePanelManage {
			t.Fatal("unexpected backup operation")
		}
		return json.RawMessage(`{"httpStatus":200,"data":{"configured":false,"automatic":false}}`), nil
	}))
	catalog, err := apicontract.Default()
	if err != nil {
		t.Fatal(err)
	}
	s.ConfigureAPI(catalog)
	for _, id := range []string{"getBackupVault", "updateBackupVault", "importBackupVaultCopy", "listRecoverableRoomArchives"} {
		op, ok := catalog.Operation(id)
		if !ok || op.Callable() {
			t.Fatalf("private endpoint callable: %s", id)
		}
		if _, ok := s.tool(op.ToolName()); ok {
			t.Fatalf("private tool exposed: %s", id)
		}
	}
	panel := Principal{ID: "test-admin", Profile: ProfilePanelManage}
	for id, query := range map[string]string{
		"getRoomBackupCoverage": "存档保护", "replicateDistributedBackupSet": "复制备份到异地", "createMachineBackup": "创建整机备份", "importBackupSetAsNewRoom": "恢复为新房间",
	} {
		op, ok := catalog.Operation(id)
		if !ok || !op.Callable() || op.ExecutionPolicy().Profile != ProfilePanelManage {
			t.Fatal(id)
		}
		tool, ok := s.tool(op.ToolName())
		if !ok {
			t.Fatal(id)
		}
		hints := s.mcpDefinition(tool).Annotations
		if hints.ReadOnlyHint != (id == "getRoomBackupCoverage") || hints.DestructiveHint == nil || *hints.DestructiveHint {
			t.Fatalf("%s %+v", id, hints)
		}
		raw := json.RawMessage(`{"query":"` + query + `","limit":4}`)
		items, e := s.discoverFor(panel, raw)
		if e != nil || !strings.Contains(string(items), id) {
			t.Errorf("missing discovery: %s %v", id, e)
		}
		for _, profile := range []string{ProfileGameManage, ProfileGameRead} {
			p := Principal{ID: "restricted", Profile: profile, RoomIDs: []string{"example"}}
			items, e := s.discoverFor(p, raw)
			if e != nil || strings.Contains(string(items), id) || p.AllowsOperation(id, "example") {
				t.Fatalf("forbidden %s %s", profile, id)
			}
		}
	}
	resp, err := s.dispatchMCP(t.Context(), panel, json.RawMessage(`{"operationId":"getRoomBackupCoverage","arguments":{"path":{"roomId":"example"}}}`))
	if err != nil || resp.Status != "succeeded" || calls != 1 {
		t.Fatalf("coverage request failed %v %v", resp, err)
	}
}
