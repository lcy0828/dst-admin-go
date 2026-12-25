package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	apidocs "dont/docs"
	"dont/internal/aicontrol"
	"dont/internal/apicontract"
	"dont/internal/authn"
	"github.com/gin-gonic/gin"
	"github.com/jinzhu/gorm"
)

func TestCompanionGatewayRealRouterIdentityScopeAndDedup(t *testing.T) {
	db, e := gorm.Open("sqlite3", filepath.Join(t.TempDir(), "gateway.db"))
	if e != nil {
		t.Fatal(e)
	}
	defer db.Close()
	db.DB().SetMaxOpenConns(1)
	db.LogMode(false)
	auth := authn.NewService(db)
	if e = auth.Migrate(); e != nil {
		t.Fatal(e)
	}
	session, _, e := auth.Setup("admin", "synthetic-password", "127.0.0.1", "test")
	if e != nil {
		t.Fatal(e)
	}
	store := aicontrol.NewStore(db, "generic_http_", t.TempDir())
	if e = store.Migrate(); e != nil {
		t.Fatal(e)
	}
	if _, e = store.SaveConfig(aicontrol.ConfigInput{Config: aicontrol.Config{Revision: "initial", Enabled: true}}); e != nil {
		t.Fatal(e)
	}
	_, secret, e := store.CreateToken(aicontrol.TokenInput{Name: "private plugin fixture", Days: 1, AdminID: session.Admin.ID})
	if e != nil {
		t.Fatal(e)
	}
	catalog, e := apicontract.Default()
	if e != nil {
		t.Fatal(e)
	}
	gin.SetMode(gin.TestMode)
	router := gin.New()
	scopeMiddleware := AITokenScope(store, catalog, nil)
	router.Use(Recovery(), RequestContext(), RequireSession(auth, func(secret string) (authn.Admin, error) {
		p, e := store.Authenticate(secret)
		if e != nil {
			return authn.Admin{}, e
		}
		return auth.AdministratorByID(p.AdminID)
	}), func(c *gin.Context) { scopeMiddleware(c) })
	v2 := router.Group("/api/v2", NewIdempotencyStore(time.Hour, 100).Middleware())
	backend := &AIBackend{}
	backend.ConfigureAPI(router, store)
	service := aicontrol.New(store, backend)
	service.ConfigureAPI(catalog)
	NewAIHandler(service).registerTasks(v2)
	executed := 0
	v2.POST("/rooms/:roomId/backups", func(c *gin.Context) { executed++; Success(c, 200, gin.H{"saved": true}) })
	actor := aicontrol.CompanionActor{Identity: []string{"test-platform", "test-bot", "test-group", "test-user"}, Profile: aicontrol.ProfileGameManage, Rooms: []string{"room-test"}, Categories: []string{"*"}, Writes: []string{"*"}}
	request := func(in aicontrol.GenericInput, model bool) *httptest.ResponseRecorder {
		t.Helper()
		b, _ := json.Marshal(in)
		req := httptest.NewRequest("POST", "/api/v2/bot/gateway", strings.NewReader(string(b)))
		req.Header.Set("Authorization", "Bearer "+secret)
		req.Header.Set("Content-Type", "application/json")
		if model {
			req = req.WithContext(aicontrol.WithModelChannel(context.Background()))
		}
		out := httptest.NewRecorder()
		router.ServeHTTP(out, req)
		return out
	}
	input := aicontrol.GenericInput{Actor: actor, Mode: "run", Operation: "createRoomBackup", RequestID: "platform-message-001", Arguments: map[string]any{"path": map[string]any{"roomId": "room-test"}, "body": map[string]any{}}}
	if out := request(input, true); out.Code != 403 {
		t.Fatalf("model delegated: %d %s", out.Code, out.Body)
	}
	prepared := request(input, false)
	var envelope struct {
		Data struct {
			TaskRef string `json:"taskRef"`
			State   string `json:"state"`
		} `json:"data"`
	}
	if prepared.Code != 200 || json.Unmarshal(prepared.Body.Bytes(), &envelope) != nil || envelope.Data.State != "needs_confirmation" || executed != 0 {
		t.Fatalf("prepare: %d %s %d", prepared.Code, prepared.Body, executed)
	}
	input = aicontrol.GenericInput{Actor: actor, Mode: "execute", TaskRef: envelope.Data.TaskRef}
	for i := 0; i < 2; i++ {
		out := request(input, false)
		if out.Code != 200 {
			t.Fatal(out.Code, out.Body)
		}
	}
	if executed != 1 {
		t.Fatal("duplicate dispatch", executed)
	}
	input.Actor.Writes = nil
	if out := request(input, false); out.Code != 403 {
		t.Fatal("HTTP cached response bypassed revocation", out.Code, out.Body)
	}
	input.Actor = actor
	input.Actor.Identity = append([]string{}, actor.Identity...)
	input.Actor.Identity[2] = "different-group"
	input.Mode = "result"
	if out := request(input, false); out.Code != 403 {
		t.Fatal("cross-group receipt", out.Code, out.Body)
	}
	t.Run("handshake-advertises-gateway-only-to-credentials-it-accepts", func(t *testing.T) {
		_, scoped, e := store.CreateToken(aicontrol.TokenInput{Name: "room-limited maintainer", Days: 1, AdminID: session.Admin.ID, Profile: aicontrol.ProfilePanelManage, RoomIDs: []string{"room-test"}})
		if e != nil {
			t.Fatal(e)
		}
		for token, accepted := range map[string]bool{secret: true, scoped: false} {
			handshake := httptest.NewRequest("GET", "/api/v2/bot/protocol", nil)
			handshake.Header.Set("Authorization", "Bearer "+token)
			out := httptest.NewRecorder()
			router.ServeHTTP(out, handshake)
			var reply struct {
				Data struct {
					Features []string `json:"features"`
				} `json:"data"`
			}
			if out.Code != 200 || json.Unmarshal(out.Body.Bytes(), &reply) != nil || slices.Contains(reply.Data.Features, "companion-gateway-v1") != accepted {
				t.Fatalf("advertised gateway=%v, want %v: %d %s", !accepted, accepted, out.Code, out.Body)
			}
			body, _ := json.Marshal(aicontrol.GenericInput{Actor: actor, Mode: "find", Query: "备份"})
			probe := httptest.NewRequest("POST", "/api/v2/bot/gateway", strings.NewReader(string(body)))
			probe.Header.Set("Authorization", "Bearer "+token)
			probe.Header.Set("Content-Type", "application/json")
			out = httptest.NewRecorder()
			router.ServeHTTP(out, probe)
			if (out.Code == 200) != accepted {
				t.Fatalf("gateway acceptance differs from the handshake: %d %s", out.Code, out.Body)
			}
		}
	})
	t.Run("frozen-python-plugin-new-native-API", func(t *testing.T) {
		python := os.Getenv("DST_GENERIC_PYTHON")
		if python == "" {
			t.Skip("set DST_GENERIC_PYTHON for the real Go/HTTP/AstrBot integration")
		}
		// Only the server contract changes. There is no plugin registry entry,
		// keyword, category or operation-specific adapter for these endpoints.
		extra := `  /generic-fixture:
    get:
      tags: [System]
      operationId: readSprout
      summary: 合成植物读数
      responses:
        '200': {description: Synthetic array, content: {application/json: {schema: {type: object}}}}
    patch:
      tags: [System]
      operationId: changeSprout
      summary: 修改合成植物设置
      x-dst-access: {profile: panel-manage, access: write, confirmation: none}
      requestBody:
        required: true
        content:
          application/json:
            schema:
              type: object
              additionalProperties: false
              properties:
                enabled: {type: boolean, default: true}
                omitted: {type: integer, default: 9}
                nullable: {type: [string, 'null']}
                composite: {oneOf: [{type: string}, {type: integer}]}
      responses:
        '204': {description: Updated}
`
		future, e := apicontract.Parse([]byte(strings.Replace(string(apidocs.OpenAPI), "paths:\n", "paths:\n"+extra, 1)))
		if e != nil {
			t.Fatal(e)
		}
		service.ConfigureAPI(future)
		scopeMiddleware = AITokenScope(store, future, nil)
		v2.GET("/generic-fixture", func(c *gin.Context) { Success(c, 200, []any{false, 0, nil, "synthetic"}) })
		writes := 0
		v2.PATCH("/generic-fixture", func(c *gin.Context) {
			var body map[string]any
			if c.ShouldBindJSON(&body) != nil {
				t.Error("bad body")
			}
			if len(body) != 3 || body["enabled"] != false || body["composite"] != float64(0) {
				t.Errorf("PATCH was changed: %#v", body)
			}
			writes++
			c.Status(204)
		})
		router.POST("/mcp", func(c *gin.Context) { service.MCP(c.Writer, c.Request) })
		// Native history/inventory endpoints return synthetic offline data. The
		// real API backend must preserve typed 409 details through the gateway.
		v2.GET("/rooms", func(c *gin.Context) {
			Success(c, 200, gin.H{"items": []gin.H{{"id": "r1", "name": "示例房间"}}})
		})
		v2.GET("/rooms/:roomId/worlds", func(c *gin.Context) {
			Success(c, 200, gin.H{"items": []gin.H{{"id": "world-m", "name": "Master"}, {"id": "world-c", "name": "Caves"}}})
		})
		v2.GET("/rooms/:roomId/players/resolve", func(c *gin.Context) {
			Success(c, 200, gin.H{"status": "resolved", "match": "exact_name", "items": []gin.H{{"id": "KU_SYNTH001", "name": "示例玩家", "online": false}}})
		})
		v2.GET("/rooms/:roomId/player-activity/events", func(c *gin.Context) {
			from, e1 := time.Parse(time.RFC3339Nano, c.Query("from"))
			to, e2 := time.Parse(time.RFC3339Nano, c.Query("to"))
			if c.Query("userId") != "KU_SYNTH001" || c.Query("limit") != "20" || e1 != nil || e2 != nil || to.Sub(from) != 48*time.Hour {
				t.Errorf("history filter lost: %s", c.Request.URL.RawQuery)
			}
			Success(c, 200, gin.H{"items": []gin.H{{"userId": "KU_SYNTH001", "name": "示例玩家", "kind": "action.harvest", "worldId": "world-c", "occurredAt": "2026-01-01T01:00:00Z", "fields": gin.H{"targetPrefab": "cutgrass", "count": 2}}}, "coverage": []gin.H{{"complete": false}}})
		})
		v2.GET("/rooms/:roomId/player-activity/trajectory", func(c *gin.Context) {
			if c.Query("userId") != "KU_SYNTH001" || c.Query("limit") != "20" || c.Query("projection") != "compact" {
				t.Errorf("compact trajectory filter lost: %s", c.Request.URL.RawQuery)
			}
			Success(c, 200, gin.H{"items": []gin.H{{"userId": "KU_SYNTH001", "worldId": "world-c", "occurredAt": "2026-01-01T01:00:00Z", "position": gin.H{"x": 12.5, "z": -3}}}, "coverage": []gin.H{{"complete": false}}})
		})
		v2.GET("/rooms/:roomId/player-activity/combat", func(c *gin.Context) {
			if c.Query("userId") != "KU_SYNTH001" || c.Query("limit") != "" {
				t.Errorf("combat accepts only its own contract fields: %s", c.Request.URL.RawQuery)
			}
			Success(c, 200, gin.H{"items": []gin.H{{"userId": "KU_SYNTH001", "worldId": "world-c", "lastAt": "2026-01-01T01:00:00Z", "direction": "incoming", "targetPrefab": "hound", "hits": 2, "unknownDamageHits": 2}}, "coverage": []gin.H{{"complete": false}}})
		})
		v2.GET("/rooms/:roomId/players/:playerId/inventory", func(c *gin.Context) {
			if c.Query("sourceId") == "" {
				Failure(c, 409, "SOURCE_AMBIGUOUS", "请选择存档来源", gin.H{"candidates": []gin.H{
					{"sourceId": strings.Repeat("a", 64), "worldId": "world-m", "worldName": "Master"},
					{"sourceId": strings.Repeat("b", 64), "worldId": "world-c", "worldName": "Caves"},
				}})
				return
			}
			if c.Query("source") != "save" || c.Query("worldId") != "world-c" || c.Query("sourceId") != strings.Repeat("b", 64) {
				t.Errorf("source selection changed: %s", c.Request.URL.RawQuery)
			}
			Success(c, 200, gin.H{"source": "save", "status": "complete", "worldName": "Caves", "inventory": []gin.H{{"prefab": "cutgrass", "count": 5}}})
		})
		selfRoom, _, _ := installPlayerSelfFixture(t, db, service, v2)
		server := httptest.NewServer(router)
		defer server.Close()
		command := exec.Command(python, "-m", "unittest", "test_generic_live_contract", "-q")
		tests, err := filepath.Abs("../../integrations/astrbot/tests")
		if err != nil {
			t.Fatal(err)
		}
		command.Dir = t.TempDir()
		command.Env = append(os.Environ(), "DST_TEST_GENERIC_URL="+server.URL, "DST_TEST_GENERIC_TOKEN="+secret, "DST_TEST_SELF_ROOM="+selfRoom, "PYTHONPATH="+tests+string(os.PathListSeparator)+filepath.Dir(tests)+string(os.PathListSeparator)+os.Getenv("PYTHONPATH"))
		if output, e := command.CombinedOutput(); e != nil {
			t.Fatalf("real plugin failed: %v\n%s", e, output)
		}
		if writes != 1 {
			t.Fatalf("expected one actual native write, got %d", writes)
		}
	})
}

// The plugin treats AI_INVALID as "refused before dispatch". Only a real
// validation verdict may use it; anything unclassified stays unconfirmed.
func TestCompanionFailureKeepsUnclassifiedErrorsApartFromRefusals(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, test := range []struct {
		err    error
		status int
		code   string
	}{
		{aicontrol.ErrInvalid, 422, "AI_INVALID"},
		{fmt.Errorf("%w: body.count", aicontrol.ErrInvalid), 422, "AI_INVALID"},
		{aicontrol.ErrDenied, 403, "AI_DENIED"},
		{aicontrol.ErrBusy, 429, "AI_BUSY"},
		{aicontrol.ErrUncertain, 409, "AI_RESULT_UNCERTAIN"},
		{fmt.Errorf("%w: %w", aicontrol.ErrUncertain, aicontrol.ErrInvalid), 409, "AI_RESULT_UNCERTAIN"},
		{errors.New("database is locked"), 500, "AI_FAILED"},
		{context.DeadlineExceeded, 500, "AI_FAILED"},
	} {
		out := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(out)
		c.Request = httptest.NewRequest("POST", "/api/v2/bot/gateway", nil)
		companionFailure(c, test.err)
		var reply struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		if json.Unmarshal(out.Body.Bytes(), &reply) != nil || out.Code != test.status || reply.Error.Code != test.code {
			t.Fatalf("%v: got %d %s, want %d %s", test.err, out.Code, out.Body, test.status, test.code)
		}
	}
}
