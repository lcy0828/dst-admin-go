package configuration

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"dont/internal/rooms"
	"dont/internal/runtimedriver"
	"dont/internal/topology"
)

type splitAccessCatalog struct {
	configurationCatalog
	splitConfigurationRuntimes
}

func (c splitAccessCatalog) Worlds(string) ([]rooms.World, error) {
	return []rooms.World{{ID: "Caves"}, c.world}, nil
}

func (c splitAccessCatalog) ReadConfiguration(ctx context.Context, _, world, scope string) (runtimedriver.ConfigurationSnapshot, error) {
	target := c.targets[world]
	result, err := c.drivers[world].ReadConfiguration(ctx, target, scope)
	return runtimedriver.ConfigurationSnapshot{Target: target, Result: result}, err
}

func TestSplitAccessListPublicationAndRollback(t *testing.T) {
	for _, failSecond := range []bool{false, true} {
		t.Run(map[bool]string{false: "published", true: "rolled back"}[failSecond], func(t *testing.T) {
			room := rooms.Room{ID: "room", DirectoryName: "Cluster", Managed: true}
			catalog := splitAccessCatalog{
				configurationCatalog:       configurationCatalog{room: room, world: rooms.World{ID: "Master", IsMaster: true}},
				splitConfigurationRuntimes: splitConfigurationRuntimes{drivers: map[string]*inlineConfigurationDriver{}, targets: map[string]runtimedriver.Target{}},
			}
			placements := publicationPlacementCatalog{}
			paths := map[string]string{}
			for _, id := range []string{"Master", "Caves"} {
				root := t.TempDir()
				dir := filepath.Join(root, "Cluster")
				paths[id] = dir
				if err := os.MkdirAll(filepath.Join(dir, id), 0750); err != nil {
					t.Fatal(err)
				}
				for name, data := range map[string]string{"cluster.ini": "[CUSTOM]\nworld=" + id + "\n", "whitelist.txt": "KU_OLD\n", "adminlist.txt": "KU_ADMIN\n", "blocklist.txt": "KU_BLOCKED\n"} {
					if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0640); err != nil {
						t.Fatal(err)
					}
				}
				native, err := runtimedriver.NewNative(root, publicationNativeControl{})
				if err != nil {
					t.Fatal(err)
				}
				catalog.drivers[id] = &inlineConfigurationDriver{Native: native}
				catalog.targets[id] = runtimedriver.Target{TargetID: "agent:" + id, InstallationID: "default", RoomID: room.ID, WorldID: id, Cluster: "Cluster", Shard: id, TopologyRevision: "r1"}
				placements.values = append(placements.values, topology.ExecutionPlacement{Room: room, World: rooms.World{ID: id, RoomID: room.ID, DirectoryName: id, IsMaster: id == "Master"}})
			}
			if failSecond {
				catalog.drivers["Caves"].publishErr = errors.New("cannot publish")
			}
			pub, err := NewRemotePublisher(placements, catalog, &publicationLeaseService{})
			if err != nil {
				t.Fatal(err)
			}
			service, err := NewService(t.TempDir(), catalog, &configurationBackups{})
			if err != nil {
				t.Fatal(err)
			}
			if err := service.ConfigureReader(catalog); err != nil {
				t.Fatal(err)
			}
			if err := service.ConfigurePublisher(pub); err != nil {
				t.Fatal(err)
			}
			before, err := service.ConsistentAccessListsContext(t.Context(), room.ID)
			if err != nil {
				t.Fatal(err)
			}
			req := AccessUpdateRequest{ExpectedRevision: before.Revision, Admins: before.Admins, Blocked: before.Blocked, Whitelist: []string{"KU_NEW", "KU_OLD"}}
			result, err := service.ApplyAccess(t.Context(), "review", room.ID, req)
			if (err != nil) != failSecond || !failSecond && result.PublishedTargets != 2 {
				t.Fatal(result, err)
			}
			observed, err := service.ConsistentAccessListsContext(t.Context(), room.ID)
			want := req.Whitelist
			if failSecond {
				want = before.Whitelist
			}
			if err != nil || !slices.Equal(observed.Whitelist, want) || !slices.Equal(observed.Admins, before.Admins) || !slices.Equal(observed.Blocked, before.Blocked) {
				t.Fatal(observed, err)
			}
			for id, dir := range paths {
				if data, err := os.ReadFile(filepath.Join(dir, "cluster.ini")); err != nil || string(data) != "[CUSTOM]\nworld="+id+"\n" || catalog.drivers[id].staged != 1 {
					t.Fatal("shard configuration changed or not staged", id, err)
				}
			}
			if err := os.WriteFile(filepath.Join(paths["Caves"], "blocklist.txt"), []byte("KU_NEW\n"), 0640); err != nil {
				t.Fatal(err)
			}
			if _, err := service.ConsistentAccessListsContext(t.Context(), room.ID); !errors.Is(err, ErrRevisionConflict) {
				t.Fatal("diverging blocklists were not detected", err)
			}
			if master, err := service.AccessListsContext(t.Context(), room.ID); err != nil || !slices.Equal(master.Blocked, before.Blocked) {
				t.Fatal("regular panel read must keep the Master view", master, err)
			}
		})
	}
}
