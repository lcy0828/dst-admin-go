package roomcheck

import (
	"fmt"
	"slices"
	"strconv"

	"dont/internal/gameupdate"
	"dont/internal/moddiagnostics"
	"dont/internal/mods"
	"dont/internal/savehealth"
)

func (w world) addInstallation(r *Report, release gameupdate.OfficialRelease) {
	v := w.installation.version
	item := w.item("installation", "游戏安装", Unknown, "暂时无法确认是否已安装游戏服务端。", "请检查机器连接和安装位置。", "game_update")
	switch {
	case v == nil:
	case !v.Installed:
		item = w.item("installation", "游戏安装", Fail, "这台机器上没有找到可用的游戏服务端。", "请先安装游戏服务端，或检查安装目录是否正确。", "game_update")
	case v.IntegrityError != "":
		item = w.item("installation", "游戏安装", Fail, "游戏文件校验未通过。", "请检查并修复游戏文件。", "game_update")
	case v.RuntimeWarning != "":
		item = w.item("installation", "游戏安装", Warning, "已找到游戏文件，运行环境有异常提示。", "请查看游戏安装详情。", "game_update")
	default:
		item = w.item("installation", "游戏安装", Pass, "已找到游戏服务端。", "", "")
	}
	if v != nil && !v.ObservedAt.IsZero() {
		item.ObservedAt = &v.ObservedAt
	}
	r.Add(item)

	version := w.item("version", "游戏版本", Unknown, "暂时无法比较当前版本和官方稳定版。", "请在游戏更新页面重新检查版本。", "game_update")
	if v != nil && v.Installed && (v.Branch == "public" || v.Branch == "") && !release.Stale {
		current, err1 := strconv.ParseUint(v.GameVersion, 10, 32)
		latest, err2 := strconv.ParseUint(release.Version, 10, 32)
		if err1 == nil && err2 == nil && current > 0 && latest > 0 {
			switch {
			case current == latest:
				version = w.item("version", "游戏版本", Pass, fmt.Sprintf("当前版本 %d 与已知官方稳定版一致。", current), "", "")
			case current < latest:
				version = w.item("version", "游戏版本", Warning, fmt.Sprintf("当前版本 %d，官方稳定版已更新至 %d。", current, latest), "如玩家已更新游戏，请安排停服更新。", "game_update")
			default:
				version.Message = "当前版本高于已知官方稳定版。"
			}
			if !release.CheckedAt.IsZero() {
				version.ObservedAt = &release.CheckedAt
			}
		}
	}
	r.Add(version)
	c, t := w.installation.config, w.installation.token
	switch {
	case t == nil:
		r.Add(w.item("token", "房间令牌", Unknown, "暂时无法确认是否已填写 Klei 令牌。", "请检查房间令牌设置。", "token"))
	case *t:
		r.Add(w.item("token", "房间令牌", Pass, "已填写 Klei 令牌。", "", ""))
	case c != nil && c.offline:
		r.Add(w.item("token", "房间令牌", Warning, "当前为离线模式，未填写 Klei 令牌。", "如需联网开服，请先填写令牌。", "token"))
	default:
		r.Add(w.item("token", "房间令牌", Fail, "未填写联网开服所需的 Klei 令牌。", "请为这个房间填写有效的令牌。", "token"))
	}
	switch {
	case c == nil:
		r.Add(w.item("visibility", "房间可见性", Unknown, "暂时无法读取房间可见范围。", "请检查房间设置。", "room_settings"))
	case c.offline:
		r.Add(w.item("visibility", "房间可见性", Warning, "房间开启了离线模式。", "希望其他玩家通过互联网加入时，请关闭离线模式。", "room_settings"))
	case c.lan:
		r.Add(w.item("visibility", "房间可见性", Warning, "只有同一局域网内的玩家可以看到房间。", "希望外网玩家加入时，请关闭仅限局域网。", "room_settings"))
	case c.group:
		r.Add(w.item("visibility", "房间可见性", Warning, "房间仅允许指定 Steam 群组的成员加入。", "如需其他玩家加入，请取消群组限制。", "steam_settings"))
	default:
		r.Add(w.item("visibility", "房间可见性", Pass, "房间设置允许通过互联网查找。", "", ""))
	}
}

func (item Item) withReason(reason string) Item {
	item.Reason = reason
	return item
}

func (w world) addState(r *Report) {
	switch w.state.State {
	case "running":
		switch w.state.Code {
		case savehealth.SaveWriteFailedCode:
			r.Add(w.item("world", "世界运行", Warning, "世界正在运行，最近一次存档失败，进度可能丢失。", "请检查可用磁盘空间和存档目录的写入权限。", "logs").withReason("save_write_failed"))
		case savehealth.SnapshotBarrierFailedCode:
			r.Add(w.item("world", "世界运行", Warning, "世界正在运行，备份后可能未恢复游戏。", "请确认玩家能否继续游戏，必要时再安排重启。", "runtime").withReason("backup_not_resumed"))
		default:
			message := "世界正在运行。"
			if w.state.Paused != nil && *w.state.Paused {
				message = "世界正在运行，游戏当前已暂停。"
			}
			r.Add(w.item("world", "世界运行", Pass, message, "", ""))
		}
	case "starting":
		r.Add(w.item("world", "世界运行", Unknown, "世界还在启动中。", "请等加载完成后再检查。", "logs"))
	case "stopped":
		r.Add(w.item("world", "世界运行", Warning, "世界已停止，玩家暂时无法进入。", "如需开放，请启动世界。", "runtime").withReason("stopped"))
	case "failed":
		switch w.state.Code {
		case "KLEI_CONNECTION_FAILED":
			r.Add(w.item("world", "世界运行", Fail, "世界启动时无法连接 Klei 登录服务。", "请查看启动日志中的网络错误。", "logs").withReason("klei_connection_failed"))
			r.Add(w.item("authentication", "联机认证", Fail, "无法连接 Klei 登录服务，未能完成联机认证。", "请检查运行游戏的机器能否上网，以及 DNS 和代理设置。", "logs").withReason("klei_connection_failed"))
			return
		case "WORLDGEN_TASK_SET_MISSING", "WORLDGEN_TASK_SET_INVALID", "WORLDGEN_FAILED":
			r.Add(w.item("world", "世界运行", Fail, "创建地图时发生错误。", "请检查地图预设和影响地图生成的模组。", "world_settings"))
		default:
			r.Add(w.item("world", "世界运行", Fail, "世界启动或运行失败。", "请查看最近一次启动日志。", "logs"))
		}
	default:
		r.Add(w.item("world", "世界运行", Unknown, "暂时无法确认世界是否正在运行。", "请检查运行机器的连接。", "topology"))
	}
	// The primary world registers the room. A secondary world's local
	// connection to its primary does not prove public registration.
	if !w.primary() && w.state.Code != "TOKEN_MISSING" && w.state.Code != "TOKEN_EXPIRED" {
		return
	}
	switch {
	case w.state.State == "failed" && (w.state.Code == "TOKEN_EXPIRED" || w.state.Code == "TOKEN_MISSING"):
		r.Add(w.item("authentication", "联机认证", Fail, "启动时未找到有效的 Klei 令牌。", "请检查令牌是否正确、是否已过期。", "token"))
	case w.state.State == "running" && w.log.registered:
		r.Add(w.item("authentication", "联机认证", Pass, "本次启动时已成功注册房间。", "", ""))
	default:
		r.Add(w.item("authentication", "联机认证", Unknown, "暂时无法确认房间是否已注册。", "请在主世界启动后查看日志。", "logs"))
	}
}

func (w world) addMods(r *Report, facts *mods.ModList) {
	if w.state.State == "failed" && (w.state.Code == "WORKSHOP_DOWNLOAD_FAILED" || w.state.Code == "WORKSHOP_DOWNLOAD_TIMEOUT") {
		r.Add(w.item("mods", "启用的模组", Fail, "启动时未能下载所需模组。", "请检查网络并重新下载缺少的模组。", "mods"))
		return
	}
	if facts == nil {
		r.Add(w.item("mods", "启用的模组", Unknown, "暂时无法读取模组启用情况。", "请在房间模组中检查。", "mods"))
		return
	}
	o := moddiagnostics.Observation{WorldID: w.ID, TargetID: w.target.TargetID, InstallationID: w.target.InstallationID}
	moddiagnostics.CollectMods(&o, facts, nil)
	if len(o.Mods) == 0 {
		r.Add(w.item("mods", "启用的模组", Pass, "这个世界没有启用模组。", "", ""))
		return
	}
	diagnosis := moddiagnostics.Analyze(moddiagnostics.Input{Observation: o})
	suspected := false
	for _, finding := range diagnosis.Findings {
		switch finding.Code {
		case "MOD_FILES_UNAVAILABLE", "DECLARED_NOT_DST":
			r.Add(w.item("mods", "启用的模组", Fail, "有模组缺少可用文件，或明确不支持联机版。", "请查看模组检查结果，修复或停用相关模组。", "mod_diagnostics"))
			return
		case "DECLARED_DEPENDENCY_NOT_ENABLED":
			suspected = true
		}
	}
	switch {
	case suspected:
		r.Add(w.item("mods", "启用的模组", Warning, "部分模组声明的前置模组尚未启用。", "请检查模组依赖。", "mod_diagnostics"))
	case slices.Contains(o.Limitations, "MOD_LIMIT_REACHED") || slices.ContainsFunc(o.Mods, func(m moddiagnostics.Mod) bool { return m.FileStatus != "present" }):
		r.Add(w.item("mods", "启用的模组", Unknown, "尚未确认全部已启用模组的文件状态。", "请检查运行机器上的模组。", "mod_diagnostics"))
	default:
		r.Add(w.item("mods", "启用的模组", Pass, fmt.Sprintf("已找到 %d 个启用模组的文件，已知信息中未发现冲突。", len(o.Mods)), "", ""))
	}
}
