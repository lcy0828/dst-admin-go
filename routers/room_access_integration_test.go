package routers

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"dont/internal/apicontract"
	"dont/internal/roomcheck"
	"dont/internal/rooms"
	"dont/internal/roomshare"
	"dont/models"
	"dont/pkg/setting"
	"github.com/google/jsonschema-go/jsonschema"
	"github.com/google/uuid"
)

// Use the production middleware, a private database, fake game executable
// and isolated config tree. Never write a test signing key to the operator's config.
func TestRoomReadinessAndShareHTTP(t *testing.T) {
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
	const dir = "private-test-directory"
	files := map[string]string{
		"cluster.ini":             "[NETWORK]\ncluster_name = Summer Club\\\ncluster_password = private-test-password\ncluster_description = private-test-description\n[GAMEPLAY]\nmax_players = 12\n",
		"Master/server.ini":       "[SHARD]\nis_master = true\nid = 1\n[NETWORK]\nserver_port = 10999\n",
		"Master/modoverrides.lua": "return {}\n",
	}
	for name, content := range files {
		path := filepath.Join(saves, dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	app, err := initApplicationConfig(false, false, config)
	if err != nil {
		t.Fatal(err)
	}
	router := app.Router()
	setup := request(router, http.MethodPost, "/api/v2/auth/setup", map[string]string{"username": "test-admin", "password": "Synthetic!9" + uuid.NewString()}, nil, "")
	var session struct {
		Data struct {
			CSRF string `json:"csrfToken"`
		}
	}
	if setup.Code != 201 || json.Unmarshal(setup.Body.Bytes(), &session) != nil || session.Data.CSRF == "" || len(setup.Result().Cookies()) == 0 {
		t.Fatalf("session HTTP %d", setup.Code)
	}
	cookie := setup.Result().Cookies()[0]
	catalog, err := apicontract.Default()
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"getRoomShare", "saveRoomShare", "revokeRoomShare", "visitRoomShare", "createRoomCheckInvitation", "checkRoomReadiness"} {
		op, ok := catalog.Operation(id)
		if !ok || op.Callable() != (id == "checkRoomReadiness") {
			t.Fatalf("unexpected tool access %s", id)
		}
	}
	call := func(method, path string, body any, loggedIn bool, expected int, opID string, out any) {
		t.Helper()
		var buf bytes.Buffer
		if body != nil {
			if err := json.NewEncoder(&buf).Encode(body); err != nil {
				t.Fatal(err)
			}
		}
		req := httptest.NewRequest(method, path, &buf)
		req.Header.Set("Content-Type", "application/json")
		if loggedIn {
			req.AddCookie(cookie)
			req.Header.Set("X-CSRF-Token", session.Data.CSRF)
			req.Header.Set("Idempotency-Key", uuid.NewString())
			req.Header.Set("X-DST-Runtime-Target", "agent:test")
		}
		res := httptest.NewRecorder()
		router.ServeHTTP(res, req)
		if res.Code != expected {
			t.Fatalf("%s %s HTTP %d, expected %d", method, path, res.Code, expected)
		}
		if expected != 200 {
			return
		}
		if res.Header().Get("Cache-Control") != "no-store" {
			t.Fatal("sensitive response can be cached")
		}
		if !loggedIn && (res.Header().Get("Referrer-Policy") != "no-referrer" || len(res.Result().Cookies()) > 0) {
			t.Fatal("public visit carries an identity")
		}
		var envelope struct {
			Data json.RawMessage `json:"data"`
		}
		if json.Unmarshal(res.Body.Bytes(), &envelope) != nil || json.Unmarshal(envelope.Data, out) != nil {
			t.Fatalf("invalid response for %s", opID)
		}
		if !loggedIn || opID == "checkRoomReadiness" {
			for _, secret := range []string{dir, "private-test-password", "private-test-description", "cluster_key", "cluster_token", "KU_"} {
				if strings.Contains(string(envelope.Data), secret) {
					t.Fatal("private data in response")
				}
			}
		}
		op, ok := catalog.Operation(opID)
		if !ok {
			t.Fatal(opID)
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
		validator, err := schema.Resolve(nil)
		if err != nil {
			t.Fatal(err)
		}
		var result any
		if err := json.Unmarshal(envelope.Data, &result); err != nil {
			t.Fatal(err)
		}
		if err := validator.Validate(result); err != nil {
			t.Fatalf("%s schema mismatch: %v", opID, err)
		}
	}
	base := "/api/v2/rooms/" + rooms.EncodeID(dir)
	share, check, visit := base+"/share", base+"/start-check", "/api/v2/public/room-share"
	call("GET", share, nil, false, 401, "", nil)
	call("GET", check, nil, false, 401, "", nil)
	call("POST", check+"/invitation", map[string]any{}, false, 401, "", nil)
	if res := request(router, "PUT", share, map[string]any{}, cookie, ""); res.Code != 403 {
		t.Fatal("missing CSRF accepted")
	}
	var report roomcheck.Report
	call("GET", check, nil, true, 200, "checkRoomReadiness", &report)
	if len(report.Checks) < 2 || report.Checks[len(report.Checks)-1].Code != "external" {
		t.Fatal("missing readiness checks")
	}
	var challenge roomcheck.Invitation
	call("POST", check+"/invitation", map[string]any{}, true, 200, "createRoomCheckInvitation", &challenge)
	if !strings.HasPrefix(challenge.Code, "DST-") {
		t.Fatal("missing challenge")
	}
	// Simulate only the game's append, then follow the real local Runtime,
	// log parser and room check path. No player or challenge is in the result.
	chatPath := filepath.Join(saves, dir, "Master", "server_chat_log.txt")
	if err := os.WriteFile(chatPath, []byte("[00:01:15]: [Say] (KU_TEST) TestGuest: "+challenge.Code+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	call("GET", check, nil, true, 200, "checkRoomReadiness", &report)
	last := report.Checks[len(report.Checks)-1]
	rawReport, _ := json.Marshal(report)
	if last.Code != "external" || last.AttemptID == "" || last.AttemptID != challenge.AttemptID || last.Status != roomcheck.Pass || last.ObservedAt == nil || bytes.Contains(rawReport, []byte(challenge.Code)) || bytes.Contains(rawReport, []byte("TestGuest")) {
		t.Fatalf("missing or unsafe receipt: %s", last.Status)
	}
	call("POST", check+"/invitation", map[string]any{"host": "external.invalid"}, true, 400, "", nil)
	var settings roomshare.Settings
	call("GET", share, nil, true, 200, "getRoomShare", &settings)
	if settings.Active || settings.Revision == "" || settings.ReadOnly {
		t.Fatal("unexpected initial state")
	}
	body := map[string]any{"revision": settings.Revision, "rotate": false, "validHours": 24, "announcement": "hello", "rules": "be kind", "maintenance": ""}
	call("PUT", share, body, true, 200, "saveRoomShare", &settings)
	if !settings.Active || len(settings.Token) != 43 {
		t.Fatal("link not active")
	}
	call("PUT", share, body, true, 409, "", nil)
	key := map[string]string{"token": settings.Token}
	var public roomshare.Public
	call("POST", visit, key, false, 200, "visitRoomShare", &public)
	if public.Name != "Summer Club\\" || public.PasswordProtected == nil || !*public.PasswordProtected || public.MaxPlayers != 12 || public.Host != "" || public.Port != 0 {
		t.Fatal("wrong public fields")
	}
	call("POST", visit, map[string]string{"token": settings.Token, "roomId": "another"}, false, 404, "", nil)
	call("POST", visit+"?token=invalid", key, false, 404, "", nil)
	call("POST", visit, map[string]string{"token": strings.Repeat("a", 43)}, false, 404, "", nil)
	call("POST", visit, map[string]string{"token": strings.Repeat("a", 2048)}, false, 404, "", nil)
	body["revision"] = settings.Revision
	body["rotate"] = true
	call("PUT", share, body, true, 200, "saveRoomShare", &settings)
	call("POST", visit, key, false, 404, "", nil)
	key["token"] = settings.Token
	call("POST", visit, key, false, 200, "visitRoomShare", &public)
	call("DELETE", share, map[string]string{"revision": settings.Revision}, true, 200, "revokeRoomShare", &roomshare.Settings{})
	call("POST", visit, key, false, 404, "", nil)
	// Same database and signing key, now managed by another controller.
	// Public access must still be revocable from the panel that issued it.
	call("GET", share, nil, true, 200, "getRoomShare", &settings)
	body["revision"] = settings.Revision
	call("PUT", share, body, true, 200, "saveRoomShare", &settings)
	key["token"] = settings.Token
	if err := app.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DST_ADMIN_FLEET_CONTROLLER_ENABLED", "false")
	t.Setenv("DST_ADMIN_FLEET_MEMBER_ENABLED", "true")
	t.Setenv("DST_ADMIN_FLEET_CONTROLLER_URL", "wss://controller.example/agent")
	t.Setenv("DST_ADMIN_FLEET_MEMBER_KEY", base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{'x'}, 32)))
	t.Setenv("DST_ADMIN_FLEET_STATE_PATH", filepath.Join(root, "member"))
	member, err := initApplicationConfig(false, false, config)
	if err != nil {
		t.Fatal(err)
	}
	defer member.Close(t.Context())
	router = member.Router()
	settings = roomshare.Settings{}
	call("GET", share, nil, true, 200, "getRoomShare", &settings)
	if !settings.ReadOnly || !settings.Active || key["token"] != settings.Token {
		t.Fatal("member must let the owner revoke an existing local link")
	}
	report = roomcheck.Report{}
	call("GET", check, nil, true, 200, "checkRoomReadiness", &report)
	if last := report.Checks[len(report.Checks)-1]; last.Code != "external" || last.Reason != "member_read_only" || last.AttemptID != "" {
		t.Fatal("offered a trial on a managed member")
	}
	call("POST", visit, key, false, 200, "visitRoomShare", &public)
	call("POST", check+"/invitation", map[string]any{}, true, 423, "", nil)
	call("PUT", share, body, true, 423, "", nil)
	revoke := map[string]string{"revision": settings.Revision}
	call("DELETE", share, revoke, false, 401, "", nil)
	if res := request(router, "DELETE", share, revoke, cookie, ""); res.Code != 403 {
		t.Fatal("missing CSRF on member revoke accepted")
	}
	var revoked roomshare.Settings
	call("DELETE", share, revoke, true, 200, "revokeRoomShare", &revoked)
	if !revoked.ReadOnly || revoked.Active || revoked.Token != "" {
		t.Fatal("incorrect member revocation response")
	}
	call("POST", visit, key, false, 404, "", nil)
	for name, content := range files {
		data, err := os.ReadFile(filepath.Join(saves, dir, name))
		if err != nil || string(data) != content {
			t.Fatalf("changed %s", name)
		}
	}
}
