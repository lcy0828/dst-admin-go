package httpapi

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"dont/internal/aicontrol"
	"dont/internal/apicontract"
	"dont/internal/authn"
	"dont/internal/configuration"
	"dont/internal/dstruntime"
	"dont/internal/jobs"
	"dont/internal/players"
	"dont/internal/rooms"
	"github.com/gin-gonic/gin"
	"github.com/jinzhu/gorm"
)

type rolePlayerRuntime struct {
	consoleHandlerRooms
	players.AccessManager
	players.Probe
	calls chan string
}

func (f rolePlayerRuntime) Worlds(room string) ([]rooms.World, error) {
	world, _ := f.World(room, "master")
	return []rooms.World{world}, nil
}
func (rolePlayerRuntime) AccessLists(string) (configuration.AccessLists, error) {
	return configuration.AccessLists{}, nil
}
func (f rolePlayerRuntime) ExecuteCommand(_ context.Context, room, world string, req dstruntime.CommandRequest) (dstruntime.CommandReceipt, error) {
	f.calls <- strings.Join([]string{room, world, req.Action, req.Arguments["userId"].(string)}, "/")
	return dstruntime.CommandReceipt{OK: true}, nil
}

func TestRoomRoleBotRoutesUseRealPlayerValidationAndScopedActor(t *testing.T) {
	db, err := gorm.Open("sqlite3", filepath.Join(t.TempDir(), "role.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.DB().SetMaxOpenConns(1)
	store := aicontrol.NewStore(db, "role_", t.TempDir())
	if err = store.Migrate(); err != nil {
		t.Fatal(err)
	}
	if _, err = store.SaveConfig(aicontrol.ConfigInput{Config: aicontrol.Config{Revision: "initial", Enabled: true}}); err != nil {
		t.Fatal(err)
	}
	token, key, err := store.CreateToken(aicontrol.TokenInput{AdminID: 1, Name: "role fixture", Days: 1, Role: "moderator", Profile: aicontrol.ProfileGameManage, RoomIDs: []string{"room-a", "room-b"}})
	if err != nil {
		t.Fatal(err)
	}
	p, err := store.Authenticate(key)
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := apicontract.Default()
	if err != nil {
		t.Fatal(err)
	}
	playersStore := players.NewStore(db, "role_")
	if err := playersStore.Migrate(); err != nil {
		t.Fatal(err)
	}
	if err := playersStore.ReplaceWorldSnapshot("room-a", "master", "Master", []players.Observation{{ID: "KU_SYNTHETIC", Name: "Example"}}, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	runtime := rolePlayerRuntime{calls: make(chan string, 8)}
	playerService, err := players.NewService(runtime, runtimeHandlerProcess{}, consoleHandlerSender{}, runtime, playersStore, runtime, runtime)
	if err != nil {
		t.Fatal(err)
	}
	_, jobService := newPlayerHandlerApp(t)
	router := gin.New()
	backend := &AIBackend{}
	backend.ConfigureAPI(router, store)
	service := aicontrol.New(store, backend)
	service.ConfigureAPI(catalog)
	v2 := router.Group("/api/v2", AITokenScope(store, catalog, jobService), func(c *gin.Context) {
		c.Set(authn.ContextAdminKey, authn.Admin{ID: 1})
		channel, id := AutomationActor(c)
		if id != token.ID {
			t.Errorf("actor identity mismatch for %s", c.FullPath())
		}
		if strings.Contains(c.FullPath(), "/players/") && channel != "astrbot" {
			t.Errorf("nested bot operation lost channel %s", channel)
		}
		if strings.Contains(c.FullPath(), "/rooms/:roomId/actions/") && channel != "mcp" {
			t.Errorf("expected direct MCP, got %s", channel)
		}
		c.Next()
	})
	handler := NewAIHandler(service)
	handler.registerBot(v2)
	handler.registerTasks(v2)
	NewPlayerHandler(playerService, jobService).Register(v2)
	v2.POST("/rooms/:roomId/actions/:action", func(c *gin.Context) { c.Status(202) })
	request := func(method, path, body, id string, want int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, "/api/v2"+path, nil)
		if body != "" {
			req = httptest.NewRequest(method, "/api/v2"+path, strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
		}
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Idempotency-Key", id)
		// Simulate an MCP call admitted before the room was removed.
		req = req.WithContext(aicontrol.WithDispatchedPrincipal(req.Context(), p))
		out := httptest.NewRecorder()
		router.ServeHTTP(out, req)
		if out.Code != want {
			t.Fatalf("%s %s: %d %s", method, path, out.Code, out.Body.String())
		}
		return out
	}
	info := request("GET", "/bot/protocol", "", "", 200).Body.String()
	if !strings.Contains(info, "room-role-grants-v1") || strings.Contains(info, "companion-gateway-v1") {
		t.Fatal(info)
	}
	request("POST", "/bot/gateway", "{}", "", 403)
	request("POST", "/rooms/room-b/actions/save", "", "", 202)
	if err = store.RemoveRoomGrants(db, "room-b"); err != nil {
		t.Fatal(err)
	}
	request("POST", "/rooms/room-b/actions/save", "", "", 403)
	request("POST", "/rooms/room-a/actions/restart", "", "", 403)
	request("GET", "/rooms/room-a/players?includeAccessLists=true", "", "", 403)
	directory := request("GET", "/bot/capabilities?protocolVersion=2&limit=64", "", "", 200)
	var page struct {
		Data struct{ Items []aicontrol.BotCapability }
	}
	if err := json.Unmarshal(directory.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	revisions := map[string]string{}
	for _, item := range page.Data.Items {
		revisions[item.ID] = item.SchemaRevision
		if strings.HasPrefix(item.ID, "workbench.") || item.ID == "room.stop" || item.ID == "player.give_item" {
			t.Fatal("unauthorized recipe", item.ID)
		}
	}
	if revisions["room.save"] == "" {
		t.Fatal("room.save missing")
	}
	for _, tc := range []struct {
		id     string
		params map[string]any
	}{
		{"player.resurrect", map[string]any{"player_id": "KU_SYNTHETIC"}},
		{"player.kick", map[string]any{"playerId": "KU_SYNTHETIC"}},
	} {
		path := "/rooms/room-a/bot/actions/" + tc.id
		body, _ := json.Marshal(map[string]any{"contractVersion": 1, "schemaRevision": revisions[tc.id], "parameters": tc.params})
		for i := 0; i < 2; i++ {
			out := request("POST", path, string(body), "role-action-"+tc.id, 200)
			var ack struct{ Data aicontrol.BotResult }
			if err := json.Unmarshal(out.Body.Bytes(), &ack); err != nil || ack.Data.JobID == "" {
				t.Fatalf("no job receipt: %v %s", err, out.Body.String())
			}
			if job := waitForPlayerJob(t, jobService, ack.Data.JobID); job.Status != jobs.StatusSucceeded {
				t.Fatalf("validation failed: %+v", job)
			}
		}
		if len(runtime.calls) != 1 {
			t.Fatalf("%s dispatch count %d", tc.id, len(runtime.calls))
		}
		if got := <-runtime.calls; got != "room-a/master/"+tc.id+"/KU_SYNTHETIC" {
			t.Fatal(got)
		}
	}
}
