package aicontrol

import (
	"slices"
	"strings"

	"dont/internal/apicontract"
	"dont/internal/roomaccess"
)

const (
	ProfileGameRead    = "game-read"
	ProfileGameManage  = "game-manage"
	ProfilePanelManage = "panel-manage"
)

// Policies are compiled from the native API definition, not a second operation list.
func (p Principal) nativeCatalog() *apicontract.Catalog {
	catalog := p.catalog
	if catalog == nil {
		catalog, _ = apicontract.Default()
	}
	return catalog
}

func (p Principal) operation(id string) *apicontract.Operation {
	if catalog := p.nativeCatalog(); catalog != nil {
		op, _ := catalog.Operation(id)
		return op
	}
	return nil
}

func (p Principal) operationPolicy(id string) string {
	if op := p.operation(id); op != nil && op.Callable() {
		return op.ExecutionPolicy().Profile
	}
	return ""
}

func (p Principal) allowsExposure(id string) bool {
	op := p.operation(id)
	return op == nil || !op.PanelOnly && (!op.ExecutionPolicy().PanelWide || p.AllowsGlobalTasks())
}

func (p Principal) Restricted() bool {
	return p.Role != "" || p.companionScope || p.Profile != "" && p.Profile != ProfilePanelManage || p.RoomID != "" || len(p.RoomIDs) > 0
}
func (p Principal) AllowsRoom(room string) bool {
	if (p.Role != "" || p.companionScope) && !slices.Contains(p.RoomIDs, room) {
		return false
	}
	if p.RoomID != "" && p.RoomID != room {
		return false
	}
	if len(p.RoomIDs) > 0 {
		return slices.Contains(p.RoomIDs, room)
	}
	return p.Profile == "" || p.Profile == ProfilePanelManage
}
func (p Principal) AllowsOperation(id, room string) bool {
	if p.PrivatePlayerRoom(room) && p.personalRead(id) || !p.allowsExposure(id) || p.Role != "" && !p.roleAllowsOperation(id) {
		return false
	}
	if id == "getBotProtocol" || id == "queryBotTask" || id == "getBotTask" {
		return true
	}
	if id == "prepareBotTask" || id == "executeBotTask" {
		return p.Profile == "" || p.Profile == ProfilePanelManage || p.Profile == ProfileGameManage
	}
	if room != "" && !p.AllowsRoom(room) {
		return false
	}
	if p.Profile == "" || p.Profile == ProfilePanelManage {
		return !p.Restricted() || p.companionPanel || room != "" || id == "listRooms" || id == "listBotCapabilities" || id == "getJob"
	}
	if id == "listRooms" || id == "listBotCapabilities" {
		return true
	}
	if id == "getJob" {
		return p.Profile == ProfileGameManage
	} // resource ownership checked by HTTP dispatcher
	if room == "" {
		return false
	}
	policy := p.operationPolicy(id)
	return policy == ProfileGameRead || p.Profile == ProfileGameManage && policy == ProfileGameManage
}

// AllowsGlobalTasks does not drop room filters for an explicitly delegated
// panel maintainer. Ordinary scoped credentials retain their old restrictions.
func (p Principal) AllowsGlobalTasks() bool { return !p.Restricted() || p.companionPanel }
func (p Principal) AllowsTool(name string) bool {
	if p.Role != "" {
		// Only canonical operations and their bounded dispatchers are exposed.
		// Legacy aggregate tools can combine reads outside the granted set.
		if name == discoverAPI || name == dispatchAPI {
			return true
		}
		if _, task := taskNames[name]; task {
			return p.roleAllowsTask(name)
		}
		id, native := strings.CutPrefix(name, apicontract.ToolPrefix)
		return native && len(p.RoomIDs) > 0 && p.AllowsOperation(id, p.RoomIDs[0])
	}
	if strings.HasPrefix(name, apicontract.ToolPrefix) {
		id := strings.TrimPrefix(name, apicontract.ToolPrefix)
		if !p.allowsExposure(id) {
			return false
		}
		if id == "getBotProtocol" || id == "queryBotTask" || id == "getBotTask" || id == "prepareBotTask" || id == "executeBotTask" {
			return p.AllowsOperation(id, "")
		}
	}
	if write, ok := taskNames[name]; ok {
		return !write || p.Profile == "" || p.Profile == ProfilePanelManage || p.Profile == ProfileGameManage
	}
	if p.Profile == "" || p.Profile == ProfilePanelManage {
		return true
	}
	if strings.HasPrefix(name, apicontract.ToolPrefix) {
		id := strings.TrimPrefix(name, apicontract.ToolPrefix)
		policy := p.operationPolicy(id)
		return policy == ProfileGameRead || p.Profile == ProfileGameManage && (policy == ProfileGameManage || id == "getJob")
	}
	return name == discoverAPI || name == dispatchAPI || name == "list_rooms" || name == "call_result" || p.Profile == ProfileGameManage && (name == "get_job" || name == "room_control")
}
func (p Principal) AllowsAPI(op *apicontract.Operation, in apicontract.Input) bool {
	return p.CheckAPI(op, in) == nil
}

func (p Principal) CheckAPI(op *apicontract.Operation, in apicontract.Input) error {
	room, _ := in.Path["roomId"].(string)
	if !p.AllowsOperation(op.ID, room) {
		return ErrDenied
	}
	if err := p.checkPrivateRead(op.ID, room, in); err != nil {
		return err
	}
	switch op.ID {
	case "runRoomAction":
		action, _ := in.Path["action"].(string)
		if (p.Role != "" || p.Profile == ProfileGameRead || p.Profile == ProfileGameManage) && !p.AllowsRoomAction(action) {
			return ErrDenied
		}
		if body, ok := in.Body.(map[string]any); ok && p.Role != "" {
			for name := range body {
				if name != "worldIds" {
					return ErrDenied
				}
			}
		}
	case "createDistributedBackupSet":
		if body, ok := in.Body.(map[string]any); ok && p.Role != "" {
			if mode, explicit := body["mode"]; explicit && mode != "hot-consistent" {
				return ErrDenied
			}
		}
	case "listRoomPlayers":
		_, err := p.playerListAccess(in)
		return err
	}
	return nil
}
func normalizeTokenScope(input *TokenInput) error {
	if input.Profile == "" {
		input.Profile = ProfilePanelManage
	}
	if !slices.Contains([]string{ProfileGameRead, ProfileGameManage, ProfilePanelManage}, input.Profile) || len(input.RoomIDs) > 64 {
		return ErrInvalid
	}
	for _, room := range input.RoomIDs {
		if room == "" || len(room) > 255 || strings.ContainsAny(room, "\x00\r\n") {
			return ErrInvalid
		}
	}
	slices.Sort(input.RoomIDs)
	input.RoomIDs = slices.Compact(input.RoomIDs)
	if input.Role != "" {
		grants, err := roomaccess.Normalize(input.Role, input.Permissions)
		if err != nil {
			return ErrInvalid
		}
		input.Permissions = grants
	} else if input.Permissions != nil {
		return ErrInvalid
	}
	if (input.Profile != ProfilePanelManage || input.Role != "") && len(input.RoomIDs) == 0 {
		return ErrInvalid
	}
	return nil
}
