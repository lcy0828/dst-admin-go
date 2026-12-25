package aicontrol

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"sync"

	"dont/internal/apicontract"
	"dont/internal/roomaccess"
)

type RoomPermission struct {
	roomaccess.Permission
	Profiles []string `json:"profiles"`
}

// RoomPermissions derives the key editor's choices from the same checks as
// tool discovery. A grant may cover a list and a more restricted detail view.
// An available list is sufficient to show the grant in the editor.
func RoomPermissions() []RoomPermission {
	grants := roomaccess.Permissions()
	items := make([]RoomPermission, 0, len(grants))
	for _, grant := range grants {
		item := RoomPermission{Permission: grant, Profiles: []string{}}
		ids := grant.OperationIDs()
		for _, profile := range []string{ProfileGameRead, ProfileGameManage, ProfilePanelManage} {
			p := Principal{Profile: profile, Role: "admin", Permissions: []string{grant.ID}, RoomIDs: []string{"selected"}}
			for _, id := range ids {
				if op := p.operation(id); op != nil && op.Callable() && p.AllowsOperation(id, p.RoomIDs[0]) {
					item.Profiles = append(item.Profiles, profile)
					break
				}
			}
		}
		items = append(items, item)
	}
	return items
}

// AllowsRoomAction checks the action within runRoomAction. Callers must also
// check the operation itself (including the profile) and the actual room.
func (p Principal) AllowsRoomAction(action string) bool {
	if action == "" {
		return false
	}
	if p.Role != "" {
		return roomaccess.Allows(p.Permissions, "runRoomAction", action)
	}
	if p.Profile == ProfileGameManage {
		switch action {
		case "start", "stop", "restart", "save":
			return true
		}
		return false
	}
	return p.Profile == "" || p.Profile == ProfilePanelManage
}

// Protocol/receipt wrappers check their concrete underlying operation and room
// again on every call. A role cannot grant a wrapper's entire operation family.
func (p Principal) roleAllowsOperation(id string) bool {
	switch id {
	case "getBotProtocol", "listBotCapabilities", "queryBotCapability", "queryBotTask", "getBotCapabilityResult", "getBotTask":
		return true
	case "getJob":
		// Native operations can submit jobs without a bot recipe. The HTTP
		// dispatcher also checks the actual job owner and originating grant.
		catalog := p.nativeCatalog()
		if catalog == nil || len(p.RoomIDs) == 0 {
			return false
		}
		for _, grant := range roomaccess.Permissions() {
			if !slices.Contains(p.Permissions, grant.ID) {
				continue
			}
			for _, id := range grant.OperationIDs() {
				if op, ok := catalog.Operation(id); ok && op.Mutation() && op.Callable() {
					if _, accepted := op.Responses["202"]; accepted && p.AllowsOperation(id, p.RoomIDs[0]) {
						return true
					}
				}
			}
		}
		return false
	case "runBotCapability", "prepareBotTask", "executeBotTask":
		return p.roleAllowsTask("dst_run")
	default:
		return roomaccess.Allows(p.Permissions, id, "")
	}
}

// The original plugin recipes retain their old contracts for existing keys.
// A restricted credential uses narrower native endpoints instead of receiving
// access to a workbench executor, cross-room diagnostics or cold backups.
var roleRecipes = sync.OnceValue(func() []BotCapability {
	list := BotCapabilities()
	for i := range list {
		c := &list[i]
		switch c.ID {
		case "room.status":
			c.Operation = "listRoomWorlds"
			c.NativeTools = []string{"api_listRoomWorlds"}
		case "room.backup.create":
			c.Operation = "createDistributedBackupSet"
			c.NativeTools = []string{"api_createDistributedBackupSet"}
			c.Title = "立即备份（不停服）"
			c.build = func(room string, _ map[string]any) apicontract.Input {
				return apicontract.Input{Path: map[string]any{"roomId": room}, Body: map[string]any{"mode": "hot-consistent"}}
			}
		case "player.resurrect":
			c.Operation = "resurrectRoomPlayer"
			c.NativeTools = []string{"api_resurrectRoomPlayer"}
			c.ResultKind = "job"
			c.Parameters = botSchema(map[string]any{"player_id": botString(128), "worldId": botString(255)}, "player_id")
			c.ParameterHints = map[string]string{"player_id": "player", "worldId": "world"}
			c.build = func(room string, p map[string]any) apicontract.Input {
				// players.Service resolves the current shard when worldId is absent.
				body := map[string]any{"confirmation": p["player_id"]}
				if world, ok := p["worldId"]; ok {
					body["worldId"] = world
				}
				return apicontract.Input{Path: map[string]any{"roomId": room, "playerId": p["player_id"]}, Body: body}
			}
		default:
			continue
		}
		c.SchemaRevision = botSchemaRevision(*c)
	}
	return list
})

func (p Principal) botRecipes() []BotCapability {
	if p.Role != "" {
		return roleRecipes()
	}
	return BotCapabilities()
}

func (p Principal) allowsRecipe(c BotCapability, room string) bool {
	if !p.AllowsRoom(room) || !p.AllowsOperation(c.Operation, room) {
		return false
	}
	if c.Operation == "runRoomAction" {
		return p.AllowsRoomAction(strings.TrimPrefix(c.ID, "room."))
	}
	return true
}

func (p Principal) roleAllowsTask(name string) bool {
	if len(p.RoomIDs) == 0 {
		return false
	}
	switch name {
	case "dst_find", "dst_result", "dst_read":
		return true
	}
	for _, c := range roleRecipes() {
		if (name == "dst_run" && c.Access == "write" || name == recommendedTask(c)) && p.allowsRecipe(c, p.RoomIDs[0]) {
			return true
		}
	}
	return false
}

// Only the trusted dispatch path can mark a bot call. No HTTP header or model
// argument supplies an identity to the audit log.
type botDispatchKey struct{}

func botContext(ctx context.Context) context.Context {
	return context.WithValue(ctx, botDispatchKey{}, true)
}
func (p Principal) BotDispatch(ctx context.Context) bool {
	bot, _ := ctx.Value(botDispatchKey{}).(bool)
	return bot || p.companionScope
}

// DecodeTokenInput rejects misspelled or ambiguous authority fields instead of
// silently treating them as an omitted optional ceiling and issuing a broad key.
func DecodeTokenInput(raw []byte) (TokenInput, error) {
	fields, err := strictBotJSONLimit(raw, 16<<10, 3)
	if err != nil {
		return TokenInput{}, ErrInvalid
	}
	for name, value := range fields {
		switch name {
		case "profile", "roomIds", "name", "days", "role", "permissions":
		default:
			return TokenInput{}, ErrInvalid
		}
		if (name == "permissions" || name == "role") && (value == nil || value == "") {
			return TokenInput{}, ErrInvalid
		}
	}
	var input TokenInput
	if json.Unmarshal(raw, &input) != nil || normalizeTokenScope(&input) != nil {
		return TokenInput{}, ErrInvalid
	}
	return input, nil
}

// Follow the generated schema's references when projecting a cloned tool.
func roleSchemaProperties(root map[string]any, sections ...string) map[string]any {
	defs, _ := root["$defs"].(map[string]any)
	props, _ := root["properties"].(map[string]any)
	for _, name := range sections {
		object, _ := props[name].(map[string]any)
		if ref, ok := object["$ref"].(string); ok {
			object, _ = defs[strings.TrimPrefix(ref, "#/$defs/")].(map[string]any)
		}
		props, _ = object["properties"].(map[string]any)
	}
	return props
}

func roleOperationHelp(p Principal, name string) ([]string, string) {
	if p.Role == "" || len(p.RoomIDs) == 0 {
		return nil, ""
	}
	switch name {
	case "api_runRoomAction":
		var choices []string
		for _, action := range []string{"start", "stop", "restart", "save"} {
			if p.AllowsRoomAction(action) {
				choices = append(choices, action)
			}
		}
		return choices, "可用房间操作为 " + strings.Join(choices, "、") + "。可用 worldIds 指定世界，省略时作用于整个房间。提交后可通过 getJob 查看本次任务。"
	case "api_createDistributedBackupSet":
		return []string{"hot-consistent"}, "只能创建不停服备份。提交后可通过 getJob 查看本次任务。"
	}
	return nil, ""
}

// Restrict action selectors in every discovery view. The returned schemas are
// descriptive only. CheckAPI and botCapability independently authorize calls.
func roleInputSchema(p Principal, name string, input map[string]any) (map[string]any, string) {
	if p.Role == "" || len(p.RoomIDs) == 0 {
		return input, ""
	}
	var field map[string]any
	choices, help := roleOperationHelp(p, name)
	switch name {
	case "api_runRoomAction":
		input = cloneGenericSchema(input)
		field, _ = roleSchemaProperties(input, "path")["action"].(map[string]any)
		body := roleSchemaProperties(input, "body")
		for key := range body {
			if key != "worldIds" {
				delete(body, key)
			}
		}
		defs, _ := input["$defs"].(map[string]any)
		delete(defs, "RuntimePerformanceMode")
	case "api_createDistributedBackupSet":
		input = cloneGenericSchema(input)
		field, _ = roleSchemaProperties(input, "body")["mode"].(map[string]any)
	case "dst_servers", "dst_player", "dst_world", "dst_server_action", "dst_player_action":
		input = cloneGenericSchema(input)
		selector := "view"
		if taskNames[name] {
			selector = "action"
		}
		field, _ = roleSchemaProperties(input)[selector].(map[string]any)
		for _, c := range roleRecipes() {
			if recommendedTask(c) == name && p.allowsRecipe(c, p.RoomIDs[0]) {
				if choice, ok := recommendedTaskInput(c)[selector].(string); ok {
					choices = append(choices, choice)
				}
			}
		}
		help = "可用查询为 " + strings.Join(choices, "、") + "。用 dst_find 获取参数。"
		if taskNames[name] {
			help = "可准备的操作为 " + strings.Join(choices, "、") + "。用 dst_find 获取参数，准备后使用 dst_run execute 提交同一 taskRef。"
		}
	default:
		return input, ""
	}
	if field != nil {
		field["enum"] = choices
		field["description"] = help
	}
	return input, help
}
