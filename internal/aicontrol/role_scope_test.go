package aicontrol

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"dont/internal/apicontract"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestRoomRoleTokensRejectIncompleteAuthorityAndLegacyFallback(t *testing.T) {
	for _, raw := range []string{
		`{"role":"viewer"}`, `{"role":"","roomIds":["a"]}`, `{"role":null}`,
		`{"role":"viewer","roomIds":["a"],"permissions":null}`,
		`{"role":"viewer","roomIds":["a"],"permissions":[]}`,
		`{"permissions":["room.view"],"roomIds":["a"]}`,
		`{"role":"viewer","roomIds":["a"],"permissions":["room.view","unknown"]}`,
		`{"role":"viewer","roomIds":["a"],"permissions":["room.view","room.view"]}`,
		`{"role":"viewer","role":"admin","roomIds":["a"]}`,
		`{"Role":"admin","roomIds":["a"]}`, `{"role":"unknown","roomIds":["a"]}`,
	} {
		if _, err := DecodeTokenInput([]byte(raw)); !errors.Is(err, ErrInvalid) {
			t.Errorf("ambiguous authority accepted: %s", raw)
		}
	}
	_, store := fixture(t, nil)
	input, err := DecodeTokenInput([]byte(`{"role":"moderator","profile":"game-manage","roomIds":["b","a"],"name":"fixture","days":2}`))
	if err != nil {
		t.Fatal(err)
	}
	_, key, err := store.CreateToken(input)
	if err != nil {
		t.Fatal(err)
	}
	p, err := store.Authenticate(key)
	if err != nil || p.Role != "moderator" || !p.AllowsRoomAction("save") || p.AllowsRoomAction("stop") || p.AllowsOperation("listRoomChatLogs", "a") {
		t.Fatal("role and profile did not intersect", p, err)
	}
	var count int
	if err := store.db.Table(store.tokenTable).Where("digest = ?", digest(key)).Count(&count).Error; err != nil || count != 0 {
		t.Fatal("key usable on pre-role server", err)
	}
	legacy, err := DecodeTokenInput([]byte(`{"roomIds":["a"],"name":"legacy","days":1}`))
	if err != nil {
		t.Fatal(err)
	}
	_, oldKey, err := store.CreateToken(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.RemoveRoomGrants(store.db, "a"); err != nil {
		t.Fatal(err)
	}
	if p, err = store.Authenticate(key); err != nil || p.AllowsRoom("a") || !p.AllowsRoom("b") {
		t.Fatal("stale grant", p, err)
	}
	if err := store.RemoveRoomGrants(store.db, "b"); err != nil {
		t.Fatal(err)
	}
	if _, err = store.Authenticate(key); !errors.Is(err, ErrDenied) {
		t.Fatal("last room removal did not revoke key", err)
	}
	if p, err = store.Authenticate(oldKey); err != nil || !p.AllowsRoom("a") || p.Role != "" {
		t.Fatal("legacy key changed", p, err)
	}
	token, key, err := store.CreateToken(input)
	if err != nil {
		t.Fatal(err)
	}
	for _, role := range []string{token.Role, ""} {
		token.Role = role
		token.Permissions = nil
		raw, _ := json.Marshal(token)
		if err := store.db.Table(store.tokenTable).Where("id = ?", token.ID).UpdateColumn("data", string(raw)).Error; err != nil {
			t.Fatal(err)
		}
		if _, err = store.Authenticate(key); !errors.Is(err, ErrDenied) {
			t.Fatal("damaged key expanded to preset or unscoped grant")
		}
	}
}

func roleCredential(t *testing.T, store *Store, profile, role string) (Principal, string) {
	t.Helper()
	_, key, err := store.CreateToken(TokenInput{Name: "fixture", Days: 1, Role: role, Profile: profile, RoomIDs: []string{"room-a"}})
	if err != nil {
		t.Fatal(err)
	}
	p, err := store.Authenticate(key)
	if err != nil {
		t.Fatal(err)
	}
	return p, key
}

func TestRoomRoleTypedToolsAndTasksAreRestricted(t *testing.T) {
	executed := 0
	s, store := taskFixture(t, func(op *apicontract.Operation, in apicontract.Input) (json.RawMessage, error) {
		if (op.ID != "runRoomAction" || in.Path["action"] != "save") && (op.ID != "createDistributedBackupSet" || in.Body.(map[string]any)["mode"] != "hot-consistent") {
			t.Errorf("unauthorized %s %+v", op.ID, in)
		}
		executed++
		return json.RawMessage(`{"httpStatus":202,"data":{"id":"job-a","roomId":"room-a","status":"queued"}}`), nil
	})
	p, _ := roleCredential(t, store, ProfilePanelManage, "moderator")
	admin, _ := roleCredential(t, store, ProfilePanelManage, "admin")
	reader, _ := roleCredential(t, store, ProfileGameRead, "admin")
	for _, name := range []string{"api_executeBuiltinRoomCommand", "api_executeRawRoomCommand", "api_resetRoomWorlds", "world_console", "room_control", "list_rooms", "room_players", "call_result", "api_getRoomRuntimeOverview", "api_getAIConfig"} {
		if admin.AllowsTool(name) {
			t.Errorf("role exposes %s", name)
		}
	}
	if reader.AllowsTool("api_runBotCapability") || reader.AllowsTool("dst_run") || reader.AllowsTool("api_runRoomAction") || !reader.AllowsTool("api_listRooms") {
		t.Error("profile ceiling lost")
	}
	if p.AllowsTool("api_getRoomPlayerInventory") || !admin.AllowsTool("api_getRoomPlayerInventory") {
		t.Fatal("inventory scope lost")
	}
	for _, m := range []string{"automatic", "cold-consistent"} {
		payload := fmt.Sprintf(`{"path":{"roomId":"room-a"},"body":{"mode":%q},"requestId":"request-%s"}`, m, m)
		if _, err := s.Invoke(context.Background(), admin, "api_createDistributedBackupSet", []byte(payload)); !errors.Is(err, ErrDenied) {
			t.Error("non-hot backup was not denied", err)
		}
	}
	if _, err := s.Invoke(context.Background(), admin, "api_listRoomPlayers", []byte(`{"path":{"roomId":"room-a"},"query":{"includeAccessLists":true}}`)); !errors.Is(err, ErrDenied) {
		t.Fatal("role read access lists", err)
	}
	for _, body := range []string{`"immediate":true`, `"allowCapacityRisk":true`, `"runtimeMode":"game"`, `"runtimeVersion":"game"`} {
		payload := fmt.Sprintf(`{"path":{"roomId":"room-a","action":"restart"},"body":{%s},"requestId":"test-override"}`, body)
		if _, err := s.Invoke(context.Background(), admin, "api_runRoomAction", []byte(payload)); !errors.Is(err, ErrDenied) {
			t.Errorf("role override %s: %v", body, err)
		}
	}
	for _, tc := range []struct {
		room, action string
		want         bool
	}{
		{"room-a", "stop", false}, {"room-a", "cleanup", false}, {"room-b", "save", false}, {"room-a", "save", true},
	} {
		raw := fmt.Sprintf(`{"operationId":"runRoomAction","arguments":{"path":{"roomId":%q,"action":%q},"requestId":"test-role-save-action"}}`, tc.room, tc.action)
		if _, err := s.dispatchMCP(context.Background(), p, []byte(raw)); (err == nil) != tc.want {
			t.Errorf("%+v => %v", tc, err)
		}
	}
	if executed != 1 {
		t.Fatalf("dispatch count %d", executed)
	}
	if _, err := s.InvokeTask(context.Background(), p, "dst_server_action", []byte(`{"action":"restart","room":"room-a"}`)); !errors.Is(err, ErrDenied) {
		t.Fatal("task bypass", err)
	}
	prep := callTask(t, s, admin, "dst_server_action", map[string]any{"action": "backup", "room": "room-a"})
	if prep.State != "prepared" {
		t.Fatal(prep)
	}
	for i := 0; i < 2; i++ {
		callTask(t, s, admin, "dst_run", map[string]any{"mode": "execute", "taskRef": prep.TaskRef})
	}
	if executed != 2 {
		t.Fatalf("replayed backup count %d", executed)
	}
	status := callTask(t, s, p, "dst_servers", map[string]any{"room": "room-a"})
	encoded, _ := json.Marshal(status)
	if !strings.Contains(string(encoded), `"worldId":"world-a"`) {
		t.Errorf("role overview: %s", encoded)
	}
}

func roleMCPListing(t *testing.T, s *Service, key, view string) map[string]*mcp.Tool {
	t.Helper()
	req := httptest.NewRequest("POST", "/mcp?view="+view+"&pagination=off", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`))
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("MCP-Protocol-Version", "2025-06-18")
	out := httptest.NewRecorder()
	s.MCP(out, req)
	var res struct {
		Result mcp.ListToolsResult `json:"result"`
	}
	if out.Code != 200 || json.Unmarshal(out.Body.Bytes(), &res) != nil || len(res.Result.Tools) == 0 {
		t.Fatalf("role view %s: %d %s", view, out.Code, out.Body.String())
	}
	tools := map[string]*mcp.Tool{}
	for _, tool := range res.Result.Tools {
		tools[tool.Name] = tool
	}
	return tools
}

func TestRoomRoleDiscoveryShowsOnlyGrantedActions(t *testing.T) {
	s, store := taskFixture(t, nil)
	p, key := roleCredential(t, store, ProfilePanelManage, "moderator")
	_, admin := roleCredential(t, store, ProfilePanelManage, "admin")
	_, reader := roleCredential(t, store, ProfileGameRead, "admin")
	bot := roleMCPListing(t, s, key, "bot")
	if bot["api_getBotProtocol"] == nil || bot["api_runBotCapability"] == nil || bot["api_getRoomPlayerInventory"] != nil || bot["api_listRoomMods"] != nil {
		t.Fatal("wrong bot view")
	}
	if roleMCPListing(t, s, reader, "bot")["api_runBotCapability"] != nil {
		t.Fatal("reader can discover writes")
	}
	tasks := roleMCPListing(t, s, key, "tasks")
	for name, expected := range map[string][]string{"dst_servers": {"overview", "players"}, "dst_player": {"network", "profile"}, "dst_server_action": {"save"}, "dst_player_action": {"kick", "resurrect"}} {
		if tasks[name] == nil {
			t.Fatal("missing", name)
		}
		props := tasks[name].InputSchema.(map[string]any)["properties"].(map[string]any)
		field := "view"
		if taskNames[name] {
			field = "action"
		}
		var got []string
		for _, a := range props[field].(map[string]any)["enum"].([]any) {
			got = append(got, a.(string))
		}
		slices.Sort(got)
		if !slices.Equal(got, expected) {
			t.Errorf("%s: %v", name, got)
		}
	}
	all := roleMCPListing(t, s, admin, "all")
	if all["api_createDistributedBackupSet"] == nil {
		t.Fatal("missing hot backup")
	}
	backup, _ := json.Marshal(all["api_createDistributedBackupSet"].InputSchema)
	if strings.Contains(string(backup), "cold-consistent") || !strings.Contains(string(backup), `"enum":["hot-consistent"]`) {
		t.Errorf("backup modes %s", backup)
	}
	result, err := s.discoverFor(p, []byte(`{"query":"runRoomAction","includeSchema":true,"limit":1}`))
	if err != nil || !strings.Contains(string(result), `"enum":["save"]`) {
		t.Errorf("action scope %v %s", err, result)
	}
	for _, name := range []string{"runtimeMode", "runtimeVersion", "allowCapacityRisk", "immediate"} {
		if strings.Contains(string(result), name) {
			t.Errorf("scope exposes %s: %s", name, result)
		}
	}
	if !strings.Contains(string(result), "worldIds") {
		t.Error("role cannot discover target selector")
	}
	op, _ := s.catalog.Operation("runRoomAction")
	raw, err := op.AIInputSchema()
	if err != nil {
		t.Fatal(err)
	}
	schema, _ := json.Marshal(raw)
	if !strings.Contains(string(schema), `"cleanup"`) {
		t.Fatal("role listing changed owner's schema")
	}
}

func TestRoomRoleJobReadsFollowNativeActionGrants(t *testing.T) {
	_, store := fixture(t, nil)
	for _, grant := range []string{"players.ban", "players.modes", "players.kick", "players.resurrect", "players.give", "players.inventory", "room.save", "backup.create"} {
		_, key, err := store.CreateToken(TokenInput{Name: "single", Days: 1, Role: "viewer", Profile: ProfilePanelManage, RoomIDs: []string{"room-a"}, Permissions: []string{"room.view", "players.view", grant}})
		if err != nil {
			t.Fatal(err)
		}
		p, err := store.Authenticate(key)
		if err != nil {
			t.Fatal(err)
		}
		want := grant != "players.inventory" && grant != "players.give"
		if p.AllowsTool("api_getJob") != want || p.AllowsOperation("getJob", "") != want || p.AllowsOperation("getJob", "other") {
			t.Errorf("incorrect job scope for %s", grant)
		}
	}
}

func TestRoomPermissionProfileChoices(t *testing.T) {
	byID := make(map[string][]string)
	for _, grant := range RoomPermissions() {
		byID[grant.ID] = grant.Profiles
		if !slices.Contains(grant.Profiles, ProfilePanelManage) {
			t.Errorf("missing profile for %s", grant.ID)
		}
	}
	for _, id := range []string{"room.view", "players.view", "players.inventory"} {
		if !slices.Contains(byID[id], ProfileGameRead) {
			t.Error(id)
		}
	}
	for _, id := range []string{"room.start", "room.save", "players.modes", "players.give"} {
		if slices.Contains(byID[id], ProfileGameRead) || !slices.Contains(byID[id], ProfileGameManage) {
			t.Error(id)
		}
	}
	for _, id := range []string{"room.check", "chat.view", "backup.create"} {
		if !slices.Equal(byID[id], []string{ProfilePanelManage}) {
			t.Error(id)
		}
	}
}
