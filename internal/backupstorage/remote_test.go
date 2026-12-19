package backupstorage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestRemoteRoundTrip(t *testing.T) {
	for _, kind := range []string{"webdav", "s3"} {
		t.Run(kind, func(t *testing.T) {
			name := uuid.NewString() + ".age"
			payload := strings.Repeat("encrypted", 50000)
			cfg := webdav("")
			base := "/dav/user folder/"
			if kind == "s3" {
				cfg = s3("")
				base = "/test-bucket/"
			}
			cfg.Prefix = "归档/room one/"
			var sent atomic.Bool
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != base+cfg.Prefix+name || r.URL.RawQuery != "" || strings.Contains(r.RequestURI, cfg.Secret) {
					t.Errorf("unexpected target %s", r.RequestURI)
				}
				b, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
				}
				if kind == "webdav" {
					username, password, ok := r.BasicAuth()
					if !ok || username != cfg.Username || password != cfg.Secret {
						t.Error("incorrect Basic authorization")
					}
				} else {
					auth := r.Header.Get("Authorization")
					if !strings.HasPrefix(auth, "AWS4-HMAC-SHA256 Credential=test-key/") ||
						!strings.Contains(auth, "/us-east-1/s3/aws4_request") || !strings.Contains(auth, "Signature=") ||
						strings.Contains(auth, cfg.Secret) || r.Header.Get("X-Amz-Content-Sha256") != fmt.Sprintf("%x", sha256.Sum256(b)) {
						t.Error("missing or invalid S3 signature fields")
					}
				}
				switch r.Method {
				case http.MethodPut:
					if r.ContentLength != int64(len(payload)) || string(b) != payload || r.Header.Get("If-None-Match") != "*" {
						t.Error("incorrect upload")
					}
					sent.Store(true)
					w.WriteHeader(http.StatusCreated)
				case http.MethodGet:
					if !sent.Load() {
						t.Error("missing earlier upload")
					}
					io.WriteString(w, payload)
				default:
					t.Errorf("unexpected method %s", r.Method)
				}
			}))
			defer srv.Close()
			cfg.Endpoint = srv.URL
			if kind == "webdav" {
				cfg.Endpoint += "/dav/user%20folder/"
			}
			if err := Put(t.Context(), cfg, name, sourceFile(t, payload)); err != nil {
				t.Fatal(err)
			}
			var dst bytes.Buffer
			if err := Get(t.Context(), cfg, name, &dst); err != nil || dst.String() != payload {
				t.Fatalf("download: %v / %d", err, dst.Len())
			}
		})
	}
}

func TestCloudProviderVirtualHosting(t *testing.T) {
	name := uuid.NewString() + ".age"
	for _, tc := range []struct{ kind, region, bucket, endpoint, want string }{
		{"cos", "ap-guangzhou", "room-123456", "", "room-123456.cos.ap-guangzhou.myqcloud.com"},
		{"oss", "cn-hangzhou", "room", "", "room.oss-cn-hangzhou.aliyuncs.com"},
		{"oss", "cn-beijing", "room", "https://oss-cn-beijing-internal.aliyuncs.com", "room.oss-cn-beijing-internal.aliyuncs.com"},
	} {
		cfg := s3(tc.endpoint)
		cfg.Kind, cfg.Region, cfg.Bucket = tc.kind, tc.region, tc.bucket
		if err := Validate(cfg); err != nil {
			t.Fatalf("%s: %v", tc.kind, err)
		}
		req, err := request(t.Context(), cfg, name, nil, 0)
		if err != nil || req.URL.String() != "https://"+tc.want+"/"+name || !strings.Contains(req.Header.Get("Authorization"), "/"+cfg.Region+"/s3/aws4_request") {
			t.Fatalf("invalid %s request: %v", tc.kind, err)
		}
		cfg.Endpoint = "https://another.example"
		if Validate(cfg) != ErrInvalid {
			t.Fatal("provider endpoint substitution allowed")
		}
	}
	cfg := s3("")
	cfg.Kind, cfg.Region = "oss", strings.Repeat("x", 60)
	if Validate(cfg) != ErrInvalid {
		t.Fatal("generated OSS hostname exceeds DNS label limit")
	}
}

func TestNoRedirectsOrCredentialLeaks(t *testing.T) {
	var redirected atomic.Bool
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirected.Store(true)
	}))
	defer target.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer srv.Close()
	cfg := webdav(srv.URL)
	name := uuid.NewString() + ".age"
	if err := Put(t.Context(), cfg, name, sourceFile(t, "content")); err != ErrUnavailable {
		t.Errorf("redirect on PUT: %v", err)
	}
	if err := Get(t.Context(), cfg, name, io.Discard); err != ErrUnavailable {
		t.Errorf("redirect on GET: %v", err)
	}
	if redirected.Load() {
		t.Fatal("redirect followed")
	}
}

func TestRemoteFailuresAreSafe(t *testing.T) {
	name := uuid.NewString() + ".age"
	for _, tc := range []struct {
		status int
		length int64
		want   error
	}{
		{401, 0, ErrPermission}, {403, 0, ErrPermission}, {404, 0, ErrNotFound},
		{412, 0, ErrConflict}, {413, 0, ErrTooLarge}, {507, 0, ErrNoSpace},
		{202, 0, ErrUnavailable}, {207, 0, ErrUnavailable}, {206, 0, ErrIncomplete},
		{200, 1000, ErrIncomplete}, {200, maxArchive + 1, ErrTooLarge},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if tc.length > 0 {
				w.Header().Set("Content-Length", strconv.FormatInt(tc.length, 10))
			}
			w.WriteHeader(tc.status)
			io.WriteString(w, "sensitive upstream details")
		}))
		cfg := webdav(srv.URL)
		if err := Get(t.Context(), cfg, name, io.Discard); err != tc.want {
			t.Errorf("%d: got %v, want %v", tc.status, err, tc.want)
		}
		srv.Close()
	}
}

func TestRemoteTransferCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		w.(http.Flusher).Flush()
		cancel()
		select {
		case <-r.Context().Done():
		case <-time.After(3 * time.Second):
			t.Error("request remained active after cancellation")
		}
	}))
	defer srv.Close()
	if err := Get(ctx, webdav(srv.URL), uuid.NewString()+".age", io.Discard); err != context.Canceled {
		t.Errorf("canceled transfer: %v", err)
	}
}

func TestEarlySuccessfulResponseCannotConfirmIncompleteUpload(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Connection", "close")
		w.WriteHeader(http.StatusCreated)
		w.(http.Flusher).Flush()
	}))
	defer srv.Close()
	file := sourceFile(t, "partial")
	if err := file.Truncate(32 << 20); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := Put(ctx, webdav(srv.URL), uuid.NewString()+".age", file); err == nil {
		t.Fatal("server replied before receiving the entire file")
	}
}

func TestStorageConnectionTimesOutOnIdleReadOrWrite(t *testing.T) {
	for _, operation := range []string{"read", "write"} {
		t.Run(operation, func(t *testing.T) {
			left, right := net.Pipe()
			defer left.Close()
			defer right.Close()
			c := &storageConn{Conn: left, idle: 20 * time.Millisecond}
			done := make(chan error, 1)
			go func() {
				var err error
				if operation == "read" {
					_, err = c.Read(make([]byte, 1))
				} else {
					_, err = c.Write([]byte("data"))
				}
				done <- err
			}()
			select {
			case err := <-done:
				if safeError(err) != context.DeadlineExceeded {
					t.Fatalf("idle operation returned %v", err)
				}
			case <-time.After(time.Second):
				t.Fatal("idle operation still blocked")
			}
		})
	}
}
