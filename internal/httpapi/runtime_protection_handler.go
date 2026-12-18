package httpapi

import (
	"errors"
	"io"
	"net/http"
	"strings"

	"dont/internal/aicontrol"
	"dont/internal/roomprotection"

	"github.com/gin-gonic/gin"
)

type RuntimeProtectionService interface {
	Get(roomID string) (roomprotection.View, error)
	Update(roomID string, settings roomprotection.Settings, expected string) (roomprotection.View, error)
}

type RuntimeProtectionHandler struct {
	service RuntimeProtectionService
}

func NewRuntimeProtectionHandler(service RuntimeProtectionService) *RuntimeProtectionHandler {
	return &RuntimeProtectionHandler{service: service}
}

func (h *RuntimeProtectionHandler) Register(v2 *gin.RouterGroup) {
	v2.GET("/rooms/:roomId/runtime-protection", h.get)
	v2.PUT("/rooms/:roomId/runtime-protection", h.update)
}

func (h *RuntimeProtectionHandler) get(c *gin.Context) {
	view, err := h.service.Get(c.Param("roomId"))
	runtimeProtectionResult(c, view, err)
}

func (h *RuntimeProtectionHandler) update(c *gin.Context) {
	raw, err := io.ReadAll(http.MaxBytesReader(c.Writer, c.Request.Body, 4096))
	if err != nil {
		Failure(c, http.StatusBadRequest, "INVALID_JSON", "运行保护设置读取失败，请检查内容大小", nil)
		return
	}
	// A partial PUT must never turn off an omitted switch. Match exact keys and
	// reject duplicate fields, nulls and trailing JSON before calling the service.
	fields, err := aicontrol.StrictBotJSON(raw)
	autoRecover, hasRecovery := fields["autoRecover"].(bool)
	restoreOnBoot, hasBoot := fields["restoreOnBoot"].(bool)
	alerts, hasAlerts := fields["alerts"].(bool)
	revision, hasRevision := fields["settingsRevision"].(string)
	if err != nil || len(fields) != 4 || !hasRevision || strings.TrimSpace(revision) == "" || len(revision) > 64 || !hasRecovery || !hasBoot || !hasAlerts {
		Failure(c, http.StatusBadRequest, "INVALID_JSON", "请先读取最新设置，再提交设置版本和三个开关", nil)
		return
	}
	view, err := h.service.Update(c.Param("roomId"), roomprotection.Settings{
		AutoRecover: autoRecover, RestoreOnBoot: restoreOnBoot, Alerts: alerts,
	}, revision)
	runtimeProtectionResult(c, view, err)
}

func runtimeProtectionResult(c *gin.Context, view roomprotection.View, err error) {
	if errors.Is(err, roomprotection.ErrSettingsChanged) {
		Failure(c, http.StatusConflict, "PROTECTION_SETTINGS_CHANGED", err.Error(), nil)
		return
	}
	if err != nil {
		roomFailure(c, err)
		return
	}
	c.Header("Cache-Control", "no-store")
	Success(c, http.StatusOK, view)
}
