package httpapi

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"

	"dont/internal/aicontrol"
	"dont/internal/authn"
	"dont/internal/backupvault"
	"dont/internal/distributedbackup"
	"dont/internal/rooms"
	"dont/internal/saveimport"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

type BackupVaultHandler struct {
	vault   *backupvault.Service
	sets    *distributedbackup.Store
	rooms   *rooms.Service
	imports *SaveImportHandler
}

func NewBackupVaultHandler(vault *backupvault.Service, sets *distributedbackup.Store, rooms *rooms.Service, imports *SaveImportHandler) *BackupVaultHandler {
	return &BackupVaultHandler{vault: vault, sets: sets, rooms: rooms, imports: imports}
}

// Check the session and the actual room of each backup before looking up
// idempotent responses. Browser and API credentials can share an admin ID.
func (h *BackupVaultHandler) Register(v2 *gin.RouterGroup, replay gin.HandlerFunc) {
	v2.GET("/rooms/:roomId/backup-coverage", h.coverage)
	v2.GET("/backup-vault", vaultSession, h.get)
	v2.GET("/backup-vault/room-archives", vaultSession, h.archives)
	v2.PUT("/backup-vault", vaultSession, replay, h.update)
	v2.POST("/backup-vault/actions/import", vaultSession, replay, h.importCopy)
	v2.POST("/backup-vault/actions/snapshot", replay, h.snapshot)
	v2.POST("/backup-sets/:backupSetId/actions/replicate", h.checkSet, replay, h.replicate)
	v2.POST("/backup-sets/:backupSetId/actions/import", h.checkSet, replay, h.importSet)
}

// A caller with a panel automation key may use an existing destination.
// It must never be able to redirect all archives to its own storage.
func vaultSession(c *gin.Context) {
	if _, ok := c.Get(authn.ContextSessionKey); !ok {
		c.Abort()
		Failure(c, http.StatusForbidden, "SESSION_REQUIRED", "请登录面板后管理备份位置或输入恢复密码", nil)
		return
	}
	c.Next()
}

func (h *BackupVaultHandler) checkSet(c *gin.Context) {
	if value, ok := c.Get(aiScopeKey); ok {
		p, ok := value.(aicontrol.Principal)
		set, err := h.sets.GetSet(c.Param("backupSetId"))
		if !ok || err != nil || !p.AllowsRoom(set.RoomID) {
			c.Abort()
			Failure(c, http.StatusForbidden, "AI_SCOPE_DENIED", "此密钥不允许访问该房间备份", nil)
			return
		}
	}
	c.Next()
}

func (h *BackupVaultHandler) archives(c *gin.Context) {
	beforeID := c.Query("beforeId")
	if beforeID != "" {
		id, err := uuid.Parse(beforeID)
		if err != nil || id.String() != beforeID || id == uuid.Nil {
			Failure(c, http.StatusBadRequest, "INVALID_INPUT", "请重新查找房间备份", nil)
			return
		}
	}
	page, err := h.vault.Archives(c.Request.Context(), beforeID)
	vaultResult(c, http.StatusOK, page, err)
}

func (h *BackupVaultHandler) coverage(c *gin.Context) {
	id := c.Param("roomId")
	if _, err := h.rooms.Room(id); err != nil {
		roomFailure(c, err)
		return
	}
	view, err := h.vault.Coverage(id)
	vaultResult(c, http.StatusOK, view, err)
}

func (h *BackupVaultHandler) get(c *gin.Context) {
	view, err := h.vault.View()
	vaultResult(c, http.StatusOK, view, err)
}

// Reject duplicates, case-folded aliases, nulls and unrelated parameters.
// No caller-provided destination or password is accepted by the copy jobs.
func vaultInput(c *gin.Context, dst any, keys ...string) bool {
	data, err := io.ReadAll(http.MaxBytesReader(c.Writer, c.Request.Body, 8192))
	if len(keys) == 0 && strings.TrimSpace(string(data)) == "" && err == nil {
		return true
	}
	fields, parseErr := aicontrol.StrictBotJSON(data)
	valid := err == nil && parseErr == nil && fields != nil
	for k, v := range fields {
		if !slices.Contains(keys, k) || v == nil {
			valid = false
		}
	}
	if len(keys) > 0 {
		if _, ok := fields["automatic"].(bool); slices.Contains(keys, "automatic") && !ok {
			valid = false
		}
		valid = valid && json.Unmarshal(data, dst) == nil
	}
	if !valid {
		Failure(c, http.StatusBadRequest, "INVALID_JSON", "请检查备份参数，勿提交多余字段", nil)
	}
	return valid
}

func (h *BackupVaultHandler) update(c *gin.Context) {
	var input backupvault.Input
	if !vaultInput(c, &input, "revision", "automatic", "kind", "directory", "endpoint", "region", "bucket", "prefix", "username", "secret", "password", "targetId", "installationId") {
		return
	}
	view, err := h.vault.Update(input)
	vaultResult(c, http.StatusOK, view, err)
}

func (h *BackupVaultHandler) replicate(c *gin.Context) {
	if !vaultInput(c, nil) {
		return
	}
	job, err := h.vault.Replicate(c.Request.Context(), c.Param("backupSetId"))
	vaultResult(c, http.StatusAccepted, job, err)
}

func (h *BackupVaultHandler) snapshot(c *gin.Context) {
	if !vaultInput(c, nil) {
		return
	}
	job, err := h.vault.Snapshot()
	vaultResult(c, http.StatusAccepted, job, err)
}

func (h *BackupVaultHandler) importSet(c *gin.Context) {
	if !vaultInput(c, nil) {
		return
	}
	value, err := h.vault.ImportSet(c.Request.Context(), c.Param("backupSetId"))
	h.analyze(c, value, err)
}

func (h *BackupVaultHandler) importCopy(c *gin.Context) {
	var input struct {
		FileName string `json:"fileName"`
		Password string `json:"password"`
	}
	if !vaultInput(c, &input, "fileName", "password") {
		return
	}
	value, err := h.vault.ImportCopy(c.Request.Context(), input.FileName, input.Password)
	h.analyze(c, value, err)
}

func (h *BackupVaultHandler) analyze(c *gin.Context, value saveimport.Session, err error) {
	if err != nil {
		vaultResult(c, 0, nil, err)
		return
	}
	job, err := h.imports.submitAnalysis(value)
	if err != nil {
		Failure(c, http.StatusInternalServerError, "JOB_CREATE_FAILED", "文件已保存，请在存档导入中重新分析", gin.H{"importId": value.ID})
		return
	}
	vaultResult(c, http.StatusAccepted, gin.H{"import": value, "job": job}, nil)
}

func vaultResult(c *gin.Context, status int, value any, err error) {
	c.Header("Cache-Control", "no-store")
	if err == nil {
		Success(c, status, value)
		return
	}
	code := "BACKUP_VAULT_FAILED"
	status = http.StatusUnprocessableEntity
	switch {
	case errors.Is(err, backupvault.ErrChanged):
		status, code = http.StatusConflict, "BACKUP_VAULT_CHANGED"
	case errors.Is(err, backupvault.ErrBusy):
		status, code = http.StatusConflict, "BACKUP_VAULT_BUSY"
	case errors.Is(err, distributedbackup.ErrNotFound):
		status, code = http.StatusNotFound, "BACKUP_SET_NOT_FOUND"
	}
	Failure(c, status, code, backupvault.Message(err), nil)
}
