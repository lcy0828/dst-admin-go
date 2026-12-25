package httpapi

import (
	"fmt"
	"log"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"dont/internal/aicontrol"
	"dont/internal/apicontract"
	"dont/internal/authn"
	"dont/internal/jobs"
	"dont/internal/operationlog"
	"dont/internal/players"
	"dont/internal/roomaccess"
	"dont/internal/rooms"
	"github.com/gin-gonic/gin"
)

const (
	operationKey    = "dst.team.operation"
	operationAction = "dst.team.action"
	operationTarget = "dst.team.target"
	submittedJobKey = "dst.team.submittedJob"
)

func requestAdmin(c *gin.Context) authn.Admin {
	value, _ := c.Get(authn.ContextAdminKey)
	admin, _ := value.(authn.Admin)
	return admin
}

func automationPrincipal(c *gin.Context) aicontrol.Principal {
	v, _ := c.Get(aiScopeKey)
	p, _ := v.(aicontrol.Principal)
	return p
}

func delegatedRequest(c *gin.Context) bool {
	admin := requestAdmin(c)
	return admin.ID > 0 && !admin.IsOwner() || automationPrincipal(c).Role != ""
}

func operator(c *gin.Context) (string, string) {
	source, identity := AutomationActor(c)
	if source != "" {
		return source, identity
	}
	return "panel", strconv.Itoa(requestAdmin(c).ID)
}

// Record the actual routed API operation, not the input URL, bot utterance,
// query parameters, credentials, or any nested tool response. The scope check
// runs inside this middleware so refused requests are visible to the owner.
func (h TeamHandler) Observe(catalog *apicontract.Catalog) gin.HandlerFunc {
	routes := operationRoutes(catalog)
	return func(c *gin.Context) {
		op := routes[c.Request.Method+" "+c.FullPath()]
		if op == nil {
			c.Next()
			return
		}
		id := op.ID
		c.Set(operationKey, id)
		c.Next()
		admin := requestAdmin(c)
		if admin.ID <= 0 || !recordOperation(c, op) {
			return
		}
		source, actorID := operator(c)
		actor, role := admin.Username, admin.Access().Role
		if p := automationPrincipal(c); p.ID != "" {
			actor, role = actorID, p.Profile
			if p.TokenName != "" {
				actor = p.TokenName
			}
			if p.Role != "" {
				role = p.Role
			}
		}
		r := operationlog.Record{
			Actor: actor, ActorID: actorID, Role: role, Source: source, OperationID: id, Status: c.Writer.Status(),
			RequestID: RequestID(c), Code: c.GetString("dst_admin.error_code"), Target: c.GetString(operationTarget),
			Action: c.GetString(operationAction), Replayed: c.Writer.Header().Get(idempotencyReplayHeader) == "true",
		}
		if room := c.Param("roomId"); len(room) <= 512 {
			if _, e := rooms.DecodeID(room); e == nil {
				r.RoomID = room
			}
		}
		if target := strings.TrimSpace(c.Param("playerId")); len(target) > 4 && players.ValidID(target) {
			r.Target = "…" + target[len(target)-4:]
		}
		switch a := c.Param("action"); a {
		case "start", "stop", "restart", "save":
			r.Action = a
		}
		if job, ok := c.Get(submittedJobKey); ok && !r.Replayed {
			ref := job.(submittedJob)
			r.JobID = ref.id
			if r.RoomID == "" {
				r.RoomID = ref.room
			}
		}
		if err := h.Log.Add(r); err != nil {
			// The operation may already be in progress. Never return an error
			// suggesting that a successful write should be repeated.
			log.Printf("[OperationLog] request_id=%s operation=%s failed to persist record: %v", r.RequestID, id, err)
		}
	}
}

type submittedJob struct{ id, room string }

func recordOperation(c *gin.Context, op *apicontract.Operation) bool {
	if c.Writer.Status() == http.StatusForbidden {
		return true
	}
	switch op.ID {
	case "invokeCompanionGateway", "prepareBotTask", "executeBotTask", "queryBotTask", "runBotCapability", "chatWithAI":
		// Successful dispatches are recorded once by the underlying operation.
		return c.Writer.Status() >= 400
	case "invokePlayerSelfService":
		return c.GetString(operationAction) != "status" || c.Writer.Status() >= 400
	case "getRoomPlayerSelfService", "getRoomPlayerInventory", "getRoomShare", "revealClusterToken", "downloadSessionSnapshot", "downloadPrivateAIResult", "downloadWorldLog", "downloadBackup", "downloadDistributedBackupSet":
		return true
	}
	return isUnsafeMethod(c.Request.Method) && op.ExecutionPolicy().Access == "write"
}

// RequireGrants runs after token authentication and before idempotency replay.
// Only the authenticated owner can reach an operation without an explicit
// member grant. Bearer requests remain subject to AITokenScope as well.
func (h TeamHandler) RequireGrants(service *jobs.Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		if _, public := publicAPIRoutes[publicRoute{c.Request.Method, c.Request.URL.Path}]; public || c.Request.Method == http.MethodOptions {
			c.Next()
			return
		}
		id := c.GetString(operationKey)
		admin, p := requestAdmin(c), automationPrincipal(c)
		allowed := admin.IsOwner()
		switch {
		case !allowed:
			_, session := c.Get(authn.ContextSessionKey)
			a := admin.Access()
			if session && admin.ID > 0 && len(a.RoomIDs) > 0 && slices.Contains(a.Permissions, "room.view") {
				switch id {
				case "logout", "changePassword", "listRooms":
					allowed = true
				case "getEntityDirectory":
					allowed = slices.Contains(a.Permissions, "players.inventory") || slices.Contains(a.Permissions, "players.give")
				case "getJob":
					allowed = h.submittedBy(c, service, a.Permissions, func(room string) bool { return slices.Contains(a.RoomIDs, room) })
				default:
					allowed = slices.Contains(a.RoomIDs, c.Param("roomId")) && roomaccess.Allows(a.Permissions, id, c.Param("action"))
				}
			}
		case p.Role != "" && id == "getJob":
			allowed = h.submittedBy(c, service, p.Permissions, p.AllowsRoom)
		}
		if !allowed {
			Failure(c, 403, "ROOM_ACCESS_DENIED", "这个账号没有该房间或操作的权限，请联系服主", nil)
			return
		}
		if delegatedRequest(c) {
			c.Header("Cache-Control", "no-store")
		}
		c.Next()
	}
}

func (h TeamHandler) submittedBy(c *gin.Context, service *jobs.Service, permissions []string, allowsRoom func(string) bool) bool {
	source, actorID := operator(c)
	row, ok := h.Log.Submitted(source, actorID, c.Param("jobId"))
	if !ok || row.RoomID == "" || !allowsRoom(row.RoomID) || !roomaccess.Allows(permissions, row.OperationID, row.Action) {
		return false
	}
	job, err := service.Get(row.JobID)
	return err == nil && job.RoomID == row.RoomID
}

// Isolate cached write receipts across credential and permission changes.
func idempotencyActor(c *gin.Context, admin authn.Admin) string {
	source, id := operator(c)
	v, _ := c.Get(authn.ContextSessionKey)
	session, _ := v.(authn.Session)
	return fmt.Sprintf("%d\x00%d\x00%s\x00%s", admin.ID, session.MemberRevision, source, id)
}

func visibleRoom(room rooms.Room) rooms.Room {
	// Imported INI values can contain continued lines. Never include a
	// multiline field from a configuration file in a delegated summary.
	if strings.ContainsAny(room.Name, "\r\n") {
		room.Name = room.DirectoryName
	}
	room.Description = ""
	room.GameMode, _, _ = strings.Cut(room.GameMode, "\n")
	return room
}
