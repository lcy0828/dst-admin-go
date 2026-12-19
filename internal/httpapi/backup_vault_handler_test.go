package httpapi

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"dont/internal/aicontrol"
	"dont/internal/authn"
	"dont/internal/backupvault"
	"dont/internal/distributedbackup"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jinzhu/gorm"
	_ "github.com/mattn/go-sqlite3"
)

func TestBackupVaultAuthenticationAndFreshHostDiscovery(t *testing.T) {
	db, err := gorm.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.LogMode(false)
	db.DB().SetMaxOpenConns(1)
	sets := distributedbackup.NewStore(db, "test_")
	if err := sets.Migrate(); err != nil {
		t.Fatal(err)
	}
	vault, err := backupvault.New(db, "test_", t.TempDir(), sets, nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	handler := NewBackupVaultHandler(vault, sets, nil, nil)
	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set(authn.ContextAdminKey, authn.Admin{ID: 1})
		if c.GetHeader("test-session") == "yes" {
			c.Set(authn.ContextSessionKey, "session")
		} else {
			c.Set(aiScopeKey, aicontrol.Principal{Profile: aicontrol.ProfilePanelManage, RoomIDs: []string{"other"}})
		}
		c.Next()
	})
	handler.Register(router.Group("/api/v2"), NewIdempotencyStore(time.Hour, 50).Middleware())
	requestWithKey := func(session bool, method, path, body, key string, expected int) string {
		t.Helper()
		r := httptest.NewRequest(method, "/api/v2"+path, strings.NewReader(body))
		r.Header.Set("Idempotency-Key", key)
		if session {
			r.Header.Set("test-session", "yes")
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		if w.Code != expected {
			t.Fatalf("%s expected=%d got=%d response=%s", path, expected, w.Code, w.Body.String())
		}
		return w.Body.String()
	}
	request := func(session bool, method, path, body string, expected int) string {
		t.Helper()
		return requestWithKey(session, method, path, body, uuid.NewString(), expected)
	}
	request(false, "GET", "/backup-vault", "", 403)
	request(false, "GET", "/backup-vault/room-archives", "", 403)
	request(false, "PUT", "/backup-vault", "{}", 403)
	request(false, "POST", "/backup-vault/actions/import", "{}", 403)
	request(true, "POST", "/backup-vault/actions/snapshot", `{"directory":"/"}`, 400)
	request(true, "POST", "/backup-vault/actions/snapshot", "", 422)
	for _, v := range []string{`{}`, `{"revision":"0","automatic":null}`, `{"automatic":true,"automatic":false}`, `{"automatic":false,"unknown":1}`, `{"automatic":false}{}`} {
		request(true, "PUT", "/backup-vault", v, 400)
	}
	pw := uuid.NewString()
	body := fmt.Sprintf(`{"revision":"0","kind":"local","directory":%q,"password":%q,"automatic":true}`, t.TempDir(), pw)
	key := uuid.NewString()
	saved := requestWithKey(true, "PUT", "/backup-vault", body, key, 200)
	// Same administrator, payload and key, but an API token cannot replay
	// the browser's response or learn about its destination.
	requestWithKey(false, "PUT", "/backup-vault", body, key, 403)
	if replay := requestWithKey(true, "PUT", "/backup-vault", body, key, 200); replay != saved {
		t.Fatal("browser replay did not return its saved result")
	}
	if strings.Contains(saved, pw) || strings.Contains(request(true, "GET", "/backup-vault", "", 200), pw) {
		t.Fatal("settings returned password")
	}
	request(true, "PUT", "/backup-vault", body, 409)
	var newest string
	for i := range 3 {
		now := time.Now().UTC().Add(time.Duration(i) * time.Minute)
		set := distributedbackup.Set{ID: uuid.NewString(), RoomID: "archived", Name: "backup", RoomName: "offline", Kind: "snapshot", ContentKind: "configuration_only", Restorable: i != 2, Status: distributedbackup.StatusVerified, VerifiedAt: &now, CreatedAt: now, UpdatedAt: now}
		if _, err = sets.CreateSet(set, nil); err != nil {
			t.Fatal(err)
		}
		if i == 1 {
			newest = set.ID
		}
	}
	request(true, "GET", "/backup-vault/room-archives?beforeId=invalid", "", 400)
	request(true, "GET", "/backup-vault/room-archives?beforeId="+uuid.NewString(), "", 404)
	data := request(true, "GET", "/backup-vault/room-archives", "", 200)
	var env struct {
		Data struct {
			Items []distributedbackup.RoomArchive `json:"items"`
		} `json:"data"`
	}
	if err = json.Unmarshal([]byte(data), &env); err != nil || len(env.Data.Items) != 1 || env.Data.Items[0].ID != newest {
		t.Fatalf("archived room not recoverable: %s err=%v", data, err)
	}
	request(false, "POST", "/backup-sets/"+newest+"/actions/replicate", "{}", 403)
	request(false, "POST", "/backup-sets/"+newest+"/actions/import", "{}", 403)
}
