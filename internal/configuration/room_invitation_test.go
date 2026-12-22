package configuration

import (
	"errors"
	"testing"
	"time"

	"dont/shared"
)

func TestRoomInvitationReadsLiteralPublicFieldsFromPrimary(t *testing.T) {
	service, _, _ := newConfigurationService(t)
	for _, test := range []struct {
		config, name string
		capacity     int
		protected    bool
	}{
		{"[NETWORK]\ncluster_name=MyServer\ncluster_password=synthetic\n[GAMEPLAY]\nmax_players=12\n", "MyServer", 12, true},
		{"[NETWORK]\ncluster_name=Camp\\\ncluster_password=synthetic\n", "Camp\\", 6, true},
		{"[NETWORK]\r\ncluster_name=Camp\\  \r\ncluster_description=synthetic\r\n", "Camp\\", 6, false},
		{"[NETWORK]\ncluster_name=\"Camp\"\ncluster_description=synthetic\n", "Camp", 6, false},
		{"[NETWORK]\ncluster_name=%(cluster_password)s\ncluster_password=synthetic\n[GAMEPLAY]\nmax_players=wrong\n", "%(cluster_password)s", 0, true},
		{"[NETWORK]\ncluster_description=private\n", "", 6, false},
	} {
		reader := configurationSnapshotReader{files: []shared.RuntimeConfigurationFile{routedConfigurationFile("cluster.ini", test.config, 0600, time.Now())}}
		if err := service.ConfigureReader(reader); err != nil {
			t.Fatal(err)
		}
		name, cap, protected, err := service.RoomInvitation(t.Context(), "room", "world")
		if err != nil || name != test.name || cap != test.capacity || protected != test.protected {
			t.Fatalf("wrong public settings: %v", err)
		}
	}
	if _, _, _, err := service.RoomInvitation(t.Context(), "room", ""); err == nil {
		t.Fatal("missing primary fell back to another world")
	}
}

func TestRoomInvitationRejectsMultilinePublicNames(t *testing.T) {
	service, _, _ := newConfigurationService(t)
	for _, value := range []string{
		"\"\"\"Camp\ncluster_password=synthetic\n\"\"\"",
		"`Camp\r\ncluster_password=synthetic\r\n`",
		"`\ncluster_password=synthetic\n`",
		"Camp\rcluster_password=synthetic",
	} {
		config := "[NETWORK]\ncluster_name=" + value + "\n[GAMEPLAY]\nmax_players=12\n"
		reader := configurationSnapshotReader{files: []shared.RuntimeConfigurationFile{routedConfigurationFile("cluster.ini", config, 0600, time.Now())}}
		if err := service.ConfigureReader(reader); err != nil {
			t.Fatal(err)
		}
		name, capacity, protected, err := service.RoomInvitation(t.Context(), "room", "world")
		if !errors.Is(err, ErrInvalidConfiguration) || name != "" || capacity != 0 || protected {
			t.Fatal("ambiguous multiline setting published on public invitation")
		}
	}
}
