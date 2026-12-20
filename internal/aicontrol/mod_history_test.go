package aicontrol

import (
	"dont/internal/apicontract"
	"testing"
)

func TestModHistoryDiscoveryAndGlobalPermissions(t *testing.T) {
	catalog, err := apicontract.Default()
	if err != nil {
		t.Fatal(err)
	}
	s := &Service{catalog: catalog}
	actor := CompanionActor{Profile: ProfilePanelManage, PanelWide: true, Rooms: []string{"room"}, Categories: []string{"*"}, Writes: []string{"*"}}
	full := Principal{Profile: ProfilePanelManage, catalog: catalog}
	for id, read := range map[string]bool{"listRoomModHistory": true, "previewRoomModRestore": true, "applyRoomModRestore": false, "saveRoomModPreset": false, "deleteModPreset": false, "listInstallationModVersions": true, "restoreInstallationModVersion": false} {
		op, ok := catalog.Operation(id)
		if !ok || !op.Callable() || (op.ToolMetadata().Access == "read") != read || !op.ExecutionPolicy().PanelWide || (op.ExecutionPolicy().Confirmation == "none") != read {
			t.Fatal("invalid policy", id)
		}
		if !full.AllowsOperation(id, "room") || !s.genericAllowed(full, actor, op) {
			t.Fatal("not discoverable by panel maintainer", id)
		}
		for _, profile := range []string{ProfileGameRead, ProfileGameManage, ProfilePanelManage} {
			restricted := Principal{Profile: profile, RoomIDs: []string{"room"}, catalog: catalog}
			if restricted.AllowsOperation(id, "room") || restricted.AllowsTool(op.ToolName()) || s.genericAllowed(restricted, actor, op) {
				t.Fatal("room-specific credentials gained shared access", id, profile)
			}
		}
	}
	op, ok := catalog.Operation("uploadInstallationMod")
	if !ok || op.Callable() || full.AllowsOperation(op.ID, "") || full.AllowsTool(op.ToolName()) || s.genericAllowed(full, actor, op) {
		t.Fatal("executable ZIP exposed to bots")
	}
}
