package httpapi

import (
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"dont/internal/aicontrol"
	"dont/internal/authn"
	"dont/internal/operationlog"
	"dont/internal/roomaccess"
	"dont/internal/roomops"
	"dont/internal/rooms"
	"github.com/gin-gonic/gin"
)

// This is an owner-only control plane. Even a full-access MCP credential
// cannot provision interactive logins or view another operator's history.
type TeamHandler struct {
	Auth  *authn.Service
	Rooms *rooms.Service
	Log   *operationlog.Store
}

func (h TeamHandler) Register(v2 *gin.RouterGroup) {
	g := v2.Group("/system", func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		raw, _ := c.Get(authn.ContextAdminKey)
		admin, _ := raw.(authn.Admin)
		if _, session := c.Get(authn.ContextSessionKey); !session || !admin.IsOwner() || c.GetBool("dst_admin.ai_action") {
			Failure(c, 403, "OWNER_REQUIRED", "只有服主本人可以管理成员和查看操作记录", nil)
			return
		}
		c.Next()
	})
	g.GET("/members", h.list)
	g.POST("/members", h.save)
	g.PUT("/members/:memberId", h.save)
	g.DELETE("/members/:memberId", h.remove)
	g.GET("/operation-records", h.records)
}

func (h TeamHandler) list(c *gin.Context) {
	items, err := h.Auth.ListMembers()
	if err != nil {
		memberFailure(c, err)
		return
	}
	policy := h.Auth.PasswordPolicy()
	Success(c, 200, gin.H{"items": items, "permissions": aicontrol.RoomPermissions(), "roles": roomaccess.Roles(),
		"passwordPolicy": gin.H{"minimumLength": policy.MinimumLength, "maximumBytes": 72, "requireComplexity": policy.RequireComplexity}})
}

// Lock the named rooms in a stable order for the short grant transaction. A
// busy or missing room must be selected again instead of authorizing a future
// room which happens to be created under that directory name.
func (h TeamHandler) ValidateRooms(c *gin.Context, ids []string) (func(), bool) {
	if len(ids) == 0 || len(ids) > 64 {
		memberFailure(c, authn.ErrMemberInvalid)
		return nil, false
	}
	ordered := slices.Clone(ids)
	slices.Sort(ordered)
	releases := make([]func(), 0, len(ids))
	release := func() {
		for i := len(releases) - 1; i >= 0; i-- {
			releases[i]()
		}
	}
	for i, id := range ordered {
		if _, err := rooms.DecodeID(id); err != nil || len(id) > 512 || i > 0 && id == ordered[i-1] {
			release()
			memberFailure(c, authn.ErrMemberInvalid)
			return nil, false
		}
		_, unlock, err := roomops.TryAcquire(c.Request.Context(), id)
		if err != nil {
			release()
			Failure(c, 409, "ROOM_BUSY", "选中的房间正在执行其他操作，请稍后再试", nil)
			return nil, false
		}
		releases = append(releases, unlock)
	}
	unlock, err := h.Rooms.HoldRoomPresence(ordered)
	if err != nil {
		release()
		Failure(c, 409, "MEMBER_ROOM_UNAVAILABLE", "找不到选中的房间，请刷新后重新选择", nil)
		return nil, false
	}
	releases = append(releases, unlock)
	return release, true
}

func (h TeamHandler) save(c *gin.Context) {
	creating := c.Request.Method == http.MethodPost
	required := []string{"username", "role", "roomIds", "disabled"}
	optional := []string{"permissions"}
	id := 0
	if creating {
		required = append(required, "password")
	} else {
		required = append(required, "revision")
		optional = append(optional, "password")
		var err error
		id, err = strconv.Atoi(c.Param("memberId"))
		if err != nil || id <= 0 {
			memberFailure(c, authn.ErrMemberInvalid)
			return
		}
	}
	var in authn.MemberInput
	if !roomAccessBody(c, 48<<10, &in, required, optional...) {
		memberFailure(c, authn.ErrMemberInvalid)
		return
	}
	// Existing room grants are protected by the member revision, including
	// when the room is deleted. Revoking access must not wait for a running job.
	added := in.RoomIDs
	enabling := false
	if !creating {
		current, err := h.Auth.Member(id)
		if err != nil {
			memberFailure(c, err)
			return
		}
		if in.Revision != current.Revision {
			memberFailure(c, authn.ErrMemberConflict)
			return
		}
		if in.Role == current.Role && in.Permissions == nil {
			in.Permissions = current.Permissions
		}
		enabling = current.Disabled && !in.Disabled
		if !enabling {
			added = slices.DeleteFunc(slices.Clone(in.RoomIDs), func(id string) bool {
				return slices.Contains(current.RoomIDs, id)
			})
		}
	}
	var err error
	in.Permissions, err = roomaccess.Normalize(in.Role, in.Permissions)
	if err != nil {
		memberFailure(c, authn.ErrMemberInvalid)
		return
	}
	if len(added) > 0 {
		release, ok := h.ValidateRooms(c, added)
		if !ok {
			return
		}
		defer release()
	}
	var member authn.Member
	status := http.StatusOK
	if creating {
		member, err = h.Auth.CreateMember(in)
		status = http.StatusCreated
	} else {
		member, err = h.Auth.UpdateMember(id, in)
	}
	if err != nil {
		memberFailure(c, err)
		return
	}
	c.Set(operationTarget, "#"+strconv.Itoa(member.ID)+" "+member.Username)
	switch {
	case member.Disabled:
		c.Set(operationAction, "disable")
	case enabling:
		c.Set(operationAction, "enable")
	case !creating && in.Password != "":
		c.Set(operationAction, "resetPassword")
	default:
		c.Set(operationAction, member.Role)
	}
	Success(c, status, member)
}

func (h TeamHandler) remove(c *gin.Context) {
	id, e := strconv.Atoi(c.Param("memberId"))
	q, qe := url.ParseQuery(c.Request.URL.RawQuery)
	revision, re := strconv.ParseInt(q.Get("revision"), 10, 64)
	if e != nil || id <= 0 || qe != nil || re != nil || revision < 1 || len(q) != 1 || len(q["revision"]) != 1 {
		memberFailure(c, authn.ErrMemberInvalid)
		return
	}
	if err := h.Auth.DeleteMember(id, revision); err != nil {
		memberFailure(c, err)
		return
	}
	c.Set(operationTarget, "#"+strconv.Itoa(id))
	Success(c, 200, gin.H{"deleted": true})
}

func memberFailure(c *gin.Context, err error) {
	switch {
	case errors.Is(err, authn.ErrMemberNotFound):
		Failure(c, 404, "MEMBER_NOT_FOUND", "找不到这个成员", nil)
	case errors.Is(err, authn.ErrMemberConflict):
		Failure(c, 409, "MEMBER_CONFLICT", "用户名已使用或账号已被修改，请刷新后重试", nil)
	case errors.Is(err, authn.ErrMemberInvalid):
		Failure(c, 422, "MEMBER_INVALID", "请检查用户名、房间和权限。玩家操作需要同时允许查看玩家", nil)
	case errors.Is(err, authn.ErrPasswordTooLong), errors.Is(err, authn.ErrWeakPassword), errors.Is(err, authn.ErrPasswordComplexity):
		Failure(c, 422, "PASSWORD_POLICY", "请按当前密码要求设置密码", nil)
	default:
		Failure(c, 503, "MEMBER_STORAGE_ERROR", "暂时无法读取或保存成员信息", nil)
	}
}

func (h TeamHandler) records(c *gin.Context) {
	limit, le := strconv.Atoi(c.DefaultQuery("limit", "25"))
	offset, oe := strconv.Atoi(c.DefaultQuery("offset", "0"))
	f := operationlog.Filter{Actor: strings.TrimSpace(c.Query("actor")), Source: c.Query("source"), RoomID: c.Query("roomId"), Limit: limit, Offset: offset}
	if le != nil || oe != nil || limit < 1 || limit > 100 || offset < 0 || offset > 100000 || len(f.Actor) > 512 || len(f.RoomID) > 512 ||
		!slices.Contains([]string{"", "panel", "ai", "mcp", "astrbot"}, f.Source) {
		Failure(c, 422, "OPERATION_FILTER_INVALID", "请检查筛选条件和页码", nil)
		return
	}
	items, total, err := h.Log.List(f)
	if err != nil {
		Failure(c, 503, "OPERATION_LOG_UNAVAILABLE", "暂时无法读取操作记录", nil)
		return
	}
	Success(c, 200, gin.H{"items": items, "total": total, "limit": limit, "offset": offset})
}
