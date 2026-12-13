package software

import (
	"context"
	"errors"
	"net/http"
	"path"
	"strings"
	"sync"
	"time"

	"oneinstack/app"
	"oneinstack/core"
	"oneinstack/internal/i18n"
	"oneinstack/internal/models"
	accessservice "oneinstack/internal/services/access"
	containerservice "oneinstack/internal/services/container"
	softwareService "oneinstack/internal/services/software"
	"oneinstack/router/input"
	"oneinstack/router/middleware"
	"oneinstack/router/output"

	"github.com/gin-gonic/gin"
)

func InstallAdvice(c *gin.Context) {
	var request softwareService.InstallAdviceRequest
	if err := c.ShouldBindJSON(&request); err != nil {
		core.HandleError(c, core.NewError(core.ErrInvalidParameter, "安装建议参数无效"))
		return
	}
	advice, err := softwareService.GetInstallAdvice(c.Request.Context(), request)
	if err != nil {
		core.HandleError(c, core.NewError(core.ErrBadRequest, err.Error()))
		return
	}
	core.HandleSuccess(c, advice)
}

func RunInstallation(c *gin.Context) {
	var req input.InstallParams
	if err := c.ShouldBindJSON(&req); err != nil {
		appErr := core.WrapError(err, core.ErrBadRequest, "软件安装参数格式不正确")
		core.HandleError(c, appErr)
		return
	}
	userID, ok := middleware.AuthenticatedUserID(c)
	if !ok {
		core.HandleError(c, core.NewError(core.ErrUnauthorized, "无法识别当前用户"))
		return
	}
	task, err := SubmitInstallationTask(req, userID)
	if err != nil {
		if HandleAdoptedMigrationUnavailable(c, err) {
			return
		}
		if handleInstallationParameterError(c, err) {
			return
		}
		appErr := core.WrapError(err, core.ErrBadRequest, "创建安装任务失败")
		core.HandleError(c, appErr)
		return
	}
	c.JSON(http.StatusAccepted, core.SuccessResponseForContext(c, gin.H{
		"taskId":           task.ID,
		"installName":      task.ID,
		"operation":        task.Operation,
		"component":        task.Component,
		"requestedVersion": task.RequestedVersion,
		"resolvedVersion":  task.ResolvedVersion,
		"installSource":    taskInstallSource(task),
		"summary":          "在线安装任务已创建",
		"status":           task.Status,
		"progress":         task.Progress,
		"statusUrl":        "/v1/soft/tasks/" + task.ID,
		"streamUrl":        "/v1/soft/tasks/" + task.ID + "/events",
	}))
}

// RunOfflineInstallation accepts a component bundle and visible
// installation fields. The server derives the offline mode and bundle ID;
// neither is accepted as a client-provided parameter.
func RunOfflineInstallation(c *gin.Context) {
	maxPackageBytes := app.ONE_CONFIG.ScriptCenter.MaxPackageBytes
	if maxPackageBytes < 1 {
		maxPackageBytes = 128 << 20
	}
	// The configured file limit is independent from the in-memory multipart
	// budget: large native Bundles spill to a temporary file instead of RAM.
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxPackageBytes+(2<<20))
	memoryBudget := int64(32 << 20)
	if maxPackageBytes < memoryBudget {
		memoryBudget = maxPackageBytes
	}
	defer func() {
		if c.Request.MultipartForm != nil {
			_ = c.Request.MultipartForm.RemoveAll()
		}
	}()
	if err := c.Request.ParseMultipartForm(memoryBudget); err != nil {
		core.HandleError(c, core.WrapError(err, core.ErrBadRequest, "离线安装包请求格式不正确"))
		return
	}
	for _, key := range []string{"install-mode", "installMode", "offline-package-id", "offlinePackageID"} {
		if strings.TrimSpace(c.PostForm(key)) != "" {
			core.HandleError(c, core.NewError(core.ErrInvalidParameter, key+" 由 Panel 后端生成，不允许手工填写"))
			return
		}
	}
	header, err := c.FormFile("bundle")
	if err != nil {
		header, err = c.FormFile("file")
	}
	if err != nil {
		core.HandleError(c, core.WrapError(err, core.ErrInvalidParameter, "请上传组件离线 Bundle"))
		return
	}
	if header.Size < 1 || header.Size > maxPackageBytes {
		core.HandleError(c, core.NewError(core.ErrInvalidParameter, "离线 Bundle 大小超过限制"))
		return
	}
	bundle, err := header.Open()
	if err != nil {
		core.HandleError(c, core.WrapError(err, core.ErrBadRequest, "无法读取离线 Bundle"))
		return
	}
	defer bundle.Close()
	parameters := make(map[string]string)
	for _, key := range []string{
		"default-maxretry",
		"redis-maxmemory-mib",
		"mysql-buffer-pool-mib",
		"php-fpm-max-children",
		"php-fpm-start-servers",
		"php-fpm-min-spare",
		"php-fpm-max-spare",
		"default-findtime",
		"default-bantime",
		"ignore-ip",
		"component-state-dir",
		"opensearch-initial-admin-password",
		"opensearch-port",
		"opensearch-bind-address",
		"opensearch-cluster-name",
		"opensearch-node-name",
		"opensearch-heap-size-mb",
		"minio-root-user",
		"minio-root-password",
		"minio-api-bind",
		"minio-api-port",
		"minio-console-bind",
		"minio-console-port",
		"minio-browser-redirect-url",
		"data-dir",
		"log-dir",
		"install-dir",
	} {
		if value := c.PostForm(key); value != "" {
			parameters[key] = value
		}
	}
	version := strings.TrimSpace(c.PostForm("version"))
	if version == "" {
		version = strings.TrimSpace(c.PostForm("software-version"))
	}
	key := strings.TrimSpace(c.PostForm("key"))
	if key == "" {
		key = "fail2ban"
	}
	if strings.EqualFold(key, "mysql") || strings.EqualFold(key, "db") {
		// Use the same visible MySQL parameters and downstream validators as
		// online installation. Runtime and SQL identities remain separate.
		for _, name := range []string{
			"mysql-port", "mysql-bind-address", "run-user", "run-group",
			"mysql-username", "mysql-password",
		} {
			if value := c.PostForm(name); value != "" {
				parameters[name] = value
			}
		}
	}
	if strings.EqualFold(key, "caddy") {
		// Keep offline uploads aligned with Caddy's visible online fields.
		// Source paths and service identity remain server-owned.
		for _, name := range []string{"port", "php-fpm-socket", "web-root"} {
			if value := c.PostForm(name); value != "" {
				parameters[name] = value
			}
		}
	}
	if strings.EqualFold(key, "nginx") || strings.EqualFold(key, "webserver") {
		// Use Nginx's visible online fields with the same manifest validators.
		// Bundle paths and installation mode remain server-owned.
		for _, name := range []string{"port", "nginx-port", "php-fpm-socket", "web-root", "run-user", "run-group"} {
			if value := c.PostForm(name); value != "" {
				parameters[name] = value
			}
		}
	}
	req := input.InstallParams{
		Key:        key,
		Version:    version,
		Parameters: parameters,
	}
	userID, ok := middleware.AuthenticatedUserID(c)
	if !ok {
		core.HandleError(c, core.NewError(core.ErrUnauthorized, "无法识别当前用户"))
		return
	}
	task, err := SubmitOfflineInstallationTask(req, bundle, userID)
	if err != nil {
		if HandleAdoptedMigrationUnavailable(c, err) {
			return
		}
		if handleInstallationParameterError(c, err) {
			return
		}
		core.HandleError(c, core.WrapError(err, core.ErrBadRequest, "创建离线安装任务失败"))
		return
	}
	c.JSON(http.StatusAccepted, core.SuccessResponseForContext(c, gin.H{
		"taskId":           task.ID,
		"installName":      task.ID,
		"operation":        task.Operation,
		"component":        task.Component,
		"requestedVersion": task.RequestedVersion,
		"resolvedVersion":  task.ResolvedVersion,
		"installSource":    taskInstallSource(task),
		"summary":          "离线安装任务已创建",
		"status":           task.Status,
		"progress":         task.Progress,
		"statusUrl":        "/v1/soft/tasks/" + task.ID,
		"streamUrl":        "/v1/soft/tasks/" + task.ID + "/events",
	}))
}

func handleInstallationParameterError(c *gin.Context, err error) bool {
	if appErr, ok := InstallationDependencyAppError(err, middleware.RequestLocale(c)); ok {
		core.HandleError(c, appErr)
		return true
	}
	if errors.Is(err, softwareService.ErrInstallCredentialsCorrupt) {
		appErr := core.NewErrorWithDetail(core.ErrInvalidParameter, "无法恢复上次安装凭据", "托管凭据已损坏或实例密钥不匹配，请重新输入密码后再升级。")
		appErr.StableCode = "SOFTWARE_CREDENTIAL_DECRYPT_FAILED"
		core.HandleError(c, appErr)
		return true
	}
	var parameterErr *softwareService.InstallParameterError
	if !errors.As(err, &parameterErr) {
		return false
	}
	message := parameterErr.InstallationMessageForLocale(c.GetString("locale"))
	if message == "" {
		message = "安装参数无效，请检查字段类型、格式和取值范围后重试"
	}
	appErr := core.NewError(core.ErrInvalidParameter, message)
	appErr.StableCode = parameterErr.PhpMyAdminWebRouteCode()
	appErr.Field = strings.TrimSpace(parameterErr.Field)
	core.HandleSimpleError(c, appErr)
	return true
}

// InstallationDependencyAppError shares dependency errors across preview,
// confirmed execution, and direct online/offline installation endpoints.
func InstallationDependencyAppError(err error, locale string) (*core.AppError, bool) {
	var securityErr interface {
		error
		ErrorCode() string
		UserMessage(string) string
	}
	if errors.As(err, &securityErr) && strings.HasSuffix(securityErr.ErrorCode(), "_SECURITY_UPDATE_REQUIRED") {
		message := securityErr.UserMessage(locale)
		appErr := core.NewErrorWithDetail(core.ErrResourceStateInvalid, message, message)
		appErr.StableCode = securityErr.ErrorCode()
		appErr.Field = "version"
		return appErr, true
	}
	var dependencyErr *softwareService.InstallDependencyError
	if !errors.As(err, &dependencyErr) {
		return nil, false
	}
	code := core.ErrContainerRuntimeUnavailable
	switch dependencyErr.Code {
	case "DOCKER_ENGINE_VERSION_MISMATCH", "DOCKER_EXTERNAL_INSTALLATION":
		code = core.ErrResourceStateInvalid
	case "DOCKER_ENGINE_PROBE_TIMEOUT":
		code = core.ErrTaskTimeout
	case "HOST_RESOURCE_INSUFFICIENT", "HOST_RESOURCE_PROBE_FAILED":
		code = core.ErrResourceStateInvalid
	}
	message := dependencyErr.UserMessage(locale)
	// The UI reads error.detail before its generic numeric-code fallback.
	appErr := core.NewErrorWithDetail(code, message, message)
	appErr.StableCode = dependencyErr.ErrorCode()
	appErr.Field = "docker"
	if dependencyErr.Code == "HOST_RESOURCE_INSUFFICIENT" || dependencyErr.Code == "HOST_RESOURCE_PROBE_FAILED" {
		appErr.Field = "memory"
	}
	return appErr, true
}

func taskInstallSource(task *models.SoftwareTask) string {
	if task != nil && strings.EqualFold(strings.TrimSpace(task.InstallMode), "offline") {
		return "offline"
	}
	return "center"
}

func GetSoftware(c *gin.Context) {
	var req input.SoftwareParam
	if err := c.ShouldBindJSON(&req); err != nil {
		appErr := core.WrapError(err, core.ErrBadRequest, "软件列表参数格式不正确")
		core.HandleError(c, appErr)
		return
	}
	data, err := softwareService.List(&req)
	if err != nil {
		appErr := core.WrapError(err, core.ErrInternalError, "查询软件列表失败")
		core.HandleError(c, appErr)
		return
	}
	if access, ok := middleware.UserAccess(c); ok && access.HasPermission(accessservice.PermissionContainerRead) {
		attachContainerInstances(c.Request.Context(), data.Data)
	}
	locale := middleware.RequestLocale(c)
	for index := range data.Data {
		data.Data[index].SecurityWarning = i18n.LocalizeBusinessText(locale, data.Data[index].SecurityWarning)
		for _, availability := range []*output.SoftwareActionAvailability{data.Data[index].InstallAvailability, data.Data[index].UpgradeAvailability} {
			if availability != nil {
				availability.Message = i18n.LocalizeSoftwareActionReason(locale, availability.Code, availability.Message)
			}
		}
		data.Data[index].Describe = i18n.LocalizeSoftwareDescription(
			locale,
			data.Data[index].Key,
			data.Data[index].Describe,
		)
		for _, parameter := range data.Data[index].Params {
			if parameter != nil {
				parameter.Value = i18n.LocalizeComponentInstallParameterLabel(
					locale, data.Data[index].Component, parameter.Key, parameter.Value,
				)
			}
		}
	}
	core.HandleSuccess(c, data)
}

func ListSoftwareCategories(c *gin.Context) {
	var req input.SoftwareCategoryParam
	if err := c.ShouldBindQuery(&req); err != nil {
		core.HandleError(c, core.WrapError(err, core.ErrBadRequest, "软件分类查询参数格式不正确"))
		return
	}
	categories, err := softwareService.ListCategories(&req)
	if err != nil {
		core.HandleError(c, core.WrapError(err, core.ErrInternalError, "查询软件分类失败"))
		return
	}
	locale := middleware.RequestLocale(c)
	for index := range categories {
		categories[index].Name = i18n.LocalizeSoftwareCategory(locale, categories[index].Name)
	}
	core.HandleSuccess(c, categories)
}

func GetLogContent(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	manager, ok := taskManagerForRequest(c)
	if !ok {
		return
	}
	// The compatibility endpoint accepts task IDs only. Never fall back to a
	// client-selected filename when a lookup or ownership check fails.
	taskID := ""
	for _, name := range []string{"fn", "id", "taskId"} {
		value := strings.TrimSpace(c.Query(name))
		if value == "" {
			continue
		}
		if taskID != "" && taskID != value {
			core.HandleError(c, core.NewFieldError(core.ErrInvalidParameter, "日志参数 fn、id 和 taskId 必须指向同一任务", "taskId"))
			return
		}
		taskID = value
	}
	if taskID == "" {
		core.HandleError(c, core.NewFieldError(core.ErrInvalidParameter, "请提供软件任务 ID，例如 id 或 taskId；不接受日志文件路径", "taskId"))
		return
	}
	task, err := manager.Get(taskID)
	if err != nil {
		handleTaskLookupError(c, err)
		return
	}
	if !canAccessTask(c, task) {
		core.HandleError(c, core.NewError(core.ErrForbidden, "无权查看该软件任务"))
		return
	}
	chunk, err := manager.ReadLog(task.ID, 0, 64*1024)
	if err != nil {
		core.HandleError(c, core.WrapError(err, core.ErrInternalError, "读取软件任务日志失败"))
		return
	}
	core.HandleSuccess(c, gin.H{
		"logs":      chunk.Content,
		"completed": models.IsSoftwareTaskTerminal(task.Status),
		"taskId":    task.ID,
	})
}

func Exploration(c *gin.Context) {
	var req input.SoftwareParam
	if err := c.ShouldBindJSON(&req); err != nil {
		appErr := core.WrapError(err, core.ErrBadRequest, "软件探测参数格式不正确")
		core.HandleError(c, appErr)
		return
	}
	ok := softwareService.Exploration(&req)
	core.HandleSuccess(c, ok)
}

func RemoveSoftware(c *gin.Context) {
	var req input.RemoveParams
	if err := c.ShouldBindJSON(&req); err != nil {
		appErr := core.WrapError(err, core.ErrBadRequest, "软件卸载参数格式不正确")
		core.HandleError(c, appErr)
		return
	}
	if err := req.NormalizeIdentity(); err != nil {
		core.HandleError(c, core.NewErrorWithDetail(core.ErrInvalidParameter, "软件卸载参数无效", err.Error()))
		return
	}
	userID, ok := middleware.AuthenticatedUserID(c)
	if !ok {
		core.HandleError(c, core.NewError(core.ErrUnauthorized, "无法识别当前用户"))
		return
	}
	manager, err := getTaskManager()
	if err != nil {
		appErr := core.WrapError(err, core.ErrInternalError, "卸载任务服务不可用")
		core.HandleError(c, appErr)
		return
	}
	parameters := make(map[string]string, len(req.Parameters)+2)
	for key, value := range req.Parameters {
		parameters[key] = value
	}
	if req.DataPolicy != "" {
		parameters["data-policy"] = req.DataPolicy
	}
	if req.ConfirmDataDeletion {
		parameters["delete-data-confirm"] = "true"
	}
	task, err := manager.SubmitUninstallWithParameters(req.Name, req.Version, parameters, userID)
	if err != nil {
		if HandleAdoptedMigrationUnavailable(c, err) {
			return
		}
		appErr := core.WrapError(err, core.ErrBadRequest, "创建卸载任务失败")
		core.HandleError(c, appErr)
		return
	}
	c.JSON(http.StatusAccepted, core.SuccessResponseForContext(c, gin.H{
		"taskId":      task.ID,
		"installName": task.ID,
		"operation":   task.Operation,
		"component":   task.Component,
		"status":      task.Status,
		"progress":    task.Progress,
		"statusUrl":   "/v1/soft/tasks/" + task.ID,
		"streamUrl":   "/v1/soft/tasks/" + task.ID + "/events",
	}))
}

// Containers are separate installations. Their presence is shown without
// marking a host component installed or authorizing control of that container.
var containerInstanceCache struct {
	sync.Mutex
	expires time.Time
	loading bool
	counts  map[string]int
}

func attachContainerInstances(ctx context.Context, items []output.Software) {
	counts := runningContainerCounts(ctx)
	for index := range items {
		key := items[index].Component
		if key == "" {
			key = items[index].Key
		}
		if key == "webserver" {
			key = "nginx"
		}
		items[index].ContainerInstanceCount = counts[strings.ToLower(key)]
	}
}

func runningContainerCounts(ctx context.Context) map[string]int {
	containerInstanceCache.Lock()
	if time.Now().Before(containerInstanceCache.expires) || containerInstanceCache.loading {
		counts := containerInstanceCache.counts
		containerInstanceCache.Unlock()
		return counts
	}
	containerInstanceCache.loading = true
	containerInstanceCache.Unlock()
	var counts map[string]int
	defer func() {
		containerInstanceCache.Lock()
		containerInstanceCache.counts = counts
		containerInstanceCache.expires = time.Now().Add(10 * time.Second)
		containerInstanceCache.loading = false
		containerInstanceCache.Unlock()
	}()
	ctx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	containers, err := containerservice.New().ListContainers(ctx)
	if err != nil {
		return nil
	}
	counts = map[string]int{}
	for _, item := range containers {
		state, _ := item["State"].(string)
		status, _ := item["Status"].(string)
		if state != "running" && !strings.HasPrefix(status, "Up ") {
			continue
		}
		image, _ := item["Image"].(string)
		repository := strings.SplitN(image, "@", 2)[0]
		name := path.Base(repository)
		name = strings.SplitN(name, ":", 2)[0]
		if name != "" && name != "." {
			counts[strings.ToLower(name)]++
		}
	}
	return counts
}
