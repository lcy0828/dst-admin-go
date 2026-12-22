package httpapi

import (
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"

	"dont/internal/aicontrol"
	"dont/internal/apicontract"
	"dont/internal/roomshare"
	"github.com/gin-gonic/gin"
	"github.com/jinzhu/gorm"
)

func TestShareBodyAndVisitorLimit(t *testing.T) {
	for _, input := range []string{`{}`, `null`, `{"token":"x","token":"y"}`, `{"Token":"x"}`, `{"token":null}`, `{"token":"x"}{}`, `{"token":"x","script":"x"}`, `{"token":33}`} {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest("POST", "/", strings.NewReader(input))
		c.Request.Header.Set("Content-Type", "application/json")
		if roomAccessBody(c, 256, &struct {
			Token string `json:"token"`
		}{}, []string{"token"}) {
			t.Fatalf("invalid body accepted %s", input)
		}
	}
	for _, input := range []string{`{"host":""}`, `{"port":0}`, `{"host":"","port":0}`, `{"host":"example.org"}`} {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest("PUT", "/", strings.NewReader(input))
		c.Request.Header.Set("Content-Type", "application/json")
		if roomAccessBody(c, 256, &roomshare.SaveRequest{}, nil, "host", "port") {
			t.Fatal("invalid host or port accepted")
		}
	}
	synctest.Test(t, func(t *testing.T) {
		h := NewRoomAccessHandler(nil, nil, nil, false)
		router := gin.New()
		if err := router.SetTrustedProxies(nil); err != nil {
			t.Fatal(err)
		}
		router.POST("/public", h.Visit)
		for i := range 61 {
			r := httptest.NewRequest("POST", "/public", nil)
			r.Header.Set("X-Forwarded-For", "192.0.2.99")
			w := httptest.NewRecorder()
			router.ServeHTTP(w, r)
			if i < 60 && w.Code != 404 || i == 60 && w.Code != 429 {
				t.Fatalf("limit failed: request %d, HTTP %d", i+1, w.Code)
			}
		}
	})
}

func TestRoomShareManagementIsSessionOnly(t *testing.T) {
	db, err := gorm.Open("sqlite3", filepath.Join(t.TempDir(), "scope.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	store := aicontrol.NewStore(db, "scope_", t.TempDir())
	if err = store.Migrate(); err != nil {
		t.Fatal(err)
	}
	_, key, err := store.CreateToken(aicontrol.TokenInput{Name: "synthetic-panel", Days: 1, Profile: aicontrol.ProfilePanelManage})
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := apicontract.Default()
	if err != nil {
		t.Fatal(err)
	}
	router := gin.New()
	group := router.Group("/api/v2", AITokenScope(store, catalog, nil))
	h := NewRoomAccessHandler(nil, nil, nil, false)
	h.Register(group)
	for method, path := range map[string]string{"GET": "share", "PUT": "share", "DELETE": "share", "POST": "start-check/invitation"} {
		req := httptest.NewRequest(method, "/api/v2/rooms/a/"+path, nil)
		req.Header.Set("Authorization", "Bearer "+key)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		if w.Code != 403 {
			t.Fatalf("panel key reached %s %s: HTTP %d", method, path, w.Code)
		}
	}
}
