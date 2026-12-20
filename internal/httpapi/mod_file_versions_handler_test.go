package httpapi

import (
	"archive/zip"
	"bytes"
	"context"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"dont/internal/agents"
	"dont/internal/moddistribution"
	"dont/shared"
	"github.com/gin-gonic/gin"
)

type versionHandlerFixture struct {
	modInstallationUpdaterFixture
	root string
}

func (f *versionHandlerFixture) ModUploadDirectory() string { return f.root }
func (f *versionHandlerFixture) InstallationModVersions(ctx context.Context, target, installation, id string) (shared.ModFileVersions, error) {
	if target != "local" || installation != "primary" {
		return shared.ModFileVersions{}, agents.ErrUnsupportedAction
	}
	return moddistribution.ListFileVersions(ctx, moddistribution.TrustedInstallation{ServerPath: f.root}, id)
}
func (f *versionHandlerFixture) ApplyInstallationModVersion(ctx context.Context, target, installation, id, expected, revision string, archive io.ReaderAt, size int64) (shared.ModFileVersions, error) {
	if target != "local" || installation != "primary" {
		return shared.ModFileVersions{}, agents.ErrUnsupportedAction
	}
	return moddistribution.ApplyFileVersion(ctx, moddistribution.TrustedInstallation{ServerPath: f.root}, id, expected, revision, archive, size)
}

func TestModFileVersionHTTP(t *testing.T) {
	gin.SetMode(gin.TestMode)
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = filepath.WalkDir(root, func(path string, d os.DirEntry, e error) error {
			if e == nil && d.IsDir() {
				_ = os.Chmod(path, 0700)
			}
			return nil
		})
	})
	handler := NewModHandler(modHandlerService{}, nil)
	handler.ConfigureInstallationUpdater(&versionHandlerFixture{root: root})
	router := gin.New()
	handler.Register(router.Group("/api/v2"))
	base := "/api/v2/runtime-targets/local/installations/primary/mods/local%3Aexample"
	r := performJSON(router, http.MethodGet, base+"/versions", nil, nil, "")
	assertStatus(t, r, 200)
	if responseData(t, r)["currentRevision"] != "missing" {
		t.Fatal(r.Body.String())
	}
	upload := func(expected, version string) *httptest.ResponseRecorder {
		t.Helper()
		var body bytes.Buffer
		form := multipart.NewWriter(&body)
		file, err := form.CreateFormFile("file", "test.zip")
		if err != nil {
			t.Fatal(err)
		}
		writer := zip.NewWriter(file)
		manifest, _ := writer.Create("modinfo.lua")
		_, _ = manifest.Write([]byte("version='" + version + "'"))
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}
		if err := form.WriteField("expectedRevision", expected); err != nil {
			t.Fatal(err)
		}
		if err := form.Close(); err != nil {
			t.Fatal(err)
		}
		request := httptest.NewRequest(http.MethodPost, base+"/actions/upload", &body)
		request.Header.Set("Content-Type", form.FormDataContentType())
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		return response
	}
	assertAPIError(t, upload("", "one"), 400, "MOD_FILE_INVALID")
	first := upload("missing", "one")
	assertStatus(t, first, 200)
	revision := responseData(t, first)["currentRevision"].(string)
	assertAPIError(t, upload("missing", "two"), 409, "MOD_FILE_CHANGED")
	second := upload(revision, "two")
	assertStatus(t, second, 200)
	restore := map[string]any{"expectedRevision": responseData(t, second)["currentRevision"], "revision": revision, "path": "/tmp"}
	assertAPIError(t, performJSON(router, http.MethodPost, base+"/actions/restore-version", restore, nil, ""), 400, "MOD_FILE_INVALID")
	delete(restore, "path")
	back := performJSON(router, http.MethodPost, base+"/actions/restore-version", restore, nil, "")
	assertStatus(t, back, 200)
	if responseData(t, back)["currentVersion"] != "one" {
		t.Fatal(back.Body.String())
	}
	assertAPIError(t, performJSON(router, http.MethodGet, "/api/v2/runtime-targets/agent:old/installations/primary/mods/123/versions", nil, nil, ""), 503, "MOD_FILE_VERSIONS_UNAVAILABLE")
}
