package aicontrol

import (
	"dont/internal/apicontract"
	"testing"
)

func TestRoomCheckScopedDiscoveryKeepsShareSecretsOutOfTools(t *testing.T) {
	catalog, err := apicontract.Default()
	if err != nil {
		t.Fatal(err)
	}
	service := &Service{catalog: catalog}
	actor := CompanionActor{Profile: ProfilePanelManage, Rooms: []string{"room"}, Categories: []string{"*"}, Writes: []string{"*"}}
	restricted := Principal{Profile: ProfilePanelManage, RoomIDs: []string{"room"}, catalog: catalog}
	check, ok := catalog.Operation("checkRoomReadiness")
	if !ok || !check.Callable() || check.Mutation() || check.ToolName() != "api_checkRoomReadiness" || check.ToolMetadata().Access != "read" || check.ExecutionPolicy().PanelWide || check.ExecutionPolicy().Confirmation != "none" {
		t.Fatal("incorrect room check policy")
	}
	if !restricted.AllowsOperation(check.ID, "room") || restricted.AllowsOperation(check.ID, "other") || !service.genericAllowed(restricted, actor, check) {
		t.Fatal("room scope was not respected")
	}
	for _, profile := range []string{ProfileGameRead, ProfileGameManage} {
		p := Principal{Profile: profile, RoomIDs: []string{"room"}, catalog: catalog}
		if p.AllowsOperation(check.ID, "room") || p.AllowsTool(check.ToolName()) {
			t.Fatal("panel diagnostics exposed to game profiles")
		}
	}
	full := Principal{Profile: ProfilePanelManage, catalog: catalog}
	actor.PanelWide = true
	for _, id := range []string{"getRoomShare", "saveRoomShare", "revokeRoomShare", "visitRoomShare", "createRoomCheckInvitation"} {
		op, ok := catalog.Operation(id)
		if !ok || op.Callable() || full.AllowsOperation(id, "room") || full.AllowsTool(op.ToolName()) || service.genericAllowed(full, actor, op) {
			t.Fatalf("shared link or challenge available to AI: %s", id)
		}
	}
}
