package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"dont/internal/agents"
	"dont/internal/moddistribution"
	"dont/internal/roomops"
	"dont/internal/runtimedriver"
	"dont/shared"

	"github.com/gin-gonic/gin"
)

type modFileVersionService interface {
	ModUploadDirectory() string
	InstallationModVersions(ctx context.Context, targetID, installationID, id string) (shared.ModFileVersions, error)
	ApplyInstallationModVersion(ctx context.Context, targetID, installationID, id, expected, revision string, archive io.ReaderAt, size int64) (shared.ModFileVersions, error)
}

func (h *ModHandler) modFileVersions(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	svc, ok := h.installationUpdater.(modFileVersionService)
	if !ok {
		modFileFailure(c, runtimedriver.ErrCapabilityMissing)
		return
	}
	value, err := svc.InstallationModVersions(c.Request.Context(), c.Param("targetId"), c.Param("installationId"), c.Param("modId"))
	if err != nil {
		modFileFailure(c, err)
		return
	}
	Success(c, http.StatusOK, value)
}

func (h *ModHandler) uploadInstallationMod(c *gin.Context) {
	svc, ok := h.installationUpdater.(modFileVersionService)
	if !ok {
		modFileFailure(c, runtimedriver.ErrCapabilityMissing)
		return
	}
	id := c.Param("modId")
	if !moddistribution.ValidVersionID(id) || !strings.HasPrefix(id, "local:") {
		modFileFailure(c, moddistribution.ErrInvalidInput)
		return
	}
	ctx, release, err := roomops.TryAcquire(c.Request.Context(), "@local-mod-upload")
	if err != nil {
		Failure(c, 409, "MOD_UPLOAD_BUSY", "已有模组正在上传，请稍后重试", nil)
		return
	}
	defer release()
	file, err := readUpload(c, svc.ModUploadDirectory(), shared.MaxModZIPBytes)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			Failure(c, 413, "MOD_ARCHIVE_TOO_LARGE", "请上传不超过 64 MiB 的模组 ZIP", nil)
			return
		}
		uploadFailure(c, err)
		return
	}
	defer file.cleanup()
	if len(file.Fields) != 1 || !moddistribution.ValidExpectedRevision(file.Fields["expectedRevision"]) {
		modFileFailure(c, moddistribution.ErrInvalidInput)
		return
	}
	value, err := svc.ApplyInstallationModVersion(ctx, c.Param("targetId"), c.Param("installationId"), id, file.Fields["expectedRevision"], "", file, file.Size)
	if err != nil {
		modFileFailure(c, err)
		return
	}
	Success(c, http.StatusOK, value)
}

func (h *ModHandler) restoreInstallationModVersion(c *gin.Context) {
	svc, ok := h.installationUpdater.(modFileVersionService)
	if !ok {
		modFileFailure(c, runtimedriver.ErrCapabilityMissing)
		return
	}
	var input struct {
		ExpectedRevision string `json:"expectedRevision"`
		Revision         string `json:"revision"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(c.Writer, c.Request.Body, 4096))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&input) != nil || decoder.Decode(new(any)) != io.EOF || !moddistribution.ValidExpectedRevision(input.ExpectedRevision) ||
		!moddistribution.ValidExpectedRevision(input.Revision) || input.Revision == shared.MissingModRevision {
		modFileFailure(c, moddistribution.ErrInvalidInput)
		return
	}
	value, err := svc.ApplyInstallationModVersion(c.Request.Context(), c.Param("targetId"), c.Param("installationId"), c.Param("modId"), input.ExpectedRevision, input.Revision, nil, 0)
	if err != nil {
		modFileFailure(c, err)
		return
	}
	Success(c, http.StatusOK, value)
}

func modFileFailure(c *gin.Context, err error) {
	code := moddistribution.FileErrorCode(err)
	switch {
	case errors.Is(err, moddistribution.ErrInvalidInput):
		Failure(c, 400, code, "请核对运行机器、模组目录名和文件版本", nil)
	case errors.Is(err, moddistribution.ErrModArchive):
		Failure(c, 400, code, moddistribution.ErrModArchive.Error(), nil)
	case errors.Is(err, moddistribution.ErrUnsafePath):
		Failure(c, 400, code, "目录包含不安全路径或链接，无法读写模组文件", nil)
	case errors.Is(err, moddistribution.ErrVersionChanged), errors.Is(err, moddistribution.ErrManualWorkshop), errors.Is(err, moddistribution.ErrVersionUnavailable):
		Failure(c, 409, code, moddistribution.FileError(code).Error(), nil)
	case errors.Is(err, moddistribution.ErrIntegrity):
		Failure(c, 422, code, "模组文件过多、体积过大或校验失败，无法保留旧版", nil)
	case errors.Is(err, moddistribution.ErrInsufficientSpace):
		Failure(c, 507, code, "运行机器磁盘空间不足，无法暂存模组文件", nil)
	case errors.Is(err, runtimedriver.ErrCapabilityMissing), errors.Is(err, agents.ErrUnsupportedAction):
		Failure(c, 503, code, "该机器暂不支持模组文件版本，请升级面板和运行机器上的 Agent", nil)
	default:
		Failure(c, 503, code, "模组文件状态未确认，请检查机器连接和目录权限，重新读取后再操作", nil)
	}
}
