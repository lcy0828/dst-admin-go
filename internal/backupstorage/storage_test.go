package backupstorage

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/google/uuid"
)

func sourceFile(t *testing.T, content string) *os.File {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "input")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	if _, err := io.WriteString(f, content); err != nil {
		t.Fatal(err)
	}
	return f
}

func webdav(url string) Config {
	return Config{Kind: "webdav", Endpoint: url, Username: "test-user", Secret: "test-password"}
}

func s3(url string) Config {
	return Config{Kind: "s3", Endpoint: url, Username: "test-key", Secret: "test-secret", Bucket: "test-bucket", Region: "us-east-1"}
}

func TestValidateStorageTargets(t *testing.T) {
	for _, valid := range []Config{
		{Kind: "local", Directory: t.TempDir() + "/"},
		webdav("https://storage.example/dav/files/user%20name/"),
		webdav("http://[::1]:8080/"),
		s3("http://10.0.0.1:9000"),
		s3("https://objects.example/"),
	} {
		if err := Validate(valid); err != nil {
			t.Fatalf("valid %s: %v", valid.Kind, err)
		}
	}
	for _, raw := range []string{
		"", "https://", "ftp://host/", "http://169.254.169.254/", "http://8.8.8.8",
		"https://0.0.0.0", "https://[fe80::1]", "https://[::ffff:169.254.169.254]",
		"https://host:0", "https://host:600000", "https://user:secret@host", "https://host?secret",
		"https://host/#secret", "https://host/../place", "https://host/dir/%2E%2e/",
		"https://host/%252e%252e/", "https://host/a%2fb", "https://host/%00", "https://host/path//file",
	} {
		if err := Validate(webdav(raw)); !errors.Is(err, ErrInvalid) {
			t.Fatalf("unsafe WebDAV endpoint accepted: %q", raw)
		}
	}
	for _, bad := range []Config{
		{}, {Kind: "local", Directory: "../data"}, {Kind: "local", Directory: "/a/../data"}, {Kind: "local", Directory: "//"},
		{Kind: "local", Directory: t.TempDir(), Secret: "unused"}, s3("https://storage.example/bucket"),
		{Kind: "webdav", Endpoint: "https://dav.example/", Username: "user"},
		{Kind: "webdav", Endpoint: "https://dav.example/", Username: "u:pw", Secret: "pw"},
	} {
		if err := Validate(bad); !errors.Is(err, ErrInvalid) {
			t.Fatalf("unsafe config accepted: %s", bad.Kind)
		}
	}
	for _, prefix := range []string{"..", "a/../b", "/outside", "a//b", "a%2fb", "x\\y", "x\n", "space /path", strings.Repeat("a", 513)} {
		cfg := s3("https://storage.example")
		cfg.Prefix = prefix
		if err := Validate(cfg); !errors.Is(err, ErrInvalid) {
			t.Fatalf("unsafe prefix accepted: %q", prefix)
		}
	}
	for _, addr := range []string{"0.0.0.0", "::", "169.254.169.254", "fe80::1", "224.0.0.1", "ff01::1"} {
		if allowedIP(netip.MustParseAddr(addr), true) {
			t.Errorf("unsafe resolved address: %s", addr)
		}
	}
	if allowedIP(netip.MustParseAddr("203.0.113.5"), false) {
		t.Error("public cleartext address accepted")
	}
}

func TestLocalRoundTripOnlyCompleteObjects(t *testing.T) {
	ctx := t.Context()
	cfg := Config{Kind: "local", Directory: t.TempDir()}
	name := uuid.NewString() + ".age"
	payload := strings.Repeat("encrypted-backup", 20000)
	f := sourceFile(t, payload)
	if err := Put(ctx, cfg, name, f); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(cfg.Directory, name))
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("unexpected permissions: %v / %v", info, err)
	}
	pos, err := f.Seek(0, io.SeekCurrent)
	if err != nil || pos != int64(len(payload)) {
		t.Fatalf("source closed or offset changed: %d / %v", pos, err)
	}
	if err := Put(ctx, cfg, name, sourceFile(t, "another file")); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate: %v", err)
	}
	var dst bytes.Buffer
	if err := Get(ctx, cfg, name, &dst); err != nil || dst.String() != payload {
		t.Fatalf("round trip: %d / %v", dst.Len(), err)
	}
	if err := putLocal(ctx, cfg.Directory, uuid.NewString()+".age", f, int64(len(payload)+1)); !errors.Is(err, ErrIncomplete) {
		t.Fatalf("truncated source: %v", err)
	}
	entries, err := os.ReadDir(cfg.Directory)
	if err != nil || len(entries) != 1 {
		t.Fatalf("partial left on disk: %v / %v", entries, err)
	}
}

func TestLocalRejectsTraversalAndSymlinks(t *testing.T) {
	ctx := t.Context()
	cfg := Config{Kind: "local", Directory: t.TempDir()}
	name := uuid.NewString() + ".age"
	f := sourceFile(t, "encrypted")
	for _, invalid := range []string{"", "data.age", "../" + name, "/" + name, name + "/x", name + ".age", strings.ToUpper(name)} {
		if Put(ctx, cfg, invalid, f) != ErrInvalid || Get(ctx, cfg, invalid, io.Discard) != ErrInvalid {
			t.Fatalf("unsafe name accepted: %q", invalid)
		}
	}
	if err := os.Symlink(f.Name(), filepath.Join(cfg.Directory, name)); err != nil {
		t.Fatal(err)
	}
	if err := Put(ctx, cfg, name, f); !errors.Is(err, ErrConflict) {
		t.Fatalf("symlink overwrite: %v", err)
	}
	if err := Get(ctx, cfg, name, io.Discard); !errors.Is(err, ErrInvalid) {
		t.Fatalf("symlink read: %v", err)
	}
	old := cfg.Directory
	cfg.Directory = filepath.Join(t.TempDir(), "dir")
	if err := Put(ctx, cfg, name, f); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing directory: %v", err)
	}
	if err := os.Symlink(old, cfg.Directory); err != nil {
		t.Fatal(err)
	}
	if err := Put(ctx, cfg, name, f); !errors.Is(err, ErrInvalid) {
		t.Fatalf("symlink directory: %v", err)
	}
}

func TestBoundedCopies(t *testing.T) {
	ctx := t.Context()
	cfg := Config{Kind: "local", Directory: t.TempDir()}
	name := uuid.NewString() + ".age"
	f := sourceFile(t, "data")
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if Put(canceled, cfg, name, f) != context.Canceled || Get(canceled, cfg, name, io.Discard) != context.Canceled {
		t.Fatal("cancellation ignored")
	}
	if err := f.Truncate(maxSinglePut + 1); err != nil {
		t.Fatal(err)
	}
	if err := Put(ctx, s3("https://storage.example"), name, f); err != ErrTooLarge {
		t.Fatalf("oversized upload: %v", err)
	}
	if err := copyObject(ctx, io.Discard, strings.NewReader("1234"), -1, 3); err != ErrTooLarge {
		t.Fatalf("unbounded unknown-length download: %v", err)
	}
	if err := copyObject(ctx, io.Discard, strings.NewReader(""), -1, 3); err != ErrIncomplete {
		t.Fatalf("empty download: %v", err)
	}
	if safeError(&os.PathError{Path: "private-path", Err: syscall.ENOSPC}) != ErrNoSpace ||
		safeError(ErrNoSpace) != ErrNoSpace || safeError(os.ErrPermission) != ErrPermission {
		t.Fatal("storage failures should be safe and actionable")
	}
}
