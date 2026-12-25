package authn

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jinzhu/gorm"
	"golang.org/x/crypto/bcrypt"
)

func sampleMember() MemberInput {
	return MemberInput{
		Username: "helper", Password: "sample-pw-1",
		Access: Access{Role: RoleModerator, RoomIDs: []string{"A", "AA"}, Permissions: []string{"room.view", "room.start"}},
	}
}

func membersService(t *testing.T) *Service {
	t.Helper()
	s := NewService(openTestDB(t))
	s.bcryptCost = bcrypt.MinCost
	if err := s.Migrate(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Setup("owner", "sample-pw-0", "", ""); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestPrefixedMembersKeepLegacyOwnerAndTokens(t *testing.T) {
	db := openTestDB(t)
	if err := db.Table("qa_auth").CreateTable(&Admin{}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Table("qa_auth").Create(&Admin{ID: 12, Username: "owner", Password: "sample-legacy"}).Error; err != nil {
		t.Fatal(err)
	}
	// Simulate a valid session created before member_revision existed.
	if err := db.Exec(`CREATE TABLE qa_admin_session (
		id INTEGER PRIMARY KEY, token_hash TEXT, csrf_token TEXT, admin_id INTEGER,
		expires_at DATETIME, created_at DATETIME, last_seen_at DATETIME, ip_address TEXT, user_agent TEXT, session_only BOOL)`).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(`INSERT INTO qa_admin_session (token_hash, csrf_token, admin_id, expires_at, created_at, last_seen_at)
		VALUES (?, 'csrf', 12, ?, ?, ?)`, digest("previous"), time.Now().Add(time.Hour), time.Now(), time.Now()).Error; err != nil {
		t.Fatal(err)
	}
	s, err := NewServiceWithTablePrefix(db, "qa_")
	if err != nil {
		t.Fatal(err)
	}
	s.bcryptCost = bcrypt.MinCost
	if err := s.Migrate(); err != nil {
		t.Fatal(err)
	}
	if !db.HasTable("qa_auth_member") || db.HasTable("auth_member") {
		t.Fatal("wrong member prefix")
	}
	input := sampleMember()
	member, err := s.CreateMember(input)
	if err != nil || member.ID <= 12 || member.Revision != 1 {
		t.Fatal(member, err)
	}
	if err := s.Migrate(); err != nil {
		t.Fatal(err)
	}
	for _, id := range []int{0, 12} {
		owner, err := s.AdministratorByID(id)
		if err != nil || !owner.IsOwner() || owner.Access().Role != RoleOwner || owner.ID != 12 {
			t.Fatal("owner changed after upgrade", err)
		}
	}
	if a, err := s.Authenticate("previous"); err != nil || !a.Admin.IsOwner() {
		t.Fatal("old session no longer valid", err)
	}
	if _, err := s.AdministratorByID(1); err != ErrInvalidSession {
		t.Fatal("another identity resolved to initial owner", err)
	}
	var ownerCount int
	if err := db.Table("qa_auth").Count(&ownerCount).Error; err != nil || ownerCount != 1 {
		t.Fatal("old version sees unexpected owners", err)
	}
	result, raw, err := s.LoginWithRemember(input.Username, input.Password, "", "", false)
	if err != nil || !result.Session.SessionOnly || result.Admin.IsOwner() || result.Admin.ID != member.ID || OnboardingFor(result.Admin).Required {
		t.Fatal("bad member login", err)
	}
	if _, err := s.SaveOnboarding(member.ID, "complete"); err == nil {
		t.Fatal("member changed onboarding state")
	}
	reloaded, err := s.Authenticate(raw)
	if err != nil || !reflect.DeepEqual(reloaded.Admin.Access(), input.Access) || reloaded.Admin.IsOwner() {
		t.Fatal("member access changed", err)
	}
	next, err := s.AdministratorByID(member.ID)
	if err != nil || next.IsOwner() || !reflect.DeepEqual(next.Access(), input.Access) {
		t.Fatal("wrong member for token binding", err)
	}
	list, err := s.ListMembers()
	if err != nil || len(list) != 2 || list[0].Role != RoleOwner || !reflect.DeepEqual(list[1], member) {
		t.Fatalf("members: %+v %v", list, err)
	}
	for _, v := range []interface{}{list, reloaded.Admin} {
		raw, err := json.Marshal(v)
		if err != nil || strings.Contains(string(raw), "password") || strings.Contains(string(raw), input.Password) || strings.Contains(string(raw), "$2") {
			t.Fatal("credential in response")
		}
	}
}

func TestMemberChangesRevokeSessionsAndOldCredentials(t *testing.T) {
	s := membersService(t)
	input := sampleMember()
	member, err := s.CreateMember(input)
	if err != nil {
		t.Fatal(err)
	}
	login := func() (Admin, string) {
		t.Helper()
		session, token, err := s.Login(input.Username, input.Password, "", "")
		if err != nil {
			t.Fatal(err)
		}
		return session.Admin, token
	}
	invalid := func(token string) {
		t.Helper()
		if _, err := s.Authenticate(token); err != ErrInvalidSession {
			t.Fatal("stale session accepted", err)
		}
	}
	oldAdmin, raw1 := login()
	_, raw2 := login()
	edit := MemberInput{Username: "renamed", Revision: 1, Access: Access{
		Role: RoleViewer, RoomIDs: []string{"A"}, Permissions: []string{"room.view"},
	}}
	updated, err := s.UpdateMember(member.ID, edit)
	if err != nil || updated.Revision != 2 {
		t.Fatal(updated, err)
	}
	invalid(raw1)
	invalid(raw2)
	if _, _, err := s.createSessionWithRemember(oldAdmin, "", "", true); err != ErrInvalidCredentials {
		t.Fatal("stale login issued a session", err)
	}
	if _, _, err := s.Login(input.Username, input.Password, "", ""); err != ErrInvalidCredentials {
		t.Fatal("old name accepted", err)
	}
	input.Username = edit.Username
	beforeChange, raw3 := login()
	if !reflect.DeepEqual(beforeChange.Access(), edit.Access) {
		t.Fatal("wrong role after edit")
	}
	if err := s.ChangePassword(member.ID, input.Password, "sample-pw-2"); err != nil {
		t.Fatal(err)
	}
	invalid(raw3)
	if _, _, err := s.Login(input.Username, input.Password, "", ""); err != ErrInvalidCredentials {
		t.Fatal("old password accepted", err)
	}
	edit.Revision = 2
	if _, err := s.UpdateMember(member.ID, edit); err != ErrMemberConflict {
		t.Fatal("stale owner edit accepted", err)
	}
	if err := s.DeleteMember(member.ID, 2); err != ErrMemberConflict {
		t.Fatal("stale owner delete accepted", err)
	}
	input.Password = "sample-pw-2"
	_, raw4 := login()
	edit.Password, edit.Revision = "reset-pw-3", 3
	if _, err := s.UpdateMember(member.ID, edit); err != nil {
		t.Fatal(err)
	}
	invalid(raw4)
	if _, _, err := s.Login(input.Username, input.Password, "", ""); err != ErrInvalidCredentials {
		t.Fatal("password valid after reset", err)
	}
	input.Password = edit.Password
	_, raw5 := login()
	edit.Password, edit.Revision, edit.Disabled = "", 4, true
	if _, err := s.UpdateMember(member.ID, edit); err != nil {
		t.Fatal(err)
	}
	invalid(raw5)
	if _, _, err := s.Login(input.Username, input.Password, "", ""); err != ErrInvalidCredentials {
		t.Fatal("disabled account accepted", err)
	}
	if _, err := s.AdministratorByID(member.ID); err != ErrInvalidSession {
		t.Fatal("disabled account resolved by ID", err)
	}
	edit.Revision, edit.Disabled = 5, false
	if _, err := s.UpdateMember(member.ID, edit); err != nil {
		t.Fatal(err)
	}
	_, raw6 := login()
	if err := s.DeleteMember(member.ID, 6); err != nil {
		t.Fatal(err)
	}
	invalid(raw6)
	if _, err := s.AdministratorByID(member.ID); err != ErrInvalidSession {
		t.Fatal("deleted account resolved", err)
	}
	if err := s.DeleteMember(member.ID, 6); err != ErrMemberNotFound {
		t.Fatal("unexpected missing member result", err)
	}
	replacement, err := s.CreateMember(input)
	if err != nil || replacement.ID <= member.ID {
		t.Fatal("member IDs reused", err)
	}
	if _, _, err := s.Login("owner", "sample-pw-0", "", ""); err != nil {
		t.Fatal("member changes damaged owner", err)
	}
}

func TestMemberPolicyAndOwnerProtection(t *testing.T) {
	s := membersService(t)
	input := sampleMember()
	member, err := s.CreateMember(input)
	if err != nil {
		t.Fatal(err)
	}
	for _, username := range []string{"owner", "OWNER", "helper", " HeLper "} {
		input.Username = username
		if _, err := s.CreateMember(input); err != ErrMemberConflict {
			t.Fatalf("duplicate %q: %v", username, err)
		}
	}
	for _, alter := range []func(*MemberInput){
		func(i *MemberInput) { i.Role = RoleOwner },
		func(i *MemberInput) { i.Role = "" },
		func(i *MemberInput) { i.Username = "\n" },
		func(i *MemberInput) { i.Username = "helper\x00new" },
		func(i *MemberInput) { i.RoomIDs = nil },
		func(i *MemberInput) { i.RoomIDs = []string{"A", "A"} },
		func(i *MemberInput) { i.RoomIDs = []string{" "} },
		func(i *MemberInput) { i.Permissions = []string{} },
		func(i *MemberInput) { i.Permissions = []string{"room.view", "room.view"} },
		func(i *MemberInput) { i.Permissions = []string{"room.view", "players.give"} },
		func(i *MemberInput) { i.Permissions = []string{"room.view", "unexpected"} },
		func(i *MemberInput) { i.Revision = 2 },
	} {
		i := sampleMember()
		alter(&i)
		if _, err := s.CreateMember(i); err != ErrMemberInvalid {
			t.Fatal("invalid record accepted", err)
		}
	}
	input.Username, input.Revision = "owner", 1
	if _, err := s.UpdateMember(member.ID, input); err != ErrMemberConflict {
		t.Fatal("duplicate owner name allowed", err)
	}
	input.Username = "new"
	if _, err := s.UpdateMember(1, input); err != ErrMemberInvalid {
		t.Fatal("owner editable as member", err)
	}
	if err := s.DeleteMember(1, 1); err != ErrMemberNotFound {
		t.Fatal("owner deleted", err)
	}
	s.SetPolicyProvider(func() PasswordPolicy { return PasswordPolicy{MinimumLength: 12, RequireComplexity: true} })
	for pw, want := range map[string]error{"short": ErrWeakPassword, "long-weak-password": ErrPasswordComplexity, strings.Repeat("x", 73): ErrPasswordTooLong} {
		input.Password, input.Revision = pw, 0
		if _, err := s.CreateMember(input); !errors.Is(err, want) {
			t.Fatal("wrong creation policy", err)
		}
		input.Revision = 1
		if _, err := s.UpdateMember(member.ID, input); !errors.Is(err, want) {
			t.Fatal("wrong reset policy", err)
		}
	}
	// A bad persisted role never becomes an owner.
	if err := s.db.Table(s.memberTable).Where("id = ?", member.ID).UpdateColumn("access_json", `{"role":"owner","roomIds":["A"],"permissions":["read"]}`).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := s.AdministratorByID(member.ID); err != ErrInvalidSession {
		t.Fatal("bad role accepted", err)
	}
	if _, _, err := s.Login("helper", "sample-pw-1", "", ""); err != ErrInvalidCredentials {
		t.Fatal("bad role signed in", err)
	}
}

func TestRemovalRevokesOnlyMatchingRoomsAndRollsBack(t *testing.T) {
	s := membersService(t)
	input := sampleMember()
	member, err := s.CreateMember(input)
	if err != nil {
		t.Fatal(err)
	}
	_, token, err := s.Login(input.Username, input.Password, "", "")
	if err != nil {
		t.Fatal(err)
	}
	abort := errors.New("rollback")
	if err := s.db.Transaction(func(tx *gorm.DB) error {
		if err := s.RemoveRoomGrants(tx, "A"); err != nil {
			return err
		}
		return abort
	}); err != abort {
		t.Fatal(err)
	}
	if a, err := s.Authenticate(token); err != nil || !reflect.DeepEqual(a.Admin.Access(), input.Access) {
		t.Fatal("failed transaction changed grants", err)
	}
	for i, roomID := range []string{"A", "AA"} {
		if err := s.db.Transaction(func(tx *gorm.DB) error { return s.RemoveRoomGrants(tx, roomID) }); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Authenticate(token); err != ErrInvalidSession {
			t.Fatal("stale room access", err)
		}
		list, err := s.ListMembers()
		if err != nil || len(list) != 2 || !reflect.DeepEqual(list[1].RoomIDs, input.RoomIDs[i+1:]) ||
			list[1].Disabled != (i == 1) || list[1].Revision != int64(i+2) {
			t.Fatalf("removed room %v: %+v %v", roomID, list, err)
		}
		_, token, err = s.Login(input.Username, input.Password, "", "")
		if i == 0 && err != nil || i == 1 && err != ErrInvalidCredentials {
			t.Fatal("wrong activity after removal", err)
		}
	}
	input.Revision = member.Revision
	if _, err := s.UpdateMember(member.ID, input); err != ErrMemberConflict {
		t.Fatal("stale update restored removed rooms", err)
	}
}

func TestConcurrentMemberChangesHaveOneWinner(t *testing.T) {
	db, err := gorm.Open("sqlite3", filepath.Join(t.TempDir(), "concurrent.db")+"?_txlock=immediate&_busy_timeout=5000")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.LogMode(false)
	s := NewService(db)
	s.bcryptCost = bcrypt.MinCost
	if err := s.Migrate(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Setup("owner", "sample-owner", "", ""); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for _, action := range []func() error{
		func() error { _, err := s.CreateMember(sampleMember()); return err },
		func() error {
			input := sampleMember()
			input.Revision = 1
			_, err := s.UpdateMember(2, input)
			return err
		},
	} {
		results := make(chan error, 2)
		for range 2 {
			wg.Go(func() { results <- action() })
		}
		wg.Wait()
		a, b := <-results, <-results
		if !(a == nil && b == ErrMemberConflict || b == nil && a == ErrMemberConflict) {
			t.Fatal("concurrent write was not serialized", a, b)
		}
	}
}
