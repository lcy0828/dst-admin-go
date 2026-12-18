package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"dont/internal/aicontrol"
	"dont/internal/apicontract"
	"dont/internal/roomprotection"
	"dont/internal/rooms"

	"github.com/gin-gonic/gin"
	"github.com/google/jsonschema-go/jsonschema"
	"github.com/jinzhu/gorm"
)

const protectionPath = "/api/v2/rooms/example/runtime-protection"

type protectionStub struct {
	settings roomprotection.Settings
	err      error
	writes   int
}

func (s *protectionStub) Get(id string) (roomprotection.View, error) {
	return roomprotection.View{
		RoomID: id, SettingsRevision: "initial", Settings: s.settings,
		Worlds: []roomprotection.World{}, AlertsActive: []roomprotection.Alert{},
	}, s.err
}

func (s *protectionStub) Update(id string, settings roomprotection.Settings, expected string) (roomprotection.View, error) {
	if expected != "initial" {
		return roomprotection.View{}, roomprotection.ErrSettingsChanged
	}
	s.writes++
	s.settings = settings
	return s.Get(id)
}

func TestRuntimeProtectionRoundTripAndRoomErrors(t *testing.T) {
	s := &protectionStub{}
	router := gin.New()
	NewRuntimeProtectionHandler(s).Register(router.Group("/api/v2"))
	for _, settings := range []roomprotection.Settings{
		{AutoRecover: true, Alerts: true}, {RestoreOnBoot: true}, {},
	} {
		for _, method := range []string{http.MethodPut, http.MethodGet} {
			var body any
			if method == http.MethodPut {
				body = struct {
					roomprotection.Settings
					Revision string `json:"settingsRevision"`
				}{settings, "initial"}
			}
			response := performJSON(router, method, protectionPath, body, nil, "")
			assertStatus(t, response, http.StatusOK)
			data := responseData(t, response)
			if response.Header().Get("Cache-Control") != "no-store" ||
				data["roomId"] != "example" || data["autoRecover"] != settings.AutoRecover ||
				data["restoreOnBoot"] != settings.RestoreOnBoot || data["alerts"] != settings.Alerts ||
				data["alertsActive"] == nil || data["worlds"] == nil {
				t.Fatalf("%s invalid view: %s", method, response.Body)
			}
		}
	}
	if s.writes != 3 {
		t.Fatalf("unexpected writes: %d", s.writes)
	}
	body := map[string]any{"settingsRevision": "stale", "autoRecover": true, "restoreOnBoot": false, "alerts": false}
	response := performJSON(router, http.MethodPut, protectionPath, body, nil, "")
	assertStatus(t, response, http.StatusConflict)
	if !strings.Contains(response.Body.String(), "PROTECTION_SETTINGS_CHANGED") || s.writes != 3 {
		t.Fatalf("stale write: %s", response.Body)
	}
	body["settingsRevision"] = "initial"
	s.err = rooms.ErrRoomNotFound
	assertStatus(t, performJSON(router, http.MethodGet, protectionPath, nil, nil, ""), http.StatusNotFound)
	s.err = rooms.ErrRoomNotManaged
	assertStatus(t, performJSON(router, http.MethodPut, protectionPath, body, nil, ""), http.StatusConflict)
}

func TestRuntimeProtectionRejectsAmbiguousSettingsBeforeWrite(t *testing.T) {
	s := &protectionStub{}
	router := gin.New()
	NewRuntimeProtectionHandler(s).Register(router.Group("/api/v2"))
	const valid = `{"settingsRevision":"initial","autoRecover":true,"restoreOnBoot":false,"alerts":true}`
	for _, body := range []string{
		"", "null", "{}", "[]", strings.Replace(valid, `"settingsRevision":"initial",`, "", 1),
		strings.Replace(valid, "initial", "", 1),
		strings.Replace(valid, "initial", strings.Repeat("x", 65), 1),
		valid + "{}", valid + "x", valid + strings.Repeat(" ", 4096),
		`{"settingsRevision":"initial","autoRecover":false,"alerts":false}`,
		`{"settingsRevision":"initial","autoRecover":false,"restoreOnBoot":true,"alerts":null}`,
		`{"settingsRevision":"initial","autoRecover":"false","restoreOnBoot":true,"alerts":true}`,
		`{"settingsRevision":"initial","autoRecover":false,"restoreOnBoot":1,"alerts":true}`,
		`{"settingsRevision":"initial","AutoRecover":false,"restoreOnBoot":true,"alerts":true}`,
		`{"settingsRevision":"initial","autoRecover":false,"restoreOnBoot":true,"alerts":true,"readOnly":true}`,
		`{"settingsRevision":"initial","autoRecover":false,"restoreOnBoot":true,"alerts":true,"alerts":false}`,
	} {
		req := httptest.NewRequest(http.MethodPut, protectionPath, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		if w.Code != http.StatusBadRequest || s.writes != 0 {
			t.Fatalf("accepted %q: %d, writes=%d", body, w.Code, s.writes)
		}
	}
}

func TestRuntimeProtectionOpenAPIMatchesSerializedStatus(t *testing.T) {
	catalog, err := apicontract.Default()
	if err != nil {
		t.Fatal(err)
	}
	incident := time.Now().UTC()
	next := incident.Add(time.Minute)
	view := roomprotection.View{
		RoomID: "example", SettingsRevision: "initial", Settings: roomprotection.Settings{AutoRecover: true, Alerts: true},
		Worlds: []roomprotection.World{
			{WorldID: "forest", WorldName: "Master", State: "watching"},
			{WorldID: "caves", WorldName: "Caves", State: "pending", Attempts: 1,
				LastIncidentAt: &incident, NextAttemptAt: &next, Reason: "start_failed",
				Message: "等待重试", FirstError: "synthetic error"},
		},
		AlertsActive: []roomprotection.Alert{{Code: "backup_missed", Message: "备份逾期", Since: incident}},
	}
	encoded, err := json.Marshal(view)
	if err != nil {
		t.Fatal(err)
	}
	var data any
	if err := json.Unmarshal(encoded, &data); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"getRoomRuntimeProtection", "updateRoomRuntimeProtection"} {
		op, ok := catalog.Operation(id)
		if !ok {
			t.Fatal("missing operation", id)
		}
		contract, err := op.ResultSchema()
		if err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(contract.Responses["200"].DataSchema)
		if err != nil {
			t.Fatal(err)
		}
		var schema jsonschema.Schema
		if err := json.Unmarshal(raw, &schema); err != nil {
			t.Fatal(err)
		}
		resolved, err := schema.Resolve(nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := resolved.Validate(data); err != nil {
			t.Fatalf("%s: %v", id, err)
		}
	}
}

func TestRuntimeProtectionRESTRequiresPanelAndRoomAccess(t *testing.T) {
	db, err := gorm.Open("sqlite3", filepath.Join(t.TempDir(), "scope.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	store := aicontrol.NewStore(db, "scope_", t.TempDir())
	if err := store.Migrate(); err != nil {
		t.Fatal(err)
	}
	catalog, err := apicontract.Default()
	if err != nil {
		t.Fatal(err)
	}
	s := &protectionStub{}
	router := gin.New()
	NewRuntimeProtectionHandler(s).Register(router.Group("/api/v2", AITokenScope(store, catalog, nil)))
	for _, profile := range []string{aicontrol.ProfileGameRead, aicontrol.ProfileGameManage, aicontrol.ProfilePanelManage} {
		_, secret, err := store.CreateToken(aicontrol.TokenInput{Name: profile, Days: 1, Profile: profile, RoomIDs: []string{"example"}})
		if err != nil {
			t.Fatal(err)
		}
		for _, room := range []string{"example", "other"} {
			for _, method := range []string{http.MethodGet, http.MethodPut} {
				body := ""
				if method == http.MethodPut {
					body = `{"settingsRevision":"initial","autoRecover":true,"restoreOnBoot":false,"alerts":false}`
				}
				req := httptest.NewRequest(method, "/api/v2/rooms/"+room+"/runtime-protection", strings.NewReader(body))
				req.Header.Set("Authorization", "Bearer "+secret)
				req.Header.Set("Content-Type", "application/json")
				w := httptest.NewRecorder()
				router.ServeHTTP(w, req)
				want := http.StatusForbidden
				if room == "example" && profile == aicontrol.ProfilePanelManage {
					want = http.StatusOK
				}
				assertStatus(t, w, want)
			}
		}
	}
	if s.writes != 1 {
		t.Fatalf("unexpected writes: %d", s.writes)
	}
}
