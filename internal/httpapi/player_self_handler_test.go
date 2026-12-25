package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"dont/internal/aicontrol"
	"dont/internal/authn"
	"dont/internal/chatlogs"
	"dont/internal/playeractivity"
	"dont/internal/players"
	"dont/internal/playerself"
	"dont/internal/rooms"
	"dont/shared"

	"github.com/gin-gonic/gin"
	"github.com/jinzhu/gorm"
)

type selfFixture struct {
	duringRead     func()
	inventoryRoom  string
	inventoryWorld string
	query          playeractivity.Query
	inventory      shared.PlayerInventoryRequest
}

func (f *selfFixture) Room(id string) (rooms.Room, error) {
	return rooms.Room{ID: id, Managed: true, WorldCount: 1}, nil
}
func (f *selfFixture) List(_ context.Context, _ string, filter chatlogs.Filter) (chatlogs.List, error) {
	return chatlogs.List{Items: []chatlogs.Entry{{Content: filter.Query, Kind: chatlogs.KindSay, PlayerID: "KU_SYNTH001", PlayerName: "Demo"}}}, nil
}
func (f *selfFixture) Settings(string) (playeractivity.Settings, error) {
	return playeractivity.Settings{Enabled: true, RetentionDays: 14}, nil
}
func (f *selfFixture) PersonalEvents(room string, q playeractivity.Query) (playeractivity.Page, error) {
	f.query = q
	return playeractivity.Page{Items: []playeractivity.Event{{Kind: "player.death", RoomID: room, UserID: q.UserID, WorldID: rooms.EncodeID("Master"), OccurredAt: time.Now().UTC(), Fields: playeractivity.EventFields{"targetPrefab": "hound"}}}}, nil
}
func (*selfFixture) SyncPassivePlayers(context.Context, string) error { return nil }
func (f *selfFixture) PlayerSnapshot(room, player string) (players.Player, error) {
	if f.duringRead != nil {
		f.duringRead()
	}
	return players.Player{ID: player, RoomID: room, Name: "Demo", NetID: "private-network", SessionID: "private-session"}, nil
}
func (f *selfFixture) Inventory(_ context.Context, room, world string, q shared.PlayerInventoryRequest) (shared.PlayerInventory, error) {
	f.inventory = q
	f.inventoryWorld = world
	if f.inventoryRoom != "" {
		room = f.inventoryRoom
	}
	count := 5.0
	return shared.PlayerInventory{RoomID: room, WorldID: world, PlayerID: q.PlayerID, SourceID: q.SourceID, WorldName: "Master", Source: "save", Status: "complete", Inventory: []shared.InventoryItem{{Prefab: "cutgrass", Count: &count}}}, nil
}

func installPlayerSelfFixture(t *testing.T, db *gorm.DB, ai *aicontrol.Service, v2 *gin.RouterGroup) (string, *selfFixture, *playerself.Service) {
	t.Helper()
	root := t.TempDir()
	const dir = "sample"
	if err := os.Mkdir(filepath.Join(root, dir), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, dir, "cluster.ini"), []byte("[NETWORK]\ncluster_name = Demo\n"), 0600); err != nil {
		t.Fatal(err)
	}
	rs := rooms.NewStore(db, "synthetic_")
	if err := rs.Migrate(); err != nil {
		t.Fatal(err)
	}
	catalog, err := rooms.NewCatalog(root, rs)
	if err != nil {
		t.Fatal(err)
	}
	f := &selfFixture{}
	service, err := playerself.New(db, "synthetic_", f, nil, f)
	if err != nil {
		t.Fatal(err)
	}
	room := rooms.EncodeID(dir)
	if _, err := service.Configure(room, true, true, 0); err != nil {
		t.Fatal(err)
	}
	if ai != nil {
		ai.ConfigurePlayerPrivacy(service.RoomPolicies)
	}
	h := &PlayerSelfHandler{Service: service, Rooms: rooms.NewService(catalog, rs), Players: f, Activity: f}
	h.Register(v2)
	return room, f, service
}

func TestSelfReadRevocationAndSourceIsolation(t *testing.T) {
	db, err := gorm.Open("sqlite3", filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.DB().SetMaxOpenConns(1)
	auth := authn.NewService(db)
	if err = auth.Migrate(); err != nil {
		t.Fatal(err)
	}
	user, _, err := auth.Setup("test-owner", "synthetic-password", "127.0.0.1", "test")
	if err != nil {
		t.Fatal(err)
	}
	router := gin.New()
	v2 := router.Group("/api/v2", func(c *gin.Context) {
		c.Set(authn.ContextAdminKey, user.Admin)
		c.Set(aiScopeKey, aicontrol.Principal{ID: "synthetic-connector", AdminID: user.Admin.ID, Profile: aicontrol.ProfilePanelManage})
	}, NewIdempotencyStore(time.Minute, 10).Middleware())
	room, source, service := installPlayerSelfFixture(t, db, nil, v2)
	id := []string{"test-qq", "test-bot", "test-group", "demo-user"}
	call := func(action string, extra gin.H, asModel bool, status int) []byte {
		t.Helper()
		data := gin.H{"identity": id, "action": action}
		for k, v := range extra {
			data[k] = v
		}
		raw, _ := json.Marshal(data)
		req := httptest.NewRequest("POST", "/api/v2/rooms/"+room+"/bot/player-self", bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", "test-reused-key")
		if asModel {
			req = req.WithContext(aicontrol.WithModelChannel(req.Context()))
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		if w.Code != status || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("unexpected %s result %d want %d", action, w.Code, status)
		}
		return w.Body.Bytes()
	}
	call("challenge", nil, true, 403)
	call("challenge", nil, false, 200)
	var result struct{ Data playerself.Binding }
	if err := json.Unmarshal(call("verify", nil, false, 200), &result); err != nil {
		t.Fatal(err)
	}
	if b := call("profile", nil, false, 200); bytes.Contains(b, []byte("private-")) || !bytes.Contains(b, []byte("Demo")) {
		t.Fatal("profile not scoped")
	}
	call("inventory", gin.H{"playerId": "KU_OTHER"}, false, 422)
	save := strings.Repeat("a", 64)
	caves := rooms.EncodeID("Caves")
	call("inventory", gin.H{"sourceId": save}, false, 422)
	call("inventory", gin.H{"worldId": caves}, false, 422)
	call("inventory", gin.H{"sourceId": save, "worldId": caves}, false, 200)
	if source.inventory.Source != "save" || source.inventory.PlayerID != "KU_SYNTH001" || source.inventoryWorld != caves || source.inventory.SourceID != save {
		t.Fatal("save selection lost")
	}
	source.inventoryRoom = "unrelated"
	if b := call("inventory", nil, false, 503); bytes.Contains(b, []byte("cutgrass")) {
		t.Fatal("unrelated inventory returned")
	}
	call("deaths", gin.H{"days": 2}, false, 200)
	if q := source.query; q.Kind != "player.death" || q.UserID != "KU_SYNTH001" || q.Limit != 20 || q.To.Sub(q.From) != 48*time.Hour {
		t.Fatal("wrong history query", q)
	}
	source.duringRead = func() {
		if err := service.Revoke(room, result.Data.ID); err != nil {
			t.Fatal(err)
		}
	}
	if b := call("profile", nil, false, 409); bytes.Contains(b, []byte("Demo")) {
		t.Fatal("revoked mid-read")
	}
	call("profile", nil, false, 409)
}

func TestPrivateOnlineListContainsOnlyFreshPublicObservations(t *testing.T) {
	data := onlineSummary(players.List{Items: []players.Player{
		{ID: "KU_DEMO", Name: "Demo", Online: true, PresenceStatus: players.FreshnessLive, WorldName: "hidden-world", SessionID: "hidden-session", NetID: "hidden-net", BanReason: "hidden-ban", Age: 89},
		{Name: "hidden-stale", Online: true, PresenceStatus: players.FreshnessStale},
		{Name: "hidden-old", Online: true, Historical: true, PresenceStatus: players.FreshnessLive},
		{Name: "hidden-offline", PresenceStatus: players.FreshnessLive},
	}, Warnings: []string{"hidden-warning"}}, true)
	raw, _ := json.Marshal(data)
	if !bytes.Contains(raw, []byte("Demo")) || bytes.Contains(raw, []byte("hidden")) || bytes.Contains(raw, []byte("age")) || len(data["items"].([]gin.H)) != 1 {
		t.Fatal("private fields in online list")
	}
}
