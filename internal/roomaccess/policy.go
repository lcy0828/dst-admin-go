// Package roomaccess defines the finite set of room operations that the owner
// can delegate. Both session and automation clients use the same operation IDs.
package roomaccess

import (
	"errors"
	"slices"
	"strings"
)

type Permission struct {
	ID         string `json:"id"`
	Label      string `json:"label"`
	LabelEn    string `json:"labelEn"`
	operations []string
}

type Role struct {
	ID          string   `json:"id"`
	Permissions []string `json:"permissions"`
}

// Each independent action needs an explicit mapping. In particular, a new API
// with the same MCP profile never silently expands existing member permissions.
var catalog = []Permission{
	{"room.view", "查看房间和世界", "View rooms and worlds", []string{"listRooms", "getRoom", "listRoomWorlds", "listWorldStates"}},
	{"players.view", "查看玩家", "View players", []string{"listRoomPlayers", "getRoomPlayer", "resolveRoomPlayer"}},
	{"chat.view", "查看游戏聊天", "Read game chat", []string{"listRoomChatLogs"}},
	{"players.inventory", "查看玩家背包", "Inspect player inventories", []string{"getRoomPlayerInventory"}},
	{"room.check", "检查开服条件", "Check room readiness", []string{"checkRoomReadiness"}},
	{"room.start", "启动房间", "Start rooms", nil},
	{"room.stop", "停止房间", "Stop rooms", nil},
	{"room.restart", "重启房间", "Restart rooms", nil},
	{"room.save", "保存世界", "Save worlds", nil},
	{"backup.create", "不停服备份", "Back up without stopping", []string{"createDistributedBackupSet"}},
	{"players.resurrect", "复活玩家", "Revive players", []string{"resurrectRoomPlayer"}},
	{"players.kick", "踢出玩家", "Kick players", []string{"kickRoomPlayer"}},
	{"players.ban", "封禁和解封玩家", "Ban and unban players", []string{"banRoomPlayer", "unbanRoomPlayer"}},
	{"players.give", "发放物品", "Give items", []string{"giveRoomPlayerItem", "getRoomPlayerItemGrant"}},
	{"players.modes", "切换无敌和制造模式", "Set god and creative modes", []string{"setRoomPlayerGodMode", "setRoomPlayerCreativeMode"}},
}

// OperationIDs also includes the shared endpoint for single room actions.
// Use Allows with the actual action when executing a request.
func (p Permission) OperationIDs() []string {
	if len(p.operations) == 0 && Allows([]string{p.ID}, "runRoomAction", "") {
		return []string{"runRoomAction"}
	}
	return slices.Clone(p.operations)
}

func Permissions() []Permission { return slices.Clone(catalog) }

func Roles() []Role {
	var all []string
	for _, p := range catalog {
		all = append(all, p.ID)
	}
	return []Role{
		{"viewer", []string{"room.view", "players.view"}},
		{"moderator", []string{"room.view", "players.view", "chat.view", "room.save", "players.resurrect", "players.kick"}},
		{"admin", all},
	}
}

var ErrInvalid = errors.New("invalid room permissions")

// Normalize expands a preset only on creation. Save its explicit grants so later
// additions to presets cannot confer new rights on existing users or keys.
func Normalize(role string, permissions []string) ([]string, error) {
	roles := Roles()
	i := slices.IndexFunc(roles, func(r Role) bool { return r.ID == role })
	if i < 0 {
		return nil, ErrInvalid
	}
	if permissions == nil {
		permissions = roles[i].Permissions
	}
	if len(permissions) > len(catalog) || !slices.Contains(permissions, "room.view") {
		return nil, ErrInvalid
	}
	out := make([]string, 0, len(permissions))
	for _, p := range catalog {
		if slices.Contains(permissions, p.ID) {
			if strings.HasPrefix(p.ID, "players.") && !slices.Contains(permissions, "players.view") {
				return nil, ErrInvalid
			}
			out = append(out, p.ID)
		}
	}
	if len(out) != len(permissions) {
		return nil, ErrInvalid
	}
	return out, nil
}

// Allows assumes the room was checked separately. For discovery, an empty
// action means the caller may see runRoomAction if any action is allowed.
// Dispatchers must pass the actual action before execution.
func Allows(permissions []string, operationID, action string) bool {
	if operationID == "runRoomAction" {
		for _, a := range []string{"start", "stop", "restart", "save"} {
			if (action == "" || a == action) && slices.Contains(permissions, "room."+a) {
				return true
			}
		}
		return false
	}
	for _, p := range catalog {
		if slices.Contains(p.operations, operationID) {
			return slices.Contains(permissions, p.ID)
		}
	}
	return false
}
