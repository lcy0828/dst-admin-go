package routers

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"dont/internal/apicontract"
	"dont/internal/playerself"
	"github.com/google/uuid"
)

// Reuse the real owner, member, private and restricted sessions, temporary
// cluster and persisted database created by TestTeamMemberHTTP.
func exercisePlayerSelf(t *testing.T, call func(teamClient, string, string, any, int, ...string) json.RawMessage, owner, member, full, restricted teamClient, left, right, saves string) {
	t.Helper()
	catalog, err := apicontract.Default()
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"getRoomPlayerSelfService", "updateRoomPlayerSelfService", "revokeRoomPlayerBinding", "reviewRoomWhitelistApplication", "invokePlayerSelfService", "reportPlayerSelfCheck"} {
		op, ok := catalog.Operation(id)
		if !ok || op.Callable() || !op.PanelOnly && op.Transport != "identity" {
			t.Fatal("model exposure", id)
		}
	}
	admin := "/rooms/" + left + "/player-self"
	private := "/rooms/" + left + "/bot/player-self"
	other := "/rooms/" + right + "/bot/player-self"
	who := []string{"test-qq", "test-assistant", "demo-group", "synthetic-user"}
	req := func(op string) map[string]any { return map[string]any{"identity": who, "action": op} }
	for _, c := range []teamClient{member, full, restricted} {
		call(c, "GET", admin, nil, 403)
	}
	for _, c := range []teamClient{member, owner, restricted} {
		call(c, "POST", private, req("status"), 403)
	}
	call(full, "POST", private, req("challenge"), 403)
	var home playerself.Dashboard
	if json.Unmarshal(call(owner, "GET", admin, nil, 200), &home) != nil || home.Settings.Enabled || !home.Settings.SelfOnly || home.Settings.Revision != 0 {
		t.Fatal("unsafe defaults")
	}
	exerciseConnectionChecks(t, call, owner, member, full, restricted, left, right)
	// A shared bot credential must not make personal responses recoverable
	// by the same member after the owner changes the privacy setting.
	actor := map[string]any{"identity": who, "profile": "game-read", "rooms": []string{left}, "categories": []string{"*"}, "member": true}
	query := map[string]any{"path": map[string]string{"roomId": left}}
	gateway := map[string]any{"mode": "read", "actor": actor, "operationId": "listRoomPlayers", "requestId": uuid.NewString(), "arguments": query}
	var previous struct{ TaskRef string }
	if json.Unmarshal(call(full, "POST", "/bot/gateway", gateway, 200), &previous) != nil || previous.TaskRef == "" {
		t.Fatal("missing roster receipt")
	}
	settings := playerself.Settings{Enabled: true, SelfOnly: true}
	call(owner, "PUT", admin, settings, 200)
	call(owner, "PUT", admin, settings, 409)
	call(full, "POST", "/bot/gateway", map[string]any{"mode": "result", "actor": actor, "taskRef": previous.TaskRef}, 403)
	actor["categories"] = []string{"players"}
	gateway["requestId"] = uuid.NewString()
	roster := call(full, "POST", "/bot/gateway", gateway, 200)
	if !bytes.Contains(roster, []byte("not_permitted")) || bytes.Contains(roster, []byte("banned")) || bytes.Contains(roster, []byte("offline")) {
		t.Fatal("roster not minimized")
	}
	query["query"] = map[string]string{"scope": "history"}
	gateway["requestId"] = uuid.NewString()
	call(full, "POST", "/bot/gateway", gateway, 403)
	var protocol struct{ Features, SelfEnabledRoomIDs, SelfOnlyRoomIDs []string }
	if json.Unmarshal(call(full, "GET", "/bot/protocol", nil, 200), &protocol) != nil || !slices.Contains(protocol.Features, "player-self-v1") || !slices.Contains(protocol.Features, "player-self-check-v1") || !slices.Equal(protocol.SelfEnabledRoomIDs, []string{left}) || !slices.Equal(protocol.SelfOnlyRoomIDs, []string{left}) {
		t.Fatal("missing private room policy")
	}
	for _, c := range []teamClient{owner, restricted} {
		if bytes.Contains(call(c, "GET", "/bot/protocol", nil, 200), []byte("player-self-")) {
			t.Fatal("advertised player self to non-private clients")
		}
	}
	call(full, "POST", private, req("profile"), 409)
	call(full, "POST", private, req("verify"), 404)
	call(full, "POST", private, req("challenge"), 422, "")
	call(full, "POST", private+"?action=challenge", req("status"), 422)
	for _, payload := range []map[string]any{
		{"identity": who, "action": "profile", "playerId": "KU_DEMO"},
		{"identity": who, "action": "inventory", "sourceId": "invalid"},
		{"identity": who, "action": "activity", "days": 31},
		{"identity": who, "action": "deaths", "days": 0},
		{"identity": who, "action": "status", "isOwner": true},
		{"identity": who, "action": "unlink"},
		{"identity": who[:3], "action": "profile"},
		{"identity": who, "action": "other"},
	} {
		call(full, "POST", private, payload, 422)
	}
	// A manually entered ID may apply before joining, but cannot read personal data.
	apply := req("apply")
	apply["playerId"] = "KU_DEMO"
	apply["reason"] = "synthetic application"
	var pending playerself.Application
	raw := call(full, "POST", private, apply, 200)
	if json.Unmarshal(raw, &pending) != nil || pending.ID == "" || pending.Verified || pending.Status != "pending" || !bytes.Equal(call(full, "POST", private, apply, 200), raw) {
		t.Fatal("application is not unique")
	}
	call(full, "POST", private, req("inventory"), 409)
	review := admin + "/applications/" + pending.ID + "/review"
	call(full, "POST", review, map[string]any{"approve": true}, 403)
	call(owner, "POST", review, map[string]any{"approve": true}, 200)
	disk, err := os.ReadFile(filepath.Join(saves, "left", "whitelist.txt"))
	if err != nil || !strings.Contains(string(disk), "KU_DEMO") {
		t.Fatal("approval not published", err)
	}
	call(owner, "POST", review, map[string]any{"approve": true}, 409)
	var challenge playerself.Challenge
	if json.Unmarshal(call(full, "POST", private, req("challenge"), 200), &challenge) != nil || len(challenge.Code) != 21 {
		t.Fatal("missing challenge")
	}
	call(full, "POST", private, req("challenge"), 429)
	for _, world := range []string{"Master", "Caves"} {
		if err := os.WriteFile(filepath.Join(saves, "left", world, "server_chat_log.txt"), []byte("[00:00:03]: [Say] (KU_DEMO) Demo: "+challenge.Code+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	var binding playerself.Binding
	if json.Unmarshal(call(full, "POST", private, req("verify"), 200), &binding) != nil || binding.PlayerID != "KU_DEMO" || binding.ID == "" {
		t.Fatal("verification failed")
	}
	profileKey := uuid.NewString()
	if !bytes.Contains(call(full, "POST", private, req("profile"), 200, profileKey), []byte(binding.ID)) {
		t.Fatal("wrong profile")
	}
	for _, op := range []string{"activity", "deaths"} {
		call(full, "POST", private, req(op), 200)
	}
	different := req("profile")
	different["identity"] = []string{who[0], who[1], "other-group", who[3]}
	call(full, "POST", private, different, 200)
	different["identity"] = []string{who[0], who[1], who[2], "other-user"}
	call(full, "POST", private, different, 409)
	call(full, "POST", other, req("profile"), 403)
	unlink := req("unlink")
	unlink["bindingId"] = binding.ID
	otherUser := map[string]any{"action": "unlink", "identity": different["identity"], "bindingId": binding.ID}
	call(full, "POST", private, otherUser, 404)
	call(full, "POST", private, unlink, 200)
	call(full, "POST", private, req("profile"), 409, profileKey)
	call(owner, "DELETE", admin+"/bindings/"+binding.ID, nil, 404)
	records := call(owner, "GET", "/system/operation-records?source=astrbot&roomId="+left, nil, 200)
	for _, secret := range []string{who[3], challenge.Code, "synthetic application", "KU_DEMO"} {
		if bytes.Contains(records, []byte(secret)) {
			t.Fatal("sensitive data in audit")
		}
	}
	if !bytes.Contains(records, []byte("invokePlayerSelfService")) {
		t.Fatal("missing self-service audit")
	}
}

func exerciseConnectionChecks(t *testing.T, call func(teamClient, string, string, any, int, ...string) json.RawMessage, owner, member, full, restricted teamClient, left, right string) {
	t.Helper()
	route := "/rooms/" + left + "/bot/player-self/check"
	in := map[string]any{"pluginVersion": "0.4.13", "queriesEnabled": true, "broadcastEnabled": true, "chatEnabled": false, "maintenanceEnabled": true, "lastDelivery": "sent", "privateDelivery": "none"}
	for _, c := range []teamClient{member, owner, restricted} {
		call(c, "POST", route, in, 403)
	}
	call(full, "POST", route+"?a=1", in, 422)
	for field, value := range map[string]any{"identity": "not allowed", "chatEnabled": "true", "privateDelivery": "read", "lastDelivery": nil, "pluginVersion": "text", "broadcastEnabled": false} {
		original, ok := in[field]
		in[field] = value
		call(full, "POST", route, in, 422)
		if ok {
			in[field] = original
		} else {
			delete(in, field)
		}
	}
	check := func(room string, want bool) {
		t.Helper()
		var body struct {
			Checks struct {
				APIEnabled, FullKeyAvailable bool
				ActivityEnabled              *bool
				Latest                       *struct {
					PluginVersion, LastDelivery, PrivateDelivery, ReceivedAt          string
					QueriesEnabled, MaintenanceEnabled, ChatEnabled, BroadcastEnabled bool
				}
			}
		}
		raw := call(owner, "GET", "/rooms/"+room+"/player-self", nil, 200)
		if json.Unmarshal(raw, &body) != nil || !body.Checks.APIEnabled || !body.Checks.FullKeyAvailable || body.Checks.ActivityEnabled == nil || (body.Checks.Latest != nil) != want {
			t.Fatalf("wrong dashboard check, expected report %t", want)
		}
		if bytes.Contains(raw, []byte("owner-key")) || bytes.Contains(raw, []byte("rotated-test-key")) || bytes.Contains(raw, []byte("keyID")) || bytes.Contains(raw, []byte(full.token)) {
			t.Fatal("credential leaked")
		}
		if v := body.Checks.Latest; v != nil && (v.PluginVersion != "0.4.13" || v.LastDelivery != "sent" || v.PrivateDelivery != "none" || v.ReceivedAt == "" || v.ChatEnabled || !v.MaintenanceEnabled || !v.BroadcastEnabled || !v.QueriesEnabled) {
			t.Fatal("incorrect check details")
		}
	}
	check(left, false)
	var created struct {
		Token  struct{ ID string }
		Secret string
	}
	if json.Unmarshal(call(owner, "POST", "/system/ai/tokens", map[string]any{"name": "rotated-test-key", "days": 1}, 201), &created) != nil || created.Token.ID == "" || created.Secret == "" {
		t.Fatal("fixture key")
	}
	bot := teamClient{token: created.Secret}
	id := uuid.NewString()
	receipt := call(bot, "POST", route, in, 200, id)
	if !bytes.Contains(receipt, []byte("receivedAt")) || !bytes.Equal(receipt, call(bot, "POST", route, in, 200, id)) {
		t.Fatal("not idempotent")
	}
	check(left, true)
	check(right, false)
	call(owner, "DELETE", "/system/ai/tokens/"+created.Token.ID, nil, 200)
	check(left, false)
	call(bot, "POST", route, in, 401, id)
	call(full, "POST", route, in, 200)
	check(left, true)
}
