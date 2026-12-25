package aicontrol

import (
	"slices"

	"dont/internal/apicontract"
)

// ConfigurePlayerPrivacy connects the controller's room settings at startup.
// Workers and old installations do not advertise the transport.
func (s *Service) ConfigurePlayerPrivacy(source func() ([]string, []string, error)) {
	s.playerPrivacy = source
}

func (s *Service) PlayerPrivacy() (enabled, protected []string, supported bool, err error) {
	if s.playerPrivacy == nil {
		return nil, nil, false, nil
	}
	enabled, protected, err = s.playerPrivacy()
	return enabled, protected, true, err
}

// This ceiling only applies to ordinary users delegated by the companion.
// Independent panel, administrator and MCP credentials retain their own grants.
func (p Principal) PrivatePlayerRoom(room string) bool {
	return slices.Contains(p.privatePlayerRooms, room)
}

func (p Principal) personalRead(id string) bool {
	// Personal read categories are inherited by future operations. The one
	// exception is the online roster, which has a separate HTTP projection.
	if id == "listRoomPlayers" {
		return false
	}
	if op := p.operation(id); op != nil {
		policy := op.ExecutionPolicy()
		if policy.Access == "read" && (policy.Category == "profile" || policy.Category == "inventory") {
			return true
		}
	}
	switch id {
	case "readRoomNotificationEvents", "streamRoomNotifications", "listRoomRecentEvents",
		"listRoomChatLogs", "streamRoomChatLogs", "getRoomLogs", "getWorldLog",
		"downloadWorldLog", "streamWorldLog", "listStructuredLogs", "getRoomAccessLists",
		"getRoomWorldQueryRun", "getRoomTeleportPreview":
		return true
	}
	return false
}

func (p Principal) allPlayerRoomsPrivate() bool {
	if len(p.privatePlayerRooms) == 0 {
		return false
	}
	for _, room := range p.RoomIDs {
		if !p.PrivatePlayerRoom(room) {
			return false
		}
	}
	return true
}

func (p Principal) checkPrivateRead(id string, room string, in apicontract.Input) error {
	if !p.PrivatePlayerRoom(room) {
		return nil
	}
	switch id {
	case "listRoomPlayers":
		if status, ok := in.Query["status"]; ok && status != "online" {
			return ErrDenied
		}
		if scope, ok := in.Query["scope"]; ok && scope != "current" {
			return ErrDenied
		}
		if include, ok := in.Query["includeAccessLists"]; ok && include != false {
			return ErrDenied
		}
		// Full-text search also matches platform net IDs, which are not public.
		if query, ok := in.Query["query"]; ok && query != "" {
			return ErrDenied
		}
	case "queryRoomWorld":
		switch in.Path["queryId"] {
		case "entity_count", "world_info", "landmarks":
		default:
			return ErrDenied
		}
	}
	return nil
}
