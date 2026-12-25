package aicontrol

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"dont/internal/apicontract"
)

func TestCompanionPersonalReadsRecheckEachRoomAndOldReceipts(t *testing.T) {
	calls := 0
	service, _ := fixture(t, apiBackendFunc(func(_ context.Context, _ Principal, _ *apicontract.Operation, _ apicontract.Input) (json.RawMessage, error) {
		calls++
		return json.RawMessage(`{"httpStatus":200,"data":{"name":"Example"}}`), nil
	}))
	catalog, err := apicontract.Default()
	if err != nil {
		t.Fatal(err)
	}
	service.ConfigureAPI(catalog)
	ceiling := Principal{ID: "test-connector", Profile: ProfilePanelManage}
	actor := genericActor(ProfileGameRead)
	actor.Rooms = append(actor.Rooms, "other")
	enabled := false
	service.ConfigurePlayerPrivacy(func() ([]string, []string, error) {
		if !enabled {
			return []string{}, []string{}, nil
		}
		return []string{"room-test", "other"}, []string{"room-test"}, nil
	})
	invoke := func(a CompanionActor, id, room string, query map[string]any) (any, error) {
		path := map[string]any{"roomId": room}
		if id == "getRoomPlayer" || id == "getRoomPlayerInventory" {
			path["playerId"] = "KU_DEMO"
		}
		args := map[string]any{"path": path}
		if query != nil {
			args["query"] = query
		}
		return service.Generic(t.Context(), ceiling, GenericInput{Mode: "read", Operation: id, Actor: a, Arguments: args, RequestID: "synthetic-message"})
	}
	refs := []string{}
	for _, id := range []string{"listRoomPlayers", "getRoomPlayerInventory"} {
		raw, err := invoke(actor, id, "room-test", nil)
		if err != nil {
			t.Fatal(id, err)
		}
		refs = append(refs, raw.(map[string]any)["taskRef"].(string))
	}
	enabled = true
	for _, ref := range refs {
		if _, e := service.Generic(t.Context(), ceiling, GenericInput{Mode: "result", Actor: actor, TaskRef: ref}); !errors.Is(e, ErrDenied) {
			t.Fatal("replayed personal data", e)
		}
	}
	for _, query := range []map[string]any{{"scope": "history"}, {"includeAccessLists": true}, {"status": "offline"}, {"query": "private-id"}} {
		if _, err := invoke(actor, "listRoomPlayers", "room-test", query); !errors.Is(err, ErrDenied) {
			t.Fatal("private query", query, err)
		}
	}
	for _, role := range []string{ProfileGameRead, ProfileGameManage} {
		member := actor
		member.Profile = role
		member.Member = role == ProfileGameManage
		p, err := service.companionPrincipal(ceiling, member)
		if err != nil || !p.PrivatePlayerRoom("room-test") || p.PrivatePlayerRoom("other") {
			t.Fatal("room policy", err)
		}
		for _, id := range []string{"getRoomPlayer", "getRoomPlayerInventory", "getRoomPlayerCombat", "listRoomPlayerActivity", "getRoomPlayerTrajectory", "resolveRoomPlayer", "getRoomWorldQueryRun", "readRoomNotificationEvents", "listRoomChatLogs", "listRoomRecentEvents"} {
			if p.AllowsOperation(id, "room-test") {
				t.Fatal("unprotected operation", id)
			}
		}
		if _, err := invoke(member, "getRoomPlayer", "room-test", nil); !errors.Is(err, ErrDenied) {
			t.Fatal("personal read", role, err)
		}
	}
	if calls != len(refs) {
		t.Fatal("denied reads reached the backend", calls)
	}
	if _, err := invoke(actor, "listRoomPlayers", "room-test", map[string]any{"status": "online", "includeAccessLists": false}); err != nil {
		t.Fatal(err)
	}
	if _, err := invoke(actor, "getRoomPlayerInventory", "other", nil); err != nil {
		t.Fatal("unprotected room", err)
	}
	admin := actor
	admin.Profile = ProfileGameManage
	if _, err := invoke(admin, "getRoomPlayer", "room-test", nil); err != nil {
		t.Fatal("admin", err)
	}
	single := genericActor(ProfileGameRead)
	p, err := service.companionPrincipal(ceiling, single)
	if err != nil {
		t.Fatal(err)
	}
	single.Categories = []string{"players"}
	if _, err := invoke(single, "listRoomPlayers", "room-test", map[string]any{"status": "online", "includeAccessLists": false}); err != nil {
		t.Fatal("custom player roster", err)
	}
	if _, err := invoke(single, "listRoomPlayers", "room-test", map[string]any{"scope": "history"}); !errors.Is(err, ErrDenied) {
		t.Fatal("roster granted history", err)
	}
	mixed := actor
	mixed.Categories = []string{"players"}
	if _, err := invoke(mixed, "listRoomPlayers", "other", nil); !errors.Is(err, ErrDenied) {
		t.Fatal("custom grant widened to public room", err)
	}
	op, _ := catalog.Operation("getRoomPlayerInventory")
	if service.genericAllowed(p, single, op) {
		t.Fatal("advertised hidden personal query")
	}
	world, _ := catalog.Operation("queryRoomWorld")
	for _, id := range []string{"online_players", "player_modes", "world_info", "entity_count", "landmarks"} {
		err = p.CheckAPI(world, apicontract.Input{Path: map[string]any{"roomId": "room-test", "queryId": id}})
		if (id == "online_players" || id == "player_modes") != errors.Is(err, ErrDenied) {
			t.Fatal(id, err)
		}
	}
	service.ConfigurePlayerPrivacy(func() ([]string, []string, error) { return nil, nil, errors.New("offline") })
	if _, err := invoke(actor, "getRoomPlayer", "room-test", nil); !errors.Is(err, ErrUnavailable) {
		t.Fatal("missing policy", err)
	}
}
