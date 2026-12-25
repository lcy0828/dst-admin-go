package rooms

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"dont/shared"

	"github.com/jinzhu/gorm"
)

func TestLegacyDescriptionAndLiteralRoomSummary(t *testing.T) {
	service, root := newTestService(t)
	dir := filepath.Join(root, "Camp")
	if err := os.Mkdir(dir, 0750); err != nil {
		t.Fatal(err)
	}
	config := "[NETWORK]\r\ncluster_name = Camp\\\r\ncluster_password = private\r\ncluster_description = first\\\r\n second\r\n[GAMEPLAY]\r\ngame_mode = survival\\\r\nother = private\r\nmax_players = 12\r\n"
	if err := os.WriteFile(filepath.Join(dir, "cluster.ini"), []byte(config), 0640); err != nil {
		t.Fatal(err)
	}
	list, err := service.List()
	if err != nil || len(list) != 1 {
		t.Fatalf("legacy room missing: %#v, %v", list, err)
	}
	room := list[0]
	if room.Name != "Camp\\" || room.GameMode != "survival\\" || room.Description != "firstsecond" || !room.PasswordProtected || room.MaxPlayers != 12 {
		t.Fatalf("unexpected room summary: %#v", room)
	}
	if _, err := service.DeleteRoom(room.ID, DeleteRoomRequest{Confirmation: room.Name}); err != nil {
		t.Fatal(err)
	}
	if recoveries, err := service.ListRoomRecoveries(); err != nil || len(recoveries) != 1 || recoveries[0].DisplayName != room.Name {
		t.Fatalf("inconsistent room name after deletion: %+v, %v", recoveries, err)
	}
}

func TestIncompleteRuntimeScanCannotRemoveRoom(t *testing.T) {
	s, _ := newTestService(t)
	s.ConfigureLocalDiscovery(false)
	roomID := EncodeID("Camp")
	master := runtimeCatalogSource("agent:master", true, false, "Camp", shared.ShardInventoryReport{Directory: "Master", Role: "master"})
	caves := runtimeCatalogSource("agent:caves", true, false, "Camp", shared.ShardInventoryReport{Directory: "Caves"})
	syncCatalog := func(sources ...RuntimeCatalogSource) {
		t.Helper()
		if err := s.SyncRuntimeCatalog(sources); err != nil {
			t.Fatal(err)
		}
	}
	syncCatalog(master, caves)
	removed := 0
	s.store.RemoveRoomShare = func(_ *gorm.DB, _ string) error {
		removed++
		return nil
	}
	// The second host omitted the whole room while the first was healthy.
	// A later absence on the first alone must still not delete anything.
	caves.Inventory.Rooms = nil
	caves.Inventory.RoomScanComplete = false
	syncCatalog(master, caves)
	room, err := s.Room(roomID)
	if err != nil || room.ControlState != "degraded" || room.WorldCount != 2 || !reflect.DeepEqual(room.TargetIDs, []string{"agent:caves", "agent:master"}) {
		t.Fatalf("split room placement lost: %+v, %v", room, err)
	}
	master.Inventory.Rooms = nil
	assertRetained := func() {
		t.Helper()
		if room, err := s.Room(roomID); err != nil || room.WorldCount != 2 || room.ControlAvailable || removed != 0 {
			t.Fatalf("partial scan lost room: %+v, %v, cleanup count %d", room, err, removed)
		}
	}
	syncCatalog(master, caves) // Older Agent with no explicit completeness marker.
	assertRetained()
	caves.Inventory.RoomScanComplete = true
	caves.Inventory.Installation.SavePathOK = false
	syncCatalog(master, caves)
	assertRetained()
	caves.Inventory.Installation.SavePathOK = true
	other := caves
	other.Inventory.Installation.ID = "other"
	other.Inventory.RoomScanComplete = false
	for _, sources := range [][]RuntimeCatalogSource{{master, other, caves}, {master, caves, other}} {
		syncCatalog(sources...)
		assertRetained()
	}
	syncCatalog(master, caves)
	if _, err := s.Room(roomID); !errors.Is(err, ErrRoomNotFound) || removed != 1 {
		t.Fatalf("confirmed removal: err=%v, cleanups=%d", err, removed)
	}
}

func TestCatalogDeleteRollsBackRoomScopedData(t *testing.T) {
	for _, mode := range []string{"local", "remote", "discovery"} {
		t.Run(mode, func(t *testing.T) {
			s, root := newTestService(t)
			id := EncodeID("Camp")
			source := runtimeCatalogSource("agent:remote", true, false, "Camp", shared.ShardInventoryReport{Directory: "Master", Role: "master"})
			if mode == "local" {
				if _, err := s.Create(CreateRequest{DirectoryName: "Camp", Name: "Camp", GameMode: "survival", MaxPlayers: 6, IncludeCaves: true}); err != nil {
					t.Fatal(err)
				}
			} else {
				s.ConfigureLocalDiscovery(false)
				if err := s.SyncRuntimeCatalog([]RuntimeCatalogSource{source}); err != nil {
					t.Fatal(err)
				}
			}
			db := s.store.db
			if err := s.store.RememberRuntimeMode(id, EncodeID("Master"), shared.RuntimePerformanceModeLuaJIT, ""); err != nil {
				t.Fatal(err)
			}
			if err := db.Exec("CREATE TABLE scoped_setting (room_id TEXT)").Error; err != nil {
				t.Fatal(err)
			}
			if err := db.Exec("INSERT INTO scoped_setting VALUES (?)", id).Error; err != nil {
				t.Fatal(err)
			}
			s.store.RemoveRoomShare = func(tx *gorm.DB, roomID string) error {
				return tx.Exec("DELETE FROM scoped_setting WHERE room_id = ?", roomID).Error
			}
			resets := 0
			s.AddRoomResetLifecycle(func(string) { resets++ })
			remove := func() error {
				switch mode {
				case "local":
					_, err := s.DeleteRoom(id, DeleteRoomRequest{Confirmation: "Camp"})
					return err
				case "remote":
					_, err := s.FinalizeRemoteRoomRecovery(id)
					return err
				default:
					source.Inventory.Rooms = nil
					return s.SyncRuntimeCatalog([]RuntimeCatalogSource{source})
				}
			}
			assertRegistered := func(want bool) {
				t.Helper()
				var count int
				if err := db.Table("scoped_setting").Count(&count).Error; err != nil || (count == 1) != want {
					t.Fatalf("scoped settings: %d, err=%v", count, err)
				}
				if managed, err := s.store.IsManaged(id); err != nil || managed != want {
					t.Fatalf("managed=%v, err=%v", managed, err)
				}
				if prefs, err := s.RuntimeModePreferences(id); err != nil || (len(prefs) == 1) != want {
					t.Fatalf("runtime modes=%v, err=%v", prefs, err)
				}
				if worlds, err := s.store.CatalogWorlds(id); err != nil || (len(worlds) > 0) != want {
					t.Fatalf("worlds=%v, err=%v", worlds, err)
				}
				if mode == "local" {
					_, err := os.Stat(filepath.Join(root, "Camp", "cluster.ini"))
					if (err == nil) != want {
						t.Fatalf("local room presence: %v", err)
					}
				}
				if (resets == 0) != want || resets > 1 {
					t.Fatalf("unexpected lifecycle resets: %d", resets)
				}
			}
			if err := db.Exec("CREATE TRIGGER fail_delete BEFORE DELETE ON " + s.store.catalogRoomsTable + " BEGIN SELECT RAISE(ABORT, 'simulated catalog failure'); END").Error; err != nil {
				t.Fatal(err)
			}
			if err := remove(); err == nil {
				t.Fatal("database failure ignored")
			}
			assertRegistered(true)
			if err := db.Exec("DROP TRIGGER fail_delete").Error; err != nil {
				t.Fatal(err)
			}
			if err := remove(); err != nil {
				t.Fatal(err)
			}
			assertRegistered(false)
		})
	}
}
