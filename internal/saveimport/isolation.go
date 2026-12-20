package saveimport

import (
	"os"
	"path/filepath"

	"github.com/go-ini/ini"
	"github.com/google/uuid"
)

// isolateTestRoom runs only on the private staging tree, before automatic port
// allocation. Copies use their own password and shard key, including when
// restoring a backup from a room split across multiple hosts.
func isolateTestRoom(root string) error {
	name := filepath.Join(root, "cluster.ini")
	config, err := ini.Load(name)
	if err != nil {
		return ErrInvalidArchive
	}
	network := config.Section("NETWORK")
	network.Key("offline_cluster").SetValue("true")
	network.Key("lan_only_cluster").SetValue("true")
	network.Key("cluster_password").SetValue(uuid.NewString())
	shard := config.Section("SHARD")
	shard.Key("bind_ip").SetValue("127.0.0.1")
	shard.Key("master_ip").SetValue("127.0.0.1")
	shard.Key("cluster_key").SetValue(uuid.NewString())
	if err := config.SaveTo(name); err != nil {
		return err
	}
	worlds, err := readNetworkWorlds(root)
	if err != nil {
		return err
	}
	for _, w := range worlds {
		// Do not allow a shard override from the source installation to
		// reconnect to the original master or override the new room's ports.
		for _, key := range []string{"master_ip", "master_port", "bind_ip", "cluster_key"} {
			w.config.Section("SHARD").DeleteKey(key)
		}
		for _, key := range []string{"offline_cluster", "lan_only_cluster", "cluster_password"} {
			w.config.Section("NETWORK").DeleteKey(key)
		}
		if err := w.config.SaveTo(w.path); err != nil {
			return err
		}
		if err := os.Remove(filepath.Join(root, w.directory, "cluster_token.txt")); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}
