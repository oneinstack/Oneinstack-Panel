package software

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"oneinstack/app"
	"oneinstack/core"
	"oneinstack/internal/i18n"
	"oneinstack/internal/models"
	auditservice "oneinstack/internal/services/audit"
	fail2banservice "oneinstack/internal/services/fail2ban"
	securityservice "oneinstack/internal/services/security"
	softwareService "oneinstack/internal/services/software"
	"oneinstack/internal/services/softwaretask"
	userservice "oneinstack/internal/services/user"
	"oneinstack/router/input"
	"oneinstack/router/middleware"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

type componentServiceStatus struct {
	ManagedInstalled      bool   `json:"managedInstalled"`
	BinaryPath            string `json:"binaryPath,omitempty"`
	RuntimeOwnership      string `json:"runtimeOwnership,omitempty"`
	ManagedRecordMismatch bool   `json:"managedRecordMismatch,omitempty"`
	softwareService.ComponentServiceDefinition
	Installed         bool      `json:"installed"`
	RecordedVersion   string    `json:"recordedVersion,omitempty"`
	RuntimeVersion    string    `json:"runtimeVersion,omitempty"`
	RuntimeComponent  string    `json:"runtimeComponent,omitempty"`
	VersionState      string    `json:"versionState"`
	State             string    `json:"state"`
	LoadState         string    `json:"loadState,omitempty"`
	ActiveState       string    `json:"activeState,omitempty"`
	SubState          string    `json:"subState,omitempty"`
	UnitFileState     string    `json:"unitFileState,omitempty"`
	CanReload         bool      `json:"canReload"`
	CanConfigure      bool      `json:"canConfigure"`
	AvailableActions  []string  `json:"availableActions"`
	PackageSource     string    `json:"packageSource,omitempty"`
	Busy              bool      `json:"busy"`
	ActiveTaskID      string    `json:"activeTaskId,omitempty"`
	ActiveOwner       string    `json:"activeOwner,omitempty"`
	SwitchAvailable   bool      `json:"switchAvailable"`
	ProbeErrorCode    string    `json:"probeErrorCode,omitempty"`
	ProbeError        string    `json:"probeError,omitempty"`
	CheckedAt         time.Time `json:"checkedAt"`
	ProtectionWarning string    `json:"protectionWarning,omitempty"`
}

func ListComponentServices(c *gin.Context) {
	database := app.DB()
	if database == nil {
		core.HandleError(c, core.NewError(core.ErrInternalError, "数据库服务不可用"))
		return
	}
	statuses, err := componentServiceStatuses(c.Request.Context(), database)
	if err != nil {
		core.HandleError(c, core.WrapError(err, core.ErrInternalError, "读取组件服务状态失败"))
		return
	}
	for index := range statuses {
		statuses[index].ProtectionWarning = i18n.LocalizeText(middleware.RequestLocale(c), statuses[index].ProtectionWarning)
	}
	core.HandleSuccess(c, statuses)
}

func ListPHPRuntimes(c *gin.Context) {
	items, err := softwareService.ListPHPRuntimes(c.Request.Context(), app.DB())
	if err != nil {
		core.HandleError(c, core.WrapError(err, core.ErrInternalError, "读取 PHP 运行时失败"))
		return
	}
	core.HandleSuccess(c, items)
}

func GetComponentService(c *gin.Context) {
	definition, err := softwareService.ResolveServiceComponent(app.DB(), c.Param("component"))
	if err != nil {
		core.HandleError(c, core.WrapError(err, core.ErrBadRequest, "不支持的组件服务"))
		return
	}
	database := app.DB()
	if database == nil {
		core.HandleError(c, core.NewError(core.ErrInternalError, "数据库服务不可用"))
		return
	}
	phpVersion := ""
	if definition.Component == "php" {
		phpVersion = strings.TrimSpace(c.Query("version"))
	}
	statuses, err := componentServiceStatusesFor(
		c.Request.Context(),
		database,
		[]softwareService.ComponentServiceDefinition{definition},
		phpVersion,
	)
	if err != nil {
		core.HandleError(c, core.WrapError(err, core.ErrInternalError, "读取组件服务状态失败"))
		return
	}
	for _, status := range statuses {
		if status.Component == definition.Component ||
			(definition.Component == "nginx" && status.SoftwareKey == definition.SoftwareKey) {
			status.ProtectionWarning = i18n.LocalizeText(middleware.RequestLocale(c), status.ProtectionWarning)
			core.HandleSuccess(c, status)
			return
		}
	}
	core.HandleError(c, core.NewError(core.ErrNotFound, "组件服务不存在"))
}

func RunComponentServiceAction(c *gin.Context) {
	definition, err := softwareService.ResolveServiceComponent(app.DB(), c.Param("component"))
	if err != nil {
		core.HandleError(c, core.WrapError(err, core.ErrBadRequest, "不支持的组件服务"))
		return
	}
	var request input.SoftwareServiceAction
	if err := c.ShouldBindJSON(&request); err != nil {
		core.HandleError(c, core.WrapError(err, core.ErrBadRequest, "服务控制参数格式不正确"))
		return
	}
	request.Action = strings.ToLower(strings.TrimSpace(request.Action))
	if !softwareService.IsServiceAction(request.Action) {
		core.HandleError(c, core.NewError(core.ErrBadRequest, "服务动作只能是 start、stop、restart 或 reload"))
		return
	}
	if access, hasAccessContext := middleware.UserAccess(c); hasAccessContext &&
		!access.CanControlServiceScopes(definition.ManageScopes, definition.Component) {
		core.HandleError(c, core.NewError(core.ErrForbidden, "当前角色无权控制该组件服务"))
		return
	}
	userID, ok := middleware.AuthenticatedUserID(c)
	if !ok {
		core.HandleError(c, core.NewError(core.ErrUnauthorized, "无法识别当前用户"))
		return
	}
	manager, err := getTaskManager()
	if err != nil {
		core.HandleError(c, core.WrapError(err, core.ErrInternalError, "软件任务服务不可用"))
		return
	}
	task, err := manager.SubmitServiceActionWithConfirmation(definition.Component, request.Action, request.Switch, request.Confirmation, userID, request.Version)
	if err != nil {
		message := err.Error()
		if strings.HasPrefix(message, "RUNTIME_GROUP_BUSY:") {
			core.HandleErrorWithStatus(c, http.StatusConflict, core.NewErrorWithDetail(
				core.ErrConflict,
				"RUNTIME_GROUP_BUSY",
				strings.TrimSpace(strings.TrimPrefix(message, "RUNTIME_GROUP_BUSY:")),
			))
			return
		}
		if appErr, ok := RuntimeDependencyBusyAppError(err); ok {
			core.HandleErrorWithStatus(c, http.StatusConflict, appErr)
			return
		}
		if strings.HasPrefix(message, "SWITCH_UNSUPPORTED:") {
			core.HandleError(c, core.NewErrorWithDetail(
				core.ErrBadRequest,
				"SWITCH_UNSUPPORTED",
				strings.TrimSpace(strings.TrimPrefix(message, "SWITCH_UNSUPPORTED:")),
			))
			return
		}
		if handleFirewalldTaskCreationError(c, err) {
			return
		}
		core.HandleError(c, core.WrapError(err, core.ErrBadRequest, "创建服务控制任务失败"))
		return
	}
	c.JSON(http.StatusAccepted, core.SuccessResponseForContext(c, gin.H{
		"taskId":      task.ID,
		"operation":   task.Operation,
		"component":   task.Component,
		"softwareKey": task.SoftwareKey,
		"version":     task.RequestedVersion,
		"status":      task.Status,
		"progress":    task.Progress,
		"statusUrl":   "/v1/soft/tasks/" + task.ID,
		"streamUrl":   "/v1/soft/tasks/" + task.ID + "/events",
	}))
}

func RuntimeDependencyBusyAppError(err error) (*core.AppError, bool) {
	var dependencyErr *softwaretask.RuntimeDependencyBusyError
	if !errors.As(err, &dependencyErr) {
		return nil, false
	}
	if dependencyErr.Reason != "" {
		appErr := core.NewErrorWithDetail(core.ErrConflict, "无法停止或卸载旧 PHP-FPM", dependencyErr.Reason)
		appErr.StableCode = "RUNTIME_DEPENDENCY_BUSY"
		return appErr, true
	}
	owner := strings.TrimSpace(dependencyErr.OwnerService)
	if owner == "" {
		owner = "Web Server"
	}
	appErr := core.NewErrorWithDetail(
		core.ErrConflict,
		"无法停止 PHP-FPM：运行中的 Web 服务器仍依赖该服务",
		fmt.Sprintf("PHP-FPM 正被运行中的 Web 服务器 %s 使用；停止 PHP-FPM 会导致 PHP 网站和 phpMyAdmin 返回 502。", owner),
	)
	appErr.StableCode = "RUNTIME_DEPENDENCY_BUSY"
	appErr.Suggestion = fmt.Sprintf("请先停止 Web 服务器 %s，或者移除其 PHP-FPM 配置，再重新停止 PHP-FPM。", owner)
	return appErr, true
}

func GetComponentServiceConfiguration(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	definition, version, ok := installedConfigurationTarget(c)
	if !ok {
		return
	}
	configuration, err := softwareService.NewInstaller().InspectServiceConfiguration(
		c.Request.Context(),
		definition.Component,
		version,
	)
	if err != nil {
		core.HandleError(c, core.WrapError(err, core.ErrInternalError, "读取组件配置失败"))
		return
	}
	localizeComponentConfiguration(c.GetString("locale"), &configuration)
	core.HandleSuccess(c, configuration)
}

func GetComponentServiceLog(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	c.Header("Pragma", "no-cache")
	if c.Param("component") != "clamav" {
		message, detail := "当前组件没有受管服务日志", "请在组件支持的日志入口查看。"
		if strings.HasPrefix(c.GetString("locale"), "en") {
			message, detail = "Managed service logs are unavailable for this component", "Use a log source supported by the component."
		}
		failure := core.NewErrorWithDetail(core.ErrBadRequest, message, detail)
		failure.StableCode = "SERVICE_LOG_UNSUPPORTED"
		core.HandleError(c, failure)
		return
	}
	definition, version, ok := installedConfigurationTarget(c)
	if !ok {
		return
	}
	if _, err := softwareService.NewInstaller().InspectServiceConfiguration(c.Request.Context(), definition.Component, version); err != nil {
		message, detail := "ClamAV 受管服务配置不可用", "请先检查目标机安装状态和服务配置，再刷新页面。"
		if strings.HasPrefix(c.GetString("locale"), "en") {
			message, detail = "Managed ClamAV configuration is unavailable", "Check the target installation and service configuration, then refresh the page."
		}
		failure := core.NewErrorWithDetail(core.ErrBadRequest, message, detail)
		failure.StableCode = "SERVICE_LOG_CONFIG_UNAVAILABLE"
		core.HandleError(c, failure)
		return
	}
	result, err := softwareService.ReadClamavServiceLog(strings.TrimSpace(c.DefaultQuery("source", "clamd")))
	if err != nil {
		message, detail, stableCode, code := "读取 ClamAV 服务日志失败", "请检查受管日志文件的权限和服务状态后重试。", "SERVICE_LOG_READ_FAILED", core.ErrInternalError
		if errors.Is(err, softwareService.ErrInvalidClamavLogSource) {
			message, detail, stableCode, code = "不支持的 ClamAV 日志来源", "source 仅支持 clamd 或 freshclam。", "SERVICE_LOG_SOURCE_INVALID", core.ErrBadRequest
		}
		if strings.HasPrefix(c.GetString("locale"), "en") {
			if stableCode == "SERVICE_LOG_SOURCE_INVALID" {
				message, detail = "Unsupported ClamAV log source", "source must be clamd or freshclam."
			} else {
				message, detail = "Could not read the ClamAV service log", "Check the managed log file permissions and service status, then retry."
			}
		}
		failure := core.NewErrorWithDetail(code, message, detail)
		failure.StableCode = stableCode
		core.HandleError(c, failure)
		return
	}
	core.HandleSuccess(c, result)
}

type revealComponentCredentialsRequest struct {
	PanelPassword string `json:"panelPassword" binding:"required"`
}

func RevealComponentServiceCredentials(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	c.Header("Pragma", "no-cache")
	definition, version, ok := installedConfigurationTarget(c)
	if !ok {
		return
	}
	userID, ok := middleware.AuthenticatedUserID(c)
	if !ok {
		core.HandleError(c, core.NewError(core.ErrUnauthorized, "登录状态无效"))
		return
	}
	usernameValue, _ := c.Get(middleware.ContextUsername)
	username, _ := usernameValue.(string)
	component := definition.Component
	remoteIP := auditservice.RemoteIP(c.Request)
	if allowed, remaining := securityservice.PasswordVerificationAllowed(userID, remoteIP); !allowed {
		seconds := int64(remaining.Seconds())
		if seconds < 1 {
			seconds = 1
		}
		c.Header("Retry-After", strconv.FormatInt(seconds, 10))
		auditservice.RecordAuthEvent(c, "software.credential_reveal", username, userID,
			http.StatusTooManyRequests, "failure", "", "component="+component)
		core.HandleError(c, core.NewError(core.ErrRateLimitExceeded, "密码校验失败次数过多，请稍后再试"))
		return
	}
	var request revealComponentCredentialsRequest
	if err := c.ShouldBindJSON(&request); err != nil {
		auditservice.RecordAuthEvent(c, "software.credential_reveal", username, userID,
			http.StatusBadRequest, "failure", "", "component="+component)
		core.HandleError(c, core.NewError(core.ErrBadRequest, "请输入当前面板密码"))
		return
	}
	account, verified := userservice.CheckUserPassword(username, request.PanelPassword)
	if !verified || account.ID != userID {
		locked, cooldown := securityservice.RecordPasswordVerificationFailure(userID, remoteIP)
		if locked {
			c.Header("Retry-After", strconv.FormatInt(int64(cooldown.Seconds()), 10))
		}
		auditservice.RecordAuthEvent(c, "software.credential_reveal", username, userID,
			http.StatusForbidden, "failure", "", "component="+component)
		core.HandleError(c, core.NewError(core.ErrReauthenticationFailed, "当前面板密码错误"))
		return
	}
	securityservice.ResetPasswordVerificationFailures(userID, remoteIP)
	installer := softwareService.NewInstaller()
	configuration, err := installer.InspectServiceConfiguration(
		c.Request.Context(), component, version,
	)
	if err != nil {
		auditservice.RecordAuthEvent(c, "software.credential_reveal", username, userID,
			http.StatusInternalServerError, "failure", "", "component="+component)
		core.HandleError(c, core.WrapError(err, core.ErrInternalError, "读取组件凭据失败"))
		return
	}
	localizeComponentConfiguration(c.GetString("locale"), &configuration)
	var credentials softwareService.RevealedCredentials
	if configuration.Component == "minio" {
		credentials, err = installer.RevealManagedServiceCredentials(
			c.Request.Context(), configuration, version,
		)
	} else {
		credentials, err = softwareService.RevealInstalledCredentials(configuration)
		if errors.Is(err, softwareService.ErrInstallCredentialsUnavailable) {
			credentials, err = installer.RevealManagedServiceCredentials(
				c.Request.Context(), configuration, version,
			)
		}
	}
	if err != nil {
		auditservice.RecordAuthEvent(c, "software.credential_reveal", username, userID,
			http.StatusBadRequest, "failure", "", "component="+component)
		switch {
		case errors.Is(err, softwareService.ErrInstallCredentialsUnavailable):
			appErr := core.NewErrorWithDetail(core.ErrBadRequest, "该组件没有可查看的托管凭据", "历史安装未保存凭据，请在下次升级时重新输入。")
			appErr.StableCode = "SOFTWARE_CREDENTIAL_UNAVAILABLE"
			core.HandleError(c, appErr)
		case errors.Is(err, softwareService.ErrInstallCredentialsCorrupt):
			appErr := core.NewErrorWithDetail(core.ErrOperationFailed, "组件凭据无法解密", "托管凭据已损坏或实例密钥不匹配，请在下次升级时重新输入。")
			appErr.StableCode = "SOFTWARE_CREDENTIAL_DECRYPT_FAILED"
			core.HandleError(c, appErr)
		default:
			core.HandleError(c, core.WrapError(err, core.ErrInternalError, "读取组件凭据失败"))
		}
		return
	}
	auditservice.RecordAuthEvent(c, "software.credential_reveal", username, userID,
		http.StatusOK, "success", "", "component="+component)
	core.HandleSuccess(c, credentials)
}

func PreviewComponentServiceConfiguration(c *gin.Context) {
	definition, version, ok := installedConfigurationTarget(c)
	if !ok {
		return
	}
	var request input.SoftwareServiceConfiguration
	if err := c.ShouldBindJSON(&request); err != nil {
		core.HandleError(c, core.WrapError(err, core.ErrBadRequest, "组件配置预览参数格式不正确"))
		return
	}
	current, err := softwareService.NewInstaller().InspectServiceConfiguration(
		c.Request.Context(),
		definition.Component,
		version,
	)
	if err != nil {
		core.HandleError(c, core.WrapError(err, core.ErrInternalError, "读取当前组件配置失败"))
		return
	}
	preview, err := softwareService.PreviewConfigurationWithContext(
		c.Request.Context(), current, request.Revision, request.Values,
	)
	if err != nil {
		handleConfigurationPreviewError(c, err, "配置参数校验失败")
		return
	}
	localizeConfigurationPreview(c.GetString("locale"), &preview)
	core.HandleSuccess(c, preview)
}

func ApplyComponentServiceConfiguration(c *gin.Context) {
	definition, version, ok := installedConfigurationTarget(c)
	if !ok {
		return
	}
	var request input.SoftwareServiceConfiguration
	if err := c.ShouldBindJSON(&request); err != nil {
		core.HandleError(c, core.WrapError(err, core.ErrBadRequest, "组件配置应用参数格式不正确"))
		return
	}
	current, err := softwareService.NewInstaller().InspectServiceConfiguration(
		c.Request.Context(),
		definition.Component,
		version,
	)
	if err != nil {
		core.HandleError(c, core.WrapError(err, core.ErrInternalError, "读取当前组件配置失败"))
		return
	}
	preview, err := softwareService.PreviewConfigurationWithContext(
		c.Request.Context(), current, request.Revision, request.Values,
	)
	if err != nil {
		handleConfigurationPreviewError(c, err, "配置参数校验失败")
		return
	}
	if !preview.HasChanges {
		core.HandleError(c, core.NewError(core.ErrBadRequest, "配置没有发生变化"))
		return
	}
	userID, ok := middleware.AuthenticatedUserID(c)
	if !ok {
		core.HandleError(c, core.NewError(core.ErrUnauthorized, "无法识别当前用户"))
		return
	}
	manager, err := getTaskManager()
	if err != nil {
		core.HandleError(c, core.WrapError(err, core.ErrInternalError, "软件任务服务不可用"))
		return
	}
	var task *models.SoftwareTask
	if definition.Component == "firewalld" {
		task, err = manager.SubmitConfigurationWithConfirmation(
			definition.Component,
			preview.Revision,
			current.Values,
			preview.Values,
			"",
			request.Confirmation,
			userID,
		)
	} else {
		task, err = manager.SubmitConfigurationWithConfirmation(definition.Component, preview.Revision, current.Values, preview.Values, "", request.Confirmation, userID, version)
	}
	if err != nil {
		if handleFirewalldTaskCreationError(c, err) {
			return
		}
		core.HandleError(c, core.WrapError(err, core.ErrBadRequest, "创建组件配置任务失败"))
		return
	}
	c.JSON(http.StatusAccepted, core.SuccessResponseForContext(c, gin.H{
		"taskId":      task.ID,
		"operation":   task.Operation,
		"component":   task.Component,
		"softwareKey": task.SoftwareKey,
		"version":     task.RequestedVersion,
		"status":      task.Status,
		"progress":    task.Progress,
		"statusUrl":   "/v1/soft/tasks/" + task.ID,
		"streamUrl":   "/v1/soft/tasks/" + task.ID + "/events",
	}))
}

func handleFirewalldTaskCreationError(c *gin.Context, err error) bool {
	if err == nil || !strings.HasPrefix(strings.TrimSpace(err.Error()), "FIREWALL_CONFIRMATION_REQUIRED:") {
		return false
	}
	appErr := core.NewErrorWithDetail(
		core.ErrOperationNotConfirmed,
		"高风险防火墙操作需要二次确认",
		"The requested firewalld operation requires explicit confirmation before the task can be queued.",
	)
	appErr.StableCode = "FIREWALL_CONFIRMATION_REQUIRED"
	appErr.Field = "confirmation"
	appErr.Suggestion = "请在 confirmation 字段传入接口要求的确认文本后重试。"
	core.HandleError(c, appErr)
	return true
}

func ListComponentServiceConfigurationHistory(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	definition, version, ok := installedConfigurationTarget(c)
	if !ok {
		return
	}
	page, err := strconv.Atoi(c.DefaultQuery("page", "1"))
	if err != nil || page < 1 {
		core.HandleError(c, core.NewError(core.ErrBadRequest, "页码必须是正整数"))
		return
	}
	pageSize, err := strconv.Atoi(c.DefaultQuery("pageSize", "20"))
	if err != nil || pageSize < 1 || pageSize > 100 {
		core.HandleError(c, core.NewError(core.ErrBadRequest, "每页数量必须在 1 到 100 之间"))
		return
	}
	result, err := softwareService.ListConfigurationHistory(
		app.DB(),
		definition.Component,
		page,
		pageSize,
		version,
	)
	if err != nil {
		log.Printf(
			"read component configuration history failed component=%s page=%d pageSize=%d: %v",
			definition.Component,
			page,
			pageSize,
			err,
		)
		core.HandleError(c, core.WrapError(err, core.ErrInternalError, "读取组件配置历史失败"))
		return
	}
	core.HandleSuccess(c, result)
}

func PreviewComponentServiceConfigurationRestore(c *gin.Context) {
	history, current, preview, ok := configurationRestorePreview(c)
	if !ok {
		return
	}
	localizeConfigurationPreview(c.GetString("locale"), &preview)
	core.HandleSuccess(c, gin.H{
		"history": history,
		"current": gin.H{
			"revision": current.Revision,
			"values":   current.Values,
		},
		"preview": preview,
	})
}

func localizeComponentConfiguration(locale string, configuration *softwareService.ComponentConfiguration) {
	if configuration == nil {
		return
	}
	for index := range configuration.Fields {
		configuration.Fields[index].Label = i18n.LocalizeComponentConfigurationText(
			locale, configuration.Component, configuration.Fields[index].Key, configuration.Fields[index].Label,
		)
		configuration.Fields[index].Description = i18n.LocalizeComponentConfigurationText(
			locale, configuration.Component, configuration.Fields[index].Key, configuration.Fields[index].Description,
		)
		configuration.Fields[index].Unit = i18n.LocalizeComponentConfigurationText(
			locale, configuration.Component, configuration.Fields[index].Key, configuration.Fields[index].Unit,
		)
	}
	for index := range configuration.InstallParameters {
		configuration.InstallParameters[index].Label = i18n.LocalizeComponentInstallParameterLabel(
			locale, configuration.Component, configuration.InstallParameters[index].Key, configuration.InstallParameters[index].Label,
		)
		configuration.InstallParameters[index].Description = i18n.LocalizeComponentConfigurationText(
			locale, configuration.Component, configuration.InstallParameters[index].Key, configuration.InstallParameters[index].Description,
		)
	}
}

func localizeConfigurationPreview(locale string, preview *softwareService.ConfigurationPreview) {
	if preview == nil {
		return
	}
	for index := range preview.Changes {
		preview.Changes[index].Label = i18n.LocalizeBusinessText(locale, preview.Changes[index].Label)
		preview.Changes[index].Unit = i18n.LocalizeBusinessText(locale, preview.Changes[index].Unit)
	}
}

func handleConfigurationPreviewError(c *gin.Context, err error, message string) {
	var parameterErr *softwareService.InstallParameterError
	if errors.As(err, &parameterErr) {
		if userMessage := parameterErr.UserMessage(); userMessage != "" {
			core.HandleSimpleError(c, core.NewError(core.ErrInvalidParameter, userMessage))
			return
		}
		appErr := core.NewErrorWithDetail(core.ErrInvalidParameter, "组件配置参数无效", parameterErr.Error())
		appErr.Field = parameterErr.Field
		core.HandleError(c, appErr)
		return
	}
	if errors.Is(err, softwareService.ErrConfigurationConflict) {
		message = "配置已被其他操作修改，请刷新后重试"
	}
	core.HandleError(c, core.WrapError(err, core.ErrBadRequest, message))
}

func RestoreComponentServiceConfiguration(c *gin.Context) {
	history, current, preview, ok := configurationRestorePreview(c)
	if !ok {
		return
	}
	if !preview.HasChanges {
		core.HandleError(c, core.NewError(core.ErrBadRequest, "当前配置已经与该历史版本一致"))
		return
	}
	userID, ok := middleware.AuthenticatedUserID(c)
	if !ok {
		core.HandleError(c, core.NewError(core.ErrUnauthorized, "无法识别当前用户"))
		return
	}
	manager, err := getTaskManager()
	if err != nil {
		core.HandleError(c, core.WrapError(err, core.ErrInternalError, "软件任务服务不可用"))
		return
	}
	task, err := manager.SubmitConfigurationWithConfirmation(
		history.Component,
		preview.Revision,
		current.Values,
		preview.Values,
		history.ID,
		"",
		userID,
		current.SoftwareVersion,
	)
	if err != nil {
		core.HandleError(c, core.WrapError(err, core.ErrBadRequest, "创建配置恢复任务失败"))
		return
	}
	c.JSON(http.StatusAccepted, core.SuccessResponseForContext(c, gin.H{
		"taskId":        task.ID,
		"operation":     task.Operation,
		"component":     task.Component,
		"softwareKey":   task.SoftwareKey,
		"version":       task.RequestedVersion,
		"status":        task.Status,
		"progress":      task.Progress,
		"restoreFromId": history.ID,
		"statusUrl":     "/v1/soft/tasks/" + task.ID,
		"streamUrl":     "/v1/soft/tasks/" + task.ID + "/events",
	}))
}

func configurationRestorePreview(
	c *gin.Context,
) (
	softwareService.ConfigurationHistoryEntry,
	softwareService.ComponentConfiguration,
	softwareService.ConfigurationPreview,
	bool,
) {
	definition, version, ok := installedConfigurationTarget(c)
	if !ok {
		return softwareService.ConfigurationHistoryEntry{},
			softwareService.ComponentConfiguration{},
			softwareService.ConfigurationPreview{},
			false
	}
	history, err := softwareService.GetConfigurationHistory(
		app.DB(),
		definition.Component,
		c.Param("id"),
	)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			core.HandleError(c, core.NewError(core.ErrNotFound, "配置历史不存在"))
		} else {
			core.HandleError(c, core.WrapError(err, core.ErrInternalError, "读取配置历史失败"))
		}
		return softwareService.ConfigurationHistoryEntry{},
			softwareService.ComponentConfiguration{},
			softwareService.ConfigurationPreview{},
			false
	}
	if history.Status != models.SoftwareConfigurationStatusSucceeded ||
		softwareService.ValidateConfigurationHistoryRuntime(app.DB(), history, version) != nil {
		core.HandleError(c, core.NewError(core.ErrBadRequest, "只能恢复当前实例发布成功的配置历史"))
		return softwareService.ConfigurationHistoryEntry{},
			softwareService.ComponentConfiguration{},
			softwareService.ConfigurationPreview{},
			false
	}
	current, err := softwareService.NewInstaller().InspectServiceConfiguration(
		c.Request.Context(),
		definition.Component,
		version,
	)
	if err != nil {
		core.HandleError(c, core.WrapError(err, core.ErrInternalError, "读取当前组件配置失败"))
		return softwareService.ConfigurationHistoryEntry{},
			softwareService.ComponentConfiguration{},
			softwareService.ConfigurationPreview{},
			false
	}
	preview, err := softwareService.PreviewConfigurationWithContext(
		c.Request.Context(), current, current.Revision, history.Before,
	)
	if err != nil {
		handleConfigurationPreviewError(c, err, "该历史配置与当前版本不兼容")
		return softwareService.ConfigurationHistoryEntry{},
			softwareService.ComponentConfiguration{},
			softwareService.ConfigurationPreview{},
			false
	}
	return history, current, preview, true
}

func installedConfigurationTarget(
	c *gin.Context,
) (softwareService.ComponentServiceDefinition, string, bool) {
	database := app.DB()
	if database == nil {
		core.HandleError(c, core.NewError(core.ErrInternalError, "数据库服务不可用"))
		return softwareService.ComponentServiceDefinition{}, "", false
	}
	definition, err := softwareService.ResolveServiceComponent(database, c.Param("component"))
	if err != nil {
		core.HandleError(c, core.WrapError(err, core.ErrBadRequest, "不支持的组件服务"))
		return softwareService.ComponentServiceDefinition{}, "", false
	}
	var installed models.Software
	if err := database.
		Where("installed = ?", true).
		Where("(`key` = ? OR `component` = ?)", definition.SoftwareKey, definition.Component).
		Order("install_time DESC").
		First(&installed).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			core.HandleError(c, core.NewError(core.ErrBadRequest, "组件尚未安装"))
		} else {
			core.HandleError(c, core.WrapError(err, core.ErrInternalError, "读取组件安装记录失败"))
		}
		return softwareService.ComponentServiceDefinition{}, "", false
	}
	if definition.Component == "php" && c.Query("version") != "" {
		installed, err = softwareService.InstalledRuntime(database, "php", c.Query("version"), nil)
		if err != nil {
			core.HandleError(c, core.NewError(core.ErrBadRequest, "组件安装版本缺失"))
			return definition, "", false
		}
	}
	version := strings.TrimSpace(installed.InstallVersion)
	if version == "" {
		version = strings.TrimSpace(installed.Version)
	}
	if version == "" {
		core.HandleError(c, core.NewError(core.ErrBadRequest, "组件安装版本缺失"))
		return softwareService.ComponentServiceDefinition{}, "", false
	}
	if !softwareService.SupportsManagedConfiguration(definition.Component) {
		core.HandleError(c, core.NewError(core.ErrBadRequest, "该组件当前不支持托管配置"))
		return softwareService.ComponentServiceDefinition{}, "", false
	}
	return definition, version, true
}

func componentServiceStatuses(
	ctx context.Context,
	database *gorm.DB,
) ([]componentServiceStatus, error) {
	definitions, err := softwareService.InstalledComponentServices(database)
	if err != nil {
		return nil, err
	}
	return componentServiceStatusesFor(ctx, database, definitions)
}

func componentServiceStatusesFor(
	ctx context.Context,
	database *gorm.DB,
	definitions []softwareService.ComponentServiceDefinition,
	phpVersions ...string,
) ([]componentServiceStatus, error) {
	var installedRows []models.Software
	if err := database.
		Where("installed = ?", true).
		Order("install_time DESC").
		Find(&installedRows).Error; err != nil {
		return nil, err
	}
	if len(phpVersions) > 0 && phpVersions[0] != "" {
		selected, err := softwareService.InstalledRuntime(database, "php", phpVersions[0], nil)
		if err != nil {
			return nil, err
		}
		filtered := make([]models.Software, 0, len(installedRows))
		for _, row := range installedRows {
			if row.Key != "php" || row.Id == selected.Id {
				filtered = append(filtered, row)
			}
		}
		installedRows = filtered
	}
	installedByKey := make(map[string]models.Software, len(installedRows))
	for _, row := range installedRows {
		if _, exists := installedByKey[row.Key]; !exists {
			installedByKey[row.Key] = row
		}
	}
	var activeTasks []models.SoftwareTask
	if err := database.
		Where("status IN ?", models.ActiveSoftwareTaskStatuses()).
		Order("created_at DESC").
		Find(&activeTasks).Error; err != nil {
		return nil, err
	}
	activeByComponent := make(map[string]models.SoftwareTask, len(activeTasks))
	for _, task := range activeTasks {
		if _, exists := activeByComponent[task.Component]; !exists {
			activeByComponent[task.Component] = task
		}
	}
	activeOwners := activeRuntimeGroupOwners(ctx, definitions)

	result := make([]componentServiceStatus, len(definitions))
	var probes sync.WaitGroup
	for index, definition := range definitions {
		now := time.Now().UTC()
		installed, exists := installedComponentService(
			definition,
			installedRows,
			installedByKey,
			activeOwners[definition.RuntimeGroup],
		)
		runtimeDefinition := definition
		status := componentServiceStatus{
			ComponentServiceDefinition: runtimeDefinition,
			State:                      "not_installed",
			CanConfigure:               false,
			AvailableActions:           defaultServiceActions(runtimeDefinition.Component),
			CanReload:                  runtimeDefinition.Component == "nginx" || runtimeDefinition.Component == "openresty" || runtimeDefinition.Component == "tengine" || runtimeDefinition.Component == "caddy" || runtimeDefinition.Component == "apache" || runtimeDefinition.Component == "php",
			SwitchAvailable:            runtimeDefinition.RuntimeGroup != "",
			CheckedAt:                  now,
			VersionState:               "unavailable",
		}
		if active, exists := activeByComponent[runtimeDefinition.Component]; exists {
			status.Busy = true
			status.ActiveTaskID = active.ID
		}
		if !exists {
			probes.Add(1)
			go func(index int, status componentServiceStatus) {
				defer probes.Done()
				probeCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
				defer cancel()
				probe, found, err := softwareService.InspectHostService(probeCtx, status.ComponentServiceDefinition)
				if markNginxTengineConflict(&status, probe) {
					result[index] = status
					return
				}
				if err != nil {
					status.State = "unknown"
					status.ProbeErrorCode, status.ProbeError = softwareService.ClassifyServiceProbeError(err)
				} else if found {
					status.Installed = true
					status.ServiceName = probe.ServiceName
					status.BinaryPath = probe.BinaryPath
					status.LoadState, status.ActiveState = probe.LoadState, probe.ActiveState
					status.SubState, status.UnitFileState = probe.SubState, probe.UnitFileState
					status.State = serviceState(probe.ActiveState)
					status.BinaryPath = probe.BinaryPath
					status.RuntimeVersion = probe.RuntimeVersion
					status.RuntimeComponent = probe.RuntimeComponent
					status.PackageSource = "external"
					status.RuntimeOwnership = "external"
					status.AvailableActions = []string{}
					status.CanReload, status.CanConfigure, status.SwitchAvailable = false, false, false
				}
				result[index] = status
			}(index, status)
			continue
		}
		status.Installed = true
		status.ManagedInstalled = true
		status.CanConfigure = softwareService.SupportsManagedConfiguration(runtimeDefinition.Component)
		if installed.Origin == models.SoftwareOriginOneinstackScript {
			status.CanConfigure = false
			status.SwitchAvailable = false
		}
		status.RecordedVersion = strings.TrimSpace(installed.InstallVersion)
		if status.RecordedVersion == "" && !installed.CatalogManaged {
			status.RecordedVersion = strings.TrimSpace(installed.Version)
		}
		status.State = "unknown"
		probes.Add(1)
		go func(index int, definition softwareService.ComponentServiceDefinition, status componentServiceStatus) {
			defer probes.Done()
			probeCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
			defer cancel()
			if definition.Component == "nginx" {
				host, _, _ := softwareService.InspectHostService(probeCtx, definition)
				if markNginxTengineConflict(&status, host) {
					result[index] = status
					return
				}
			}
			// A UI status read must describe the current host, not depend on a
			// Center request completing successfully. The local probe also keeps
			// Debian/offline hosts from changing state after a refresh.
			probe, probeErr := softwareService.NewInstaller().InspectServiceLocal(
				probeCtx,
				definition.Component,
				status.RecordedVersion,
			)
			if installed.Origin == models.SoftwareOriginOneinstackScript {
				status.ManagedInstalled = false
				status.RuntimeOwnership = "external"
				status.PackageSource = models.SoftwareOriginOneinstackScript
				if probeErr != nil || len(probe.AvailableActions) == 0 {
					status.ServiceName, status.BinaryPath = probe.ServiceName, probe.BinaryPath
					status.RuntimeVersion = probe.RuntimeVersion
					status.LoadState, status.ActiveState = probe.LoadState, probe.ActiveState
					status.AvailableActions = []string{}
					status.CanReload, status.CanConfigure, status.SwitchAvailable = false, false, false
					status.ProbeErrorCode, status.ProbeError = softwareService.ClassifyServiceProbeError(probeErr)
					status.ProtectionWarning = "外部组件的服务归属尚未验证，请重新扫描接管；原有程序和数据保持不变"
					result[index] = status
					return
				}
			}
			if definition.Component == "redis" {
				actual, found, actualErr := softwareService.InspectHostService(probeCtx, definition)
				if actualErr == nil && found {
					probe.ServiceName = actual.ServiceName
					probe.LoadState, probe.ActiveState = actual.LoadState, actual.ActiveState
					probe.SubState, probe.UnitFileState = actual.SubState, actual.UnitFileState
					probe.RuntimeVersion = actual.RuntimeVersion
					if probeErr != nil {
						probe.AvailableActions = []string{}
						probeErr = nil
					}
				}
			}
			if probeErr == nil && installed.Origin != models.SoftwareOriginOneinstackScript && (definition.Component == "nginx" || definition.Component == "openresty" || definition.Component == "tengine") {
				actualDefinition := definition
				if probe.ServiceName != "" {
					actualDefinition.ServiceName = probe.ServiceName
				}
				actual, found, err := softwareService.InspectHostService(probeCtx, actualDefinition)
				switch {
				case err != nil:
					probeErr = err
				case !found:
					probeErr = errors.New("受管 Web 服务 unit 不存在，不能仅依据数据库记录认定已安装")
				default:
					probe.BinaryPath, probe.RuntimeVersion = actual.BinaryPath, actual.RuntimeVersion
					probe.RuntimeComponent = actual.RuntimeComponent
					probe.ServiceName = actual.ServiceName
					probe.LoadState, probe.ActiveState = actual.LoadState, actual.ActiveState
					probe.SubState, probe.UnitFileState = actual.SubState, actual.UnitFileState
				}
			}
			if probeErr != nil && (definition.Component == "nginx" || definition.Component == "openresty" || definition.Component == "tengine") {
				status.ManagedInstalled = false
				status.ManagedRecordMismatch = true
				status.Installed = false
				status.State = "unknown"
				status.AvailableActions = []string{}
				status.CanConfigure = false
				status.CanReload = false
				status.ProbeErrorCode, status.ProbeError = softwareService.ClassifyServiceProbeError(probeErr)
				runtimes, runtimeErr := softwareService.WebRuntimeProcesses(probeCtx)
				host, found, hostErr := softwareService.InspectHostService(probeCtx, definition)
				if hostErr == nil && found && host.BinaryPath != "" {
					if info, err := os.Stat(host.BinaryPath); err == nil && info.Mode().IsRegular() {
						status.Installed = true
						status.ServiceName = host.ServiceName
						status.BinaryPath = host.BinaryPath
						status.State = serviceState(host.ActiveState)
						status.LoadState = host.LoadState
						status.ActiveState = host.ActiveState
						status.SubState = host.SubState
						status.UnitFileState = host.UnitFileState
						status.RuntimeVersion, status.RuntimeComponent = host.RuntimeVersion, host.RuntimeComponent
					}
				}
				for _, runtime := range runtimes {
					if runtime.Component == definition.Component {
						status.Installed = true
						status.State = "running"
						status.RuntimeVersion = runtime.Version
						status.RuntimeComponent = runtime.Component
						status.BinaryPath = runtime.BinaryPath
						status.RuntimeOwnership = "external"
						if !found || hostErr != nil || host.BinaryPath != runtime.BinaryPath {
							status.ServiceName = ""
							native := definition
							native.ServiceName = definition.Component
							if candidate, available, err := softwareService.InspectHostService(probeCtx, native); err == nil && available && candidate.BinaryPath == runtime.BinaryPath {
								status.ServiceName = candidate.ServiceName
								status.LoadState = candidate.LoadState
								status.ActiveState = candidate.ActiveState
							}
						}
						status.PackageSource = "external"
					}
				}
				if runtimeErr != nil {
					status.ProtectionWarning = runtimeErr.Error()
				} else {
					status.ProtectionWarning = "受管记录与实际路径或 unit 不一致；已禁用受管服务动作，请先核实并修复或显式接管"
				}
				result[index] = status
				return
			}
			if probeErr != nil {
				status.ProbeErrorCode, status.ProbeError = softwareService.ClassifyServiceProbeError(probeErr)
				running, runningErr := softwareService.ComponentProcessRunning(probeCtx, definition.Component)
				if runningErr == nil {
					if running {
						status.State = "running"
					} else {
						status.State = "stopped"
					}
				}
				result[index] = status
				return
			}
			status.RuntimeVersion = probe.RuntimeVersion
			status.RuntimeComponent = probe.RuntimeComponent
			status.ServiceName = probe.ServiceName
			switch {
			case status.RuntimeVersion == "" || status.RecordedVersion == "":
				status.VersionState = "unavailable"
			case status.RecordedVersion != "" && status.RuntimeVersion == status.RecordedVersion:
				status.VersionState = "matched"
			default:
				status.VersionState = "drifted"
			}
			status.LoadState = probe.LoadState
			status.ActiveState = probe.ActiveState
			status.SubState = probe.SubState
			status.UnitFileState = probe.UnitFileState
			status.CanReload = probe.CanReload
			status.AvailableActions = probe.AvailableActions
			status.PackageSource = probe.PackageSource
			status.State = serviceState(probe.ActiveState)
			if status.State == "unknown" {
				// Some legacy distributions do not expose a usable systemd state
				// while the component process is running. Preserve the verified
				// probe fields, but use the actual process as a narrow fallback so
				// a healthy service is not shown as unknown.
				running, runningErr := softwareService.ComponentProcessRunning(probeCtx, definition.Component)
				if runningErr == nil && running {
					status.State = "running"
					status.LoadState = "loaded"
					status.ActiveState = "active"
					status.SubState = "running"
				} else if runningErr == nil {
					status.State = "stopped"
					status.ActiveState = "inactive"
					status.SubState = "dead"
				}
			}
			result[index] = status
		}(index, runtimeDefinition, status)
	}
	probes.Wait()
	for index := range result {
		if result[index].Component != "fail2ban" || !result[index].Installed || result[index].State != "running" {
			continue
		}
		probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		count, err := fail2banservice.ProtectionJailCount(probeCtx)
		cancel()
		if err != nil {
			result[index].ProtectionWarning = "无法读取 Fail2ban 防护规则状态，请检查任务日志和 fail2ban-client status"
		} else if count == 0 {
			result[index].ProtectionWarning = "Fail2ban 服务已运行，但尚未启用防护规则；请创建并启用 SSH 或其他防护策略，当前尚未提供自动防护"
		}
	}
	for _, status := range result {
		if status.RuntimeGroup == "" || status.ActiveState != "active" {
			continue
		}
		if activeOwners[status.RuntimeGroup] == "" {
			activeOwners[status.RuntimeGroup] = status.Component
		}
	}
	for index := range result {
		owner := activeOwners[result[index].RuntimeGroup]
		if owner == result[index].Component && result[index].Installed {
			// A legacy nginx.service may be active while the new unique unit is
			// still inactive. Expose the logical component as running so the
			// service card and the runtime-group guard use the same truth source.
			result[index].State = "running"
			result[index].LoadState = "loaded"
			result[index].ActiveState = "active"
			result[index].SubState = "running"
			result[index].ProbeErrorCode = ""
			result[index].ProbeError = ""
			continue
		}
		if owner != "" && owner != result[index].Component {
			result[index].ActiveOwner = owner
		}
	}
	return result, nil
}

func markNginxTengineConflict(status *componentServiceStatus, runtime softwareService.ComponentServiceProbe) bool {
	if status.Component != "nginx" || runtime.RuntimeComponent != "tengine" {
		return false
	}
	status.RuntimeComponent, status.RuntimeVersion = runtime.RuntimeComponent, runtime.RuntimeVersion
	status.RuntimeOwnership, status.PackageSource = "external", "external"
	status.BinaryPath = runtime.BinaryPath
	status.ManagedRecordMismatch = status.RecordedVersion != ""
	status.Installed, status.ManagedInstalled = false, false
	status.State = "unknown"
	if status.ManagedRecordMismatch {
		status.VersionState = "drifted"
	}
	status.AvailableActions = []string{}
	status.CanConfigure, status.CanReload, status.SwitchAvailable = false, false, false
	status.ProtectionWarning = "检测到 Tengine 正在使用原 Nginx 服务的运行路径，请核对安装目录；现有服务受保护"
	return true
}

func installedComponentService(
	definition softwareService.ComponentServiceDefinition,
	rows []models.Software,
	byKey map[string]models.Software,
	activeOwner string,
) (models.Software, bool) {
	legacyOwner := activeOwner
	if legacyOwner == "tengine" {
		// A historical, untyped webserver row cannot establish Tengine ownership.
		legacyOwner = "nginx"
	}
	// The aggregate PHP card describes the adopted runtime when one still
	// exists. A request for an exact version has already filtered rows.
	if definition.Component == "php" {
		for _, row := range rows {
			if row.Key == "php" && row.Origin == models.SoftwareOriginOneinstackScript {
				return row, true
			}
		}
	}
	for _, row := range rows {
		key := strings.ToLower(strings.TrimSpace(row.Key))
		component := strings.ToLower(strings.TrimSpace(row.Component))
		if legacyWebServerRecord(row) &&
			definition.RuntimeGroup == "web-server" &&
			legacyOwner != "" &&
			legacyOwner != strings.ToLower(strings.TrimSpace(definition.Component)) {
			continue
		}
		canonicalComponent := component
		if normalized, err := softwareService.NormalizeServiceComponent(component); err == nil {
			canonicalComponent = normalized.Component
		}
		if key == strings.ToLower(strings.TrimSpace(definition.SoftwareKey)) &&
			(definition.Component != "nginx" || canonicalComponent == "nginx" || component == "") ||
			canonicalComponent == strings.ToLower(strings.TrimSpace(definition.Component)) {
			return row, true
		}
	}
	if definition.RuntimeGroup == "web-server" &&
		legacyOwner == strings.ToLower(strings.TrimSpace(definition.Component)) {
		for _, row := range rows {
			if legacyWebServerRecord(row) {
				return row, true
			}
		}
	}
	if installed, exists := byKey[definition.SoftwareKey]; exists {
		if legacyWebServerRecord(installed) &&
			definition.RuntimeGroup == "web-server" &&
			legacyOwner != "" &&
			legacyOwner != strings.ToLower(strings.TrimSpace(definition.Component)) {
			return models.Software{}, false
		}
		component := strings.ToLower(strings.TrimSpace(installed.Component))
		canonicalComponent := component
		if normalized, err := softwareService.NormalizeServiceComponent(component); err == nil {
			canonicalComponent = normalized.Component
		}
		if definition.Component != "nginx" || canonicalComponent == "nginx" || component == "" {
			return installed, true
		}
	}
	return models.Software{}, false
}

func activeRuntimeGroupOwners(
	ctx context.Context,
	definitions []softwareService.ComponentServiceDefinition,
) map[string]string {
	ownersByGroup := make(map[string]string)
	for _, definition := range definitions {
		group := strings.TrimSpace(definition.RuntimeGroup)
		if group == "" {
			continue
		}
		if _, exists := ownersByGroup[group]; exists {
			continue
		}
		owners := softwareService.ActiveRuntimeGroupOwners(ctx, group, "")
		if len(owners) > 0 {
			ownersByGroup[group] = softwareService.RuntimeGroupOwnerComponent(ctx, owners[0])
		}
	}
	return ownersByGroup
}

func legacyWebServerRecord(row models.Software) bool {
	return strings.EqualFold(strings.TrimSpace(row.Key), "webserver") &&
		strings.TrimSpace(row.Component) == ""
}

func defaultServiceActions(component string) []string {
	result := []string{"start", "stop", "restart"}
	if component == "nginx" || component == "openresty" || component == "tengine" ||
		component == "apache" || component == "caddy" || component == "php" {
		result = append(result, "reload")
	}
	return result
}

func serviceState(activeState string) string {
	switch activeState {
	case "active":
		return "running"
	case "inactive":
		return "stopped"
	case "failed":
		return "failed"
	case "activating", "deactivating", "reloading":
		return "transitioning"
	default:
		return "unknown"
	}
}
