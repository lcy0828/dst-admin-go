package backupvault

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func webdavInput() Input {
	return Input{Settings: Settings{Revision: "0", Destination: Destination{Kind: "webdav", Endpoint: "https://storage.example/dav/", Username: "test-account"}},
		Secret: uuid.NewString(), Password: uuid.NewString()}
}

func TestSettingsConfidentialityAndDestinationBinding(t *testing.T) {
	s := newVault(t)
	initial, err := s.View()
	if err != nil || initial.Configured || initial.HasSecret || initial.HasPassword || initial.Revision != "0" {
		t.Fatalf("unexpected initial state: %+v / %v", initial, err)
	}
	input := webdavInput()
	view, err := s.Update(input)
	if err != nil || !view.Configured || !view.HasSecret || !view.HasPassword || view.Revision == input.Revision {
		t.Fatalf("create settings: %v", err)
	}
	encoded, err := json.Marshal(view)
	if err != nil {
		t.Fatal(err)
	}
	var row settingsRow
	if err := s.db.Table(s.settingsTable).First(&row).Error; err != nil {
		t.Fatal(err)
	}
	raw, err := base64.StdEncoding.DecodeString(row.Payload)
	if err != nil || len(raw) < 32 {
		t.Fatal("missing ciphertext")
	}
	for _, secret := range []string{input.Secret, input.Password} {
		if bytes.Contains(encoded, []byte(secret)) || bytes.Contains(raw, []byte(secret)) ||
			strings.Contains(Message(fmt.Errorf("upstream disclosed %s: %w", secret, ErrVerify)), secret) {
			t.Fatal("sensitive value visible outside protected settings")
		}
	}
	key := filepath.Join(s.root, ".vault", "key")
	if info, err := os.Stat(key); err != nil || info.Mode().Perm()&0077 != 0 || info.Size() != 32 {
		t.Fatalf("unsafe key file: %v", err)
	}
	view.Automatic = true
	view, err = s.Update(Input{Settings: view.Settings})
	if err != nil {
		t.Fatal(err)
	}
	current, err := s.settings()
	if err != nil || current.Password != input.Password || current.Secret != input.Secret || !current.Automatic {
		t.Fatal("retaining existing secrets failed")
	}
	changed := view.Settings
	changed.Endpoint = "https://different.example/"
	if _, err := s.Update(Input{Settings: changed}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("reused credentials at another destination: %v", err)
	}
	if err := s.db.Table(s.settingsTable).Where("id = ?", 1).Update("payload", row.Payload).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := s.View(); !errors.Is(err, ErrKey) {
		t.Fatal("previous revision accepted as current")
	}
	if err := os.Remove(key); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Update(input); !errors.Is(err, ErrKey) {
		t.Fatalf("key loss: %v", err)
	}
	if _, err := os.Stat(key); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("replacement key created over configured vault")
	}
	c, err := s.Coverage("example")
	if err != nil || c.LastError != ErrKey.Error() {
		t.Fatalf("key loss hidden: %+v / %v", c, err)
	}
}

func TestUpdateRejectsConcurrentAndStaleTasks(t *testing.T) {
	s := newVault(t)
	view, err := s.Update(localVaultInput(t))
	if err != nil {
		t.Fatal(err)
	}
	previous, err := s.settings()
	if err != nil {
		t.Fatal(err)
	}
	results := make(chan error, 2)
	for i := 0; i < 2; i++ {
		go func() {
			_, err := s.Update(Input{Settings: view.Settings, Password: uuid.NewString()})
			results <- err
		}()
	}
	a, b := <-results, <-results
	if !((a == nil && errors.Is(b, ErrChanged)) || (b == nil && errors.Is(a, ErrChanged))) {
		t.Fatalf("both writes accepted or rejected: %v / %v", a, b)
	}
	err = s.run(t.Context(), previous, func(context.Context) error {
		t.Fatal("stale job started a transfer")
		return nil
	})
	if !errors.Is(err, ErrChanged) {
		t.Fatalf("stale job: %v", err)
	}
}

func TestSettingsRejectUnsafeInput(t *testing.T) {
	s := newVault(t)
	for _, mutate := range []func(*Input){
		func(in *Input) { in.Password = "short" },
		func(in *Input) { in.Password = strings.Repeat("a", 129) },
		func(in *Input) { in.Password = " " + in.Password },
		func(in *Input) { in.Password += "\nextra" },
		func(in *Input) { in.Secret = "" },
		func(in *Input) { in.Secret += "\x00" },
		func(in *Input) { in.Username = "" },
		func(in *Input) { in.Directory = "/unexpected" },
		func(in *Input) { in.TargetID = "not-local" },
		func(in *Input) { in.Endpoint = "https://user:password@other.example/" },
		func(in *Input) { in.Endpoint = "https://storage.example/#token" },
		func(in *Input) { in.Prefix = "../other" },
	} {
		input := webdavInput()
		mutate(&input)
		if _, err := s.Update(input); !errors.Is(err, ErrInvalid) {
			t.Fatalf("unsafe input: %v", err)
		}
	}
	if _, err := os.Lstat(filepath.Join(s.root, ".vault")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("invalid settings created a key")
	}
	if err := os.Symlink(t.TempDir(), filepath.Join(s.root, ".vault")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Update(webdavInput()); !errors.Is(err, ErrKey) {
		t.Fatalf("followed key directory symlink: %v", err)
	}
}

func TestInterruptedCopyIsNotResentOnStartup(t *testing.T) {
	s := newVault(t)
	input := localVaultInput(t)
	if _, err := s.Update(input); err != nil {
		t.Fatal(err)
	}
	item := Record{ID: uuid.NewString(), Kind: "room", Destination: input.identity(), Status: "pending"}
	item.FileName = item.ID + ".age"
	if err := s.db.Table(s.recordsTable).Create(&item).Error; err != nil {
		t.Fatal(err)
	}
	restarted, err := New(s.db, "test_", s.root, s.sets, s.export, s.imports, s.jobs, nil)
	if err != nil {
		t.Fatal(err)
	}
	view, err := restarted.View()
	if err != nil || len(view.Records) != 1 || view.Records[0].Status != "failed" || view.Records[0].Message != ErrInterrupted.Error() {
		t.Fatalf("interrupted job not recorded: %+v / %v", view.Records, err)
	}
	entries, err := os.ReadDir(input.Directory)
	if err != nil || len(entries) != 0 {
		t.Fatalf("unexpected upload: %v / %v", entries, err)
	}
}
