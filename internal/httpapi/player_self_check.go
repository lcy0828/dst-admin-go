package httpapi

import (
	"regexp"
	"sync"
	"time"

	"dont/internal/aicontrol"
	"github.com/gin-gonic/gin"
)

// A report is a point-in-time observation from one group, never a heartbeat or
// an authorization decision. Only the latest group per room is kept, without
// a platform identity, text, or a bot-supplied timestamp.
type companionReport struct {
	PluginVersion      string `json:"pluginVersion"`
	QueriesEnabled     bool   `json:"queriesEnabled"`
	BroadcastEnabled   bool   `json:"broadcastEnabled"`
	MaintenanceEnabled bool   `json:"maintenanceEnabled"`
	ChatEnabled        bool   `json:"chatEnabled"`
	LastDelivery       string `json:"lastDelivery"`
	PrivateDelivery    string `json:"privateDelivery"`
}

var companionVersion = regexp.MustCompile(`^v?[0-9]{1,4}\.[0-9]{1,4}\.[0-9]{1,4}$`)

func deliveryStatus(s string) bool {
	switch s {
	case "none", "sent", "not_sent", "unknown", "sending", "expired":
		return true
	}
	return false
}

func (r companionReport) valid() bool {
	return companionVersion.MatchString(r.PluginVersion) && deliveryStatus(r.LastDelivery) &&
		deliveryStatus(r.PrivateDelivery) && (r.BroadcastEnabled || !r.ChatEnabled && !r.MaintenanceEnabled)
}

type checkObservation struct {
	companionReport
	ReceivedAt time.Time `json:"receivedAt"`
	keyID      string
}

type companionChecks struct {
	APIEnabled       bool              `json:"apiEnabled"`
	FullKeyAvailable bool              `json:"fullKeyAvailable"`
	ActivityEnabled  bool              `json:"activityEnabled"`
	Latest           *checkObservation `json:"latest,omitempty"`
}

type companionCheckCache struct {
	mu    sync.Mutex
	rooms map[string]checkObservation
}

const maxCheckRooms = 256

func (s *companionCheckCache) put(room string, v checkObservation) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.rooms == nil {
		s.rooms = make(map[string]checkObservation)
	}
	if _, ok := s.rooms[room]; !ok && len(s.rooms) >= maxCheckRooms {
		oldest := ""
		for id, entry := range s.rooms {
			if oldest == "" || entry.ReceivedAt.Before(s.rooms[oldest].ReceivedAt) {
				oldest = id
			}
		}
		delete(s.rooms, oldest)
	}
	s.rooms[room] = v
}

func (h *PlayerSelfHandler) ForgetCheck(room string) {
	h.checks.mu.Lock()
	defer h.checks.mu.Unlock()
	delete(h.checks.rooms, room)
}

func (s *companionCheckCache) latest(room string, now time.Time) checkObservation {
	s.mu.Lock()
	defer s.mu.Unlock()
	v := s.rooms[room]
	// A report can arrive between the caller reading the clock and
	// acquiring this lock. Do not delete a newer observation.
	if now.Before(v.ReceivedAt) {
		return checkObservation{}
	}
	if now.Sub(v.ReceivedAt) >= 24*time.Hour {
		delete(s.rooms, room)
		return checkObservation{}
	}
	return v
}

// Fail independently of approvals and settings. A missing optional section is
// preferable to reporting that an unreadable setting has been switched off.
func (h *PlayerSelfHandler) connectionChecks(room string) *companionChecks {
	if h.Connections == nil || h.Activity == nil {
		return nil
	}
	config, err := h.Connections.Config()
	if err != nil {
		return nil
	}
	keys, err := h.Connections.Tokens()
	if err != nil {
		return nil
	}
	activity, err := h.Activity.Settings(room)
	if err != nil {
		return nil
	}
	checks := &companionChecks{APIEnabled: config.Enabled, ActivityEnabled: activity.Enabled}
	now := time.Now().UTC()
	v := h.checks.latest(room, now)
	for _, key := range keys {
		p := aicontrol.Principal{Profile: key.Profile, Role: key.Role, RoomIDs: key.RoomIDs}
		if p.Restricted() || !key.ExpiresAt.After(now) || key.ID == "" {
			continue
		}
		checks.FullKeyAvailable = true
		if config.Enabled && v.keyID == key.ID {
			checks.Latest = &v
		}
	}
	return checks
}

func (h *PlayerSelfHandler) check(c *gin.Context) {
	if !privateCompanion(c) {
		return
	}
	var in companionReport
	if !idempotencyKeyPattern.MatchString(c.GetHeader(idempotencyRequestHeader)) ||
		!roomAccessBody(c, 1024, &in, []string{"pluginVersion", "queriesEnabled", "broadcastEnabled", "maintenanceEnabled", "chatEnabled", "lastDelivery", "privateDelivery"}) || !in.valid() {
		Failure(c, 422, "SELF_CHECK_INVALID", "请检查伴随助手版本和接入检查内容", nil)
		return
	}
	if !h.available(c) {
		return
	}
	room := c.Param("roomId")
	release, ok := selfLease(c)
	if !ok {
		return
	}
	defer release()
	var received time.Time
	err := h.Rooms.WithRoomPresence(room, func() error {
		received = time.Now().UTC()
		h.checks.put(room, checkObservation{in, received, automationPrincipal(c).ID})
		return nil
	})
	selfResponse(c, gin.H{"receivedAt": received}, err)
}
