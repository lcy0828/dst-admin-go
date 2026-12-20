package routers

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"dont/internal/modcontrol"
	"dont/internal/rooms"
	"dont/models"
	"github.com/google/uuid"
)

// Exercise the actual control-plane router, local placement and file writer.
// The fixture provides a fake game, no Steam account and no background tasks.
func TestRouterModHistoryRestore(t *testing.T) {
	configureRouterTestEnvironment(t)
	saves := os.Getenv("DST_ADMIN_SAVE_PATH")
	root := filepath.Dir(saves)
	t.Setenv("DST_ADMIN_DATABASE_PATH", filepath.Join(root, "history.db"))
	t.Setenv("DST_ADMIN_AGENT_RELEASE_DIR", filepath.Join(root, "releases"))
	// Other router tests use a process-wide in-memory connection. Open a
	// fresh database under this fixture before registering any credentials.
	if err := models.CloseDB(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := models.CloseDB(); err != nil {
			t.Error(err)
		}
	})

	write := func(path, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	check := func(path, expected string) {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil || string(data) != expected {
			t.Fatalf("unexpected contents of %s: %v", path, err)
		}
	}
	const (
		source  = "PresetSource"
		target  = "PresetTarget"
		desired = "-- preserve source comment\nreturn { [\"workshop-321\"] = { enabled = true, configuration_options = { limit = 5 } } }\n"
		prior   = "return { [\"workshop-321\"] = { enabled = true, configuration_options = { limit = 9 } } }\n"
		manual  = "-- manual edit\nreturn { [\"workshop-321\"] = { enabled = true, configuration_options = { limit = 99 } } }\n"
		cave    = "return {}\n"
	)
	for _, name := range []string{source, target} {
		dir := filepath.Join(saves, name)
		write(filepath.Join(dir, "cluster.ini"), "[NETWORK]\ncluster_name = "+name+"\n")
		write(filepath.Join(dir, "Master", "server.ini"), "[SHARD]\nis_master = true\nid = 1\n")
		write(filepath.Join(dir, "Caves", "server.ini"), "[SHARD]\nis_master = false\nid = 2\n")
		write(filepath.Join(dir, "Caves", "modoverrides.lua"), cave)
	}
	sourceFile := filepath.Join(saves, source, "Master", "modoverrides.lua")
	targetFile := filepath.Join(saves, target, "Master", "modoverrides.lua")
	saveFile := filepath.Join(saves, target, "Master", "save", "session", "fixture")
	write(sourceFile, desired)
	write(targetFile, prior)
	write(saveFile, "unchanged world save")
	router, err := InitRouter()
	if err != nil {
		t.Fatal(err)
	}
	setup := request(router, http.MethodPost, "/api/v2/auth/setup", map[string]string{
		"username": "mod-history-test", "password": "Fixture!9" + uuid.NewString(),
	}, nil, "")
	var session struct {
		Data struct {
			CSRF string `json:"csrfToken"`
		}
	}
	if setup.Code != http.StatusCreated || json.Unmarshal(setup.Body.Bytes(), &session) != nil || session.Data.CSRF == "" || len(setup.Result().Cookies()) == 0 {
		t.Fatalf("could not establish test session (HTTP %d)", setup.Code)
	}
	cookie := setup.Result().Cookies()[0]
	call := func(method, path string, body any, want int, output any) string {
		t.Helper()
		var payload bytes.Buffer
		if body != nil {
			if err := json.NewEncoder(&payload).Encode(body); err != nil {
				t.Fatal(err)
			}
		}
		req := httptest.NewRequest(method, path, &payload)
		req.Host = "dst-admin.test"
		req.AddCookie(cookie)
		if method != http.MethodGet {
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-CSRF-Token", session.Data.CSRF)
			req.Header.Set("Idempotency-Key", uuid.NewString())
		}
		out := httptest.NewRecorder()
		router.ServeHTTP(out, req)
		var response struct {
			Data  json.RawMessage
			Error struct{ Code string }
		}
		if out.Code != want || json.Unmarshal(out.Body.Bytes(), &response) != nil {
			t.Fatalf("%s %s: HTTP %d, expected %d: %s", method, path, out.Code, want, out.Body)
		}
		if output != nil {
			if err := json.Unmarshal(response.Data, output); err != nil {
				t.Fatalf("%s: %v", path, err)
			}
		}
		return response.Error.Code
	}

	sourcePath := "/api/v2/rooms/" + rooms.EncodeID(source)
	historyPath := "/api/v2/rooms/" + rooms.EncodeID(target) + "/mod-history"
	if out := request(router, "GET", historyPath, nil, nil, ""); out.Code != http.StatusUnauthorized {
		t.Fatalf("history exposed without session: HTTP %d", out.Code)
	}
	presetInput := map[string]string{"name": "Fixture preset"}
	if out := request(router, "POST", sourcePath+"/mod-presets", presetInput, cookie, ""); out.Code != http.StatusForbidden {
		t.Fatalf("preset accepted without CSRF: HTTP %d", out.Code)
	}
	var preset modcontrol.HistoryEntry
	call("POST", sourcePath+"/mod-presets", presetInput, 200, &preset)
	if preset.ID == "" || preset.Kind != "preset" || len(preset.Worlds) != 2 {
		t.Fatalf("incomplete preset: %+v", preset)
	}
	master := rooms.EncodeID("Master")
	mapping := map[string]string{master: master}
	preview := func(entryID string) modcontrol.RestoreRequest {
		t.Helper()
		var value modcontrol.RestorePreview
		call("POST", historyPath+"/"+entryID+"/preview", map[string]any{"worldMapping": mapping}, 200, &value)
		if value.TopologyRevision == "" || value.Revisions[master] == "" || len(value.Worlds) != 1 || !value.Worlds[0].Changed || value.Worlds[0].WorldID != master ||
			len(value.Worlds[0].Changes) != 1 || !slices.Equal(value.Worlds[0].Changes[0].ChangedKeys, []string{"limit"}) {
			t.Fatalf("incomplete restore comparison: %+v", value)
		}
		return modcontrol.RestoreRequest{WorldMapping: mapping, ExpectedTopologyRevision: value.TopologyRevision, ExpectedRevisions: value.Revisions}
	}
	apply := func(entryID string, input modcontrol.RestoreRequest) {
		t.Helper()
		var result modcontrol.RestoreResult
		call("POST", historyPath+"/"+entryID+"/actions/apply", input, 200, &result)
		if result.PublishedTargets != 1 || result.RestoredFiles != 0 {
			t.Fatalf("wrong scope: %+v", result)
		}
	}

	stale := preview(preset.ID)
	check(targetFile, prior)
	write(targetFile, manual)
	if code := call("POST", historyPath+"/"+preset.ID+"/actions/apply", stale, 409, nil); code != "CONFIG_REVISION_CONFLICT" {
		t.Fatalf("manual edit conflict returned %q", code)
	}
	check(targetFile, manual)
	apply(preset.ID, preview(preset.ID))
	check(targetFile, desired)

	var list modcontrol.HistoryList
	call("GET", historyPath, nil, 200, &list)
	if len(list.Presets) != 1 || list.Presets[0].ID != preset.ID || len(list.Items) != 1 || list.Items[0].Action != "apply" || list.Items[0].Status != "applied" {
		t.Fatalf("wrong history after preset: %+v", list)
	}
	entry := list.Items[0]
	apply(entry.ID, preview(entry.ID))
	check(targetFile, manual)
	call("DELETE", "/api/v2/mod-presets/"+preset.ID, nil, 200, nil)
	call("GET", historyPath, nil, 200, &list)
	if len(list.Presets) != 0 || len(list.Items) != 2 || list.Items[0].Action != "restore" {
		t.Fatalf("wrong history after restore: %+v", list)
	}
	check(sourceFile, desired)
	check(filepath.Join(saves, target, "Caves", "modoverrides.lua"), cave)
	check(saveFile, "unchanged world save")
}
