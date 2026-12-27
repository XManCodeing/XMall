package systemhttp

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"

	ginutil "github.com/XManCodeing/XMall/internal/platform/http/ginutil"
	"github.com/XManCodeing/XMall/internal/platform/http/response"
	"github.com/XManCodeing/XMall/internal/selfupdate"
	"github.com/XManCodeing/XMall/internal/version"

	"github.com/gin-gonic/gin"
)

// GetUpdateCapability 返回当前部署环境是否支持一键升级。
// 前端据此决定展示升级按钮还是手动升级指引（容器部署走 compose 命令）。
// GET /api/v1/admin/system/update/capability
func (h *AdminHandler) GetUpdateCapability(c *gin.Context) {
	capability := selfupdate.Detect()
	if version.ValidateRepository(h.repository) != nil {
		capability.CanUpdate = false
		capability.BlockReason = selfupdate.BlockUpdateSource
	}
	response.Success(c, gin.H{
		"capability": capability,
		"state":      h.updates.Snapshot(),
	})
}

// StartUpdate 启动一键升级任务。任务在后台执行，进度由 GetUpdateStatus 轮询。
// POST /api/v1/admin/system/update/start
func (h *AdminHandler) StartUpdate(c *gin.Context) {
	// 仅支持原有空请求或 {}。候选发布、协议、校验清单来自受信通道；不能
	// 接受用户路径、凭证或标签，也不能悄悄忽略用户以为已指定的确认清单。
	if c.Request.URL.RawQuery != "" || !emptyUpdateRequest(c.Request.Body) {
		ginutil.RespondError(c, response.CodeBadRequest, "error.bad_request", nil)
		return
	}
	err := h.updates.Start(c.Request.Context())
	switch {
	case err == nil:
		state := h.updates.Snapshot()
		// 替换二进制是不可逆的高危操作，留下操作者与目标版本便于事后追溯
		logOperation(c, "self_update_started", "target_version", state.TargetVersion)
		response.Success(c, state)
	case errors.Is(err, version.ErrUpdateSourceNotConfigured), errors.Is(err, version.ErrInvalidUpdateSource):
		ginutil.RespondError(c, response.CodeBadRequest, "error.update_source_unavailable", err)
	case errors.Is(err, selfupdate.ErrNotSupported):
		ginutil.RespondError(c, response.CodeBadRequest, "error.update_not_supported", err)
	case errors.Is(err, selfupdate.ErrUpdateInProgress):
		ginutil.RespondError(c, response.CodeBadRequest, "error.update_in_progress", err)
	case errors.Is(err, selfupdate.ErrNoUpdateAvailable):
		ginutil.RespondError(c, response.CodeBadRequest, "error.update_already_latest", err)
	default:
		ginutil.RespondError(c, response.CodeInternal, "error.update_failed", err)
	}
}

func emptyUpdateRequest(body io.Reader) bool {
	if body == nil {
		return true
	}
	data, err := io.ReadAll(io.LimitReader(body, 1025))
	if err != nil || len(data) > 1024 {
		return false
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return true
	}
	var fields map[string]json.RawMessage
	return json.Unmarshal(data, &fields) == nil && fields != nil && len(fields) == 0
}

// GetUpdateStatus 轮询升级任务进度
// GET /api/v1/admin/system/update/status
func (h *AdminHandler) GetUpdateStatus(c *gin.Context) {
	response.Success(c, h.updates.Snapshot())
}

// rollbackRequest 回滚请求体。force 用于在迁移已开始或元数据不可信时确认风险后强制回滚。
type rollbackRequest struct {
	Force bool `json:"force"`
}

// RollbackUpdate 还原到升级前的二进制。
//
// 只有「二进制已替换但新版本还没开始迁移，且升级元数据可信」这个窗口内回滚是安全的。
// AutoMigrate 一旦开始，即使后来失败也可能已部分推进 schema，退回旧二进制未必兼容。
// 这种情况下默认拒绝，返回 error.update_rollback_unsafe，让前端确认后带 force 重试。
//
// 注意：如果新版本压根起不来，这个 HTTP 接口本身也是不可用的。那种场景请在终端执行
// `xmall rollback`，它不依赖 HTTP 服务与数据库。
// POST /api/v1/admin/system/update/rollback
func (h *AdminHandler) RollbackUpdate(c *gin.Context) {
	var req rollbackRequest
	// 允许空 body：老前端与 curl 调用不带 JSON 时按 force=false 处理
	_ = c.ShouldBindJSON(&req)

	err := h.updates.Rollback(req.Force)
	switch {
	case err == nil:
		logOperation(c, "self_update_rolled_back", "forced", req.Force)
		response.Success(c, h.updates.Snapshot())
	case errors.Is(err, selfupdate.ErrNoBackup):
		ginutil.RespondError(c, response.CodeBadRequest, "error.update_no_backup", err)
	case errors.Is(err, selfupdate.ErrRollbackUnsafe):
		ginutil.RespondError(c, response.CodeBadRequest, "error.update_rollback_unsafe", err)
	case errors.Is(err, selfupdate.ErrUpdateInProgress):
		ginutil.RespondError(c, response.CodeBadRequest, "error.update_in_progress", err)
	default:
		ginutil.RespondError(c, response.CodeInternal, "error.update_rollback_failed", err)
	}
}

// RestartService reserves the update lock, then acknowledges before shutdown.
// POST /api/v1/admin/system/restart
func (h *AdminHandler) RestartService(c *gin.Context) {
	plan, err := h.updates.PrepareRestart()
	if err != nil {
		key := "error.restart_not_supported"
		if errors.Is(err, selfupdate.ErrUpdateInProgress) {
			key = "error.update_in_progress"
		}
		ginutil.RespondError(c, response.CodeBadRequest, key, err)
		return
	}
	logOperation(c, "self_update_restart_requested")
	response.Success(c, gin.H{"restarting": true})
	c.Writer.Flush()
	plan.Request()
}

// logOperation 记录升级类操作的操作者。这类接口会替换程序文件或重启进程，
// 出问题时需要能回答「谁在什么时候动了什么版本」。
func logOperation(c *gin.Context, action string, kv ...any) {
	adminID, _ := ginutil.GetAdminID(c)
	fields := append([]any{"admin_id", adminID, "client_ip", c.ClientIP()}, kv...)
	ginutil.RequestLog(c).Infow(action, fields...)
}
