package roomaccess

import (
	"dont/internal/apicontract"
	"slices"
	"strings"
	"testing"
)

func TestDelegationCatalog(t *testing.T) {
	c, err := apicontract.Default()
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]string{}
	for _, p := range Permissions() {
		for _, id := range p.operations {
			if ids[id] != "" {
				t.Fatalf("conflicting grants for %s", id)
			}
			ids[id] = p.ID
			op, ok := c.Operation(id)
			if !ok || !op.Callable() || id != "listRooms" && !strings.HasPrefix(op.Path, "/rooms/{roomId}") {
				t.Fatalf("unexpected scope for %s", id)
			}
			if !Allows([]string{p.ID}, id, "") {
				t.Fatal(id)
			}
		}
	}
	ownerLevel, err := Normalize("admin", nil)
	if err != nil || len(ownerLevel) != len(Permissions()) {
		t.Fatal(err)
	}
	for _, bad := range []string{"executeRoomCommand", "executeRawRoomCommand", "runBatchRoomAction", "createAIToken", "saveRoomShare", "resetRoomWorlds", "deleteRoom", "unknown"} {
		if Allows(ownerLevel, bad, "") {
			t.Fatal(bad)
		}
	}
	for _, bad := range [][]string{{}, {"room.view", "room.view"}, {"room.view", "players.kick"}, {"room.start"}, {"room.view", "unlisted"}} {
		if _, err := Normalize("admin", bad); err == nil {
			t.Fatal(bad)
		}
	}
	for _, role := range []string{"owner", "other", ""} {
		if _, err := Normalize(role, nil); err == nil {
			t.Fatal(role)
		}
	}
	grants, err := Normalize("moderator", nil)
	if err != nil || !Allows(grants, "runRoomAction", "save") || Allows(grants, "runRoomAction", "stop") ||
		Allows(ownerLevel, "runRoomAction", "delete") || !Allows(grants, "resurrectRoomPlayer", "") {
		t.Fatal(grants)
	}
	custom, err := Normalize("admin", []string{"room.save", "room.view"})
	if err != nil || !slices.Equal(custom, []string{"room.view", "room.save"}) || Allows(custom, "runRoomAction", "start") {
		t.Fatal(custom)
	}
}
