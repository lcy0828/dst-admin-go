package roomcheck

import (
	"context"
	"fmt"
	"net/netip"
	"strings"

	"dont/internal/rooms"
	"dont/internal/runtimedriver"
	"dont/internal/runtimefiles"
	"dont/internal/topology"
	"github.com/go-ini/ini"
)

type clusterConfig struct {
	offline, lan, group, shards bool
	bind, master, key           string
	port                        int
}
type worldConfig struct {
	server, auth, steam, id int
	master                  bool
}

func readINI(ctx context.Context, w world, scope, name string) *ini.File {
	if w.endpoint.ConfigReader == nil || !runtimedriver.HasEndpointCapability(w.endpoint, w.target, runtimedriver.CapabilityConfigRead) {
		return nil
	}
	result, err := w.endpoint.ConfigReader.ReadConfiguration(ctx, w.target, scope)
	if err != nil || runtimefiles.ValidateConfiguration(scope, result) != nil {
		return nil
	}
	for _, file := range result.Files {
		if file.Name == name && file.Exists && len(file.Data) > 0 && len(file.Data) <= 256<<10 {
			config, err := ini.Load(file.Data)
			if err == nil {
				return config
			}
		}
	}
	return nil
}

func readCluster(ctx context.Context, w world) *clusterConfig {
	config := readINI(ctx, w, runtimefiles.ConfigurationScopeShared, "cluster.ini")
	if config == nil || !config.HasSection("NETWORK") {
		return nil
	}
	network, shard, steam := config.Section("NETWORK"), config.Section("SHARD"), config.Section("STEAM")
	for _, key := range []*ini.Key{network.Key("offline_cluster"), network.Key("lan_only_cluster"), steam.Key("steam_group_only"), shard.Key("shard_enabled")} {
		if _, err := key.Bool(); key.String() != "" && err != nil {
			return nil
		}
	}
	c := &clusterConfig{
		offline: network.Key("offline_cluster").MustBool(false),
		lan:     network.Key("lan_only_cluster").MustBool(false),
		group:   steam.Key("steam_group_only").MustBool(false),
		shards:  shard.Key("shard_enabled").MustBool(true),
		bind:    shard.Key("bind_ip").MustString("127.0.0.1"),
		master:  shard.Key("master_ip").MustString("127.0.0.1"),
		key:     shard.Key("cluster_key").String(),
		port:    10889,
	}
	if shard.Key("master_port").String() != "" {
		c.port = shard.Key("master_port").MustInt(-1)
	}
	return c
}

func readWorld(ctx context.Context, w world) *worldConfig {
	config := readINI(ctx, w, runtimefiles.ConfigurationScopeWorld, "server.ini")
	if config == nil {
		return nil
	}
	steam, shard := config.Section("STEAM"), config.Section("SHARD")
	c := &worldConfig{
		server: config.Section("NETWORK").Key("server_port").MustInt(-1),
		master: shard.Key("is_master").MustBool(false),
		id:     shard.Key("id").MustInt(-1),
	}
	if steam.Key("authentication_port").String() != "" {
		c.auth = steam.Key("authentication_port").MustInt(-1)
	}
	if steam.Key("master_server_port").String() != "" {
		c.steam = steam.Key("master_server_port").MustInt(-1)
	}
	return c
}
func (w world) primary() bool { return w.IsMaster || w.Role == rooms.WorldRoleMaster }

// Resolve the same primary for both startup validation and log interpretation.
// A truncated list cannot establish which world is the unique primary.
func checkPrimary(r *Report, worlds []world, limited bool) *world {
	if limited {
		return nil
	}
	var primary *world
	for i := range worlds {
		if !worlds[i].primary() {
			continue
		}
		if primary != nil {
			r.Add(Item{Code: "shard_link", Title: "世界互联", Status: Fail, Message: "房间设置了多个主世界，无法启动。", Advice: "请只保留一个主世界。", Action: "world_settings"})
			return nil
		}
		primary = &worlds[i]
	}
	if primary == nil {
		r.Add(Item{Code: "shard_link", Title: "世界互联", Status: Fail, Message: "房间缺少主世界，无法启动。", Advice: "请先添加或指定一个主世界。", Action: "world_settings"})
	}
	return primary
}

func (w world) ports() []int {
	c := w.config
	if c == nil || w.installation == nil {
		return nil
	}
	ports := []int{c.server}
	if c.auth != 0 {
		ports = append(ports, c.auth)
	}
	if c.steam != 0 {
		ports = append(ports, c.steam)
	}
	// Startup reserves the cluster port even when the primary is the only world.
	if w.primary() && w.installation.config != nil {
		ports = append(ports, w.installation.config.port)
	}
	return ports
}

func addNetwork(r *Report, worlds []world, primary *world, links []topology.ShardLink, limited bool) {
	type binding struct {
		target string
		port   int
	}
	counts := map[binding]int{}
	known := !limited
	for _, w := range worlds {
		if w.installation == nil || w.config == nil || w.primary() && w.installation.config == nil {
			known = false
		}
		for _, p := range w.ports() {
			counts[binding{w.target.TargetID, p}]++
		}
	}
	for _, w := range worlds {
		if w.installation == nil {
			continue
		}
		item := w.item("ports", "端口设置", Unknown, "暂时无法核对整个房间的端口。", "请检查各世界的端口设置。", "world_settings")
		if known {
			item = w.item("ports", "端口设置", Pass, "本房间在这台机器上配置的端口没有重复。", "", "")
		}
		if w.config != nil && validPort(w.config.server) {
			item.Port = w.config.server
		}
		for _, p := range w.ports() {
			if !validPort(p) {
				item = w.item("ports", "端口设置", Fail, "端口缺失或超出可用范围。", "请将端口设置为 1 至 65535 之间的数字。", "world_settings")
				break
			}
			if counts[binding{w.target.TargetID, p}] > 1 {
				item = w.item("ports", "端口设置", Fail, fmt.Sprintf("同一台机器上的端口 %d 被重复使用。", p), "请为这个房间的每个服务设置不同端口。", "world_settings")
				item.Port = p
				break
			}
		}
		if w.state.State == "failed" && (w.state.Code == "PORT_IN_USE" || w.state.Code == "PORT_BIND_FAILED") {
			item = w.item("ports", "端口设置", Fail, "本次启动时游戏无法使用配置的端口。", "请查看日志，检查是否有其他房间或程序占用端口。", "logs")
		}
		r.Add(item)
	}
	if primary == nil {
		return
	}
	if len(worlds) == 1 {
		if primary.installation != nil && primary.config != nil && !primary.config.master {
			r.Add(primary.item("shard_link", "世界互联", Fail, "运行机器上没有将这个世界设为主世界。", "请检查主世界设置。", "world_settings"))
		}
		return
	}
	ids := map[int]int{}
	for _, w := range worlds {
		if w.installation != nil && w.config != nil && w.config.id >= 0 {
			ids[w.config.id]++
		}
	}
	for _, w := range worlds {
		if !w.primary() && w.installation != nil {
			r.Add(w.shardLink(*primary, links, ids))
		}
	}
}

func validPort(port int) bool { return port >= 1 && port <= 65535 }
func localOnly(address string) bool {
	ip, err := netip.ParseAddr(address)
	return strings.EqualFold(address, "localhost") || err == nil && ip.Unmap().IsLoopback()
}

func (w world) shardLink(primary world, links []topology.ShardLink, ids map[int]int) Item {
	missing := w.item("shard_link", "世界互联", Unknown, "暂时无法核对与主世界的连接设置。", "请检查主世界与这个世界的运行机器。", "topology")
	if primary.installation == nil || w.config == nil || primary.config == nil || primary.installation.config == nil || w.installation.config == nil {
		return missing
	}
	main, sub := primary.installation.config, w.installation.config
	switch {
	case !main.shards || !sub.shards:
		return w.item("shard_link", "世界互联", Fail, "多世界房间关闭了世界互联。", "请在房间设置中开启世界互联。", "room_settings")
	case !primary.config.master || w.config.master || ids[w.config.id] > 1:
		return w.item("shard_link", "世界互联", Fail, "主世界设置不一致或世界编号重复。", "请确认只有一个主世界，各世界的编号不同。", "world_settings")
	case main.key != sub.key:
		return w.item("shard_link", "世界互联", Fail, "两个世界使用的连接密钥不一致。", "请统一房间的世界连接设置。", "room_settings")
	}
	port := main.port
	if w.target.TargetID != primary.target.TargetID {
		if localOnly(main.bind) || localOnly(sub.master) || sub.master == "0.0.0.0" || sub.master == "::" {
			return w.item("shard_link", "世界互联", Fail, "跨机器连接使用了仅本机可用的地址。", "请为其他机器设置可访问的主世界地址。", "topology")
		}
		if links == nil {
			return missing
		}
		for _, link := range links {
			if link.SourceTargetID == w.target.TargetID && link.SourceInstallationID == w.target.InstallationID && link.MasterTargetID == primary.target.TargetID && link.MasterInstallationID == primary.target.InstallationID {
				if !strings.EqualFold(link.Address, sub.master) {
					return w.item("shard_link", "世界互联", Fail, "这个世界连接的地址与已生效的线路不一致。", "请核对世界间的连接线路。", "topology")
				}
				port = link.Port
				break
			}
		}
	}
	if !validPort(port) || sub.port != port {
		return w.item("shard_link", "世界互联", Fail, "连接主世界的端口与配置不一致。", "请检查各世界使用的主世界端口。", "topology")
	}
	if w.log.connected && primary.state.State == "running" {
		return w.item("shard_link", "世界互联", Pass, "本次启动日志中有连接主世界成功的记录。", "", "")
	}
	return w.item("shard_link", "世界互联", Unknown, "暂未从本次启动日志确认已连上主世界。", "请确认两个世界都已启动，再查看日志。", "logs")
}
