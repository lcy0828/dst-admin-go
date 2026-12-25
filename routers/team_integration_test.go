package routers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"dont/internal/apicontract"
	"dont/internal/automation"
	"dont/internal/gamenotifications"
	"dont/internal/jobs"
	"dont/internal/modupdates"
	"dont/internal/operationlog"
	"dont/internal/roomops"
	"dont/internal/rooms"
	"dont/models"
	"dont/pkg/setting"
	"github.com/google/uuid"
)

type teamClient struct {
	cookie *http.Cookie
	csrf   string
	token  string
}

func TestTeamMemberHTTP(t *testing.T) {
	configureRouterTestEnvironment(t)
	saves := os.Getenv("DST_ADMIN_SAVE_PATH")
	root := filepath.Dir(saves)
	t.Setenv("DST_ADMIN_DATABASE_PATH", filepath.Join(root, "test.db"))
	t.Setenv("DST_ADMIN_AGENT_RELEASE_DIR", filepath.Join(root, "releases"))
	if err := models.CloseDB(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := models.CloseDB(); err != nil {
			t.Error(err)
		}
	})
	config := setting.CurrentSnapshot()
	config.ConfigPath = filepath.Join(root, "app.conf")
	if err := setting.Cfg.SaveTo(config.ConfigPath); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"left", "right"} {
		for file, text := range map[string]string{
			"cluster.ini":       "[NETWORK]\ncluster_name = " + dir + "\\\ncluster_password = synthetic-private\ncluster_description = private-description\n[GAMEPLAY]\nmax_players = 12\n",
			"Master/server.ini": "[SHARD]\nis_master = true\nid = 1\n[NETWORK]\nserver_port = 10999\n",
			"Caves/server.ini":  "[SHARD]\nis_master = false\nid = 2\n[NETWORK]\nserver_port = 11000\n",
		} {
			path := filepath.Join(saves, dir, file)
			if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(text), 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	app, err := initApplicationConfig(false, false, config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := app.Close(context.Background()); err != nil {
			t.Error(err)
		}
	})
	router := app.Router()
	catalog, err := apicontract.Default()
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"listPanelMembers", "updatePanelMember", "deletePanelMember", "createPanelMember", "listPanelOperationRecords"} {
		op, ok := catalog.Operation(id)
		if !ok || op.Callable() || !op.PanelOnly {
			t.Fatal("only interactive owner must manage accounts", id)
		}
	}
	left, right := rooms.EncodeID("left"), rooms.EncodeID("right")
	base := "/rooms/" + left
	const members = "/system/members"
	const history = "/system/operation-records"
	pass := "Demo!8" + uuid.NewString()
	login := func(name string, setup bool) teamClient {
		t.Helper()
		path, code := "/auth/login", 200
		if setup {
			path, code = "/auth/setup", 201
		}
		res := request(router, "POST", "/api/v2"+path, map[string]string{"username": name, "password": pass}, nil, "")
		var session struct {
			Data struct {
				CSRF string `json:"csrfToken"`
				User struct{ Role string }
			}
		}
		if res.Code != code || json.Unmarshal(res.Body.Bytes(), &session) != nil || session.Data.CSRF == "" || session.Data.User.Role == "" || len(res.Result().Cookies()) == 0 {
			t.Fatalf("login %s: %d", name, res.Code)
		}
		return teamClient{cookie: res.Result().Cookies()[0], csrf: session.Data.CSRF}
	}
	call := func(who teamClient, method, path string, body any, expected int, keys ...string) json.RawMessage {
		t.Helper()
		var buf bytes.Buffer
		if body != nil {
			if err := json.NewEncoder(&buf).Encode(body); err != nil {
				t.Fatal(err)
			}
		}
		req := httptest.NewRequest(method, "/api/v2"+path, &buf)
		if body == nil {
			req.Body = http.NoBody
		} else {
			req.Header.Set("Content-Type", "application/json")
		}
		if who.cookie != nil {
			req.AddCookie(who.cookie)
			req.Header.Set("X-CSRF-Token", who.csrf)
		}
		if who.token != "" {
			req.Header.Set("Authorization", "Bearer "+who.token)
		}
		key := uuid.NewString()
		if len(keys) > 0 {
			key = keys[0]
		}
		req.Header.Set("Idempotency-Key", key)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		var response struct {
			Data  json.RawMessage
			Error struct{ Code string }
		}
		if json.Unmarshal(rec.Body.Bytes(), &response) != nil || rec.Code != expected {
			t.Fatalf("%s %s: got %d (%s), want %d", method, path, rec.Code, response.Error.Code, expected)
		}
		if bytes.Contains(rec.Body.Bytes(), []byte(pass)) {
			t.Fatal("password in API response")
		}
		return response.Data
	}
	// Accepted saves still hold the room while running. Wait for the submitter's
	// receipt before testing another operation that requires the same room.
	waitForSave := func(who teamClient, id string) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for {
			var job jobs.Job
			if json.Unmarshal(call(who, "GET", "/jobs/"+id, nil, 200), &job) != nil || job.ID != id {
				t.Fatal("invalid save receipt")
			}
			switch job.Status {
			case jobs.StatusSucceeded, jobs.StatusFailed:
				return // The fixture has no running game server.
			case jobs.StatusQueued, jobs.StatusRunning:
				if time.Now().After(deadline) {
					t.Fatalf("save %s still %s", id, job.Status)
				}
				time.Sleep(10 * time.Millisecond)
			default:
				t.Fatalf("unexpected save status %q", job.Status)
			}
		}
	}
	owner := login("test-owner", true)
	makeMember := func(name string, role string, permissions []string) int {
		t.Helper()
		payload := map[string]any{"username": name, "password": pass, "role": role, "roomIds": []string{left}, "disabled": false}
		if permissions != nil {
			payload["permissions"] = permissions
		}
		data := call(owner, "POST", members, payload, 201)
		var m struct {
			ID          int
			Revision    int
			Permissions []string
		}
		if json.Unmarshal(data, &m) != nil || m.ID <= 1 || m.Revision != 1 || len(m.Permissions) == 0 {
			t.Fatal("bad member response")
		}
		return m.ID
	}
	id := makeMember("helper", "moderator", nil)
	secondID := makeMember("second", "admin", []string{"room.view", "room.save", "backup.create"})
	member := login("helper", false)
	second := login("second", false)
	call(owner, "POST", members, map[string]any{"username": "ineligible", "role": "owner", "roomIds": []string{left}, "disabled": false, "password": pass}, 422)
	call(owner, "POST", members, map[string]any{"username": "missing", "role": "admin", "roomIds": []string{rooms.EncodeID("missing")}, "disabled": false, "password": pass}, 409)
	call(owner, "POST", members, map[string]any{"username": "unknown", "role": "viewer", "permissions": []string{"room.view", "unknown"}, "roomIds": []string{left}, "disabled": false, "password": pass}, 422)
	call(member, "GET", members, nil, 403)
	call(member, "GET", history, nil, 403)
	call(member, "POST", members, map[string]any{}, 403)
	call(member, "GET", "/system/ai/tokens", nil, 403)
	call(member, "GET", "/jobs", nil, 403)
	call(member, "GET", "/rooms/"+right+"/worlds", nil, 403)
	call(member, "POST", "/rooms/"+right+"/actions/save", map[string]any{}, 403)
	call(member, "POST", base+"/actions/stop", map[string]any{}, 403)
	call(member, "POST", base+"/actions/reset-worlds", map[string]any{}, 403)
	call(member, "GET", base+"/share", nil, 403)
	call(member, "GET", base+"/players?includeAccessLists=true", nil, 403)
	call(member, "GET", base+"/players", nil, 200)
	call(second, "GET", base+"/players", nil, 403)
	call(second, "POST", base+"/backup-sets", map[string]any{"mode": "cold"}, 403)
	for _, path := range []string{"/rooms", base, base + "/worlds", base + "/world-states"} {
		data := call(member, "GET", path, nil, 200)
		if strings.Contains(string(data), "synthetic-private") || strings.Contains(string(data), "private-description") || strings.Contains(string(data), "right") {
			t.Fatal("unexpected data in room projection", path)
		}
		if path == "/rooms" && !strings.Contains(string(data), left) {
			t.Fatal("missing authorized room")
		}
	}
	key := uuid.NewString()
	action := base + "/actions/save"
	for _, option := range []map[string]any{{"allowCapacityRisk": true}, {"immediate": true}, {"runtimeMode": "game"}, {"runtimeVersion": "game"}} {
		call(member, "POST", action, option, 403)
	}
	data := call(member, "POST", action, map[string]any{}, 202, key)
	var job struct{ ID string }
	if json.Unmarshal(data, &job) != nil || job.ID == "" {
		t.Fatal("missing job")
	}
	waitForSave(member, job.ID)
	call(second, "GET", "/jobs/"+job.ID, nil, 403)
	if replay := call(member, "POST", action, map[string]any{}, 202, key); !bytes.Equal(data, replay) {
		t.Fatal("write was not replayed")
	}
	data = call(owner, "GET", history+"?source=panel&actor=helper&roomId="+left, nil, 200)
	var records struct {
		Items []operationlog.Record
		Total int
	}
	if json.Unmarshal(data, &records) != nil || records.Total < 3 {
		t.Fatal("missing audit records")
	}
	var replayed, submitted, denied bool
	for _, row := range records.Items {
		if row.Actor != "helper" || row.RoomID != left {
			t.Fatal("inconsistent filter")
		}
		if row.Action == "save" && row.Replayed {
			replayed = true
		}
		if row.Action == "save" && row.JobID == job.ID && row.JobStatus != "" {
			submitted = true
		}
		if row.Action == "stop" && row.Status == 403 {
			denied = true
		}
	}
	if !replayed || !submitted || !denied {
		t.Fatalf("replay %v job %v denial %v", replayed, submitted, denied)
	}
	memberPath := fmt.Sprintf("%s/%d", members, id)
	update := map[string]any{"username": "helper", "role": "viewer", "roomIds": []string{left}, "disabled": false, "revision": 1}
	func() {
		_, release, err := roomops.Acquire(context.Background(), left)
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		call(owner, "POST", members, map[string]any{"username": "busy", "role": "viewer", "roomIds": []string{left}, "disabled": false, "password": pass}, 409)
		call(owner, "PUT", memberPath, update, 200)
	}()
	call(owner, "PUT", memberPath, update, 409)
	call(member, "GET", base, nil, 401)
	member = login("helper", false)
	call(member, "GET", base, nil, 200)
	call(member, "POST", action, map[string]any{}, 403, key)
	call(member, "GET", "/jobs/"+job.ID, nil, 403)
	call(owner, "DELETE", memberPath+"?revision=1", nil, 409)
	call(owner, "DELETE", memberPath+"?revision=2", nil, 200)
	call(member, "GET", base, nil, 401)
	call(owner, "GET", members, nil, 200)
	call(owner, "POST", "/system/ai/tokens", map[string]any{"name": "room role", "profile": "game-manage", "role": "viewer", "roomIds": []string{}, "days": 1}, 422)
	data = call(owner, "GET", "/system/ai", nil, 200)
	var state struct{ Config struct{ Revision string } }
	if json.Unmarshal(data, &state) != nil {
		t.Fatal("config")
	}
	call(owner, "PUT", "/system/ai", map[string]any{"revision": state.Config.Revision, "enabled": true, "endpoint": "", "model": ""}, 200)
	token := func(payload map[string]any) teamClient {
		t.Helper()
		var created struct{ Secret string }
		if json.Unmarshal(call(owner, "POST", "/system/ai/tokens", payload, 201), &created) != nil || created.Secret == "" {
			t.Fatal("token creation")
		}
		return teamClient{token: created.Secret}
	}
	full := token(map[string]any{"name": "owner-key", "days": 1})
	capped := token(map[string]any{"name": "role-key", "profile": "game-manage", "role": "viewer", "roomIds": []string{left}, "days": 1})
	call(full, "GET", members, nil, 403)
	call(full, "GET", history, nil, 403)
	call(capped, "GET", base+"/players", nil, 200)
	call(capped, "GET", "/rooms/"+right+"/players", nil, 403)
	call(capped, "POST", action, map[string]any{}, 403)
	manager := token(map[string]any{"name": "saver", "profile": "game-manage", "role": "moderator", "roomIds": []string{left}, "days": 1})
	call(manager, "GET", "/jobs/"+job.ID, nil, 403)
	data = call(manager, "POST", action, map[string]any{}, 202, key)
	var otherJob struct{ ID string }
	if json.Unmarshal(data, &otherJob) != nil || otherJob.ID == "" || otherJob.ID == job.ID {
		t.Fatal("room key must have its own receipt")
	}
	waitForSave(manager, otherJob.ID)
	call(second, "GET", "/jobs/"+otherJob.ID, nil, 403)
	data = call(owner, "GET", history+"?source=mcp&actor=saver", nil, 200)
	if !strings.Contains(string(data), "runRoomAction") || strings.Contains(string(data), capped.token) || strings.Contains(string(data), full.token) {
		t.Fatal("invalid credential attribution")
	}
	// Bot submissions and direct API polling share a key, not all callers
	// that can see the same room.
	var page struct {
		Items []struct{ ID, SchemaRevision string }
	}
	if json.Unmarshal(call(manager, "GET", "/bot/capabilities?protocolVersion=2&limit=64", nil, 200), &page) != nil {
		t.Fatal("missing bot catalog")
	}
	var rev string
	for _, item := range page.Items {
		if item.ID == "room.save" {
			rev = item.SchemaRevision
		}
	}
	if rev == "" {
		t.Fatal("missing save capability")
	}
	botRequest := uuid.NewString()
	ack := call(manager, "POST", base+"/bot/actions/room.save", map[string]any{
		"contractVersion": 1, "schemaRevision": rev, "parameters": map[string]any{},
	}, 200, botRequest)
	var botJob struct{ JobID string }
	if json.Unmarshal(ack, &botJob) != nil || botJob.JobID == "" {
		t.Fatal("missing bot job")
	}
	call(manager, "GET", base+"/bot/requests/"+botRequest, nil, 200)
	waitForSave(manager, botJob.JobID)
	call(second, "GET", "/jobs/"+botJob.JobID, nil, 403)
	data = call(owner, "GET", history+"?source=astrbot&actor=saver", nil, 200)
	if !bytes.Contains(data, []byte(botJob.JobID)) || bytes.Contains(data, []byte(manager.token)) {
		t.Fatal("missing bot attribution")
	}
	// A rename must not reset hand-picked grants to the admin preset.
	renamed := call(owner, "PUT", fmt.Sprintf("%s/%d", members, secondID), map[string]any{
		"username": "renamed", "role": "admin", "roomIds": []string{left}, "revision": 1, "disabled": false,
	}, 200)
	if bytes.Contains(renamed, []byte("players.view")) || !bytes.Contains(renamed, []byte("room.save")) {
		t.Fatal("custom permissions were lost")
	}
	second = login("renamed", false)
	exercisePlayerSelf(t, call, owner, second, full, capped, left, right, saves)
	// The same directory may later host another game. Removal must revoke
	// unattended work and reset alerts without affecting the other room.
	modPolicy := modupdates.PolicyInput{AutoCheck: true, AutoPrepare: true, ApplyWhenEmpty: true, EmptyGraceSeconds: 90, CheckIntervalMinutes: 30}
	for _, id := range []string{left, right} {
		call(owner, "PUT", "/rooms/"+id+"/mod-update/policy", modPolicy, 200)
		call(owner, "PUT", "/rooms/"+id+"/game-notification-policy", gamenotifications.PolicyInput{Enabled: false, CountdownSeconds: 55}, 200)
	}
	call(second, "PUT", base+"/mod-update/policy", modPolicy, 403)
	call(second, "PUT", base+"/game-notification-policy", gamenotifications.PolicyInput{Enabled: false, CountdownSeconds: 55}, 403)
	call(owner, "POST", base+"/automation/groups", map[string]any{"name": "maintenance-check", "enabled": true}, 201)
	var beforeDelete struct{ Name string }
	if json.Unmarshal(call(owner, "GET", base, nil, 200), &beforeDelete) != nil || beforeDelete.Name == "" {
		t.Fatal("missing room name")
	}
	call(owner, "DELETE", base, map[string]any{"confirmation": beforeDelete.Name}, 200)
	prefix := setting.Cfg.Section("database").Key("TABLE_PREFIX").String()
	modStore := modupdates.NewStore(models.DB(), prefix)
	notices := gamenotifications.NewStore(models.DB(), prefix)
	if groups, e := automation.NewStore(models.DB(), prefix).Groups(left); e != nil || len(groups) != 0 {
		t.Fatal("retired room schedules", e)
	}
	for _, id := range []string{left, right} {
		if cfg, e := modStore.Policy(id); e != nil || cfg.AutoCheck != (id == right) {
			t.Fatal("room mod policy", e)
		}
		if state, e := modStore.State(id); e != nil || (state.NextCheckAt != nil) != (id == right) {
			t.Fatal("room mod state", e)
		}
		if cfg, e := notices.Policy(id); e != nil || cfg.Enabled != (id == left) {
			t.Fatal("room notice policy", e)
		}
	}
	call(second, "GET", "/rooms", nil, 401)
	call(manager, "GET", "/rooms", nil, 401)
	call(capped, "GET", "/rooms", nil, 401)
	call(full, "GET", "/rooms", nil, 200)
	if bytes.Contains(call(full, "GET", "/bot/protocol", nil, 200), []byte(left)) {
		t.Fatal("removed room still visible in player privacy policy")
	}
	var after struct {
		Items []struct {
			ID       int
			Disabled bool
			RoomIDs  []string
		}
	}
	if json.Unmarshal(call(owner, "GET", members, nil, 200), &after) != nil || len(after.Items) != 2 ||
		after.Items[1].ID != secondID || !after.Items[1].Disabled || len(after.Items[1].RoomIDs) != 0 {
		t.Fatal("member not suspended on final room removal")
	}
}
