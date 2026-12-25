package worldidentity

import (
	"bytes"
	"os"
	"strings"

	"github.com/go-ini/ini"
)

// ClusterSummary contains just the metadata needed by local and Agent discovery.
type ClusterSummary struct {
	Name, Description, GameMode string
	MaxPlayers                  int
	PvP, PasswordProtected      bool
	BindIP, MasterIP            string
	MasterPort                  int
	ClusterKeySet               bool
}

func ReadClusterSummary(path string) (ClusterSummary, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return ClusterSummary{}, err
	}

	// A trailing backslash can pull the next setting (including a password)
	// into a name. Read the fields we advertise from physical lines only.
	config, err := ini.LoadSources(ini.LoadOptions{IgnoreContinuation: true}, data)
	if err != nil {
		if !bytes.ContainsRune(data, '\\') {
			return ClusterSummary{}, err
		}
		// Older saves can use continuations in descriptions. Only tolerate
		// standalone continuation lines after validating the original syntax.
		legacy, legacyErr := ini.Load(data)
		if legacyErr != nil {
			return ClusterSummary{}, err
		}
		config, err = ini.LoadSources(ini.LoadOptions{IgnoreContinuation: true, SkipUnrecognizableLines: true}, data)
		if err != nil {
			// A continued value can itself resemble malformed INI. Preserve
			// the directory in discovery without exporting ambiguous strings.
			return ClusterSummary{MaxPlayers: 6, PasswordProtected: true}, nil
		}
		config.Section("NETWORK").Key("cluster_description").SetValue(legacy.Section("NETWORK").Key("cluster_description").Value())
	}
	network, gameplay, shard := config.Section("NETWORK"), config.Section("GAMEPLAY"), config.Section("SHARD")
	return ClusterSummary{
		Name:              singleLine(network.Key("cluster_name")),
		Description:       strings.TrimSpace(network.Key("cluster_description").Value()),
		GameMode:          singleLine(gameplay.Key("game_mode")),
		MaxPlayers:        gameplay.Key("max_players").MustInt(6),
		PvP:               gameplay.Key("pvp").MustBool(false),
		PasswordProtected: network.Key("cluster_password").Value() != "",
		BindIP:            singleLine(shard.Key("bind_ip")),
		MasterIP:          singleLine(shard.Key("master_ip")),
		MasterPort:        shard.Key("master_port").MustInt(0),
		ClusterKeySet:     strings.TrimSpace(shard.Key("cluster_key").Value()) != "",
	}, nil
}

func singleLine(key *ini.Key) string {
	// Value keeps references literal. Even with continuations disabled,
	// triple quotes and backticks can span more than one physical line.
	if strings.ContainsAny(key.Value(), "\r\n") {
		return ""
	}
	return strings.TrimSpace(key.Value())
}
