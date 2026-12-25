package machinerecovery

import (
	"bytes"
	"errors"
	"path/filepath"
	"reflect"
	"strconv"
	"testing"

	"dont/internal/aicontrol"
	"dont/internal/authn"
	"dont/internal/operationlog"
	"dont/internal/rooms"
	"github.com/jinzhu/gorm"
)

func TestOfflineRestorePreservesMemberGrantsButNotSessions(t *testing.T) {
	src := fixture(t)
	db, err := gorm.Open("sqlite3", src.db)
	must(t, err)
	service, err := authn.NewServiceWithTablePrefix(db, src.prefix)
	must(t, err)
	_, ownerCookie, err := service.Setup("owner", "test-owner-password", "", "")
	must(t, err)
	addMember := func(s *authn.Service, username string, disabled bool) authn.Member {
		t.Helper()
		member, err := s.CreateMember(authn.MemberInput{
			Username: username, Password: "test-member-password", Disabled: disabled,
			Access: authn.Access{
				Role: authn.RoleModerator, RoomIDs: []string{rooms.EncodeID("demo")},
				Permissions: []string{"room.view", "room.save"},
			},
		})
		must(t, err)
		return member
	}
	active := addMember(service, "active", false)
	disabled := addMember(service, "disabled", true)
	removed := addMember(service, "former", false)
	must(t, service.DeleteMember(removed.ID, removed.Revision))
	_, memberCookie, err := service.Login(active.Username, "test-member-password", "", "")
	must(t, err)
	expected, err := service.ListMembers()
	must(t, err)
	log, err := operationlog.New(db, src.prefix)
	must(t, err)
	must(t, log.Add(operationlog.Record{
		Actor: active.Username, ActorID: strconv.Itoa(active.ID), Source: "panel", Role: active.Role,
		RoomID: active.RoomIDs[0], OperationID: "runRoomAction", Action: "save", Status: 202,
	}))
	ai := aicontrol.NewStore(db, src.prefix, filepath.Join(filepath.Dir(src.config), "ai"))
	_, secret, err := ai.CreateToken(aicontrol.TokenInput{
		Name: "save-only", Days: 1, Profile: aicontrol.ProfileGameManage,
		Role: active.Role, RoomIDs: active.RoomIDs, Permissions: active.Permissions,
	})
	must(t, err)

	var encrypted bytes.Buffer
	must(t, create(t.Context(), &encrypted, password, src))
	root := filepath.Join(t.TempDir(), "recovered")
	must(t, Restore(t.Context(), &encrypted, password, root))
	restored, err := gorm.Open("sqlite3", filepath.Join(root, databaseName))
	must(t, err)
	defer restored.Close()
	recovered, err := authn.NewServiceWithTablePrefix(restored, src.prefix)
	must(t, err)
	must(t, recovered.Migrate())
	actual, err := recovered.ListMembers()
	must(t, err)
	if !reflect.DeepEqual(actual, expected) {
		t.Fatal("restored members, access or revisions changed")
	}
	for _, cookie := range []string{ownerCookie, memberCookie} {
		if _, err := recovered.Authenticate(cookie); !errors.Is(err, authn.ErrInvalidSession) {
			t.Fatal("old browser session survived machine recovery")
		}
		if _, err := service.Authenticate(cookie); err != nil {
			t.Fatal("source session changed", err)
		}
	}
	if _, _, err := recovered.Login(disabled.Username, "test-member-password", "", ""); !errors.Is(err, authn.ErrInvalidCredentials) {
		t.Fatal("disabled member was re-enabled")
	}
	login, _, err := recovered.Login(active.Username, "test-member-password", "", "")
	must(t, err)
	if login.Admin.ID != active.ID || login.Admin.IsOwner() || !reflect.DeepEqual(login.Admin.Access(), active.Access) {
		t.Fatal("restored member signed in with different permissions")
	}
	log, err = operationlog.New(restored, src.prefix)
	must(t, err)
	history, total, err := log.List(operationlog.Filter{Actor: active.Username, Limit: 5})
	must(t, err)
	if total != 1 || len(history) != 1 || history[0].ActorID != strconv.Itoa(active.ID) ||
		history[0].RoomID != active.RoomIDs[0] || history[0].Action != "save" {
		t.Fatal("lost actor attribution during restore")
	}
	ai = aicontrol.NewStore(restored, src.prefix, filepath.Join(root, "control", "ai"))
	must(t, ai.Migrate())
	principal, err := ai.Authenticate(secret)
	must(t, err)
	if !principal.AllowsRoom(active.RoomIDs[0]) || principal.AllowsRoom(rooms.EncodeID("other")) ||
		!principal.AllowsRoomAction("save") || principal.AllowsRoomAction("stop") {
		t.Fatal("role-scoped key permissions changed after restore")
	}
	if replacement := addMember(recovered, "new-member", false); replacement.ID <= removed.ID {
		t.Fatal("restored database reused a former member ID")
	}
}
