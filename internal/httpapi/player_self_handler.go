package httpapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"
	"unicode"

	"dont/internal/aicontrol"
	"dont/internal/authn"
	"dont/internal/playeractivity"
	"dont/internal/players"
	"dont/internal/playerself"
	"dont/internal/roomops"
	"dont/internal/rooms"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

type selfPlayerSource interface {
	inventoryService
	PlayerSnapshot(string, string) (players.Player, error)
	SyncPassivePlayers(context.Context, string) error
}
type selfActivitySource interface {
	Settings(string) (playeractivity.Settings, error)
	PersonalEvents(string, playeractivity.Query) (playeractivity.Page, error)
}

type PlayerSelfHandler struct {
	Service     *playerself.Service
	Connections *aicontrol.Store
	checks      companionCheckCache
	Rooms       *rooms.Service
	Players     selfPlayerSource
	Activity    selfActivitySource
	Member      bool
	reads       chan struct{}
}

func (h *PlayerSelfHandler) Register(v2 *gin.RouterGroup) {
	h.reads = make(chan struct{}, 2)
	group := v2.Group("/rooms/:roomId/player-self", func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		_, session := c.Get(authn.ContextSessionKey)
		if !session || !requestAdmin(c).IsOwner() || c.GetBool("dst_admin.ai_action") {
			Failure(c, 403, "OWNER_REQUIRED", "请用服主账号管理玩家自助", nil)
			return
		}
		if !h.available(c) {
			return
		}
		c.Next()
	})
	group.GET("", h.dashboard)
	group.PUT("", h.configure)
	group.DELETE("/bindings/:bindingId", h.revoke)
	group.POST("/applications/:applicationId/review", h.review)
	v2.POST("/rooms/:roomId/bot/player-self", h.bot)
	v2.POST("/rooms/:roomId/bot/player-self/check", h.check)
}

func (h *PlayerSelfHandler) available(c *gin.Context) bool {
	if h.Member {
		Failure(c, http.StatusLocked, "FLEET_MEMBER_READ_ONLY", "请在管理中心使用玩家自助", nil)
		return false
	}
	if err := h.Rooms.CheckRoomPresence(c.Param("roomId")); err != nil {
		selfFailure(c, err)
		return false
	}
	return true
}

func (h *PlayerSelfHandler) dashboard(c *gin.Context) {
	room := c.Param("roomId")
	v, err := h.Service.Dashboard(room)
	if err != nil {
		selfFailure(c, err)
		return
	}
	Success(c, 200, struct {
		playerself.Dashboard
		Checks *companionChecks `json:"checks,omitempty"`
	}{v, h.connectionChecks(room)})
}

func selfLease(c *gin.Context) (func(), bool) {
	ctx, release, err := roomops.TryAcquire(c.Request.Context(), c.Param("roomId"))
	if err != nil {
		selfFailure(c, playerself.ErrBusy)
		return nil, false
	}
	c.Request = c.Request.WithContext(ctx)
	return release, true
}

func (h *PlayerSelfHandler) configure(c *gin.Context) {
	room := c.Param("roomId")
	var in playerself.Settings
	if !roomAccessBody(c, 1024, &in, []string{"enabled", "selfOnly", "revision"}) {
		selfFailure(c, playerself.ErrInvalid)
		return
	}
	release, ok := selfLease(c)
	if !ok {
		return
	}
	defer release()
	var v playerself.Settings
	err := h.Rooms.WithRoomPresence(room, func() error {
		var err error
		v, err = h.Service.Configure(room, in.Enabled, in.SelfOnly, in.Revision)
		return err
	})
	action := "disable"
	if in.Enabled {
		action = "enable"
		if in.SelfOnly {
			action = "private"
		}
	}
	c.Set(operationAction, action)
	selfResponse(c, v, err)
}

func (h *PlayerSelfHandler) revoke(c *gin.Context) {
	id := c.Param("bindingId")
	if uuid.Validate(id) != nil || c.Request.URL.RawQuery != "" || c.Request.ContentLength != 0 || len(c.Request.TransferEncoding) > 0 {
		selfFailure(c, playerself.ErrInvalid)
		return
	}
	release, ok := selfLease(c)
	if !ok {
		return
	}
	defer release()
	c.Set(operationTarget, id)
	err := h.Service.Revoke(c.Param("roomId"), id)
	selfResponse(c, gin.H{"deleted": true}, err)
}

func (h *PlayerSelfHandler) review(c *gin.Context) {
	id := c.Param("applicationId")
	var body struct {
		Approve bool `json:"approve"`
	}
	if uuid.Validate(id) != nil || !roomAccessBody(c, 1024, &body, []string{"approve"}) {
		selfFailure(c, playerself.ErrInvalid)
		return
	}
	c.Set(operationTarget, id)
	if body.Approve {
		c.Set(operationAction, "approve")
	} else {
		c.Set(operationAction, "reject")
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 60*time.Second)
	defer cancel()
	result, err := h.Service.Review(ctx, c.Param("roomId"), id, body.Approve)
	selfResponse(c, result, err)
}

type playerSelfRequest struct {
	Identity  []string `json:"identity"`
	Action    string   `json:"action"`
	BindingID *string  `json:"bindingId"`
	PlayerID  *string  `json:"playerId"`
	Reason    *string  `json:"reason"`
	Days      *int     `json:"days"`
	SourceID  *string  `json:"sourceId"`
	WorldID   *string  `json:"worldId"`
}

func (in playerSelfRequest) valid() bool {
	if len(in.Identity) != 4 {
		return false
	}
	for _, part := range in.Identity {
		if part == "" || len(part) > 255 || strings.TrimSpace(part) != part || strings.IndexFunc(part, unicode.IsControl) >= 0 {
			return false
		}
	}
	if (in.WorldID != nil) != (in.SourceID != nil) {
		return false
	}
	if in.WorldID != nil {
		if _, err := rooms.DecodeID(*in.WorldID); err != nil || len(*in.WorldID) > 255 {
			return false
		}
	}
	if (in.BindingID != nil) != (in.Action == "unlink") || in.BindingID != nil && uuid.Validate(*in.BindingID) != nil ||
		(in.PlayerID != nil || in.Reason != nil) && in.Action != "apply" ||
		in.Days != nil && (in.Action != "deaths" && in.Action != "activity" || *in.Days < 1 || *in.Days > 30) ||
		in.SourceID != nil && (in.Action != "inventory" || len(*in.SourceID) != 64 || strings.Trim(*in.SourceID, "0123456789abcdef") != "") {
		return false
	}
	switch in.Action {
	case "status", "challenge", "verify", "cancel", "unlink", "profile", "inventory", "apply", "deaths", "activity":
		return true
	}
	return false
}

// A binding survives key rotation and a change of group for the same bot.
// The room is part of the digest and the database key. Neither conversation
// names nor raw platform account numbers are saved in the directory or audit.
func (in playerSelfRequest) actor(room string) string {
	raw, _ := json.Marshal([]string{"player-self-v1", room, in.Identity[0], in.Identity[1], in.Identity[3]})
	key := sha256.Sum256(raw)
	return hex.EncodeToString(key[:])
}

func selfText(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func privateCompanion(c *gin.Context) bool {
	c.Header("Cache-Control", "no-store")
	p := automationPrincipal(c)
	if p.ID == "" || p.Restricted() || p.Profile != aicontrol.ProfilePanelManage || !requestAdmin(c).IsOwner() ||
		c.GetBool("dst_admin.ai_action") || aicontrol.IsModelChannel(c.Request.Context()) {
		Failure(c, 403, "SELF_PRIVATE_ONLY", "请通过已接入的机器人私有连接使用玩家自助", nil)
		return false
	}
	return true
}

func (h *PlayerSelfHandler) bot(c *gin.Context) {
	if !privateCompanion(c) {
		return
	}
	var in playerSelfRequest
	if !idempotencyKeyPattern.MatchString(c.GetHeader(idempotencyRequestHeader)) ||
		!roomAccessBody(c, 4096, &in, []string{"identity", "action"}, "playerId", "bindingId", "reason", "days", "sourceId", "worldId") || !in.valid() {
		selfFailure(c, playerself.ErrInvalid)
		return
	}
	if !h.available(c) {
		return
	}
	room := c.Param("roomId")
	actor := in.actor(room)
	c.Set(operationAction, in.Action)
	c.Set(operationTarget, actor[:10])
	if in.Action == "status" {
		status, err := h.Service.Status(room, actor)
		selfResponse(c, status, err)
		return
	}
	switch in.Action {
	case "profile", "inventory", "activity", "deaths":
		h.personal(c, in, room, actor)
		return
	}
	release, ok := selfLease(c)
	if !ok {
		return
	}
	defer release()
	var value any
	var err error
	switch in.Action {
	case "challenge":
		value, err = h.Service.Challenge(room, actor)
	case "verify":
		value, err = h.Service.Verify(c.Request.Context(), room, actor)
	case "cancel":
		value, err = gin.H{"deleted": true}, h.Service.Cancel(room, actor)
	case "unlink":
		value, err = gin.H{"deleted": true}, h.Service.Unlink(room, actor, *in.BindingID)
	case "apply":
		value, err = h.Service.Apply(room, actor, selfText(in.PlayerID), selfText(in.Reason))
	}
	selfResponse(c, value, err)
}

func selfResponse(c *gin.Context, value any, err error) {
	if err != nil {
		selfFailure(c, err)
		return
	}
	Success(c, 200, value)
}

func selfFailure(c *gin.Context, err error) {
	switch {
	case errors.Is(err, playerself.ErrInvalid), errors.Is(err, rooms.ErrInvalidID):
		Failure(c, 422, "SELF_INVALID", "请检查游戏 ID、申请理由和查询范围", nil)
	case errors.Is(err, playerself.ErrDisabled):
		Failure(c, 403, "SELF_DISABLED", "这个房间还没有开启玩家自助", nil)
	case errors.Is(err, playerself.ErrUnbound):
		Failure(c, 409, "SELF_UNBOUND", "请先绑定自己的游戏账号", nil)
	case errors.Is(err, playerself.ErrConflict):
		Failure(c, 409, "SELF_CONFLICT", "设置、绑定或申请已变化，请刷新后核对", nil)
	case errors.Is(err, playerself.ErrNotFound), errors.Is(err, rooms.ErrRoomNotFound):
		Failure(c, 404, "SELF_NOT_FOUND", "找不到房间或对应记录，请刷新后重试", nil)
	case errors.Is(err, playerself.ErrBusy), errors.Is(err, roomops.ErrBusy):
		Failure(c, 409, "SELF_BUSY", "房间正在处理其他操作，请稍后再试", nil)
	case errors.Is(err, playerself.ErrRateLimited):
		Failure(c, 429, "SELF_RATE_LIMITED", "操作较频繁，请稍后再试", nil)
	case errors.Is(err, playerself.ErrNoEvidence):
		Failure(c, 409, "SELF_NO_EVIDENCE", "尚未找到对应的游戏公屏消息，请核对验证码和房间", nil)
	case errors.Is(err, playerself.ErrAmbiguous):
		Failure(c, 409, "SELF_AMBIGUOUS", "多个玩家发送了相同的验证码，请重新绑定", nil)
	case errors.Is(err, playerself.ErrBlocked):
		Failure(c, 409, "SELF_BLOCKED", "玩家仍在封禁名单中，无法加入白名单", nil)
	case errors.Is(err, playerself.ErrUncertain):
		Failure(c, 409, "SELF_UNCERTAIN", "未能确认白名单是否已生效，请核对名单，避免重复提交", nil)
	default:
		Failure(c, 503, "SELF_UNAVAILABLE", "暂时无法核对游戏数据或保存设置，请稍后查看", nil)
	}
}
