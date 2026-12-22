package httpapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"sync"
	"time"
	"unicode/utf8"

	"dont/internal/roomcheck"
	"dont/internal/roomops"
	"dont/internal/rooms"
	"dont/internal/roomshare"
	"github.com/gin-gonic/gin"
)

type RoomAccessHandler struct {
	member      bool
	checks      *roomcheck.Service
	invitations *roomcheck.Invitations
	shares      *roomshare.Service
	visitors    chan struct{}
	mu          sync.Mutex
	minute      int64
	counts      map[string]int
	total       int
}

func NewRoomAccessHandler(checks *roomcheck.Service, invitations *roomcheck.Invitations, shares *roomshare.Service, member bool) *RoomAccessHandler {
	return &RoomAccessHandler{member: member, checks: checks, invitations: invitations, shares: shares, visitors: make(chan struct{}, 8), counts: make(map[string]int)}
}

func (h *RoomAccessHandler) Register(v2 *gin.RouterGroup) {
	group := v2.Group("/rooms/:roomId", func(c *gin.Context) { c.Header("Cache-Control", "no-store"); c.Next() })
	group.GET("/start-check", h.check)
	group.POST("/start-check/invitation", h.invite)
	group.GET("/share", h.manage)
	group.PUT("/share", h.manage)
	group.DELETE("/share", h.manage)
}

func accessResult(c *gin.Context, data any, err error) {
	switch {
	case err == nil:
		Success(c, 200, data)
	case errors.Is(err, rooms.ErrRoomNotFound), errors.Is(err, rooms.ErrInvalidID), errors.Is(err, roomshare.ErrUnavailable):
		NotFound(c)
	case errors.Is(err, roomshare.ErrInvalid):
		Failure(c, 422, "SHARE_INVALID", roomshare.ErrInvalid.Error(), nil)
	case errors.Is(err, roomops.ErrBusy):
		Failure(c, 409, "ROOM_BUSY", "房间正在进行其他操作，请稍后重试", nil)
	case errors.Is(err, roomshare.ErrConflict):
		Failure(c, 409, "SHARE_CHANGED", roomshare.ErrConflict.Error(), nil)
	case errors.Is(err, roomshare.ErrKey):
		Failure(c, 503, "SHARE_KEY_UNAVAILABLE", roomshare.ErrKey.Error(), nil)
	case errors.Is(err, roomcheck.ErrCheckBusy):
		Failure(c, 429, "CHECK_BUSY", roomcheck.ErrCheckBusy.Error(), nil)
	case errors.Is(err, roomcheck.ErrInvitationLimit):
		Failure(c, 422, "CHECK_LIMIT", roomcheck.ErrInvitationLimit.Error(), nil)
	case errors.Is(err, roomcheck.ErrInvitationBusy):
		Failure(c, 429, "CHECK_BUSY", roomcheck.ErrInvitationBusy.Error(), nil)
	default:
		Failure(c, 503, "ROOM_ACCESS_UNAVAILABLE", "暂时无法读取房间或保存设置，请稍后重试", nil)
	}
}

func (h *RoomAccessHandler) check(c *gin.Context) {
	ctx, id := c.Request.Context(), c.Param("roomId")
	report, err := h.checks.Check(ctx, id)
	if err == nil {
		switch {
		case h.member:
			report.Add(roomcheck.Item{Code: "external", Title: "好友试连", Status: roomcheck.Unknown, Reason: "member_read_only", Message: "请在管理中心邀请朋友试连。"})
		case slices.ContainsFunc(report.Checks, func(item roomcheck.Item) bool { return item.Code == "limit" }):
			report.Add(roomcheck.Item{Code: "external", Title: "好友试连", Status: roomcheck.Unknown, Reason: "world_limit", Message: roomcheck.ErrInvitationLimit.Error()})
		default:
			report.Add(h.invitations.External(ctx, id))
		}
	}
	accessResult(c, report, err)
}

// Reject unexpected fields, duplicate keys and nulls. Requests here are flat
// JSON objects and never carry query strings, credentials or auth overrides.
func roomAccessBody(c *gin.Context, limit int64, target any, required []string, optional ...string) bool {
	if c.ContentType() != "application/json" || c.Request.URL.RawQuery != "" {
		return false
	}
	data, err := io.ReadAll(http.MaxBytesReader(c.Writer, c.Request.Body, limit))
	if err != nil || !utf8.Valid(data) {
		return false
	}
	fields := make(map[string]bool)
	for _, key := range required {
		fields[key] = true
	}
	for _, key := range optional {
		fields[key] = false
	}
	d := json.NewDecoder(bytes.NewReader(data))
	if t, err := d.Token(); err != nil || t != json.Delim('{') {
		return false
	}
	for d.More() {
		key, err := d.Token()
		if err != nil {
			return false
		}
		name, ok := key.(string)
		if _, exists := fields[name]; !ok || !exists {
			return false
		}
		delete(fields, name)
		var v json.RawMessage
		if d.Decode(&v) != nil || string(v) == "null" {
			return false
		}
	}
	for _, missing := range fields {
		if missing {
			return false
		}
	}
	if json.Unmarshal(data, target) != nil {
		return false
	}
	if request, ok := target.(*roomshare.SaveRequest); ok {
		_, omitHost := fields["host"]
		_, omitPort := fields["port"]
		if omitHost != omitPort || !omitHost && (request.Host == "" || request.Port == 0) {
			return false
		}
	}
	return true
}

func (h *RoomAccessHandler) invite(c *gin.Context) {
	if !roomAccessBody(c, 128, &struct{}{}, nil) {
		Failure(c, 400, "INVALID_REQUEST", "请重新发起试连", nil)
		return
	}
	invitation, err := h.invitations.Create(c.Param("roomId"))
	accessResult(c, invitation, err)
}

func (h *RoomAccessHandler) manage(c *gin.Context) {
	var result roomshare.Settings
	var err error
	id := c.Param("roomId")
	switch c.Request.Method {
	case http.MethodGet:
		result, err = h.shares.Get(id)
	case http.MethodPut:
		var request roomshare.SaveRequest
		if !roomAccessBody(c, 32<<10, &request, []string{"revision", "announcement", "rules", "maintenance", "rotate"}, "host", "port", "validHours") {
			Failure(c, 400, "INVALID_REQUEST", "请检查分享设置", nil)
			return
		}
		result, err = h.shares.Save(id, request)
	case http.MethodDelete:
		var request struct {
			Revision string `json:"revision"`
		}
		if !roomAccessBody(c, 256, &request, []string{"revision"}) || request.Revision == "" || len(request.Revision) > 36 {
			Failure(c, 400, "INVALID_REQUEST", "请重新打开分享设置", nil)
			return
		}
		result, err = h.shares.Revoke(id, request.Revision)
	}
	result.ReadOnly = h.member
	accessResult(c, result, err)
}

func (h *RoomAccessHandler) admit(ip string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	minute := time.Now().Unix() / 60
	if minute != h.minute {
		clear(h.counts)
		h.total = 0
		h.minute = minute
	}
	if h.total >= 600 || h.counts[ip] >= 60 {
		return false
	}
	h.counts[ip]++
	h.total++
	return true
}

// Visit is intentionally mounted as one exact POST outside the management
// group. It cannot select a room ID, destination, operation or Runtime target.
func (h *RoomAccessHandler) Visit(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	c.Header("Referrer-Policy", "no-referrer")
	c.Header("X-Robots-Tag", "noindex, nofollow")
	busy := func() { c.Header("Retry-After", "15"); Failure(c, 429, "SHARE_BUSY", roomshare.ErrBusy.Error(), nil) }
	if !h.admit(c.ClientIP()) {
		busy()
		return
	}
	select {
	case h.visitors <- struct{}{}:
		defer func() { <-h.visitors }()
	default:
		busy()
		return
	}
	var request struct {
		Token string `json:"token"`
	}
	if !roomAccessBody(c, 256, &request, []string{"token"}) {
		NotFound(c)
		return
	}
	result, err := h.shares.Visit(c.Request.Context(), request.Token)
	if errors.Is(err, roomshare.ErrBusy) {
		busy()
		return
	}
	if errors.Is(err, roomshare.ErrUnavailable) {
		NotFound(c)
		return
	}
	if err != nil {
		Failure(c, http.StatusServiceUnavailable, "ROOM_ACCESS_UNAVAILABLE", "暂时无法读取房间，请稍后重试", nil)
		return
	}
	Success(c, http.StatusOK, result)
}
