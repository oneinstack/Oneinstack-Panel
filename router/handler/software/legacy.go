package software

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"oneinstack/app"
	"oneinstack/core"
	"oneinstack/internal/models"
	"oneinstack/internal/services/legacyoneinstack"
	"oneinstack/internal/services/softwaretask"
	websiteService "oneinstack/internal/services/website"
	"oneinstack/router/middleware"

	"github.com/gin-gonic/gin"
)

func HandleAdoptedMigrationUnavailable(c *gin.Context, err error) bool {
	var uninstallBlocked legacyoneinstack.UninstallBlockedError
	if errors.As(err, &uninstallBlocked) {
		message := uninstallBlocked.Message
		if strings.HasPrefix(strings.ToLower(middleware.RequestLocale(c)), "en") {
			message = "Cannot safely uninstall this adopted component. Refresh discovery and review website dependencies, shared directories and service ownership. Adopted components only support preserving data."
		}
		appErr := core.NewErrorWithDetail(core.ErrConflict, message, message)
		appErr.StableCode = uninstallBlocked.ErrorCode()
		core.HandleError(c, appErr)
		return true
	}
	var unavailable legacyoneinstack.MigrationUnavailableError
	if !errors.As(err, &unavailable) {
		return false
	}
	message := unavailable.Notice()
	if strings.HasPrefix(strings.ToLower(middleware.RequestLocale(c)), "en") {
		message = "Script-adopted components support verified service controls and data-preserving uninstall through preview. Upgrade and template configuration require migration."
		if unavailable.Component == "redis" {
			message = "Complete the explicit Redis migration in the software store first."
		}
	}
	appErr := core.NewError(core.ErrConflict, message)
	appErr.StableCode = unavailable.ErrorCode()
	core.HandleErrorWithStatus(c, http.StatusConflict, appErr)
	return true
}

func ScanLegacyEnvironment(c *gin.Context) {
	report, err := legacyoneinstack.ScanInstalled(c.Request.Context(), app.DB(), "")
	if err != nil {
		if strings.HasSuffix(c.FullPath(), "/discovery") {
			core.HandleSuccess(c, gin.H{"legacy": nil, "legacyDiscoveryAvailable": false,
				"warnings":  []string{"旧环境接管扫描未就绪，请检查 ONEINSTACK_LEGACY_ROOT 和原脚本目录；实际 Web 运行时仍可发现和维护"},
				"webServer": websiteService.WebServerStatus()})
			return
		}
		core.HandleError(c, core.NewError(core.ErrConfigError, "读取 OneinStack 环境失败，请检查 ONEINSTACK_LEGACY_ROOT 和原脚本目录"))
		return
	}
	if strings.HasSuffix(c.FullPath(), "/discovery") {
		core.HandleSuccess(c, gin.H{"legacy": report, "legacyDiscoveryAvailable": true, "webServer": websiteService.WebServerStatus()})
		return
	}
	core.HandleSuccess(c, report)
}

func ImportLegacyEnvironment(c *gin.Context) {
	var request struct {
		RepairWebsites       bool   `json:"repairWebsites"`
		ConfigureLogRotation bool   `json:"configureLogRotation"`
		Confirm              string `json:"confirm"`
	}
	if c.Request.Body != nil && c.Request.ContentLength != 0 {
		if err := c.ShouldBindJSON(&request); err != nil {
			core.HandleError(c, core.NewError(core.ErrBadRequest, "发现参数必须为 JSON 对象"))
			return
		}
	}
	var revision []string
	if request.RepairWebsites && request.ConfigureLogRotation {
		core.HandleError(c, core.NewError(core.ErrBadRequest, "网站归属修复与日志轮转配置需要分别创建任务"))
		return
	}
	if request.RepairWebsites || request.ConfigureLogRotation {
		confirmation := "REPAIR WEB RUNTIME"
		if request.ConfigureLogRotation {
			confirmation = "CONFIGURE LOG ROTATION"
		}
		if request.Confirm != confirmation {
			core.HandleError(c, core.NewFieldError(core.ErrOperationNotConfirmed, "当前操作需要显式确认 "+confirmation, "confirm"))
			return
		}
		value, err := websiteService.WebRuntimeRevision()
		if err != nil {
			core.HandleError(c, core.NewError(core.ErrConfigError, "无法确认当前 Web 运行时，请先恢复对应服务与配置"))
			return
		}
		revision = []string{value}
		if request.ConfigureLogRotation {
			revision = append(revision, "log-rotation")
		}
	}
	actor, ok := middleware.AuthenticatedUserID(c)
	if !ok {
		core.HandleError(c, core.NewError(core.ErrUnauthorized, "无法识别当前用户"))
		return
	}
	m, err := getTaskManager()
	if err != nil {
		core.HandleError(c, core.NewError(core.ErrInternalError, "任务服务不可用"))
		return
	}
	task, err := m.SubmitLegacyImport(c.Request.Context(), "", actor, revision...)
	if err != nil {
		handleLegacyImportError(c, err)
		return
	}
	if task == nil {
		core.HandleSuccess(c, gin.H{"task": nil, "message": "扫描完成，未发现需要接管的脚本组件；受管组件按实际 unit 和路径识别"})
		return
	}
	c.JSON(http.StatusAccepted, core.SuccessResponseForContext(c, gin.H{"task": task}))
}

func handleLegacyImportError(c *gin.Context, err error) {
	code, stable := core.ErrConflict, "DISCOVERY_FAILED"
	message := "刷新发现失败，请检查面板日志后重试"
	english := "Discovery failed. Check the Panel logs and retry."
	switch detail := err.Error(); {
	case strings.Contains(detail, "ONEINSTACK_SOURCE_INVALID"):
		code, stable = core.ErrConfigError, "ONEINSTACK_SOURCE_INVALID"
		message = "接管扫描目录未就绪，原 OneinStack 脚本目录不存在或缺少必需文件；若正在升级，请待升级完成并恢复扫描配置后重试"
		english = "The adoption scan directory is unavailable or missing required OneinStack script files. If an upgrade is in progress, wait for it to finish and restore the scan configuration before retrying."
	case strings.Contains(detail, "already has an active task"), strings.Contains(detail, "COMPONENT_BUSY"), strings.Contains(detail, "RUNTIME_GROUP_BUSY"):
		stable = "COMPONENT_BUSY"
		message = "已有组件或网站任务正在执行，请在任务中心等待完成后再刷新发现"
		english = "A component or website task is running. Wait for it to finish in the task center before refreshing discovery."
	case strings.Contains(detail, "CONFIG_REVISION_CONFLICT"):
		stable = "CONFIG_REVISION_CONFLICT"
		message = "扫描期间组件或配置发生变化，请重新刷新发现"
		english = "The component or configuration changed during discovery. Refresh discovery again."
	case strings.Contains(detail, "legacy path"), strings.Contains(detail, "EXTERNAL_SERVICE_CONFLICT"):
		code, stable = core.ErrConfigError, "DISCOVERY_OWNERSHIP_UNVERIFIED"
		message = "原组件路径或服务归属无法安全验证，请检查原安装目录和服务配置后重试；现有程序和数据未改动"
		english = "The existing component paths or service ownership could not be safely verified. Check the installation directory and service configuration, then retry. Programs and data were preserved."
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		stable = "DISCOVERY_TIMEOUT"
		message = "扫描超时或请求已取消，请稍后重试；现有程序和数据未改动"
		english = "Discovery timed out or was canceled. Retry later. Programs and data were preserved."
	case strings.Contains(detail, "queue is full"):
		stable = "COMPONENT_BUSY"
		message = "任务队列已满，请等待已有任务完成后再刷新发现"
		english = "The task queue is full. Wait for existing tasks to finish before refreshing discovery."
	}
	log.Printf("OneinStack discovery request %s failed (%s): %v", c.GetString(middleware.ContextRequestID), stable, err)
	if strings.HasPrefix(strings.ToLower(middleware.RequestLocale(c)), "en") {
		message = english
	}
	// The frontend intentionally prefers a safe public detail over a generic
	// numeric-code translation. Keep the concrete reason in both fields.
	appErr := core.NewErrorWithDetail(code, message, message)
	appErr.StableCode = stable
	core.HandleError(c, appErr)
}

// AutoImportLegacy is run before website lifecycle/renewal workers. It is
// idempotent and fails open for Panel availability; existing services are never
// stopped when discovery is incomplete or a custom layout cannot be imported.
func AutoImportLegacy(ctx context.Context, m *softwaretask.Manager) error {
	var admin models.User
	if err := app.DB().Where("is_admin = ?", true).Order("id ASC").First(&admin).Error; err != nil {
		return nil
	}
	task, err := m.SubmitLegacyImport(ctx, "", admin.ID)
	if err != nil || task == nil {
		return err
	}
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for {
		if models.IsSoftwareTaskTerminal(task.Status) {
			if task.Status != models.SoftwareTaskStatusSucceeded {
				return fmt.Errorf("OneinStack adoption task %s: %s", task.ID, task.ErrorCode)
			}
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			task, err = m.Get(task.ID)
			if err != nil {
				return err
			}
		}
	}
}

// WatchLegacy discovers components installed outside Panel after startup.
// Imports remain metadata-only, idempotent and serialized by the task engine.
func WatchLegacy(ctx context.Context, m *softwaretask.Manager) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			scanCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
			err := AutoImportLegacy(scanCtx, m)
			cancel()
			if err != nil && ctx.Err() == nil {
				log.Printf("OneinStack automatic adoption incomplete: %v", err)
			}
		}
	}
}
