package httpapi

import (
	"regexp"
	"strconv"
	"strings"

	"dont/internal/aicontrol"
	"dont/internal/apicontract"
	"dont/internal/authn"
	"dont/internal/jobs"
	"github.com/gin-gonic/gin"
)

const aiScopeKey = "dst.ai.principal"

// operationRoutes matches the registered Gin route, never user-provided paths.
func operationRoutes(catalog *apicontract.Catalog) map[string]*apicontract.Operation {
	routes := map[string]*apicontract.Operation{}
	parameter := regexp.MustCompile(`\{([^}]+)\}`)
	for _, op := range catalog.Operations() {
		routes[op.Method+" /api/v2"+parameter.ReplaceAllString(op.Path, ":$1")] = op
	}
	return routes
}

// AITokenScope protects ordinary REST as well as MCP's internal dispatch. It
// runs before idempotency replay: an old response cannot bypass current scope.
func AITokenScope(store *aicontrol.Store, catalog *apicontract.Catalog, jobService *jobs.Service) gin.HandlerFunc {
	routes := operationRoutes(catalog)
	return func(c *gin.Context) {
		scheme, secret, ok := strings.Cut(c.GetHeader("Authorization"), " ")
		if !ok || !strings.EqualFold(scheme, "Bearer") {
			c.Next()
			return
		}
		p, err := store.Authenticate(secret)
		if err != nil {
			Failure(c, 401, "AI_AUTH_INVALID", "接入密钥无效", nil)
			c.Abort()
			return
		}
		if delegated, ok := aicontrol.DispatchedPrincipal(c.Request.Context()); ok && !p.Restricted() && delegated.ID != "" {
			// Only unrestricted private connections can delegate. Refresh scoped
			// grants at dispatch, even when a call was queued before room removal.
			p = delegated
		}
		c.Set(aiScopeKey, p)
		deny := func() {
			Failure(c, 403, "AI_SCOPE_DENIED", "此密钥不允许访问该功能或房间", nil)
			c.Abort()
		}
		op := routes[c.Request.Method+" "+c.FullPath()]
		if op != nil && op.PanelOnly {
			deny()
			return
		}
		if !p.Restricted() {
			c.Next()
			return
		}
		// Resource records enforce owner and re-enter this same router for their
		// original operation. No anonymous or cross-owner resource authorization.
		if p.Role == "" && c.Request.Method == "GET" && c.FullPath() == "/api/v2/system/ai/resources/:resourceId" {
			c.Next()
			return
		}
		if op == nil {
			deny()
			return
		}
		room := c.Param("roomId")
		if op.ID == "getJob" {
			if jobService == nil {
				deny()
				return
			}
			job, e := jobService.Get(c.Param("jobId"))
			if e != nil || job.RoomID == "" && !p.AllowsGlobalTasks() || job.RoomID != "" && !p.AllowsRoom(job.RoomID) {
				deny()
				return
			}
		}
		if !p.AllowsOperation(op.ID, room) {
			deny()
			return
		}
		if op.ID == "listRoomPlayers" {
			if _, ok := playerListAccess(c); !ok {
				return
			}
		}
		if op.ID == "runRoomAction" && !p.AllowsRoomAction(c.Param("action")) {
			deny()
			return
		}
		c.Next()
	}
}

// AutomationActor reports only authenticated public key identifiers or the
// gateway's opaque, per-conversation actor digest. Never inspect user-supplied
// platform identity, a UA, or a request body to infer the source of a write.
func AutomationActor(c *gin.Context) (channel, actor string) {
	ctx := c.Request.Context()
	if value, ok := c.Get(aiScopeKey); ok {
		if p, ok := value.(aicontrol.Principal); ok && p.ID != "" {
			if p.BotDispatch(ctx) || strings.Contains(c.FullPath(), "/bot/") {
				return "astrbot", p.ID
			}
			return "mcp", p.ID
		}
	}
	if _, internal := aicontrol.DispatchedPrincipal(ctx); internal && aicontrol.Metadata(ctx) != nil {
		value, _ := c.Get(authn.ContextAdminKey)
		if admin, ok := value.(authn.Admin); ok && admin.ID > 0 {
			return "ai", "admin:" + strconv.Itoa(admin.ID)
		}
	}
	return "", ""
}
