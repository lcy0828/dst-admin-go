package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"dont/internal/modcontrol"
	"github.com/gin-gonic/gin"
)

type modHistoryService interface {
	ModHistory(string) (modcontrol.HistoryList, error)
	SaveModPreset(context.Context, string, string) (modcontrol.HistoryEntry, error)
	DeleteModPreset(string) (modcontrol.HistoryEntry, error)
	PreviewModRestore(context.Context, string, string, modcontrol.RestoreRequest) (modcontrol.RestorePreview, error)
	ApplyModRestore(context.Context, string, string, modcontrol.RestoreRequest) (modcontrol.RestoreResult, error)
}

func (h *ModHandler) registerModHistory(v2 *gin.RouterGroup) {
	room := v2.Group("/rooms/:roomId")
	room.GET("/mod-history", h.modHistory)
	room.POST("/mod-presets", h.saveModPreset)
	v2.DELETE("/mod-presets/:entryId", h.deleteModPreset)
	room.POST("/mod-history/:entryId/preview", h.previewModRestore)
	room.POST("/mod-history/:entryId/actions/apply", h.applyModRestore)
}

func (h *ModHandler) historyService(c *gin.Context) modHistoryService {
	c.Header("Cache-Control", "no-store")
	service, ok := h.placement.(modHistoryService)
	if !ok {
		modFailure(c, modcontrol.ErrHistoryUnavailable)
		return nil
	}
	return service
}

func bindHistory(c *gin.Context, target any) bool {
	decoder := json.NewDecoder(http.MaxBytesReader(c.Writer, c.Request.Body, 64<<10))
	decoder.DisallowUnknownFields()
	if decoder.Decode(target) != nil || decoder.Decode(new(any)) != io.EOF {
		Failure(c, http.StatusBadRequest, "INVALID_JSON", "请检查模组方案和世界选择", nil)
		return false
	}
	return true
}

func (h *ModHandler) modHistory(c *gin.Context) {
	service := h.historyService(c)
	if service == nil {
		return
	}
	result, err := service.ModHistory(c.Param("roomId"))
	if err != nil {
		modFailure(c, err)
		return
	}
	Success(c, http.StatusOK, result)
}

func (h *ModHandler) saveModPreset(c *gin.Context) {
	service := h.historyService(c)
	var input struct {
		Name string `json:"name"`
	}
	if service == nil || !bindHistory(c, &input) {
		return
	}
	result, err := service.SaveModPreset(c.Request.Context(), c.Param("roomId"), input.Name)
	if err != nil {
		modFailure(c, err)
		return
	}
	Success(c, http.StatusOK, result)
}

func (h *ModHandler) deleteModPreset(c *gin.Context) {
	service := h.historyService(c)
	if service == nil {
		return
	}
	result, err := service.DeleteModPreset(c.Param("entryId"))
	if err != nil {
		modFailure(c, err)
		return
	}
	Success(c, http.StatusOK, result)
}

func (h *ModHandler) previewModRestore(c *gin.Context) {
	service := h.historyService(c)
	var input struct {
		WorldMapping map[string]string `json:"worldMapping"`
	}
	if service == nil || !bindHistory(c, &input) {
		return
	}
	result, err := service.PreviewModRestore(c.Request.Context(), c.Param("roomId"), c.Param("entryId"), modcontrol.RestoreRequest{WorldMapping: input.WorldMapping})
	if err != nil {
		modFailure(c, err)
		return
	}
	Success(c, http.StatusOK, result)
}

func (h *ModHandler) applyModRestore(c *gin.Context) {
	service := h.historyService(c)
	var input modcontrol.RestoreRequest
	if service == nil || !bindHistory(c, &input) {
		return
	}
	result, err := service.ApplyModRestore(c.Request.Context(), c.Param("roomId"), c.Param("entryId"), input)
	if err != nil {
		if result.RestoredFiles > 0 || errors.Is(err, modcontrol.ErrFileRestoreUncertain) {
			Failure(c, http.StatusConflict, "MOD_RESTORE_PARTIAL", "恢复未全部确认。请重新读取模组文件和世界配置后再决定，不要重复提交。", gin.H{"restoredFiles": result.RestoredFiles, "publishedWorlds": result.PublishedTargets})
		} else {
			modConfigurationFailure(c, result.ConfigApplyResult, err)
		}
		return
	}
	Success(c, http.StatusOK, result)
}
