package operationpreview

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"oneinstack/app"
	"oneinstack/core"
	"oneinstack/internal/i18n"
	"oneinstack/internal/models"
	accessservice "oneinstack/internal/services/access"
	artifactcleanupservice "oneinstack/internal/services/artifactcleanup"
	"oneinstack/internal/services/artifactpolicy"
	auditservice "oneinstack/internal/services/audit"
	configsnapshot "oneinstack/internal/services/configsnapshot"
	fail2banservice "oneinstack/internal/services/fail2ban"
	"oneinstack/internal/services/legacyoneinstack"
	previewservice "oneinstack/internal/services/operationpreview"
	safeservice "oneinstack/internal/services/safe"
	"oneinstack/internal/services/scriptregistry"
	softwareService "oneinstack/internal/services/software"
	"oneinstack/internal/services/softwaretask"
	storageservice "oneinstack/internal/services/storage"
	systemservice "oneinstack/internal/services/system"
	"oneinstack/internal/services/website"
	controlledjobhandler "oneinstack/router/handler/cron"
	"oneinstack/router/handler/software"
	websitehandler "oneinstack/router/handler/website"
	"oneinstack/router/input"
	"oneinstack/router/middleware"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

type previewRequest struct {
	Operation string          `json:"operation" binding:"required"`
	Payload   json.RawMessage `json:"payload"`
}

type executeRequest struct {
	Confirm bool `json:"confirm"`
}

type websiteSettingsUpdatePayload struct {
	ID        int64                   `json:"id"`
	WebsiteID int64                   `json:"websiteId"`
	Settings  website.WebsiteSettings `json:"settings"`
	patch     json.RawMessage
}

func (request *websiteSettingsUpdatePayload) UnmarshalJSON(data []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	if raw == nil {
		return core.NewFieldError(core.ErrBadRequest, "网站设置必须为 JSON 对象", "settings")
	}
	if value, ok := raw["id"]; ok {
		if err := json.Unmarshal(value, &request.ID); err != nil {
			return err
		}
	}
	if value, ok := raw["websiteId"]; ok {
		if err := json.Unmarshal(value, &request.WebsiteID); err != nil {
			return err
		}
	}
	fields := map[string]json.RawMessage{}
	if value, ok := raw["settings"]; ok {
		if err := json.Unmarshal(value, &fields); err != nil || fields == nil {
			return core.NewFieldError(core.ErrBadRequest, "settings 必须为对象", "settings")
		}
	}
	knownJSON, _ := json.Marshal(website.WebsiteSettings{})
	var known map[string]json.RawMessage
	_ = json.Unmarshal(knownJSON, &known)
	for key, value := range raw {
		if key == "id" || key == "websiteId" || key == "revision" || key == "settings" {
			continue
		}
		if _, ok := known[key]; !ok {
			return core.NewFieldError(core.ErrBadRequest, "未知网站设置字段："+key, key)
		}
		if _, exists := fields[key]; exists {
			return core.NewFieldError(core.ErrBadRequest, "请勿同时在顶层与 settings 提交同一字段", key)
		}
		fields[key] = value
	}
	for key := range fields {
		if _, ok := known[key]; !ok {
			return core.NewFieldError(core.ErrBadRequest, "未知网站设置字段："+key, "settings."+key)
		}
	}
	if len(fields) == 0 {
		return core.NewFieldError(core.ErrBadRequest, "请提供要修改的 settings 字段", "settings")
	}
	for _, key := range []string{"proxy_rules", "redirects", "bindings"} {
		value, ok := fields[key]
		if !ok || string(value) == "null" {
			continue
		}
		var rules []map[string]json.RawMessage
		if err := json.Unmarshal(value, &rules); err != nil {
			return err
		}
		for _, rule := range rules {
			if rule == nil {
				return core.NewFieldError(core.ErrBadRequest, "规则必须为对象", "settings."+key)
			}
			if _, supplied := rule["enabled"]; !supplied {
				rule["enabled"] = json.RawMessage("true")
			}
		}
		fields[key], _ = json.Marshal(rules)
	}
	request.patch, _ = json.Marshal(fields)
	return json.Unmarshal(request.patch, &request.Settings)
}

func (request *websiteSettingsUpdatePayload) mergeSettings(current website.WebsiteSettings) {
	if len(request.patch) == 0 {
		return
	}
	_ = json.Unmarshal(request.patch, &current)
	request.Settings = current
}

type websiteConfigUpdatePayload struct {
	ID        int64  `json:"id"`
	WebsiteID int64  `json:"websiteId"`
	Content   string `json:"content"`
	Revision  string `json:"revision"`
}

type softwareConfigurationPayload struct {
	Version            string            `json:"version,omitempty"`
	Component          string            `json:"component"`
	Revision           string            `json:"revision"`
	Values             map[string]string `json:"values"`
	Confirmation       string            `json:"confirmation,omitempty"`
	RestoreFromID      string            `json:"restoreFromId,omitempty"`
	RestoreFromHistory string            `json:"restoreFromHistoryId,omitempty"`
}

type softwareServiceActionPayload struct {
	Version         string                     `json:"version,omitempty"`
	Component       string                     `json:"component"`
	Action          string                     `json:"action"`
	Switch          bool                       `json:"switch,omitempty"`
	Confirmation    string                     `json:"confirmation,omitempty"`
	ResolvedPackage *scriptregistry.PackagePin `json:"resolvedPackage,omitempty"`
}

var (
	errSoftwareConfigurationComponentRequired = errors.New("software configuration component is required")
	errSoftwareConfigurationUnsupported       = errors.New("software configuration component is unsupported")
	errSoftwareConfigurationDatabase          = errors.New("software configuration database is unavailable")
	errSoftwareConfigurationNotInstalled      = errors.New("software configuration component is not installed")
	errSoftwareConfigurationVersionMissing    = errors.New("software configuration install version is missing")
	errSoftwareConfigurationCurrentRead       = errors.New("software configuration current state cannot be read")
	errSoftwareConfigurationHistoryNotFound   = errors.New("software configuration history does not exist")
	errSoftwareConfigurationHistoryRead       = errors.New("software configuration history cannot be read")
	errSoftwareConfigurationHistoryState      = errors.New("software configuration history is not successfully published")
	errSoftwareConfigurationRestoreIDs        = errors.New("software configuration restore source IDs do not match")
	errSoftwareConfigurationRestoreValues     = errors.New("software configuration history restore has conflicting fields")
	errSoftwareConfigurationNoChanges         = errors.New("software configuration has no changes")
)

var errUnsupportedWebsiteOperation = errors.New("unsupported website operation")

func websitePayloadID(id, websiteID int64) int64 {
	if id > 0 {
		return id
	}
	return websiteID
}

func websiteTargetVersion(id int64, revision string) string {
	return fmt.Sprintf("website|id=%d|revision=%s", id, revision)
}

type webServerPreviewPresentation struct {
	Name            string
	SyntaxName      string
	ValidateName    string
	ValidateCommand string
	ReloadName      string
	ReloadCommand   string
	Service         string
}

func webServerPreviewForEngine(engine string) webServerPreviewPresentation {
	component := strings.ToLower(strings.TrimSpace(engine))
	if component == "" {
		server := website.WebServerStatus()
		return webServerPreviewForServer(server)
	}
	return webServerPreviewForServer(website.WebServerInfo{Component: component})
}

func webServerPreviewForServer(server website.WebServerInfo) webServerPreviewPresentation {
	component := strings.ToLower(strings.TrimSpace(server.Component))
	presentation := webServerPreviewPresentation{
		Name:            strings.TrimSpace(server.Name),
		ValidateCommand: fmt.Sprintf("%s -t", webServerDisplayBinary(server.BinaryPath, component)),
		ReloadCommand:   fmt.Sprintf("%s -s reload", webServerDisplayBinary(server.BinaryPath, component)),
		Service:         strings.TrimSpace(server.ServiceName),
	}
	switch component {
	case "nginx":
		presentation.Name = "Nginx"
		presentation.Service = defaultWebServerService(component, presentation.Service)
	case "openresty":
		presentation.Name = "OpenResty"
		presentation.Service = defaultWebServerService(component, presentation.Service)
	case "tengine":
		presentation.Name = "Tengine"
		presentation.Service = defaultWebServerService(component, presentation.Service)
	case "apache":
		presentation.Name = "Apache"
		presentation.ValidateCommand = fmt.Sprintf("%s -t -f <config>", webServerDisplayBinary(server.BinaryPath, component))
		presentation.ReloadCommand = fmt.Sprintf("systemctl reload %s.service", defaultWebServerService(component, presentation.Service))
		presentation.Service = defaultWebServerService(component, presentation.Service)
	case "caddy":
		presentation.Name = "Caddy"
		presentation.ValidateCommand = fmt.Sprintf("%s validate --config <config> --adapter caddyfile", webServerDisplayBinary(server.BinaryPath, component))
		presentation.ReloadCommand = fmt.Sprintf("%s reload --config <config> --adapter caddyfile --force", webServerDisplayBinary(server.BinaryPath, component))
		presentation.Service = defaultWebServerService(component, presentation.Service)
	default:
		if presentation.Name == "" {
			presentation.Name = "Web Server"
		}
		presentation.Service = defaultWebServerService(component, presentation.Service)
	}
	presentation.SyntaxName = presentation.Name + " 配置语法"
	presentation.ValidateName = "校验 " + presentation.Name + " 配置"
	presentation.ReloadName = "重新加载 " + presentation.Name
	return presentation
}

func webServerDisplayBinary(binary, component string) string {
	if value := strings.TrimSpace(binary); value != "" {
		base := filepath.Base(value)
		if base != "." && base != string(filepath.Separator) && base != "" {
			return base
		}
	}
	switch component {
	case "apache":
		return "httpd"
	case "caddy":
		return "caddy"
	default:
		return "nginx"
	}
}

func defaultWebServerService(component, service string) string {
	if strings.TrimSpace(service) != "" {
		return strings.TrimSpace(service)
	}
	switch component {
	case "nginx":
		return "oneinstack-nginx"
	case "openresty":
		return "oneinstack-openresty"
	case "tengine":
		return "oneinstack-tengine"
	case "apache":
		return "oneinstack-httpd"
	case "caddy":
		return "oneinstack-caddy"
	default:
		return ""
	}
}

func webServerPreviewActions(server website.WebServerInfo) []previewservice.Action {
	presentation := webServerPreviewForServer(server)
	return webServerPreviewActionsForPresentation(presentation)
}

func webServerPreviewActionsForEngine(engine string) []previewservice.Action {
	return webServerPreviewActionsForPresentation(webServerPreviewForEngine(engine))
}

func webServerPreviewActionsForPresentation(presentation webServerPreviewPresentation) []previewservice.Action {
	return []previewservice.Action{
		{Type: "command", Name: presentation.ValidateName, DisplayCommand: presentation.ValidateCommand},
		{Type: "service", Name: presentation.ReloadName, DisplayCommand: presentation.ReloadCommand, Service: presentation.Service},
	}
}

func websiteRuntimeDocument(operation string, runtime website.WebsiteRuntimePreview) (previewservice.Document, string) {
	presentation := webServerPreviewForEngine(runtime.Website.Engine)
	document := previewservice.Document{
		Review:    previewservice.Review{Required: true, RiskLevel: "high", Reason: fmt.Sprintf("网站 %s（%s）将修改运行配置或流量路径，执行前需要确认", runtime.Website.Name, runtime.Website.Domain)},
		Files:     []previewservice.FileChange{{Path: runtime.AfterPath, Action: "update", ChangeSummary: "更新网站受管虚拟主机配置", Diff: boundedConfigDiff(runtime.BeforeContent, runtime.AfterContent)}},
		Prechecks: []previewservice.Precheck{{Name: "网站配置版本", Status: "passed", Message: "预览基于当前网站和运行配置生成"}, {Name: presentation.SyntaxName, Status: "deferred", Message: "执行阶段将重新校验"}},
		Actions:   webServerPreviewActionsForEngine(runtime.Website.Engine),
		Impact:    previewservice.Impact{WriteFiles: runtime.BeforePath != runtime.AfterPath || runtime.BeforeContent != runtime.AfterContent, ModifyDatabase: operation != "website.config.update", ReloadService: runtime.Reload},
		Rollback:  previewservice.Rollback{Supported: true, Summary: "执行前创建配置快照；发布或重载失败时恢复原配置"},
	}
	if runtime.AccessLogPath != "" && strings.EqualFold(runtime.Website.Engine, "caddy") {
		document.Impact.WriteFiles = true
		document.Files = append(document.Files, previewservice.FileChange{
			Path: runtime.AccessLogPath, Action: "create_or_use_file", ChangeSummary: "创建或复用 Caddy 访问日志文件并授予运行用户写入权限",
		})
	}
	if !runtime.Reload {
		document.Actions = document.Actions[:1]
	}
	if operation == "website.toggle" {
		document.Files[0].Action = "enable_or_remove"
		document.Files[0].ChangeSummary = "启用或停用网站虚拟主机配置；网站数据和网站文件保留"
		document.Impact.NetworkRisk = true
	}
	if operation == "website.config.update" {
		warnEmptyWebConfig(&document, runtime.AfterContent, "网站")
	}
	if runtime.LayoutRepairPath != "" {
		document.Files = append(document.Files, previewservice.FileChange{Path: runtime.LayoutRepairPath, Action: "update", ChangeSummary: "将 Panel 站点 include 移到原有默认站点之后，修复默认入口被覆盖的问题"})
		document.Impact.NetworkRisk = true
		document.Review.Reason += "；同时修正 Panel 站点加载顺序，恢复原有默认入口，请确认对未匹配域名请求的影响"
		document.Rollback.Summary += "；主配置加载顺序纳入同一事务回滚"
	}
	return document, websiteTargetVersion(runtime.Website.ID, runtime.CurrentVersion)
}

func warnEmptyWebConfig(document *previewservice.Document, content, target string) {
	if strings.TrimSpace(content) != "" {
		return
	}
	document.Review.Reason = "配置内容为空，保存后将清空" + target + "配置，可能导致站点不可访问；请确认是否继续"
	document.Prechecks = append(document.Prechecks, previewservice.Precheck{Name: "配置内容", Status: "warning", Message: document.Review.Reason})
	document.Impact.NetworkRisk = true
}

func boundedConfigDiff(before, after string) string {
	if before == after {
		return ""
	}
	const maxDiffBytes = 128 << 10
	var builder strings.Builder
	beforeLines := strings.Split(strings.ReplaceAll(before, "\r\n", "\n"), "\n")
	afterLines := strings.Split(strings.ReplaceAll(after, "\r\n", "\n"), "\n")
	builder.WriteString("--- current\n+++ proposed\n")
	limit := len(beforeLines)
	if len(afterLines) > limit {
		limit = len(afterLines)
	}
	for index := 0; index < limit; index++ {
		var oldLine, newLine string
		if index < len(beforeLines) {
			oldLine = beforeLines[index]
		}
		if index < len(afterLines) {
			newLine = afterLines[index]
		}
		if oldLine == newLine {
			continue
		}
		if index < len(beforeLines) {
			builder.WriteString("-" + oldLine + "\n")
		}
		if index < len(afterLines) {
			builder.WriteString("+" + newLine + "\n")
		}
		if builder.Len() >= maxDiffBytes {
			return builder.String()[:maxDiffBytes] + "\n... diff truncated"
		}
	}
	return builder.String()
}

var fail2banPreviewLimiter = middleware.NewRateLimiter(10, time.Minute)

const fail2banProtectedAddressDetail = "目标地址属于私网、回环、链路本地、可信代理、Panel 监听地址或当前请求来源 IP，不能封禁。"

func Preview(c *gin.Context) {
	var request previewRequest
	if err := c.ShouldBindJSON(&request); err != nil {
		core.HandleError(c, core.WrapError(err, core.ErrBadRequest, "预览请求格式错误"))
		return
	}
	operation := strings.TrimSpace(request.Operation)
	if !supportedOperation(operation) {
		core.HandleError(c, core.NewError(core.ErrBadRequest, "不支持的操作类型"))
		return
	}
	if err := requireOperationPermission(c, operation); err != nil {
		core.HandleError(c, err)
		return
	}
	if err := requireServiceComponentPermission(c, operation, request.Payload); err != nil {
		core.HandleError(c, err)
		return
	}
	userID, ok := middleware.AuthenticatedUserID(c)
	if !ok {
		core.HandleError(c, core.NewError(core.ErrUnauthorized, "无法识别当前用户"))
		return
	}
	if operation == "fail2ban.ban" || operation == "fail2ban.unban" {
		target, ok := fail2banPreviewTarget(request.Payload)
		if ok {
			key := fmt.Sprintf("%d|%s|%s", userID, operation, target)
			allowed, retryAfter := fail2banPreviewLimiter.Allow(key)
			if !allowed {
				seconds := max(1, int(math.Ceil(retryAfter.Seconds())))
				c.Header("Retry-After", fmt.Sprint(seconds))
				action := "封禁"
				if operation == "fail2ban.unban" {
					action = "解封"
				}
				core.HandleErrorWithStatus(c, http.StatusTooManyRequests, core.NewErrorWithDetail(
					core.ErrRateLimitExceeded,
					fmt.Sprintf("%s预览请求过于频繁：%s", action, target),
					fmt.Sprintf("请在 %d 秒后重试。", seconds),
				))
				return
			}
		}
	}
	payload := request.Payload
	installPreviewPayload := request.Payload
	if operation == "process.terminate" {
		var input systemservice.ProcessTerminationRequest
		if err := json.Unmarshal(payload, &input); err != nil {
			core.HandleError(c, core.NewError(core.ErrBadRequest, "进程操作参数必须包含 pid/createTime，可选 tree/force"))
			return
		}
		plan, err := systemservice.PrepareProcessTermination(c.Request.Context(), input)
		if err != nil {
			core.HandleError(c, core.NewErrorWithDetail(core.ErrBadRequest, "进程结束预检失败", err.Error()))
			return
		}
		payload, err = json.Marshal(plan)
		if err != nil {
			writeExecutionError(c, err)
			return
		}
	}
	if operation == "software.nginx_migrate" {
		var request struct {
			Version string `json:"version"`
		}
		if err := json.Unmarshal(payload, &request); err != nil {
			writeExecutionError(c, err)
			return
		}
		plan, err := softwareService.PreviewNginxMigration(c.Request.Context(), request.Version)
		if err != nil {
			writeExecutionError(c, err)
			return
		}
		payload, err = json.Marshal(plan)
		if err != nil {
			writeExecutionError(c, err)
			return
		}
	}
	if operation == "software.web_switch" {
		var err error
		payload, err = prepareWebSwitch(c.Request.Context(), payload)
		if err != nil {
			writeExecutionError(c, err)
			return
		}
	}
	if operation == "software.tengine_migrate" {
		plan, err := softwareService.PreviewTengineMigration(c.Request.Context())
		if err != nil {
			writeExecutionError(c, err)
			return
		}
		payload, err = json.Marshal(plan)
		if err != nil {
			writeExecutionError(c, err)
			return
		}
	}
	if operation == "software.redis_migrate" {
		plan, err := softwareService.PreviewRedisMigration(c.Request.Context())
		if err != nil {
			writeExecutionError(c, err)
			return
		}
		payload, err = json.Marshal(plan)
		if err != nil {
			core.HandleError(c, core.NewError(core.ErrInternalError, "无法保存 Redis 迁移预检"))
			return
		}
	}
	if operation == "software.install" {
		var err error
		payload, err = normalizeSoftwareInstallPreviewPayload(c.Request.Context(), payload)
		if err != nil {
			if handleSoftwareInstallPreviewError(c, err, installPreviewPayload, userID) {
				return
			}
			if isSoftwareInstallPayloadDecodeError(err) {
				core.HandleError(c, core.NewError(core.ErrInvalidParameter, "软件安装请求格式错误，请检查参数类型和字段名"))
				return
			}
			core.HandleError(c, core.WrapError(err, core.ErrBadRequest, "组件安装包解析失败"))
			return
		}
	}
	if operation == "software.uninstall" || operation == "software.service_action" {
		var err error
		payload, err = normalizeSoftwareLifecyclePreviewPayload(c.Request.Context(), operation, payload)
		if err != nil {
			log.Printf("software lifecycle preview failed operation=%s: %v", operation, err)
			if handleSoftwareLifecyclePreviewError(c, err) {
				return
			}
			core.HandleError(c, core.WrapError(err, core.ErrBadRequest, "组件操作预览生成失败"))
			return
		}
	}
	if operation == "software.configure" {
		var err error
		payload, err = normalizeSoftwareConfigurePayload(c.Request.Context(), payload)
		if err != nil {
			handleSoftwareConfigurationPreviewError(c, err)
			return
		}
	}
	if operation == "website.create" {
		err := error(nil)
		payload, err = normalizeWebsiteCreatePayload(payload)
		if err != nil {
			if handleWebsitePreviewError(c, operation, err) {
				return
			}
			core.HandleError(c, core.WrapError(err, core.ErrBadRequest, "网站创建参数无效"))
			return
		}
	}
	if operation == "fail2ban.policy_change" {
		var err error
		payload, err = normalizeFail2banPolicyChangePayload(payload, userID)
		if err != nil {
			if handleFail2banPreviewError(c, err) {
				return
			}
			core.HandleError(c, core.WrapError(err, core.ErrBadRequest, "入侵防护预览参数无效"))
			return
		}
	}
	if operation == "fail2ban.ban" || operation == "fail2ban.unban" {
		var err error
		payload, err = normalizeFail2banBanPayload(payload, operation, c.ClientIP())
		if err != nil {
			if handleFail2banPreviewError(c, err) {
				return
			}
			core.HandleError(c, core.WrapError(err, core.ErrBadRequest, "入侵防护预览参数无效"))
			return
		}
	}
	document, resourceVersion, err := buildDocument(c.Request.Context(), operation, payload)
	if err != nil {
		var fieldError *core.AppError
		if errors.As(err, &fieldError) {
			core.HandleError(c, fieldError)
			return
		}
		if operation == "artifact.cleanup" && handleArtifactCleanupError(c, err) {
			return
		}
		if writeFirewallCollisionError(c, err) {
			return
		}
		if operation == "software.install" && handleSoftwareInstallParameterError(c, err) {
			return
		}
		if operation != "software.install" {
			var parameterErr *softwareService.InstallParameterError
			if errors.As(err, &parameterErr) {
				if userMessage := parameterErr.UserMessage(); userMessage != "" {
					core.HandleSimpleError(c, core.NewError(core.ErrInvalidParameter, userMessage))
				} else {
					appErr := core.NewErrorWithDetail(core.ErrInvalidParameter, "软件安装参数无效", parameterErr.Error())
					appErr.Field = parameterErr.Field
					core.HandleError(c, appErr)
				}
				return
			}
		}
		if operation == "software.install" && handleSoftwareInstallPreviewError(c, err, payload, userID) {
			return
		}
		if handleWebsitePreviewError(c, operation, err) {
			return
		}
		if operation == "panel.network" && errors.Is(err, systemservice.ErrNetworkConfigInvalid) && strings.Contains(err.Error(), "system.panelEntryPath") {
			core.HandleError(c, core.NewFieldError(core.ErrInvalidParameter, "安全入口路径必须以 / 开头，后接 10–20 位大小写字母或数字；不能使用保留路径 /v1、/health 或 /favicon.ico", "panelEntryPath"))
			return
		}
		if errors.Is(err, safeservice.ErrValidation) {
			message := safeservice.ValidationMessage(err)
			if message == "" {
				message = "防火墙参数无效"
			}
			core.HandleError(c, core.NewError(core.ErrBadRequest, message))
		} else {
			core.HandleError(c, core.WrapError(err, core.ErrBadRequest, "生成操作预览失败"))
		}
		return
	}
	service := previewservice.New(app.DB())
	created, err := service.Create(operation, userID, payload, document, resourceVersion)
	if err != nil {
		core.HandleError(c, core.WrapError(err, core.ErrInternalError, "保存操作预览失败"))
		return
	}
	localizeDocument(c.GetString("locale"), created)
	core.HandleSuccess(c, created)
}

func isWebsiteOperation(operation string) bool {
	switch operation {
	case "website.create", "website.update", "website.settings.update",
		"website.config.update", "website.webserver.config.update", "website.toggle":
		return true
	default:
		return false
	}
}

func isJSONDecodeError(err error) bool {
	var syntaxErr *json.SyntaxError
	var typeErr *json.UnmarshalTypeError
	return errors.As(err, &syntaxErr) || errors.As(err, &typeErr)
}

func handleSoftwareInstallPreviewError(c *gin.Context, err error, payload json.RawMessage, requestedBy int64) bool {
	if err == nil {
		return false
	}
	if software.HandleAdoptedMigrationUnavailable(c, err) {
		return true
	}
	var exclusivityErr *softwaretask.InstallExclusivityError
	if errors.As(err, &exclusivityErr) {
		labels := map[string]string{
			"nginx": "Nginx", "tengine": "Tengine", "openresty": "OpenResty",
			"caddy": "Caddy", "apache": "Apache",
			"mysql": "MySQL", "mariadb": "MariaDB", "percona": "Percona Server",
		}
		component, conflict := labels[exclusivityErr.Component], labels[exclusivityErr.InstalledComponent]
		if component == "" || conflict == "" {
			core.HandleError(c, core.NewError(core.ErrConflict, "Web 服务器安装存在互斥冲突，请刷新软件状态后重试"))
			return true
		}
		message := fmt.Sprintf("不能安装 %s，因为已安装 %s；请先卸载冲突组件后重试。", component, conflict)
		appErr := core.NewErrorWithDetail(core.ErrConflict, message, message)
		appErr.PublicDetail = true
		appErr.StableCode = "SOFTWARE_INSTALL_CONFLICT"
		core.HandleError(c, appErr)
		return true
	}
	if handleSoftwareInstallParameterError(c, err) {
		return true
	}
	stableCode := softwareStableErrorCode(err)
	if stableCode == "" {
		return false
	}
	appErr := softwareStableAppError(stableCode, middleware.RequestLocale(c))
	var lowSpaceErr *artifactcleanupservice.LowSpaceError
	if errors.As(err, &lowSpaceErr) {
		available := lowSpaceErr.Space.AvailableBytes
		availableGiB := float64(available) / (1 << 30)
		appErr.Message = fmt.Sprintf("根分区可用空间不足：当前 %.2f GiB（%d 字节），至少需要 5 GiB", availableGiB, available)
		if strings.HasPrefix(strings.ToLower(middleware.RequestLocale(c)), "en") {
			appErr.Message = fmt.Sprintf("Root filesystem space is too low: %.2f GiB (%d bytes) available; at least 5 GiB required", availableGiB, available)
		}
		appErr.Detail = fmt.Sprintf("Root filesystem available space: %d bytes; required: %d bytes.", available, uint64(5<<30))
	}
	var hostErr *softwareService.HostInstallationError
	if errors.As(err, &hostErr) {
		if hostErr.Info.RecommendedVersion != "" {
			appErr.Detail += " Host repository recommendation: " + hostErr.Info.RecommendedVersion + "."
		}
		if hostErr.Info.ConflictingBackend != "" {
			appErr.Detail += " Active backend: " + hostErr.Info.ConflictingBackend + "."
		}
	}
	var request input.InstallParams
	if requestedBy > 0 && json.Unmarshal(payload, &request) == nil {
		_ = software.RecordInstallPreviewFailure(
			request,
			requestedBy,
			"resolving",
			stableCode,
			appErr.Message,
		)
	}
	core.HandleError(c, appErr)
	return true
}

func handleSoftwareLifecyclePreviewError(c *gin.Context, err error) bool {
	if err == nil {
		return false
	}
	if software.HandleAdoptedMigrationUnavailable(c, err) {
		return true
	}
	stableCode := softwareStableErrorCode(err)
	if stableCode == "" {
		detail := strings.ToLower(err.Error())
		if strings.Contains(detail, "lifecycle preview") ||
			strings.Contains(detail, "validate uninstall preview parameters") {
			stableCode = "PACKAGE_PREVIEW_CONTRACT_INVALID"
		}
	}
	if stableCode == "" {
		return false
	}
	core.HandleError(c, softwareStableAppError(stableCode, middleware.RequestLocale(c)))
	return true
}

func handleSoftwareInstallParameterError(c *gin.Context, err error) bool {
	if appErr, ok := software.InstallationDependencyAppError(err, middleware.RequestLocale(c)); ok {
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

func isSoftwareInstallPayloadDecodeError(err error) bool {
	if err == nil {
		return false
	}
	if isJSONDecodeError(err) {
		return true
	}
	return strings.HasPrefix(strings.TrimSpace(err.Error()), "install parameter ")
}

func softwareStableErrorCode(err error) string {
	if err == nil {
		return ""
	}
	var provider interface{ ErrorCode() string }
	if errors.As(err, &provider) {
		if code := strings.TrimSpace(provider.ErrorCode()); code != "" {
			return strings.ToUpper(code)
		}
	}
	detail := strings.ToLower(strings.TrimSpace(err.Error()))
	known := []string{
		"PHP_PARALLEL_RUNTIME_UNSUPPORTED", "PHP_RUNTIME_STATE_INVALID", "PHP_RUNTIME_IDENTITY_CONFLICT",
		"REDIS_SECURITY_UPDATE_REQUIRED", "NODEJS_SECURITY_UPDATE_REQUIRED", "APACHE_SECURITY_UPDATE_REQUIRED",
		"ADMINER_SECURITY_UPDATE_REQUIRED", "PHP_SECURITY_UPDATE_REQUIRED",
		"CENTER_UNAVAILABLE", "CENTER_TIMEOUT", "CENTER_AUTH_FAILED", "CATALOG_STALE",
		"PACKAGE_UNPUBLISHED", "PACKAGE_UNAVAILABLE", "PACKAGE_RESOLVE_FAILED",
		"PACKAGE_CHECKSUM_MISMATCH", "PACKAGE_SIGNATURE_INVALID", "PACKAGE_DOWNLOAD_FAILED",
		"PACKAGE_VERIFY_FAILED", "PACKAGE_CONTENT_INVALID", "PACKAGE_PREVIEW_CONTRACT_INVALID", "DEPENDENCY_MISSING", "VERSION_UNSUPPORTED",
		"HOST_PLATFORM_UNSUPPORTED", "HOST_DEPENDENCY_UNAVAILABLE", "SCRIPT_EXECUTION_FAILED",
		"HOST_PACKAGE_VERSION_UNAVAILABLE", "HOST_REPOSITORY_UNAVAILABLE", "HOST_VERSION_PROBE_UNAVAILABLE", "HOST_VERSION_PROBE_FAILED",
		"ROLLBACK_FAILED", "RECOVERY_REQUIRED", "PANEL_PORT_NOT_PROTECTED",
		"EXTERNAL_SERVICE_CONFLICT", "FIREWALL_BACKEND_CONFLICT", "EXTERNAL_MIGRATION_FAILED", "EXTERNAL_MIGRATION_UNSUPPORTED", "REDIS_MIGRATION_UNSUPPORTED", "FIREWALL_CONFIRMATION_REQUIRED", "SERVICE_START_FAILED",
		"SERVICE_STOP_FAILED", "SERVICE_RESTART_FAILED", "SERVICE_RELOAD_FAILED", "PRECHECK_FAILED",
		"CONFIGURE_FAILED", "VERIFY_FAILED", "UNINSTALL_FAILED", "ACTION_TIMEOUT", "ACTION_CANCELED",
		"CONFIG_REVISION_CONFLICT", "CONFIG_APPLY_FAILED", "CONFIG_INVALID", "VERSION_MISMATCH",
	}
	for _, code := range known {
		if strings.Contains(strings.ToUpper(detail), code) {
			return code
		}
	}
	switch {
	case strings.Contains(detail, "no compatible package"),
		strings.Contains(detail, "no compatible bundled"),
		strings.Contains(detail, "no compatible cached"),
		strings.Contains(detail, "not published by center"),
		strings.Contains(detail, "outside the published version lines"):
		return "PACKAGE_UNPUBLISHED"
	case strings.Contains(detail, "script center connectivity"),
		strings.Contains(detail, "script center is not ready"),
		strings.Contains(detail, "script center returned http"):
		return "CENTER_UNAVAILABLE"
	default:
		return ""
	}
}

func softwareStableAppError(code, locale string) *core.AppError {
	type descriptor struct {
		status     core.ErrorCode
		message    string
		detail     string
		suggestion string
		field      string
	}
	descriptors := map[string]descriptor{
		"PHP_PARALLEL_RUNTIME_UNSUPPORTED": {
			status: core.ErrResourceStateInvalid, message: "当前组件包不支持维护并行 PHP 实例",
			detail:     "This component package cannot maintain a parallel PHP runtime.",
			suggestion: "请更新为支持并行实例的 PHP 组件包并重新预览，不要改为默认实例路径。",
		},
		"PHP_RUNTIME_STATE_INVALID": {
			status: core.ErrResourceStateInvalid, message: "所选 PHP 实例的安装记录无效",
			detail:     "The selected PHP runtime installation record is invalid.",
			suggestion: "请先核对并修复所选实例的安装记录，再重新预览；不要覆盖其他实例。",
		},
		"PHP_RUNTIME_IDENTITY_CONFLICT": {
			status: core.ErrConflict, message: "PHP 维护参数与所选实例路径不一致",
			detail:     "The maintenance paths do not match the selected PHP runtime.",
			suggestion: "请重新选择实例并读取已安装参数，不要在维护时更换程序或 Socket 路径。",
		},
		"REDIS_SECURITY_UPDATE_REQUIRED": {
			status: core.ErrResourceStateInvalid, message: "Redis 版本被安装安全策略禁止",
			detail:     "Select a published Redis 7.4.12+ release in 7.4.x or Redis 8.12.x. Keep existing 7.4 installations on their branch; do not downgrade Redis 8.x data to 7.4.",
			suggestion: "请刷新软件目录并选择已发布的受支持安全版本；不要降低现有数据的版本。", field: "version",
		},
		"NODEJS_SECURITY_UPDATE_REQUIRED": {
			status: core.ErrResourceStateInvalid, message: "Node.js 版本被安装安全策略禁止",
			detail:     "Select a published Node.js 22.23.5+ release in the 22.x branch on a qualified host platform.",
			suggestion: "请刷新软件目录并选择已发布的受支持安全版本。", field: "version",
		},
		"APACHE_SECURITY_UPDATE_REQUIRED": {
			status: core.ErrResourceStateInvalid, message: "Apache 版本被安装安全策略禁止",
			detail:     "Select a published Apache 2.4.71+ release with the required dependency security updates.",
			suggestion: "请刷新软件目录并选择已发布的受支持安全版本。", field: "version",
		},
		"ADMINER_SECURITY_UPDATE_REQUIRED": {
			status: core.ErrResourceStateInvalid, message: "Adminer 版本被安装安全策略禁止",
			detail:     "Select a published Adminer 6.3.1+ release with PHP 5.4+.",
			suggestion: "请刷新软件目录并选择已发布的受支持安全版本。", field: "version",
		},
		"PHP_SECURITY_UPDATE_REQUIRED": {
			status: core.ErrResourceStateInvalid, message: "PHP 版本被安装安全策略禁止",
			detail:     "Select a published PHP 8.2.36+, 8.3.37+, 8.4.28+ or 8.5.13+ release. Migration from an older branch requires an explicit target version.",
			suggestion: "请刷新软件目录并选择已发布的受支持安全版本。", field: "version",
		},
		"HOST_DISK_SPACE_LOW": {
			status: core.ErrResourceStateInvalid, message: "根分区可用空间不足，暂不能执行大容量组件操作",
			detail:     "Root filesystem has less than 5 GiB available space.",
			suggestion: "请先到系统 / 存储清理查看安全候选，释放空间后重新预览。",
		},
		"CENTER_UNAVAILABLE": {
			status: core.ErrServiceUnavailable, message: "Center 当前不可用",
			detail:     "The Panel could not reach Center or Center is not ready.",
			suggestion: "请检查 Panel 到 Center 的网络连通性和 Center 健康状态后重试。",
		},
		"CENTER_TIMEOUT": {
			status: core.ErrServiceUnavailable, message: "Center 请求超时",
			detail:     "The Center request timed out before package resolution completed.",
			suggestion: "请检查 Center 负载、网络延迟和请求超时配置后重试。",
		},
		"CENTER_AUTH_FAILED": {
			status: core.ErrUnauthorized, message: "Center 认证失败",
			detail:     "Center rejected the Panel authentication or publisher identity.",
			suggestion: "请检查 Panel 与 Center 的认证配置和信任密钥后重试。",
		},
		"CATALOG_STALE": {
			status: core.ErrServiceUnavailable, message: "Panel 软件目录已过期",
			detail:     "The Panel software catalog is stale and cannot be used for installation.",
			suggestion: "请先刷新软件目录，确认 Center 可用后再重试。",
		},
		"PACKAGE_UNPUBLISHED": {
			status: core.ErrSoftwareNotFound, message: "Center 尚未发布适配当前主机的组件包",
			detail:     "Center has not published a package matching the requested component version and host platform.",
			suggestion: "请在 Center 发布当前系统、版本和架构的组件包，刷新软件目录后重试。",
			field:      "requestedVersion",
		},
		"HOST_PLATFORM_UNSUPPORTED": {
			status: core.ErrSoftwareNotFound, message: "当前主机平台不受组件包支持",
			detail:     "The published component package does not support the host distribution, version, architecture, or Panel version.",
			suggestion: "请确认当前主机矩阵受支持，或让 Center 发布对应平台的组件包。",
			field:      "targetOS",
		},
		"PACKAGE_RESOLVE_FAILED": {
			status: core.ErrSoftwareNotFound, message: "无法解析当前主机适用的组件安装包",
			detail:     "The package resolver could not find a package matching the requested version, channel, and host.",
			suggestion: "请刷新软件目录并确认 Center 已发布当前系统和架构的组件包。",
			field:      "requestedVersion",
		},
		"PACKAGE_UNAVAILABLE": {
			status: core.ErrSoftwareNotFound, message: "组件安装包当前不可用",
			detail:     "The resolved component package is not available from Center or the verified Panel cache.",
			suggestion: "请确认 Center 包已发布且 Panel 缓存未被清理，然后重新预览。",
		},
		"HOST_PACKAGE_VERSION_UNAVAILABLE": {
			status: core.ErrInvalidParameter, message: "当前主机软件源没有请求的 firewalld 版本",
			detail:     "The requested firewalld version is unavailable in the host package repository.",
			suggestion: "请刷新软件列表并选择本机推荐版本；手动指定的版本不会自动替换。",
			field:      "software-version",
		},
		"HOST_REPOSITORY_UNAVAILABLE": {
			status: core.ErrServiceUnavailable, message: "无法读取主机软件源中的 firewalld 候选版本",
			detail:     "The host package repository metadata could not be queried.",
			suggestion: "请检查当前系统的软件源并刷新包索引，再重新预览。",
		},
		"HOST_VERSION_PROBE_UNAVAILABLE": {
			status: core.ErrServiceUnavailable, message: "无法探测当前主机适用的 firewalld 版本",
			detail:     "The signed component installation probe is unavailable or failed.",
			suggestion: "请发布支持主机版本探测的 firewalld 组件包（1.0.5 或以上），刷新软件目录后重试。",
		},
		"HOST_VERSION_PROBE_FAILED": {
			status: core.ErrServiceUnavailable, message: "主机 firewalld 版本探测执行失败",
			detail:     "The signed firewalld host probe could not be executed or returned invalid data.",
			suggestion: "请检查 Panel 运行用户、组件缓存、bash 和主机包管理器后刷新软件列表重试。",
		},
		"PACKAGE_CHECKSUM_MISMATCH": {
			status: core.ErrConfigError, message: "组件安装包摘要校验失败",
			detail:     "The downloaded component package checksum does not match the signed Center metadata.",
			suggestion: "请删除失效缓存、刷新目录并重新解析；不要使用未经 Center 校验的本地包。",
			field:      "packageSHA256",
		},
		"PACKAGE_SIGNATURE_INVALID": {
			status: core.ErrConfigError, message: "组件安装包签名校验失败",
			detail:     "The component package signature or publisher fingerprint is not trusted by the Panel.",
			suggestion: "请检查 Center 发布签名和 Panel 信任密钥，确认后重新发布并刷新目录。",
			field:      "publisherFingerprint",
		},
		"PACKAGE_VERIFY_FAILED": {
			status: core.ErrConfigError, message: "组件安装包校验失败",
			detail:     "The component package checksum or signature verification failed.",
			suggestion: "请刷新 Center 软件目录并重新解析已发布的组件包。",
		},
		"PACKAGE_CONTENT_INVALID": {
			status: core.ErrConfigError, message: "组件安装包内容无效",
			detail:     "The downloaded component package contents are invalid.",
			suggestion: "请确认 Center 包构建完整并重新发布后重试。",
		},
		"PACKAGE_PREVIEW_CONTRACT_INVALID": {
			status: core.ErrConfigError, message: "组件包生命周期预览声明不完整",
			detail:     "The resolved component package does not declare rollback behavior for the requested lifecycle action.",
			suggestion: "请发布包含该动作预览与回滚声明的新组件包，刷新软件目录后重试。",
		},
		"PACKAGE_DOWNLOAD_FAILED": {
			status: core.ErrServiceUnavailable, message: "组件安装包下载失败",
			detail:     "The verified component package could not be downloaded from Center.",
			suggestion: "请检查 Panel 到 Center 的网络、TLS 和下载权限后重试。",
		},
		"EXTERNAL_SERVICE_CONFLICT": {
			status: core.ErrConflict, message: "检测到外部 firewalld 服务正在运行",
			detail:     "An external firewalld service is active and was not taken over by Panel.",
			suggestion: "请先确认服务归属并完成受控迁移，再重试安装。",
		},
		"HOST_DEPENDENCY_UNAVAILABLE": {
			status: core.ErrServiceUnavailable, message: "主机缺少组件安装依赖",
			detail:     "The host package manager could not provide the dependencies required by the component.",
			suggestion: "请修复当前发行版的软件源和包管理器后重试。",
		},
		"DEPENDENCY_MISSING": {
			status: core.ErrServiceUnavailable, message: "主机缺少组件依赖",
			detail:     "The host does not provide all dependencies required by the component.",
			suggestion: "请修复系统软件源并安装缺失依赖后重试。",
		},
		"VERSION_UNSUPPORTED": {
			status: core.ErrInvalidParameter, message: "组件版本不受支持",
			detail:     "The requested component version is outside the published support range.",
			suggestion: "请从 Center 已发布的精确版本选项中选择版本。",
			field:      "requestedVersion",
		},
		"PANEL_PORT_NOT_PROTECTED": {
			status: core.ErrConflict, message: "Panel 端口未被保护，未启动 firewalld",
			detail:     "The Panel management port was not protected before the firewall service action.",
			suggestion: "请确认 Panel 端口配置正确并重试；远程防火墙操作前必须先保护管理端口。",
		},
		"FIREWALL_BACKEND_CONFLICT": {
			status: core.ErrConflict, message: "检测到其他防火墙后端正在接管",
			detail:     "Another firewall backend is active, so firewalld was not allowed to take over.",
			suggestion: "请先备份现有规则并确认 SSH、Panel 及业务端口的放行规则，完成防火墙切换后再重试；修改版本无法解决此冲突。",
		},
		"EXTERNAL_MIGRATION_FAILED": {
			status: core.ErrConflict, message: "UFW 切换失败",
			detail:     "UFW could not be disabled safely before firewalld takeover.",
			suggestion: "请检查 UFW 状态和 SSH、Panel 端口放行规则，确认后再重试。",
		},
		"EXTERNAL_MIGRATION_UNSUPPORTED": {
			status: core.ErrConflict, message: "当前外部防火墙不支持自动切换",
			detail:     "The detected external firewall backend does not have a safe automatic migration path.",
			suggestion: "请先人工迁移或停止当前防火墙后，再重新安装 firewalld。",
		},
		"REDIS_MIGRATION_UNSUPPORTED": {
			status: core.ErrConflict, message: "当前 Redis 不满足原地迁移条件",
			detail: "The adopted Redis instance did not pass migration preflight.",
		},
		"FIREWALL_CONFIRMATION_REQUIRED": {
			status: core.ErrOperationNotConfirmed, message: "高风险防火墙操作需要二次确认",
			detail:     "Stopping or restarting the firewall requires the explicit confirmation text.",
			suggestion: "请在 confirmation 字段传入接口要求的确认文本后重试。",
		},
		"ROLLBACK_FAILED": {
			status: core.ErrOperationFailed, message: "组件回滚失败",
			detail:     "The component operation failed and automatic rollback also failed.",
			suggestion: "请保留当前回滚快照，人工核对主机服务、软件包和配置后恢复。",
		},
		"RECOVERY_REQUIRED": {
			status: core.ErrOperationFailed, message: "组件需要人工恢复",
			detail:     "The component host state requires manual recovery before another operation.",
			suggestion: "请先核对主机软件包、配置、服务状态和 Panel 任务记录，再执行恢复。",
		},
		"SERVICE_START_FAILED": {
			status: core.ErrServiceUnavailable, message: "组件服务启动失败",
			detail:     "The component service did not become ready after the start operation.",
			suggestion: "请检查组件服务状态、系统日志和依赖冲突后重试。",
		},
		"SERVICE_STOP_FAILED": {
			status: core.ErrOperationFailed, message: "组件服务停止失败",
			detail:     "The component service did not stop cleanly.",
			suggestion: "请检查组件服务状态和系统日志后重试。",
		},
		"SERVICE_RESTART_FAILED": {
			status: core.ErrServiceUnavailable, message: "组件服务重启失败",
			detail:     "The component service did not become ready after the restart operation.",
			suggestion: "请检查组件配置、服务日志和依赖冲突后重试。",
		},
		"SERVICE_RELOAD_FAILED": {
			status: core.ErrConfigApplyFailed, message: "组件服务重载失败",
			detail:     "The component configuration reload failed and the previous configuration was retained when possible.",
			suggestion: "请检查组件配置校验结果后重试。",
		},
		"CONFIG_INVALID": {
			status: core.ErrConfigValidateFailed, message: "组件配置校验失败",
			detail:     "The component configuration payload is invalid.",
			suggestion: "请检查组件配置字段和参数取值后重试。",
		},
		"VERSION_MISMATCH": {
			status: core.ErrConfigError, message: "主机实际组件版本与请求不一致",
			detail:     "The installed component runtime version does not match the requested version.",
			suggestion: "请重新解析精确版本包并确认主机软件源没有提供其他版本。",
			field:      "requestedVersion",
		},
		"SCRIPT_EXECUTION_FAILED": {
			status: core.ErrOperationFailed, message: "组件脚本执行失败",
			detail:     "The component script failed before the operation completed.",
			suggestion: "请检查任务阶段、脱敏诊断和主机服务状态后重试。",
		},
		"PRECHECK_FAILED": {
			status: core.ErrConfigError, message: "组件安装预检失败",
			detail:     "The component host or dependency precheck failed.",
			suggestion: "请检查发行版、架构、软件源和组件依赖冲突后重试。",
		},
		"CONFIGURE_FAILED": {
			status: core.ErrConfigApplyFailed, message: "组件配置阶段失败",
			detail:     "The component configuration phase failed and rollback was attempted.",
			suggestion: "请检查配置校验和回滚状态后重试。",
		},
		"VERIFY_FAILED": {
			status: core.ErrConfigError, message: "组件运行态验证失败",
			detail:     "The component package or service did not pass runtime verification.",
			suggestion: "请检查组件实际版本、配置、服务状态和原生命令接口。",
		},
		"UNINSTALL_FAILED": {
			status: core.ErrOperationFailed, message: "组件卸载失败",
			detail:     "The managed component package could not be removed safely.",
			suggestion: "请检查包管理器和服务状态；配置、日志与恢复快照已尽量保留。",
		},
		"ACTION_TIMEOUT": {
			status: core.ErrTaskTimeout, message: "组件操作超时",
			detail:     "The component operation did not complete within the configured timeout.",
			suggestion: "请检查主机负载、包管理器和组件服务状态后重试。",
		},
		"ACTION_CANCELED": {
			status: core.ErrTaskCanceled, message: "组件操作已取消",
			detail:     "The component operation was canceled before completion.",
			suggestion: "请确认组件状态后重新预览并执行。",
		},
		"CONFIG_REVISION_CONFLICT": {
			status: core.ErrConflict, message: "组件配置已发生变化，请刷新后重试",
			detail:     "The component configuration revision no longer matches the preview.",
			suggestion: "请重新获取实际生效配置并重新预览。",
			field:      "revision",
		},
		"CONFIG_APPLY_FAILED": {
			status: core.ErrConfigApplyFailed, message: "组件配置应用失败",
			detail:     "The component configuration could not be validated or applied.",
			suggestion: "请检查配置字段、规则和服务状态后重试。",
		},
	}
	selected, ok := descriptors[strings.ToUpper(strings.TrimSpace(code))]
	if ok && (strings.HasPrefix(code, "PHP_RUNTIME_") || code == "PHP_PARALLEL_RUNTIME_UNSUPPORTED") {
		if strings.HasPrefix(strings.ToLower(locale), "en") {
			selected.message = selected.detail
			selected.suggestion = "Review the selected PHP runtime and use a compatible component package before retrying."
		}
	}
	if code == "HOST_DISK_SPACE_LOW" && strings.HasPrefix(strings.ToLower(locale), "en") {
		selected.message = "Root filesystem space is too low for a large component operation"
		selected.suggestion = "Review safe candidates in System / Storage cleanup, free space, then preview again."
	}
	if !ok {
		selected = descriptor{
			status: core.ErrOperationFailed, message: "组件操作失败",
			detail:     "The component operation failed before it completed.",
			suggestion: "请检查任务阶段和组件健康状态后重试。",
		}
	}
	result := core.NewErrorWithDetail(selected.status, selected.message, selected.detail)
	result.StableCode = strings.ToUpper(strings.TrimSpace(code))
	result.Suggestion = selected.suggestion
	result.Field = selected.field
	return result
}

func normalizeSoftwareInstallPreviewPayload(ctx context.Context, payload json.RawMessage) (json.RawMessage, error) {
	var request input.InstallParams
	if err := json.Unmarshal(payload, &request); err != nil {
		return nil, err
	}
	explicit := softwareInstallExplicitParameters(request)
	validationRequest := request
	validationRequest.Parameters = cloneStringMap(request.Parameters)
	validationRequest.ExplicitParameters = explicit
	if err := softwareService.RestoreInstalledParameters(&validationRequest, explicit); err != nil {
		return nil, err
	}
	softwareService.NormalizeInstallParams(&validationRequest)
	if err := artifactcleanupservice.EnsureHighDemandSpace(validationRequest.Key); err != nil {
		return nil, err
	}
	if err := validateSoftwareInstallExclusivity(validationRequest.Key); err != nil {
		return nil, err
	}
	_, pin, err := softwareService.PreviewInstallationPackage(ctx, &validationRequest)
	if err != nil {
		return nil, err
	}
	request.ResolvedPackage = &pin
	encoded, err := json.Marshal(request)
	if err != nil {
		return nil, fmt.Errorf("固定软件安装包: %w", err)
	}
	return encoded, nil
}

func validateSoftwareInstallExclusivity(key string) error {
	return softwaretask.ValidateInstallExclusivity(app.DB(), key)
}

func normalizeSoftwareLifecyclePreviewPayload(ctx context.Context, operation string, payload json.RawMessage) (json.RawMessage, error) {
	switch operation {
	case "software.uninstall":
		var request input.RemoveParams
		if err := json.Unmarshal(payload, &request); err != nil {
			return nil, err
		}
		if request.ArchiveRetentionDays != 0 && request.ArchiveRetentionDays != 30 {
			return nil, errors.New("archiveRetentionDays must be 0 or 30")
		}
		for key := range request.Parameters {
			normalized := strings.NewReplacer("-", "", "_", "").Replace(strings.ToLower(key))
			if normalized == "artifactretentiondays" || normalized == "artifactretentionconfirmed" {
				return nil, errors.New("archive retention parameters must use confirmed request fields")
			}
		}
		if request.ArchiveRetentionDays == 30 {
			component := strings.ToLower(strings.TrimSpace(request.Name))
			if !request.ConfirmArchiveRetention || (component != "mysql" && component != "redis" && component != "db") {
				return nil, errors.New("automatic archive retention requires confirmation and a supported component")
			}
			if request.Parameters == nil {
				request.Parameters = make(map[string]string)
			}
			request.Parameters["artifact-retention-days"] = "30"
			request.Parameters["artifact-retention-confirmed"] = "true"
		}
		preview, err := softwareService.PreviewUninstallLifecycle(ctx, &request)
		if err != nil {
			return nil, err
		}
		if request.ArchiveRetentionDays == 30 {
			if preview.PackagePin == nil || !artifactpolicy.SupportsArchiveRetention(request.Name, preview.PackagePin.ResolvedVersion) {
				return nil, errors.New("installed component package does not support archive retention")
			}
		}
		request.ResolvedPackage = preview.PackagePin
		request.ExternalRevision = preview.LegacyRevision
		encoded, err := json.Marshal(request)
		if err != nil {
			return nil, fmt.Errorf("固定软件卸载包: %w", err)
		}
		return encoded, nil
	case "software.service_action":
		var request softwareServiceActionPayload
		if err := json.Unmarshal(payload, &request); err != nil {
			return nil, err
		}
		preview, err := softwareService.PreviewServiceLifecycle(ctx, request.Component, request.Action, nil, request.Version)
		if err != nil {
			return nil, err
		}
		if preview.LegacyRevision != "" {
			// An adopted service has no package pin to carry its reviewed version.
			request.Version = preview.SoftwareVersion
		}
		request.ResolvedPackage = preview.PackagePin
		encoded, err := json.Marshal(request)
		if err != nil {
			return nil, fmt.Errorf("固定服务动作组件包: %w", err)
		}
		return encoded, nil
	default:
		return payload, nil
	}
}

func softwareInstallExplicitParameters(request input.InstallParams) map[string]bool {
	result := make(map[string]bool)
	if strings.TrimSpace(request.Port) != "" {
		result["port"] = true
	}
	if strings.TrimSpace(request.Username) != "" {
		result["username"] = true
	}
	if request.Pwd != "" {
		result["password"] = true
	}
	for key := range request.Parameters {
		result[key] = true
	}
	return result
}

func firewalldPreviewMayRestartService(ctx context.Context, migrate bool) bool {
	if migrate {
		return true
	}
	output, err := exec.CommandContext(ctx, "systemctl", "is-active", "firewalld.service").Output()
	if err == nil {
		return true
	}
	// Only a definite stopped state removes the restart warning. Missing
	// systemd or an inconclusive probe keeps the conservative warning.
	switch strings.TrimSpace(string(output)) {
	case "inactive", "failed":
		return false
	default:
		return true
	}
}

func cloneStringMap(values map[string]string) map[string]string {
	if len(values) == 0 {
		return nil
	}
	result := make(map[string]string, len(values))
	for key, value := range values {
		result[key] = value
	}
	return result
}

func handleWebsitePreviewError(c *gin.Context, operation string, err error) bool {
	if !isWebsiteOperation(operation) {
		return false
	}
	if handleWebsiteRuntimeIdentityError(c, err) {
		return true
	}
	switch {
	case isJSONDecodeError(err):
		core.HandleError(c, core.NewError(core.ErrInvalidParameter, "网站操作参数格式错误"))
	case errors.Is(err, website.ErrWebsiteRootInvalid):
		core.HandleError(c, core.NewFieldError(
			core.ErrInvalidParameter,
			"网站根目录必须是受管网站根目录下的相对目录，不能越界或包含符号链接",
			"root_dir",
		))
	case errors.Is(err, website.ErrWebsiteIDRequired):
		core.HandleError(c, core.NewError(core.ErrInvalidParameter, "网站操作缺少 websiteId 或 id"))
	case errors.Is(err, website.ErrWebsiteWebServerMismatch):
		core.HandleErrorWithStatus(c, http.StatusConflict, core.NewErrorWithDetail(
			core.ErrResourceStateInvalid,
			"网站归属 Web Server 不一致",
			err.Error(),
		))
	case errors.Is(err, website.ErrWebsiteEngineImmutable):
		core.HandleError(c, core.NewErrorWithDetail(
			core.ErrInvalidParameter,
			"网站归属 Web Server 不可修改",
			err.Error(),
		))
	case errors.Is(err, website.ErrWebsiteConfigUnavailable):
		core.HandleErrorWithStatus(c, http.StatusConflict, core.NewErrorWithDetail(
			core.ErrResourceStateInvalid,
			"网站运行配置不可用",
			err.Error(),
		))
	case errors.Is(err, website.ErrWebsiteSettingsValidate):
		_, detail, _ := strings.Cut(err.Error(), website.ErrWebsiteSettingsValidate.Error()+":")
		detail = strings.TrimSpace(detail)
		if detail == "" {
			detail = "请检查网站设置字段后重试。"
		}
		appErr := core.NewErrorWithDetail(
			core.ErrInvalidParameter,
			"网站设置格式错误",
			detail,
		)
		appErr.StableCode = "WEBSITE_SETTINGS_INVALID"
		var fieldErr *website.WebsiteSettingsFieldError
		if errors.As(err, &fieldErr) {
			appErr.Field = fieldErr.Field
			appErr.Detail = fieldErr.Error()
		}
		core.HandleError(c, appErr)
	case errors.Is(err, website.ErrWebsiteParameterInvalid):
		_, detail, _ := strings.Cut(err.Error(), website.ErrWebsiteParameterInvalid.Error()+":")
		detail = strings.TrimSpace(detail)
		if detail == "" {
			detail = "请检查网站名称、域名、类型和相关参数后重试。"
		}
		core.HandleError(c, core.NewErrorWithDetail(core.ErrInvalidParameter, "网站参数无效", detail))
	case errors.Is(err, website.ErrWebServerConfigValidate):
		appErr := core.WrapError(
			err,
			core.ErrConfigValidateFailed,
			"Web Server 配置语法校验失败，请根据诊断信息修正后重新预览",
		)
		appErr.StableCode = "WEBSITE_CONFIG_VALIDATE_FAILED"
		core.HandleError(c, appErr)
	case errors.Is(err, website.ErrWebServerConfigConflict):
		core.HandleError(c, core.NewError(core.ErrConflict, "配置已发生变化，请重新预览后再执行"))
	case errors.Is(err, website.ErrWebsiteConflict):
		core.HandleError(c, core.NewError(core.ErrConflict, "网站已存在，请检查网站名称或域名"))
	case errors.Is(err, gorm.ErrRecordNotFound):
		core.HandleError(c, core.NewError(core.ErrWebsiteNotFound, "网站不存在或已被删除，请刷新后重试"))
	case errors.Is(err, website.ErrWebServerUnavailable):
		core.HandleError(c, core.NewError(core.ErrConfigError, "未检测到可管理的 Nginx 或 OpenResty"))
	case errors.Is(err, errUnsupportedWebsiteOperation):
		core.HandleError(c, core.NewError(core.ErrBadRequest, "不支持的网站更新操作"))
	default:
		return false
	}
	return true
}

func handleWebsiteRuntimeIdentityError(c *gin.Context, err error) bool {
	if !errors.Is(err, website.ErrWebsiteRuntimeIdentity) ||
		errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	detail := "无法确认当前 Web 服务的运行账号和用户组。请在软件商店检查 Web 服务的运行配置后重试。"
	if softwareStableErrorCode(err) == "PACKAGE_UNPUBLISHED" {
		detail = "本机缺少与当前 Web 服务版本及系统匹配的组件配置包。请检查软件目录和已安装的 Web 服务版本。"
	}
	appErr := core.NewErrorWithDetail(core.ErrResourceStateInvalid, "无法确认网站文件的运行账号", detail)
	appErr.StableCode = "WEBSITE_RUNTIME_IDENTITY_UNAVAILABLE"
	core.HandleErrorWithStatus(c, http.StatusConflict, appErr)
	return true
}

func fail2banPreviewTarget(payload json.RawMessage) (string, bool) {
	var request fail2banservice.BanRequest
	if err := json.Unmarshal(payload, &request); err != nil {
		return "", false
	}
	if ip := net.ParseIP(strings.TrimSpace(request.IP)); ip != nil {
		return ip.String(), true
	}
	incidentID := strings.TrimSpace(request.IncidentID)
	if incidentID != "" && len(incidentID) <= 64 {
		return "incident:" + incidentID, true
	}
	return "", false
}

func normalizeFail2banPolicyChangePayload(payload json.RawMessage, userID int64) (json.RawMessage, error) {
	var request fail2banservice.PolicyChangeRequest
	if err := json.Unmarshal(payload, &request); err != nil {
		return nil, err
	}
	normalized, _, err := fail2banservice.DefaultService().NormalizePolicyChange(request, userID)
	if err != nil {
		return nil, err
	}
	result, err := json.Marshal(normalized)
	if err != nil {
		return nil, fmt.Errorf("normalize fail2ban policy payload: %w", err)
	}
	return result, nil
}

func normalizeFail2banBanPayload(payload json.RawMessage, operation, requestIP string) (json.RawMessage, error) {
	var request fail2banservice.BanRequest
	if err := json.Unmarshal(payload, &request); err != nil {
		return nil, err
	}
	request.RequestIP = requestIP
	var err error
	if operation == "fail2ban.unban" {
		request, _, _, err = fail2banservice.DefaultService().ResolveUnbanRequest(request)
	} else {
		request, _, _, err = fail2banservice.DefaultService().ResolveBanRequest(request)
	}
	if err != nil {
		return nil, err
	}
	result, err := json.Marshal(request)
	if err != nil {
		return nil, fmt.Errorf("normalize fail2ban ban payload: %w", err)
	}
	return result, nil
}

func handleFail2banPreviewError(c *gin.Context, err error) bool {
	switch {
	case isJSONDecodeError(err):
		core.HandleError(c, core.NewError(core.ErrInvalidParameter, "入侵防护参数格式错误"))
	case errors.Is(err, fail2banservice.ErrValidation):
		detail := strings.TrimSpace(strings.TrimPrefix(err.Error(), fail2banservice.ErrValidation.Error()+":"))
		if detail == "" {
			detail = "请检查策略动作、模板和参数取值后重试。"
		}
		core.HandleError(c, core.NewErrorWithDetail(
			core.ErrValidationFailed,
			"入侵防护参数无效，请检查后重试",
			detail,
		))
	case errors.Is(err, fail2banservice.ErrRevisionConflict):
		core.HandleErrorWithStatus(c, http.StatusConflict, core.NewError(
			core.ErrResourceStateInvalid,
			"规则已被其他操作修改，请刷新后重试",
		))
	case errors.Is(err, fail2banservice.ErrProtectedAddress):
		core.HandleError(c, core.NewErrorWithDetail(
			core.ErrInsufficientPermissions,
			"该地址属于系统保护范围，不能封禁",
			fail2banProtectedAddressDetail,
		))
	case errors.Is(err, gorm.ErrRecordNotFound):
		core.HandleError(c, core.NewError(core.ErrNotFound, "目标入侵防护策略不存在，请刷新后重试"))
	case errors.Is(err, fail2banservice.ErrUnavailable):
		core.HandleError(c, core.NewError(core.ErrServiceUnavailable, "Fail2ban 未安装、未验证或服务不可用"))
	default:
		return false
	}
	return true
}

func localizeDocument(locale string, document *previewservice.Document) {
	if document == nil {
		return
	}
	document.Review.Reason = i18n.LocalizeBusinessText(locale, document.Review.Reason)
	for index := range document.Files {
		document.Files[index].Path = i18n.LocalizeBusinessText(locale, document.Files[index].Path)
		document.Files[index].ChangeSummary = i18n.LocalizeBusinessText(locale, document.Files[index].ChangeSummary)
	}
	for index := range document.Actions {
		document.Actions[index].Name = i18n.LocalizeBusinessText(locale, document.Actions[index].Name)
		document.Actions[index].DisplayCommand = i18n.LocalizeBusinessText(locale, document.Actions[index].DisplayCommand)
		document.Actions[index].Service = i18n.LocalizeBusinessText(locale, document.Actions[index].Service)
	}
	for index := range document.Prechecks {
		document.Prechecks[index].Name = i18n.LocalizeBusinessText(locale, document.Prechecks[index].Name)
		document.Prechecks[index].Message = i18n.LocalizeBusinessText(locale, document.Prechecks[index].Message)
	}
	document.Rollback.Summary = i18n.LocalizeBusinessText(locale, document.Rollback.Summary)
	for index := range document.Rollback.Unrecoverable {
		document.Rollback.Unrecoverable[index] = i18n.LocalizeBusinessText(locale, document.Rollback.Unrecoverable[index])
	}
}

func Execute(c *gin.Context) {
	var request executeRequest
	if err := c.ShouldBindJSON(&request); err != nil || !request.Confirm {
		core.HandleError(c, core.NewError(core.ErrBadRequest, "必须确认操作预览后才能执行"))
		return
	}
	userID, ok := middleware.AuthenticatedUserID(c)
	if !ok {
		core.HandleError(c, core.NewError(core.ErrUnauthorized, "无法识别当前用户"))
		return
	}
	previewService := previewservice.New(app.DB())
	operation, resourceVersion, err := previewService.Peek(c.Param("previewId"), userID)
	if err != nil {
		writeConsumeError(c, err)
		return
	}
	if err := requireOperationPermission(c, operation); err != nil {
		core.HandleError(c, err)
		return
	}
	if err := validatePreviewTarget(c.Request.Context(), operation, resourceVersion); err != nil {
		if operation == "artifact.cleanup" && handleArtifactCleanupError(c, err) {
			return
		}
		writeConsumeError(c, err)
		return
	}
	operation, payload, _, _, err := previewService.Consume(c.Param("previewId"), userID)
	if err != nil {
		writeConsumeError(c, err)
		return
	}
	if err := requireServiceComponentPermission(c, operation, payload); err != nil {
		core.HandleError(c, err)
		return
	}
	if operation == "redis.key.set" || operation == "redis.key.delete" {
		_, current, err := buildDocument(c.Request.Context(), operation, payload)
		if err != nil {
			writeExecutionError(c, err)
			return
		}
		if current != resourceVersion {
			writeConsumeError(c, previewservice.ErrRequestChanged)
			return
		}
	}
	result, err := executeOperation(c.Request.Context(), operation, payload, userID, auditservice.RemoteIP(c.Request), resourceVersion)
	if err != nil {
		if operation == "software.install" && handleSoftwareInstallParameterError(c, err) {
			return
		}
		writeExecutionError(c, err)
		return
	}
	c.JSON(http.StatusAccepted, core.SuccessResponseForContext(c, result))
}

func inspectSoftwareConfigurationTarget(
	ctx context.Context,
	component string,
	requestedVersion ...string,
) (softwareService.ComponentServiceDefinition, string, softwareService.ComponentConfiguration, error) {
	database := app.DB()
	if database == nil {
		return softwareService.ComponentServiceDefinition{}, "", softwareService.ComponentConfiguration{}, errors.New("database is not initialized")
	}
	definition, err := softwareService.ResolveServiceComponent(database, component)
	if err != nil {
		return softwareService.ComponentServiceDefinition{}, "", softwareService.ComponentConfiguration{}, err
	}
	var installed models.Software
	if err := database.
		Where("installed = ?", true).
		Where("(`key` = ? OR `component` = ?)", definition.SoftwareKey, definition.Component).
		Order("install_time DESC").
		First(&installed).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return softwareService.ComponentServiceDefinition{}, "", softwareService.ComponentConfiguration{}, errors.New("component is not installed")
		}
		return softwareService.ComponentServiceDefinition{}, "", softwareService.ComponentConfiguration{}, err
	}
	if definition.Component == "php" && len(requestedVersion) > 0 && requestedVersion[0] != "" {
		installed, err = softwareService.InstalledRuntime(database, "php", requestedVersion[0], nil)
		if err != nil {
			return definition, "", softwareService.ComponentConfiguration{}, err
		}
	}
	version := strings.TrimSpace(installed.InstallVersion)
	if version == "" {
		version = strings.TrimSpace(installed.Version)
	}
	if version == "" {
		return softwareService.ComponentServiceDefinition{}, "", softwareService.ComponentConfiguration{}, errors.New("component install version is missing")
	}
	configuration, err := softwareService.NewInstaller().InspectServiceConfiguration(ctx, definition.Component, version)
	if err != nil {
		return softwareService.ComponentServiceDefinition{}, "", softwareService.ComponentConfiguration{}, err
	}
	return definition, version, configuration, nil
}

func normalizeSoftwareConfigurePayload(ctx context.Context, payload json.RawMessage) (json.RawMessage, error) {
	var request softwareConfigurationPayload
	if err := json.Unmarshal(payload, &request); err != nil {
		return nil, err
	}
	request.Component = strings.TrimSpace(request.Component)
	if request.Component == "" {
		return nil, errSoftwareConfigurationComponentRequired
	}
	if err := legacyoneinstack.ProtectMutationVersion(app.DB(), request.Component, request.Version); err != nil {
		return nil, err
	}
	restoreFromID := strings.TrimSpace(request.RestoreFromID)
	restoreFromHistoryID := strings.TrimSpace(request.RestoreFromHistory)
	if restoreFromID != "" && restoreFromHistoryID != "" && restoreFromID != restoreFromHistoryID {
		return nil, errSoftwareConfigurationRestoreIDs
	}
	if restoreFromID == "" {
		restoreFromID = restoreFromHistoryID
	}
	definition, version, current, err := inspectSoftwareConfigurationTarget(ctx, request.Component, request.Version)
	if err != nil {
		if strings.Contains(err.Error(), "unsupported component service") ||
			strings.Contains(err.Error(), "does not support managed configuration") {
			return nil, errSoftwareConfigurationUnsupported
		}
		switch err.Error() {
		case "database is not initialized":
			return nil, errSoftwareConfigurationDatabase
		case "component is not installed":
			return nil, errSoftwareConfigurationNotInstalled
		case "component install version is missing":
			return nil, errSoftwareConfigurationVersionMissing
		}
		return nil, fmt.Errorf("%w: %v", errSoftwareConfigurationCurrentRead, err)
	}
	if definition.Component == "php" {
		request.Version = version
	}
	if restoreFromID != "" {
		if strings.TrimSpace(request.Revision) != "" || len(request.Values) != 0 {
			return nil, errSoftwareConfigurationRestoreValues
		}
		history, err := softwareService.GetConfigurationHistory(app.DB(), definition.Component, restoreFromID)
		if err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil, errSoftwareConfigurationHistoryNotFound
			}
			return nil, fmt.Errorf("%w: %v", errSoftwareConfigurationHistoryRead, err)
		}
		if history.Status != models.SoftwareConfigurationStatusSucceeded || softwareService.ValidateConfigurationHistoryRuntime(app.DB(), history, version) != nil {
			return nil, errSoftwareConfigurationHistoryState
		}
		request.Revision = current.Revision
		request.Values = history.Before
	}
	preview, err := softwareService.PreviewConfigurationWithContext(
		ctx, current, request.Revision, request.Values,
	)
	if err != nil {
		return nil, err
	}
	if !preview.HasChanges {
		return nil, errSoftwareConfigurationNoChanges
	}
	normalized, err := json.Marshal(softwareConfigurationPayload{
		Component:     definition.Component,
		Version:       request.Version,
		Revision:      preview.Revision,
		Values:        preview.Values,
		Confirmation:  strings.TrimSpace(request.Confirmation),
		RestoreFromID: restoreFromID,
	})
	if err != nil {
		return nil, fmt.Errorf("encode software configuration payload: %w", err)
	}
	return normalized, nil
}

func handleSoftwareConfigurationPreviewError(c *gin.Context, err error) {
	if software.HandleAdoptedMigrationUnavailable(c, err) {
		return
	}
	var parameterErr *softwareService.InstallParameterError
	if errors.As(err, &parameterErr) {
		message := softwareConfigurationParameterMessage(parameterErr)
		writeSoftwareConfigurationPreviewError(c, core.ErrInvalidParameter, message, parameterErr.Field)
		return
	}

	code := core.ErrBadRequest
	field := ""
	message := ""
	switch {
	case errors.Is(err, errSoftwareConfigurationComponentRequired):
		code = core.ErrInvalidParameter
		message = "组件配置预览缺少 component 字段，请提供组件标识后重试。"
	case errors.Is(err, errSoftwareConfigurationUnsupported):
		code = core.ErrInvalidParameter
		message = "当前组件不支持受管配置预览，请选择支持配置管理的已安装组件后重试。"
	case errors.Is(err, errSoftwareConfigurationDatabase):
		code = core.ErrConfigReadFailed
		message = "面板数据库尚未初始化，无法读取组件配置；请检查面板启动状态和数据库配置后重试。"
	case errors.Is(err, errSoftwareConfigurationNotInstalled):
		code = core.ErrSoftwareNotFound
		message = "当前组件未安装，无法读取受管配置；请先安装组件并确认软件状态后重试。"
	case errors.Is(err, errSoftwareConfigurationVersionMissing):
		code = core.ErrConfigReadFailed
		message = "当前组件缺少已安装版本信息，无法确定配置脚本；请刷新软件状态或重新同步安装信息后重试。"
	case errors.Is(err, errSoftwareConfigurationRestoreIDs):
		code = core.ErrInvalidParameter
		message = "组件配置预览同时收到两个不一致的历史配置标识，请只保留一个标识，或确保两个标识完全一致后重试。"
	case errors.Is(err, errSoftwareConfigurationRestoreValues):
		code = core.ErrInvalidParameter
		message = "恢复历史组件配置时不能同时提交 revision 或 values，请仅提交 component 与历史配置标识。"
	case errors.Is(err, errSoftwareConfigurationCurrentRead):
		code = core.ErrConfigReadFailed
		message = "无法读取当前组件配置，配置读取脚本或组件运行状态异常；请确认组件服务、配置脚本和运行权限后重试。"
	case errors.Is(err, errSoftwareConfigurationHistoryNotFound):
		code = core.ErrNotFound
		message = "要恢复的配置历史不存在、已被删除或不属于当前组件，请刷新配置历史后重新选择。"
	case errors.Is(err, errSoftwareConfigurationHistoryRead):
		code = core.ErrConfigReadFailed
		message = "读取配置历史失败，历史记录可能暂时不可用；请刷新配置历史后重试。"
	case errors.Is(err, errSoftwareConfigurationHistoryState):
		code = core.ErrResourceStateInvalid
		message = "只能恢复已成功发布的配置历史，当前记录尚未成功发布；请刷新列表后选择“已发布”记录。"
	case errors.Is(err, errSoftwareConfigurationNoChanges):
		message = "当前组件配置已与所选历史记录的发布前内容一致，无需恢复；请刷新历史后选择确实不同的记录。"
	case errors.Is(err, softwareService.ErrConfigurationConflict):
		code = core.ErrConflict
		message = "当前组件配置版本已发生变化，当前请求基于旧版本；请重新读取当前配置后再预览。"
	case isSoftwareConfigurationJSONError(err):
		code = core.ErrInvalidParameter
		message = "组件配置预览请求格式不正确，请检查 component、revision、values 和历史配置标识的类型与格式后重试。"
	default:
		message, field = softwareConfigurationValidationMessage(err)
		if message != "" {
			code = core.ErrInvalidParameter
		} else {
			message = "组件配置预览校验失败，请检查当前配置版本、字段取值和组件状态后重试。"
		}
	}
	writeSoftwareConfigurationPreviewError(c, code, message, field)
}

func writeSoftwareConfigurationPreviewError(c *gin.Context, code core.ErrorCode, message, field string) {
	appErr := core.NewError(code, message)
	appErr.Field = strings.TrimSpace(field)
	core.HandleSimpleError(c, appErr)
}

func isSoftwareConfigurationJSONError(err error) bool {
	return isJSONDecodeError(err) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
}

func softwareConfigurationParameterMessage(err *softwareService.InstallParameterError) string {
	if message := err.UserMessage(); message != "" {
		return message
	}
	field := strings.TrimSpace(err.Field)
	switch strings.TrimSpace(err.Message) {
	case "must be a valid port between 1 and 65535":
		return fmt.Sprintf("组件配置字段 %s 必须是 1 到 65535 之间的有效端口，请修正后重试。", field)
	case "is required":
		return fmt.Sprintf("组件配置字段 %s 未填写，请补充该字段后重试。", field)
	default:
		if field != "" {
			return fmt.Sprintf("组件配置字段 %s 参数无效，请检查类型、格式和取值范围后重试。", field)
		}
		return "组件配置参数无效，请检查类型、格式和取值范围后重试。"
	}
}

func softwareConfigurationValidationMessage(err error) (string, string) {
	text := strings.TrimSpace(err.Error())
	switch text {
	case "configuration must contain every managed field and no unknown fields":
		return "组件配置字段集合包含未知字段，请按照当前配置定义提交 values；缺少默认值的字段仍需填写。", ""
	case "workerProcesses must be auto or an integer from 1 to 99":
		return "组件配置字段 workerProcesses 必须是 auto 或 1 到 99 之间的整数，请修正后重试。", "workerProcesses"
	case "postMaxSize must be greater than or equal to uploadMaxFilesize":
		return "组件配置字段 postMaxSize 必须大于或等于 uploadMaxFilesize，请调整两个值的关系后重试。", "postMaxSize"
	case "PHP-FPM process counts must satisfy min spare ≤ start ≤ max spare ≤ max children":
		return "PHP-FPM 进程数必须满足 min spare ≤ start ≤ max spare ≤ max children，请调整相关参数后重试。", ""
	}

	const prefix = "configuration field "
	if !strings.HasPrefix(text, prefix) {
		return "", ""
	}
	rest := strings.TrimPrefix(text, prefix)
	parts := strings.SplitN(rest, " ", 2)
	if len(parts) != 2 || strings.TrimSpace(parts[0]) == "" {
		return "", ""
	}
	field, reason := parts[0], parts[1]
	switch reason {
	case "is required":
		return fmt.Sprintf("组件配置字段 %s 未填写，请补充该字段后重试。", field), field
	case "contains invalid data":
		return fmt.Sprintf("组件配置字段 %s 包含不允许的内容（空字节、换行或长度超过 128 个字符），请修正后重试。", field), field
	case "is outside the allowed range":
		return fmt.Sprintf("组件配置字段 %s 的数值超出当前版本允许范围，请按照页面显示的最小值和最大值填写后重试。", field), field
	case "must be true or false":
		return fmt.Sprintf("组件配置字段 %s 只能填写 true 或 false，请修正后重试。", field), field
	case "has an unsupported value":
		return fmt.Sprintf("组件配置字段 %s 的取值不受当前组件版本支持，请从当前版本提供的选项中选择后重试。", field), field
	case "must be a normalized absolute path":
		return fmt.Sprintf("组件配置字段 %s 必须是规范化的绝对路径，请使用以 / 开头且不含 .. 的路径后重试。", field), field
	case "is too broad":
		return fmt.Sprintf("组件配置字段 %s 不能使用过于宽泛的系统目录，请指定更具体的目录后重试。", field), field
	case "has an unsupported type":
		return fmt.Sprintf("组件配置字段 %s 使用了不受支持的字段类型，请刷新配置定义后重试。", field), field
	default:
		return "", ""
	}
}

func softwareConfigurationTargetVersion(component, revision string, versions ...string) string {
	if len(versions) > 0 && versions[0] != "" {
		return fmt.Sprintf("software-config|component=%s|revision=%s|version=%s", component, revision, versions[0])
	}
	return fmt.Sprintf("software-config|component=%s|revision=%s", component, revision)
}

func validatePreviewTarget(ctx context.Context, operation, resourceVersion string) error {
	if operation == "process.terminate" {
		parts := strings.Split(resourceVersion, "|")
		if len(parts) != 6 || parts[0] != "process" {
			return previewservice.ErrRequestChanged
		}
		pid, err := strconv.ParseInt(parts[1], 10, 32)
		if err != nil {
			return previewservice.ErrRequestChanged
		}
		created, err := strconv.ParseInt(parts[2], 10, 64)
		if err != nil {
			return previewservice.ErrRequestChanged
		}
		tree, err := strconv.ParseBool(parts[3])
		if err != nil {
			return previewservice.ErrRequestChanged
		}
		force, err := strconv.ParseBool(parts[4])
		if err != nil {
			return previewservice.ErrRequestChanged
		}
		plan, err := systemservice.PrepareProcessTermination(ctx, systemservice.ProcessTerminationRequest{PID: int32(pid), CreateTime: created, Tree: tree, Force: force})
		if err != nil || plan.Revision != parts[5] {
			return previewservice.ErrRequestChanged
		}
		return nil
	}
	if operation == "website.create" {
		parts := strings.Split(resourceVersion, "|")
		if len(parts) != 3 || parts[0] != "website-create" || !strings.HasPrefix(parts[1], "engine=") || !strings.HasPrefix(parts[2], "revision=") {
			return previewservice.ErrRequestChanged
		}
		service, err := website.DefaultService()
		if err != nil {
			return previewservice.ErrRequestChanged
		}
		current, err := service.CreateRevision(strings.TrimPrefix(parts[1], "engine="))
		if err != nil || parts[2] != "revision="+current {
			return previewservice.ErrRequestChanged
		}
		return nil
	}
	if operation == "software.nginx_migrate" {
		if err := softwareService.ValidateNginxMigrationRevision(ctx, resourceVersion); err != nil {
			return previewservice.ErrRequestChanged
		}
		return nil
	}
	if operation == "software.tengine_migrate" {
		if err := softwareService.ValidateTengineMigrationRevision(ctx, resourceVersion); err != nil {
			return previewservice.ErrRequestChanged
		}
		return nil
	}
	if operation == "software.redis_migrate" {
		if err := softwareService.ValidateRedisMigrationRevision(ctx, resourceVersion); err != nil {
			return previewservice.ErrRequestChanged
		}
		return nil
	}
	if operation == "artifact.cleanup" {
		manager, err := artifactcleanupservice.Default(app.DB())
		if err != nil {
			return err
		}
		_, err = manager.Find(resourceVersion)
		if err != nil {
			return previewservice.ErrRequestChanged
		}
		return nil
	}
	if strings.HasPrefix(resourceVersion, "software-config|") {
		if operation != "software.configure" {
			return previewservice.ErrRequestChanged
		}
		parts := strings.Split(resourceVersion, "|")
		if (len(parts) != 3 && len(parts) != 4) || !strings.HasPrefix(parts[1], "component=") || !strings.HasPrefix(parts[2], "revision=") {
			return previewservice.ErrRequestChanged
		}
		component := strings.TrimPrefix(parts[1], "component=")
		revision := strings.TrimPrefix(parts[2], "revision=")
		if component == "" || revision == "" {
			return previewservice.ErrRequestChanged
		}
		version := ""
		if len(parts) == 4 {
			if !strings.HasPrefix(parts[3], "version=") {
				return previewservice.ErrRequestChanged
			}
			version = strings.TrimPrefix(parts[3], "version=")
		}
		_, _, current, err := inspectSoftwareConfigurationTarget(ctx, component, version)
		if err != nil || !strings.EqualFold(current.Revision, revision) {
			return previewservice.ErrRequestChanged
		}
		return nil
	}
	if operation == "software.configure" {
		return previewservice.ErrRequestChanged
	}
	if strings.HasPrefix(resourceVersion, "website|") {
		parts := strings.Split(resourceVersion, "|")
		if len(parts) != 3 || !strings.HasPrefix(parts[1], "id=") || !strings.HasPrefix(parts[2], "revision=") {
			return previewservice.ErrRequestChanged
		}
		id, err := strconv.ParseInt(strings.TrimPrefix(parts[1], "id="), 10, 64)
		if err != nil || id <= 0 {
			return previewservice.ErrRequestChanged
		}
		service, err := website.DefaultService()
		if err != nil {
			return previewservice.ErrRequestChanged
		}
		current, err := service.RuntimeRevision(id)
		if err != nil || websiteTargetVersion(id, current) != resourceVersion {
			return previewservice.ErrRequestChanged
		}
		return nil
	}
	if (operation != "website.update" && operation != "website.webserver.config.update") || !strings.HasPrefix(resourceVersion, "web-server|") {
		return nil
	}
	parts := strings.Split(resourceVersion, "|")
	if len(parts) < 2 || !strings.HasPrefix(parts[1], "path=") {
		return previewservice.ErrRequestChanged
	}
	path := strings.TrimPrefix(parts[1], "path=")
	manager, err := website.NewDefaultWebServerConfigManager()
	if err != nil {
		return previewservice.ErrRequestChanged
	}
	current, err := manager.Read(path)
	if err != nil {
		return previewservice.ErrRequestChanged
	}
	if webServerTargetVersion(path, current.Revision, manager.Server) != resourceVersion {
		return previewservice.ErrRequestChanged
	}
	return nil
}

func supportedOperation(operation string) bool {
	_, ok := accessservice.OperationPermission(operation)
	return ok
}

func requireOperationPermission(c *gin.Context, operation string) *core.AppError {
	access, exists := c.Get(middleware.ContextUserAccess)
	if !exists {
		return core.NewError(core.ErrForbidden, "权限上下文不可用")
	}
	userAccess, ok := access.(*accessservice.UserAccess)
	if !ok || userAccess == nil {
		return core.NewError(core.ErrForbidden, "权限上下文无效")
	}
	permission, supported := accessservice.OperationPermission(operation)
	if !supported || !userAccess.HasPermission(permission) {
		return core.NewError(core.ErrForbidden, "没有执行该操作的权限")
	}
	if operation == "software.web_switch" && !userAccess.HasPermission(accessservice.PermissionWebsiteWrite) {
		return core.NewError(core.ErrForbidden, "切换 Web 引擎需要网站和软件管理权限")
	}
	return nil
}

func requireServiceComponentPermission(c *gin.Context, operation string, payload json.RawMessage) *core.AppError {
	if operation != "software.service_action" {
		return nil
	}
	var request struct {
		Component string `json:"component"`
	}
	if err := json.Unmarshal(payload, &request); err != nil || strings.TrimSpace(request.Component) == "" {
		return core.NewError(core.ErrBadRequest, "服务控制组件参数不正确")
	}
	access, ok := middleware.UserAccess(c)
	definition, resolveErr := softwareService.ResolveServiceComponent(app.DB(), request.Component)
	if resolveErr != nil || !ok || !access.CanControlServiceScopes(definition.ManageScopes, definition.Component) {
		return core.NewError(core.ErrForbidden, "当前角色无权控制该组件服务")
	}
	return nil
}

func softwareUninstallPreviewState(component string, versions ...string) (string, string, string, map[string]string) {
	runtimeValues := make(map[string]string)
	if app.DB() == nil {
		return "", "", "", runtimeValues
	}
	var row models.Software
	result := app.DB().Where(
		"installed = ? AND (`key` = ? OR component = ? OR service_name = ?)",
		true, component, component, component,
	).Order("install_time DESC, id DESC").First(&row)
	if result.Error != nil {
		return "", "", "", runtimeValues
	}
	if component == "php" && len(versions) > 0 && versions[0] != "" {
		var err error
		row, err = softwareService.InstalledRuntime(app.DB(), "php", versions[0], nil)
		if err != nil {
			return "", "", "", runtimeValues
		}
	}
	var stored map[string]string
	if strings.TrimSpace(row.RuntimeParamsJSON) != "" && json.Unmarshal([]byte(row.RuntimeParamsJSON), &stored) == nil {
		for key, value := range stored {
			setSoftwarePreviewRuntimeValue(runtimeValues, key, value)
		}
	}
	displayName := strings.TrimSpace(row.Name)
	if displayName == "" {
		displayName = strings.TrimSpace(row.Component)
	}
	return displayName, strings.TrimSpace(row.ServiceName), strings.TrimSpace(row.InstalledPackageVersion), runtimeValues
}

func setSoftwarePreviewRuntimeValue(values map[string]string, key, value string) {
	if values == nil {
		return
	}
	normalized := strings.ToLower(strings.TrimSpace(key))
	normalized = strings.NewReplacer("_", "-", ".", "-", " ", "-").Replace(normalized)
	switch strings.ReplaceAll(normalized, "-", "") {
	case "installdir":
		values["install-dir"] = strings.TrimSpace(value)
	case "configfile":
		values["config-file"] = strings.TrimSpace(value)
	case "datadir":
		values["data-dir"] = strings.TrimSpace(value)
	case "logdir":
		values["log-dir"] = strings.TrimSpace(value)
	case "statedir":
		values["state-dir"] = strings.TrimSpace(value)
	case "componentstatedir", "oneinstackcomponentstate":
		values["component-state-dir"] = strings.TrimSpace(value)
	}
}

func softwarePreviewRuntimeFileChanges(runtimeValues map[string]string, uninstall bool, dataPolicy string) []previewservice.FileChange {
	files := make([]previewservice.FileChange, 0, 5)
	if !uninstall {
		for _, key := range []string{"install-dir", "config-file", "data-dir", "log-dir", "state-dir"} {
			path := strings.TrimSpace(runtimeValues[key])
			if path == "" {
				continue
			}
			files = append(files, previewservice.FileChange{
				Path:          path,
				Action:        "create_or_update",
				ChangeSummary: "创建或更新受管程序文件",
			})
		}
		return files
	}
	for _, key := range []string{"install-dir", "config-file", "data-dir", "log-dir", "state-dir"} {
		path := strings.TrimSpace(runtimeValues[key])
		if path == "" {
			continue
		}
		action, summary := "preserve", "卸载后保留"
		if key == "install-dir" {
			action, summary = "remove", "移除受管程序文件"
		} else if dataPolicy == "delete" && (key == "data-dir" || key == "log-dir") {
			action, summary = "delete", "按删除策略移除"
		}
		files = append(files, previewservice.FileChange{Path: path, Action: action, ChangeSummary: summary})
	}
	return files
}

func softwarePreviewComponentStatePath(runtimeValues map[string]string, component string) string {
	root := strings.TrimSpace(runtimeValues["component-state-dir"])
	if root == "" || !filepath.IsAbs(root) || filepath.Clean(root) != root {
		return ""
	}
	return filepath.Join(root, component)
}

func adminerUpgradePreviewFiles(ctx context.Context, installedVersion, requestedPublicPath string) ([]previewservice.FileChange, error) {
	files := []previewservice.FileChange{{Path: "/usr/local/adminer", Action: "replace", ChangeSummary: "替换受管 Adminer 程序并保留事务回滚副本"}}
	configuration, err := softwareService.NewInstaller().InspectServiceConfiguration(ctx, "adminer", installedVersion)
	if err != nil {
		return files, fmt.Errorf("read installed Adminer paths for upgrade preview: %w", err)
	}
	runtime := configuration.Runtime
	if runtime == nil || runtime.InstallDir != "/usr/local/adminer" ||
		!filepath.IsAbs(runtime.DocumentRoot) || filepath.Clean(runtime.DocumentRoot) != runtime.DocumentRoot ||
		strings.Trim(runtime.PublicPath, "/") == "" {
		return files, errors.New("installed Adminer paths are unavailable for upgrade preview")
	}
	route := filepath.Join(runtime.DocumentRoot, strings.Trim(runtime.PublicPath, "/"))
	if route == runtime.DocumentRoot || !strings.HasPrefix(route, runtime.DocumentRoot+string(filepath.Separator)) {
		return files, errors.New("installed Adminer public route is outside the managed web root")
	}
	files = append(files, previewservice.FileChange{Path: route, Action: "replace", ChangeSummary: "重建受管 Adminer 公开访问入口"})
	if requestedPublicPath != "" && requestedPublicPath != runtime.PublicPath {
		return files[:1], errors.New("Adminer public route changes require execution-stage validation")
	}
	return files, nil
}

// Tomcat's managed paths are fixed by its component scripts rather than
// exposed as editable installation parameters.
func tomcatInstallPreviewFiles(stateRoot string) []previewservice.FileChange {
	return []previewservice.FileChange{
		{Path: "/usr/local/tomcat", Action: "replace", ChangeSummary: "替换 Tomcat 程序目录；旧目录移至组件回滚快照"},
		{Path: "/data/tomcat/conf/server.xml", Action: "update", ChangeSummary: "更新受管 Connector 配置"},
		{Path: "/data/tomcat/bin/setenv.sh", Action: "update", ChangeSummary: "更新受管 JVM 启动参数"},
		{Path: "/etc/systemd/system/tomcat.service", Action: "update", ChangeSummary: "更新并重启 Tomcat 服务"},
		{Path: filepath.Join(stateRoot, "tomcat", "rollback"), Action: "replace", ChangeSummary: "保存本次升级的程序、配置及服务回滚快照；下次安装或升级会覆盖"},
	}
}

func tomcatPreviewStateRoot() string {
	root := strings.TrimSpace(os.Getenv("ONEINSTACK_COMPONENT_STATE"))
	if root == "" {
		root = "/var/lib/oneinstack/components"
	}
	return filepath.Clean(root)
}

func tomcatMajorVersion(version string) string {
	major, _, ok := strings.Cut(strings.TrimSpace(version), ".")
	if !ok {
		return ""
	}
	if _, err := strconv.Atoi(major); err != nil {
		return ""
	}
	return major
}

func applyTomcatInstallPreview(ctx context.Context, document *previewservice.Document, requestedVersion string) error {
	stateRoot := tomcatPreviewStateRoot()
	if app.DB() == nil {
		return errors.New("software database is unavailable")
	}
	var installed models.Software
	err := app.DB().Where("installed = ? AND (`key` = ? OR component = ?)", true, "tomcat", "tomcat").
		Order("install_time DESC, id DESC").First(&installed).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read installed Tomcat state: %w", err)
	}
	document.Files = tomcatInstallPreviewFiles(stateRoot)
	previousVersion := strings.TrimSpace(installed.InstallVersion)
	if previousVersion == "" {
		previousVersion = strings.TrimSpace(installed.Version)
	}
	verifiedVersion := ""
	if previousVersion != "" {
		if configuration, probeErr := softwareService.NewInstaller().InspectServiceConfiguration(ctx, "tomcat", previousVersion); probeErr == nil && configuration.Runtime != nil {
			verifiedVersion = configuration.Runtime.Version
		}
	}
	majorFrom, majorTo := tomcatMajorVersion(verifiedVersion), tomcatMajorVersion(requestedVersion)
	if majorFrom != "" && majorTo != "" && majorFrom != majorTo {
		document.Review.Reason = fmt.Sprintf("Tomcat %s → %s 为跨大版本升级；服务启动成功不代表应用兼容，请先备份应用并验证业务功能", verifiedVersion, requestedVersion)
	} else if verifiedVersion == "" {
		document.Review.Reason = "无法回读当前 Tomcat 运行版本；升级前请核对实际版本、备份应用并验证兼容性"
		if recordedMajor := tomcatMajorVersion(previousVersion); recordedMajor != "" && majorTo != "" && recordedMajor != majorTo {
			document.Review.Reason = fmt.Sprintf("安装记录显示 Tomcat %s → %s 可能跨大版本，但未能回读实际运行版本；请核对版本、备份应用并验证兼容性", previousVersion, requestedVersion)
		}
	}
	document.Prechecks = append(document.Prechecks, previewservice.Precheck{
		Code: "tomcat_app_compatibility", Name: "Web 应用兼容性", Status: "deferred",
		Message: "Panel 无法验证应用兼容性；Tomcat 9 及更早版本到 10+ 需迁移 javax.* 到 jakarta.*，Tomcat 11 需 Java 17，并检查新版配置与应用功能",
	})
	rollbackDir := filepath.Join(stateRoot, "tomcat", "rollback")
	document.Rollback = previewservice.Rollback{Supported: true,
		Summary: fmt.Sprintf("失败时脚本尝试从 %s 恢复；旧程序：%s；配置快照：%s。/data/tomcat/webapps 不在此快照中，请升级前单独备份应用与数据；下次安装或升级会覆盖快照", rollbackDir, filepath.Join(rollbackDir, "previous-install"), filepath.Join(rollbackDir, "previous-config")),
	}
	return nil
}

func previewSystemdUnit(service string) string {
	service = strings.TrimSpace(service)
	if service == "" || strings.Contains(service, ".") {
		return service
	}
	return service + ".service"
}

func lifecycleTargetVersion(preview softwareService.LifecyclePreview) string {
	if preview.LegacyRevision != "" {
		return strings.Join([]string{preview.Component, preview.SoftwareVersion, preview.LegacyRevision}, "|")
	}
	if preview.PackagePin == nil {
		return ""
	}
	return strings.Join([]string{
		preview.Component,
		preview.SoftwareVersion,
		preview.PackagePin.ResolvedVersion,
		preview.PackagePin.PackageSHA256,
		preview.PackagePin.TargetOS,
		preview.PackagePin.TargetOSVersion,
		preview.PackagePin.TargetArch,
	}, "|")
}

func applyLifecyclePreviewDocument(
	document *previewservice.Document,
	preview softwareService.LifecyclePreview,
	action string,
	dataPolicy string,
) error {
	if document == nil || !preview.Contract || preview.PackagePin == nil {
		return errors.New("signed lifecycle preview contract is unavailable")
	}
	pin := preview.PackagePin
	system := strings.TrimSpace(pin.TargetOS)
	if strings.TrimSpace(pin.TargetOSVersion) != "" {
		system = strings.TrimSpace(system + " " + pin.TargetOSVersion)
	}
	document.Target = &previewservice.Target{
		Component:               preview.Component,
		DisplayName:             preview.DisplayName,
		SoftwareVersion:         preview.SoftwareVersion,
		ComponentPackageVersion: pin.ResolvedVersion,
		PackageSHA256:           pin.PackageSHA256,
		System:                  system,
		Architecture:            pin.TargetArch,
		Action:                  action,
	}
	document.EffectiveValues = []previewservice.EffectiveValue{
		{Key: "component", Value: preview.Component, Source: "component_manifest"},
		{Key: "action", Value: action, Source: "component_manifest"},
		{Key: "softwareVersion", Value: preview.SoftwareVersion, Source: "installed_state"},
		{Key: "packageVersion", Value: pin.ResolvedVersion, Source: "center_resolve"},
		{Key: "packageSHA256", Value: pin.PackageSHA256, Source: "center_resolve"},
	}
	if system != "" {
		document.EffectiveValues = append(document.EffectiveValues, previewservice.EffectiveValue{Key: "targetSystem", Value: system, Source: "center_resolve"})
	}
	if pin.TargetArch != "" {
		document.EffectiveValues = append(document.EffectiveValues, previewservice.EffectiveValue{Key: "targetArchitecture", Value: pin.TargetArch, Source: "center_resolve"})
	}
	document.Actions = make([]previewservice.Action, 0, len(preview.Services)+2)
	for _, service := range preview.Services {
		verb := action
		command := fmt.Sprintf("systemctl %s %s", action, service)
		name := fmt.Sprintf("对 %s 执行 %s", service, action)
		if action == "uninstall" {
			verb = "disable_now"
			command = fmt.Sprintf("systemctl disable --now %s", service)
			name = "停止并禁用 " + service
		}
		document.Actions = append(document.Actions, previewservice.Action{
			Type: "service", Name: name, DisplayCommand: command, Service: service, Verb: verb,
		})
	}
	if action == "uninstall" && len(preview.Packages) > 0 {
		packageAction := "remove"
		command := ""
		switch preview.PackageManager {
		case "apt":
			packageAction = "purge"
			command = "apt-get purge -y " + strings.Join(preview.Packages, " ")
		case "dnf", "yum":
			command = preview.PackageManager + " remove -y " + strings.Join(preview.Packages, " ")
		case "zypper":
			command = "zypper --non-interactive remove " + strings.Join(preview.Packages, " ")
		default:
			return fmt.Errorf("unsupported lifecycle preview package manager %q", preview.PackageManager)
		}
		for _, name := range preview.Packages {
			document.PackageChanges = append(document.PackageChanges, previewservice.PackageChange{
				Manager: preview.PackageManager, Name: name, Action: packageAction,
			})
		}
		document.Actions = append(document.Actions, previewservice.Action{
			Type: "package", Name: "移除系统软件包", DisplayCommand: command, Verb: packageAction,
		})
	}
	for _, target := range preview.Paths {
		summary := map[string]string{
			"preserve":        "卸载后保留目录",
			"remove":          "移除受管目录",
			"delete":          "按删除策略移除目录",
			"remove_contents": "移除组件状态内容",
			"remove_managed":  "仅移除组件管理的目录内容",
		}[target.Action]
		document.Files = append(document.Files, previewservice.FileChange{
			Path: target.Path, Action: target.Action, Role: target.Role, ChangeSummary: summary,
		})
	}
	document.Rollback = previewservice.Rollback{
		Supported:     preview.Rollback.Supported,
		Strategy:      preview.Rollback.Strategy,
		Summary:       preview.Rollback.Summary,
		Unrecoverable: append([]string(nil), preview.Rollback.Unrecoverable...),
	}
	document.Prechecks = []previewservice.Precheck{
		{Code: "lifecycle_contract", Name: "组件预览契约", Status: "passed", Message: "服务、软件包和目录来自已签名组件 Manifest"},
		{Code: "fixed_package", Name: "固定组件包", Status: "passed", Message: fmt.Sprintf("组件包 %s 与 SHA-256 已固定，执行阶段使用 ResolveFixed", pin.ResolvedVersion)},
		{Code: "actual_state", Name: "实际系统状态", Status: "deferred", Message: "执行阶段将重新检查服务和受管资源状态"},
	}
	if action == "uninstall" {
		document.Review.Reason = fmt.Sprintf("卸载 %s %s 将按目标主机执行已列出的服务、软件包和目录变更", preview.DisplayName, preview.SoftwareVersion)
		document.Impact = previewservice.Impact{WriteFiles: len(preview.Paths) > 0, ModifyDatabase: true}
		if dataPolicy != "" {
			document.EffectiveValues = append(document.EffectiveValues, previewservice.EffectiveValue{Key: "dataPolicy", Value: dataPolicy, Source: "request"})
		}
	} else {
		document.Review.Reason = fmt.Sprintf("将对 %s 执行 %s，目标服务和组件包已固定", preview.DisplayName, action)
		document.Impact = previewservice.Impact{RestartService: action == "restart", ReloadService: action == "reload"}
	}
	return nil
}

func buildDocument(ctx context.Context, operation string, payload json.RawMessage) (previewservice.Document, string, error) {
	if _, _, err := previewservice.NormalizePayload(payload); err != nil {
		return previewservice.Document{}, "", err
	}
	document := previewservice.Document{
		Review:    previewservice.Review{Required: true, RiskLevel: "high", Reason: "该操作会改变系统状态，执行前需要确认"},
		Prechecks: []previewservice.Precheck{{Name: "实际系统状态", Status: "deferred", Message: "执行阶段将重新探测并校验"}},
		Rollback:  previewservice.Rollback{Supported: true, Summary: "执行失败时由对应业务事务或任务流程尝试恢复"},
	}
	switch operation {
	case "redis.key.set", "redis.key.delete":
		var request storageservice.RedisKeyRequest
		if err := json.Unmarshal(payload, &request); err != nil {
			return document, "", err
		}
		request.Delete = operation == "redis.key.delete"
		if err := request.Validate(); err != nil {
			return document, "", err
		}
		version, err := storageservice.PreviewRedisMutation(ctx, request)
		if err != nil {
			return document, "", err
		}
		document.Review = previewservice.Review{Required: true, RiskLevel: "high", Reason: "将修改 Redis 中的指定键，执行前再次校验键版本"}
		document.Actions = []previewservice.Action{{Type: "database", Name: "Redis 指定键操作", DisplayCommand: "通过数据库任务执行固定类型的 Redis 键操作"}}
		document.EffectiveValues = []previewservice.EffectiveValue{{Key: "db", Value: strconv.Itoa(request.DB)}, {Key: "key", Value: request.Key}, {Key: "value", Sensitive: true, Source: "用户输入，任务参数加密保存"}}
		document.Impact.ModifyDatabase = true
		document.Rollback = previewservice.Rollback{Supported: false, Summary: "操作完成后不能自动撤销，请确认键及逻辑库"}
		return document, version, nil

	case "process.terminate":
		var plan systemservice.ProcessTerminationPlan
		if err := json.Unmarshal(payload, &plan); err != nil {
			return document, "", err
		}
		if err := systemservice.ValidateProcessTermination(ctx, plan); err != nil {
			return document, "", err
		}
		signal := "SIGTERM"
		if plan.Force {
			signal = "SIGKILL"
		}
		document.Review.Reason = "将中断所列进程及其正在执行的工作，未保存的数据可能丢失；请核对 PID、启动时间和进程范围"
		for _, target := range plan.Targets {
			document.Actions = append(document.Actions, previewservice.Action{Type: "process", Name: fmt.Sprintf("结束 PID %d（%s）", target.PID, target.Name), DisplayCommand: signal + "（通过已校验身份的 pidfd）"})
		}
		document.Prechecks = []previewservice.Precheck{{Name: "进程身份、关键服务与内核能力", Status: "passed", Message: "已校验启动标识和进程集合，执行时再次校验"}}
		document.EffectiveValues = []previewservice.EffectiveValue{{Key: "pid", Value: fmt.Sprint(plan.PID), Source: "当前主机"}, {Key: "createTime", Value: fmt.Sprint(plan.CreateTime), Source: "实际进程启动时间"}, {Key: "tree", Value: fmt.Sprint(plan.Tree), Source: "请求"}, {Key: "force", Value: fmt.Sprint(plan.Force), Source: "请求"}}
		document.Impact = previewservice.Impact{ModifyDatabase: true}
		document.Rollback = previewservice.Rollback{Supported: false, Summary: "进程终止不可回滚，请通过应用或服务恢复运行", Unrecoverable: []string{"进程内未保存的状态"}}
		return document, fmt.Sprintf("process|%d|%d|%t|%t|%s", plan.PID, plan.CreateTime, plan.Tree, plan.Force, plan.Revision), nil

	case "artifact.cleanup":
		var value struct {
			CandidateID string `json:"candidateId"`
		}
		if err := json.Unmarshal(payload, &value); err != nil {
			return previewservice.Document{}, "", err
		}
		manager, err := artifactcleanupservice.Default(app.DB())
		if err != nil {
			return previewservice.Document{}, "", err
		}
		candidate, err := manager.Find(value.CandidateID)
		if err != nil {
			return previewservice.Document{}, "", err
		}
		if !candidate.Eligible {
			return previewservice.Document{}, "", artifactcleanupservice.ErrUnsafeCandidate
		}
		busy, err := manager.Busy()
		if err != nil {
			return previewservice.Document{}, "", err
		}
		if busy {
			return previewservice.Document{}, "", artifactcleanupservice.ErrTaskActive
		}
		document.Review = previewservice.Review{Required: true, RiskLevel: "high", Reason: "永久删除此 Panel 生成文件；请核对路径与预计释放空间"}
		document.Files = []previewservice.FileChange{{Path: candidate.Path, Action: "delete", Role: candidate.Kind,
			ChangeSummary: fmt.Sprintf("预计释放 %d 字节；执行前重新核对文件身份与活动任务", candidate.Bytes)}}
		document.Actions = []previewservice.Action{{Type: "artifact", Name: "清理 Panel 生成文件", DisplayCommand: "由固定清理任务执行"}}
		document.Prechecks = []previewservice.Precheck{{Code: "candidate_identity", Name: "候选文件", Status: "passed", Message: candidate.Reason},
			{Code: "execution_recheck", Name: "执行前复核", Status: "deferred", Message: "重新检查文件身份、挂载点、归属和活动任务"}}
		document.Impact = previewservice.Impact{WriteFiles: true, ModifyDatabase: true}
		document.Rollback = previewservice.Rollback{Supported: false, Summary: "删除后只能通过外部备份或重新安装恢复旧程序与配置",
			Unrecoverable: []string{"卸载归档和下载缓存删除后无法由 Panel 自动恢复"}}
		return document, candidate.ID, nil
	case "website.create":
		var value models.Website
		if err := json.Unmarshal(payload, &value); err != nil {
			return previewservice.Document{}, "", err
		}
		service, err := website.DefaultService()
		if err != nil {
			return previewservice.Document{}, "", err
		}
		runtime, err := service.PreviewCreate(ctx, &value)
		if err != nil {
			return previewservice.Document{}, "", err
		}
		document, _ = websiteRuntimeDocument(operation, runtime)
		document.Files = append([]previewservice.FileChange{{Path: runtime.Website.RootDir, Action: "create_or_use_directory", ChangeSummary: "创建或复用规范化后的网站根目录"}}, document.Files...)
		document.Actions = append([]previewservice.Action{{
			Type: "firewall", Name: "按需放行网站端口", DisplayCommand: "由受管防火墙适配器检查并按需放行网站端口",
		}}, document.Actions...)
		document.Impact.ModifyDatabase = true
		document.Impact.NetworkRisk = true
		document.Impact.ReloadService = true
		return document, "website-create|engine=" + runtime.Website.Engine + "|revision=" + runtime.CurrentVersion, nil
	case "website.update":
		var discriminator struct {
			Action string `json:"action"`
		}
		if err := json.Unmarshal(payload, &discriminator); err != nil {
			return previewservice.Document{}, "", err
		}
		switch strings.ToLower(strings.TrimSpace(discriminator.Action)) {
		case "web_server_config":
			var request website.WebServerConfigUpdate
			if err := json.Unmarshal(payload, &request); err != nil {
				return previewservice.Document{}, "", err
			}
			manager, err := website.NewDefaultWebServerConfigManager()
			if err != nil {
				return previewservice.Document{}, "", err
			}
			current, err := manager.Read(request.Path)
			if err != nil {
				return previewservice.Document{}, "", err
			}
			if !strings.EqualFold(current.Revision, strings.TrimSpace(request.Revision)) {
				return previewservice.Document{}, "", fmt.Errorf(
					"%w: configuration changed after it was opened; reload it before saving",
					website.ErrWebServerConfigConflict,
				)
			}
			if err := manager.ValidateContent(context.Background(), request.Path, request.Content); err != nil {
				return previewservice.Document{}, "", fmt.Errorf("%w: %w", website.ErrWebServerConfigValidate, err)
			}
			document.Files = []previewservice.FileChange{{Path: current.Path, Action: "update", ChangeSummary: "更新 Web 服务器受管配置", Diff: boundedConfigDiff(current.Content, request.Content)}}
			document.Actions = webServerPreviewActions(manager.Server)
			document.Impact = previewservice.Impact{WriteFiles: true, ModifyDatabase: true, ReloadService: true}
			document.Rollback = previewservice.Rollback{Supported: true, Summary: "执行前创建配置快照，校验或重载失败时恢复原配置"}
			warnEmptyWebConfig(&document, request.Content, "Web 服务")
			return document, webServerTargetVersion(request.Path, current.Revision, manager.Server), nil
		case "":
			var value models.Website
			if err := json.Unmarshal(payload, &value); err != nil {
				return previewservice.Document{}, "", err
			}
			runtime, err := website.DefaultService()
			if err != nil {
				return previewservice.Document{}, "", err
			}
			change, err := runtime.PreviewWebsiteUpdate(&value)
			if err != nil {
				return previewservice.Document{}, "", err
			}
			document, version := websiteRuntimeDocument(operation, change)
			return document, version, nil
		default:
			return previewservice.Document{}, "", errUnsupportedWebsiteOperation
		}
	case "website.settings.update":
		var request websiteSettingsUpdatePayload
		if err := json.Unmarshal(payload, &request); err != nil {
			return previewservice.Document{}, "", err
		}
		id := websitePayloadID(request.ID, request.WebsiteID)
		if id <= 0 {
			return previewservice.Document{}, "", website.ErrWebsiteIDRequired
		}
		service, err := website.DefaultService()
		if err != nil {
			return previewservice.Document{}, "", err
		}
		current, err := service.GetSettings(id)
		if err != nil {
			return previewservice.Document{}, "", err
		}
		request.mergeSettings(current.Settings)
		change, err := service.PreviewSettingsUpdate(id, request.Settings)
		if err != nil {
			return previewservice.Document{}, "", err
		}
		document, version := websiteRuntimeDocument(operation, change)
		return document, version, nil
	case "website.config.update":
		var request websiteConfigUpdatePayload
		if err := json.Unmarshal(payload, &request); err != nil {
			return previewservice.Document{}, "", err
		}
		id := websitePayloadID(request.ID, request.WebsiteID)
		if id <= 0 {
			return previewservice.Document{}, "", website.ErrWebsiteIDRequired
		}
		service, err := website.DefaultService()
		if err != nil {
			return previewservice.Document{}, "", err
		}
		change, err := service.PreviewManagedConfig(context.Background(), id, request.Content, request.Revision)
		if err != nil {
			return previewservice.Document{}, "", err
		}
		document, version := websiteRuntimeDocument(operation, change)
		return document, version, nil
	case "website.webserver.config.update":
		var request website.WebServerConfigUpdate
		if err := json.Unmarshal(payload, &request); err != nil {
			return previewservice.Document{}, "", err
		}
		manager, err := website.NewDefaultWebServerConfigManager()
		if err != nil {
			return previewservice.Document{}, "", err
		}
		current, err := manager.Read(request.Path)
		if err != nil {
			return previewservice.Document{}, "", err
		}
		if !strings.EqualFold(current.Revision, strings.TrimSpace(request.Revision)) {
			return previewservice.Document{}, "", fmt.Errorf("%w: configuration changed after it was opened; reload it before saving", website.ErrWebServerConfigConflict)
		}
		if err := manager.ValidateContent(context.Background(), request.Path, request.Content); err != nil {
			return previewservice.Document{}, "", fmt.Errorf("%w: %w", website.ErrWebServerConfigValidate, err)
		}
		document.Files = []previewservice.FileChange{{Path: current.Path, Action: "update", ChangeSummary: "更新 Web 服务器受管配置", Diff: boundedConfigDiff(current.Content, request.Content)}}
		document.Actions = webServerPreviewActions(manager.Server)
		document.Impact = previewservice.Impact{WriteFiles: true, ModifyDatabase: true, ReloadService: true}
		document.Rollback = previewservice.Rollback{Supported: true, Summary: "执行前创建配置快照，校验或重载失败时恢复原配置"}
		warnEmptyWebConfig(&document, request.Content, "Web 服务")
		return document, webServerTargetVersion(request.Path, current.Revision, manager.Server), nil
	case "website.toggle":
		var request struct {
			ID      int64 `json:"id"`
			Enabled bool  `json:"enabled"`
		}
		if err := json.Unmarshal(payload, &request); err != nil {
			return previewservice.Document{}, "", err
		}
		if request.ID <= 0 {
			return previewservice.Document{}, "", website.ErrWebsiteIDRequired
		}
		service, err := website.DefaultService()
		if err != nil {
			return previewservice.Document{}, "", err
		}
		change, err := service.PreviewToggle(request.ID, request.Enabled)
		if err != nil {
			return previewservice.Document{}, "", err
		}
		document, version := websiteRuntimeDocument(operation, change)
		return document, version, nil
	case "software.web_switch":
		var plan webSwitchPayload
		if err := json.Unmarshal(payload, &plan); err != nil {
			return document, "", err
		}
		document.Review = previewservice.Review{Required: true, RiskLevel: "high", Reason: fmt.Sprintf("%s → %s，切换监听时网站可能短暂中断", plan.Source, plan.Target)}
		document.Impact = previewservice.Impact{WriteFiles: true, ModifyDatabase: true, RestartService: true, NetworkRisk: true}
		document.Target = &previewservice.Target{Component: plan.Target, SoftwareVersion: plan.TargetVersion, Action: "switch"}
		if plan.Package != nil {
			document.Target.ComponentPackageVersion = plan.Package.ResolvedVersion
			document.Target.PackageSHA256 = plan.Package.PackageSHA256
		}
		document.Prechecks = []previewservice.Precheck{{Name: fmt.Sprintf("受管网站 %d 个", plan.Sites), Status: "passed"}, {Name: "目标配置、HTTP 与 HTTPS", Status: "deferred"}}
		document.Actions = []previewservice.Action{{Type: "service", Name: "校验目标配置，交接原监听并复核站点和证书"}}
		document.Rollback = previewservice.Rollback{Supported: true, Summary: "切换失败时停止目标引擎，恢复原配置、监听和服务"}
		return document, plan.Revision, nil
	case "software.nginx_migrate":
		var plan softwareService.NginxMigrationPlan
		if err := json.Unmarshal(payload, &plan); err != nil {
			return document, "", err
		}
		if plan.Package == nil {
			return document, "", errors.New("missing Nginx migration package")
		}
		document.Review = previewservice.Review{Required: true, RiskLevel: "high", Reason: "将旧脚本 Nginx 原地迁移并升级，保留原配置、证书及可支持模块"}
		document.Target = &previewservice.Target{Component: "nginx", DisplayName: "Nginx", SoftwareVersion: plan.Version, ComponentPackageVersion: plan.Package.ResolvedVersion, PackageSHA256: plan.Package.PackageSHA256, Action: "migrate"}
		document.Files = []previewservice.FileChange{{Path: plan.Config, Action: "preserve", ChangeSummary: "候选程序先校验原配置，保留站点与证书"}, {Path: plan.InstallDir, Action: "update", ChangeSummary: "保留受支持模块，备份原程序后切换"}}
		document.Impact = previewservice.Impact{WriteFiles: true, ModifyDatabase: true, RestartService: true}
		document.Rollback = previewservice.Rollback{Supported: true, Summary: "切换前校验，失败恢复原程序和服务；保留迁移恢复点"}
		return document, plan.Revision, nil
	case "software.tengine_migrate":
		var plan softwareService.TengineMigrationPlan
		if err := json.Unmarshal(payload, &plan); err != nil {
			return document, "", err
		}
		if err := softwareService.ValidateTengineMigrationPackage(plan.Version, plan.Package); err != nil {
			return document, "", err
		}
		document.Review = previewservice.Review{Required: true, RiskLevel: "high", Reason: "将脚本接管的 Tengine " + plan.PreviousVersion + " 原地迁移，切换时服务会短暂中断"}
		document.Target = &previewservice.Target{Component: "tengine", DisplayName: "Tengine", SoftwareVersion: plan.Version, ComponentPackageVersion: plan.Package.ResolvedVersion, PackageSHA256: plan.Package.PackageSHA256, Action: "migrate"}
		document.Files = []previewservice.FileChange{
			{Path: plan.Config, Action: "preserve", ChangeSummary: "沿用原配置、站点和证书，切换前校验候选程序"},
			{Path: plan.InstallDir, Action: "update", ChangeSummary: "保留原安装目录及内容，切换至受管服务"},
		}
		document.Impact = previewservice.Impact{WriteFiles: true, ModifyDatabase: true, RestartService: true}
		document.Prechecks = []previewservice.Precheck{
			{Code: "tengine_source", Name: "原 Tengine 进程、配置和证书", Status: "passed", Message: "已核对服务身份和本机 HTTP 响应，并固定当前配置及证书摘要"},
			{Code: "tengine_package", Name: "主机匹配组件包", Status: "passed", Message: "已固定 Tengine 3.2.0 组件包和校验摘要"},
			{Code: "tengine_candidate", Name: "候选程序配置检查", Status: "deferred", Message: "任务会先编译候选程序并校验原配置，通过后才切换服务"},
		}
		document.Rollback = previewservice.Rollback{Supported: true, Summary: "启动或验证失败时恢复原目录、程序与服务"}
		return document, plan.Revision, nil
	case "software.redis_migrate":
		var plan softwareService.RedisMigrationPlan
		if err := json.Unmarshal(payload, &plan); err != nil {
			return document, "", err
		}
		document.Review = previewservice.Review{Required: true, RiskLevel: "high", Reason: "迁移后 Panel 可以升级和卸载该 Redis"}
		document.Target = &previewservice.Target{Component: "redis", DisplayName: "Redis", SoftwareVersion: plan.Version,
			ComponentPackageVersion: plan.Package.ResolvedVersion, PackageSHA256: plan.Package.PackageSHA256, Action: "migrate"}
		document.Files = []previewservice.FileChange{
			{Path: plan.Config, Action: "preserve", ChangeSummary: "保留并备份原 Redis 配置"},
			{Path: plan.DataDir, Action: "preserve", ChangeSummary: "保留原 Redis 数据目录"},
			{Path: plan.StateDir, Action: "create", ChangeSummary: "写入受管组件状态"},
		}
		document.Impact = previewservice.Impact{WriteFiles: true, ModifyDatabase: true}
		document.Rollback = previewservice.Rollback{Supported: true, Summary: "归属写入失败时撤销新状态，Redis 服务继续运行"}
		document.Actions = []previewservice.Action{{Type: "migration", Name: "复核 Redis 进程、服务身份和配置；备份配置；写入组件归属"}}
		return document, plan.Revision, nil
	case "software.install":
		var value input.InstallParams
		if err := json.Unmarshal(payload, &value); err != nil {
			return previewservice.Document{}, "", err
		}
		var installed models.Software
		upgrade := false
		parallelPHP := strings.EqualFold(strings.TrimSpace(value.Key), "php") && value.Parameters["parallel-runtime"] == "true"
		if db := app.DB(); db != nil {
			var err error
			if parallelPHP {
				version, resolveErr := softwareService.ResolvePHPVersionLine(db, value.Version)
				if resolveErr != nil {
					return document, "", resolveErr
				}
				installed, err = softwareService.InstalledRuntime(db, "php", version, value.Parameters)
			} else {
				err = db.Where("`key` = ? AND installed = ?", value.Key, true).Order("id DESC").First(&installed).Error
			}
			if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
				return previewservice.Document{}, "", fmt.Errorf("read installed software for preview: %w", err)
			}
			upgrade = err == nil
		}
		explicit := softwareInstallExplicitParameters(value)
		value.ExplicitParameters = explicit
		if err := softwareService.RestoreInstalledParameters(&value, explicit); err != nil {
			return previewservice.Document{}, "", err
		}
		softwareService.NormalizeInstallParams(&value)
		if err := artifactcleanupservice.EnsureHighDemandSpace(value.Key); err != nil {
			return previewservice.Document{}, "", err
		}
		if err := validateSoftwareInstallExclusivity(value.Key); err != nil {
			return previewservice.Document{}, "", err
		}
		effectiveValues, packagePin, err := softwareService.PreviewInstallationPackage(ctx, &value)
		if err != nil {
			return previewservice.Document{}, "", err
		}
		document.EffectiveValues = make([]previewservice.EffectiveValue, 0, len(effectiveValues))
		resetExistingRootPassword := false
		resetExistingRootPasswordConfirmed := false
		migrateExternalFirewall := false
		for _, value := range effectiveValues {
			document.EffectiveValues = append(document.EffectiveValues, previewservice.EffectiveValue{
				Key:       value.Key,
				Value:     value.Value,
				Sensitive: value.Sensitive,
				Source:    value.Source,
			})
			switch value.Key {
			case "reset-existing-root-password":
				resetExistingRootPassword = strings.EqualFold(value.Value, "true")
			case "reset-existing-root-password-confirm":
				resetExistingRootPasswordConfirmed = strings.EqualFold(value.Value, "true")
			case "migrate-external-firewall":
				migrateExternalFirewall = strings.EqualFold(value.Value, "true")
			}
		}
		for key, value := range map[string]string{
			"requestedVersion":     value.Version,
			"resolvedVersion":      packagePin.ResolvedVersion,
			"packageSource":        packagePin.PackageSource,
			"packageURL":           packagePin.PackageURL,
			"packageSHA256":        packagePin.PackageSHA256,
			"publisherFingerprint": packagePin.PublisherFingerprint,
			"targetOS":             packagePin.TargetOS,
			"targetOSVersion":      packagePin.TargetOSVersion,
			"targetArch":           packagePin.TargetArch,
		} {
			if strings.TrimSpace(value) == "" {
				continue
			}
			document.EffectiveValues = append(document.EffectiveValues, previewservice.EffectiveValue{
				Key: key, Value: value, Source: "center_resolve",
			})
		}
		document.Prechecks = append(document.Prechecks, previewservice.Precheck{
			Name:    "安装参数",
			Status:  "passed",
			Message: "版本、端口及组件清单参数校验通过",
		})
		installRuntimeValues := make(map[string]string)
		for _, effectiveValue := range effectiveValues {
			setSoftwarePreviewRuntimeValue(installRuntimeValues, effectiveValue.Key, effectiveValue.Value)
			if effectiveValue.Key == "component-state-dir" {
				installRuntimeValues["component-state-dir"] = effectiveValue.Value
			} else if effectiveValue.Key == "adminer-public-path" {
				installRuntimeValues["adminer-public-path"] = effectiveValue.Value
			}
		}
		document.Files = append(document.Files, softwarePreviewRuntimeFileChanges(installRuntimeValues, false, "preserve")...)
		actionName := "执行受控软件安装动作"
		verifyName := "安装后验证服务状态"
		if upgrade {
			actionName = "执行受控软件升级动作"
			verifyName = "升级后验证服务状态"
		}
		document.Actions = []previewservice.Action{{Type: "component", Name: actionName, DisplayCommand: "由组件安装器按软件 key 和版本执行"}, {Type: "service", Name: verifyName, Service: "由组件探测器确定"}}
		document.Impact = previewservice.Impact{WriteFiles: true, ModifyDatabase: true, RestartService: true}
		component := strings.ToLower(strings.TrimSpace(value.Key))
		if component == "adminer" {
			if upgrade {
				installedVersion := strings.TrimSpace(installed.InstallVersion)
				if installedVersion == "" {
					installedVersion = strings.TrimSpace(installed.Version)
				}
				files, err := adminerUpgradePreviewFiles(ctx, installedVersion, installRuntimeValues["adminer-public-path"])
				document.Files = append(document.Files, files...)
				if err != nil {
					log.Printf("Adminer upgrade preview deferred public route probe: %v", err)
					document.Prechecks = append(document.Prechecks, previewservice.Precheck{
						Name: "Adminer 公开访问入口", Status: "deferred",
						Message: "当前访问入口无法可靠探测；升级任务会按运行中的 Web 服务重新检查并验证入口",
					})
				}
			} else {
				document.Files = append(document.Files, previewservice.FileChange{Path: "/usr/local/adminer", Action: "create", ChangeSummary: "创建受管 Adminer 程序目录"})
			}
			if statePath := softwarePreviewComponentStatePath(installRuntimeValues, component); statePath != "" {
				document.Files = append(document.Files, previewservice.FileChange{Path: statePath, Action: "create_or_update", ChangeSummary: "更新受管 Adminer 安装状态"})
			}
			document.Actions[1] = previewservice.Action{Type: "component", Name: "验证 Adminer Web 访问入口"}
			document.Impact.RestartService = false
		}
		if component == "phpmyadmin" {
			for _, effectiveValue := range effectiveValues {
				if effectiveValue.Key != "web-document-root" || effectiveValue.Value == "" {
					continue
				}
				root := effectiveValue.Value
				for _, name := range []string{"phpMyAdmin", "phpmyadmin"} {
					path := filepath.Join(root, name)
					if path != "/data/wwwroot/phpMyAdmin" {
						document.Files = append(document.Files, previewservice.FileChange{Path: path, Action: "create_or_update", ChangeSummary: "创建或更新 phpMyAdmin 公开访问入口"})
					}
				}
			}
			if statePath := softwarePreviewComponentStatePath(installRuntimeValues, component); statePath != "" {
				document.Files = append(document.Files, previewservice.FileChange{Path: statePath, Action: "create_or_update", ChangeSummary: "保存 phpMyAdmin 安装及入口状态"})
			}
			document.Actions[1] = previewservice.Action{Type: "component", Name: "验证 phpMyAdmin Web 访问入口"}
			document.Impact.RestartService = false
		}
		if component == "caddy" {
			if statePath := softwarePreviewComponentStatePath(installRuntimeValues, component); statePath != "" {
				document.Files = append(document.Files, previewservice.FileChange{Path: statePath, Action: "create_or_update", ChangeSummary: "更新受管 Caddy 安装状态"})
			}
		}
		if strings.EqualFold(value.Key, "firewalld") {
			document.Impact.RestartService = firewalldPreviewMayRestartService(ctx, migrateExternalFirewall)
			document.Impact.NetworkRisk = migrateExternalFirewall
			document.Files = append(document.Files, previewservice.FileChange{Path: "/etc/firewalld", Action: "create_or_update", ChangeSummary: "更新 firewalld 受管配置及防火墙规则"})
			if statePath := softwarePreviewComponentStatePath(installRuntimeValues, component); statePath != "" {
				document.Files = append(document.Files, previewservice.FileChange{Path: statePath, Action: "create_or_update", ChangeSummary: "保存规则及回滚状态"})
			}
			document.Actions[1] = previewservice.Action{Type: "service", Name: "按现有服务状态重载或启动 firewalld", Service: "firewalld.service"}
			if migrateExternalFirewall {
				document.Actions = append(document.Actions, previewservice.Action{Type: "component", Name: "迁移当前活动的 UFW 或 nftables 后端", DisplayCommand: "先保护面板端口，再切换防火墙后端"})
			}
		}
		document.Rollback = previewservice.Rollback{Supported: true, Summary: "任务失败时由软件任务执行器按组件策略回滚或保留失败现场"}
		if parallelPHP && !upgrade {
			document.Actions[0].Name = "并行安装独立 PHP-FPM 实例"
			document.Actions[1].Name = "验证新 PHP-FPM 的实际版本和 Socket"
			document.Impact.RestartService = false
			document.Rollback.Summary = "安装失败时回滚新实例的变更。现有 PHP 服务和网站绑定保持原状。"
		}
		if strings.EqualFold(value.Key, "mysql") || strings.EqualFold(value.Key, "db") {
			document.Rollback.Summary = "失败时尝试恢复受管程序与配置；数据库内容不在回滚快照中，新初始化的数据会保留为失败现场"
		}
		if strings.EqualFold(value.Key, "tomcat") {
			if err := applyTomcatInstallPreview(ctx, &document, value.Version); err != nil {
				return previewservice.Document{}, "", err
			}
		}
		if resetExistingRootPassword && resetExistingRootPasswordConfirmed {
			document.Actions = append(document.Actions, previewservice.Action{
				Type: "component", Name: "仅当已有 MySQL 数据目录认证失败时，通过隔离本地实例重置 root 密码",
			})
			document.Rollback = previewservice.Rollback{
				Supported: false,
				Summary:   "若执行中已变更 root 密码，失败回滚会尝试恢复受管程序和配置并保留数据目录，但不会撤销密码变更或自动恢复旧密码；新密码按一次性凭据交付",
			}
		}
	case "software.uninstall":
		var value input.RemoveParams
		if err := json.Unmarshal(payload, &value); err != nil {
			return previewservice.Document{}, "", err
		}
		component := strings.ToLower(strings.TrimSpace(value.Name))
		version := strings.TrimSpace(value.Version)
		if component == "" || version == "" {
			return previewservice.Document{}, "", errors.New("software name and version are required")
		}
		dataPolicy := strings.ToLower(strings.TrimSpace(value.DataPolicy))
		if dataPolicy == "" {
			dataPolicy = "preserve"
		}
		if dataPolicy != "preserve" && dataPolicy != "delete" {
			return previewservice.Document{}, "", errors.New("dataPolicy must be preserve or delete")
		}
		if dataPolicy == "delete" && !value.ConfirmDataDeletion {
			return previewservice.Document{}, "", errors.New("confirmDataDeletion is required when dataPolicy is delete")
		}
		value.DataPolicy = dataPolicy
		if value.ArchiveRetentionDays == 30 {
			document.EffectiveValues = append(document.EffectiveValues, previewservice.EffectiveValue{
				Key: "archiveRetentionDays", Value: "30", Source: "confirmed_request",
			})
		}
		lifecycle, err := softwareService.PreviewUninstallLifecycle(ctx, &value)
		if err != nil {
			return previewservice.Document{}, "", err
		}
		if lifecycle.LegacyRevision != "" {
			document.Review.Reason = "卸载接管组件：停止并禁用已验证的服务，归档程序和服务文件，保留网站、日志及数据库数据；程序已不存在时仅清理面板旧记录"
			document.EffectiveValues = []previewservice.EffectiveValue{
				{Key: "component", Value: lifecycle.Component, Source: "discovery"},
				{Key: "softwareVersion", Value: lifecycle.SoftwareVersion, Source: "discovery"},
				{Key: "dataPolicy", Value: "preserve", Source: "request"},
			}
			for _, service := range lifecycle.Services {
				document.Actions = append(document.Actions, previewservice.Action{Type: "service", Name: "停止并禁用 " + service, Service: service, Verb: "disable_now"})
			}
			for _, path := range lifecycle.Paths {
				summary := "保留数据；位于安装目录内的数据随程序一起归档"
				if path.Action == "archive" {
					archiveRoot := lifecycle.Paths[0].Path + ".oneinstack-removed/<taskId>"
					summary = "归档至 " + archiveRoot + "；不删除文件"
				}
				document.Files = append(document.Files, previewservice.FileChange{Path: path.Path, Role: path.Role, Action: path.Action, ChangeSummary: summary})
			}
			document.Impact = previewservice.Impact{WriteFiles: len(lifecycle.Services) > 0, ModifyDatabase: true}
			document.Rollback = previewservice.Rollback{Supported: false, Summary: "执行失败时尝试恢复原目录和服务状态；完成后归档保留，需人工恢复程序、服务文件并重新扫描接管"}
			document.Prechecks = []previewservice.Precheck{{Code: "external_ownership", Name: "接管组件归属与依赖", Status: "passed", Message: "已核对实际程序、服务、共用目录与网站依赖，执行前再次校验"}}
			return document, lifecycleTargetVersion(lifecycle), nil
		}
		if lifecycle.Contract {
			if err := applyLifecyclePreviewDocument(&document, lifecycle, "uninstall", dataPolicy); err != nil {
				return previewservice.Document{}, "", err
			}
			return document, lifecycleTargetVersion(lifecycle), nil
		}
		displayName, serviceName, packageVersion, runtimeValues := softwareUninstallPreviewState(component, lifecycle.SoftwareVersion)
		if component == "php" && len(lifecycle.Services) > 0 {
			serviceName = lifecycle.Services[0]
		}
		if displayName == "" {
			displayName = component
		}
		document.Review.Reason = fmt.Sprintf("卸载 %s %s 会执行旧版组件包声明的卸载动作并移除受管程序文件，执行前需要确认", displayName, version)
		document.EffectiveValues = []previewservice.EffectiveValue{
			{Key: "component", Value: component, Source: "request"},
			{Key: "softwareVersion", Value: version, Source: "request"},
			{Key: "dataPolicy", Value: dataPolicy, Source: "request"},
		}
		if packageVersion != "" {
			document.EffectiveValues = append(document.EffectiveValues, previewservice.EffectiveValue{Key: "packageVersion", Value: packageVersion, Source: "installed_state"})
		}
		if serviceName != "" {
			document.EffectiveValues = append(document.EffectiveValues, previewservice.EffectiveValue{Key: "serviceName", Value: serviceName, Source: "installed_state"})
		}
		document.Files = append(document.Files, softwarePreviewRuntimeFileChanges(runtimeValues, true, dataPolicy)...)
		if component == "adminer" {
			files, probeErr := adminerUpgradePreviewFiles(ctx, version, "")
			for index := range files {
				files[index].Action = "remove"
				files[index].ChangeSummary = "移除 Adminer 受管程序或公开访问入口"
			}
			// Preserve keeps user plugin files, while the entrypoint and generated
			// program files are removed by the component in either data policy.
			if dataPolicy == "preserve" {
				files[0].Action = "remove_managed"
				files[0].ChangeSummary = "移除 Adminer 生成的程序文件，保留用户插件文件"
			} else {
				files[0].Action = "delete"
			}
			document.Files = files
			if runtimeValues["component-state-dir"] == "" {
				runtimeValues["component-state-dir"] = strings.TrimSpace(os.Getenv("ONEINSTACK_COMPONENT_STATE"))
				if runtimeValues["component-state-dir"] == "" {
					runtimeValues["component-state-dir"] = "/var/lib/oneinstack/components"
				}
			}
			if statePath := softwarePreviewComponentStatePath(runtimeValues, component); statePath != "" {
				document.Files = append(document.Files, previewservice.FileChange{Path: statePath, Action: "remove", ChangeSummary: "移除 Adminer 受管安装状态"})
			}
			if probeErr != nil {
				document.Prechecks = append(document.Prechecks, previewservice.Precheck{Name: "Adminer 公开访问入口", Status: "deferred", Message: "当前入口无法可靠探测；卸载任务会按组件运行状态移除受管入口"})
			}
		}
		document.Actions = []previewservice.Action{
			{Type: "component", Name: "卸载 " + displayName + " " + version, DisplayCommand: "由已验证的受管组件包执行卸载"},
		}
		if dataPolicy == "delete" {
			document.Actions = append(document.Actions, previewservice.Action{Type: "component", Name: "删除组件数据", DisplayCommand: "仅在删除策略和确认字段同时有效时执行"})
			document.Rollback = previewservice.Rollback{Supported: false, Summary: "数据删除不可自动恢复", Unrecoverable: []string{"数据目录和日志目录删除后不可由卸载任务恢复"}}
		} else {
			document.Actions = append(document.Actions, previewservice.Action{Type: "component", Name: "保留组件数据和配置", DisplayCommand: "卸载程序文件，保留受管数据与配置"})
			if component == "adminer" {
				document.Actions[len(document.Actions)-1] = previewservice.Action{Type: "component", Name: "保留 Adminer 用户插件文件", DisplayCommand: "移除公开入口和生成程序文件，保留用户插件文件"}
			}
			document.Rollback = previewservice.Rollback{Supported: false, Summary: "卸载完成后不自动恢复已移除的程序文件；保留的数据和配置可供重新安装后接管"}
		}
		document.Prechecks = append(document.Prechecks, []previewservice.Precheck{
			{Name: "卸载目标", Status: "passed", Message: fmt.Sprintf("已确认组件 %s，软件版本 %s，数据策略 %s", component, version, dataPolicy)},
			{Name: "服务与文件状态", Status: "deferred", Message: "执行阶段将重新检查服务、受管目录和已固定卸载包"},
		}...)
		document.Impact = previewservice.Impact{WriteFiles: true, ModifyDatabase: true}
	case "software.service_action":
		var value softwareServiceActionPayload
		if err := json.Unmarshal(payload, &value); err != nil {
			return previewservice.Document{}, "", err
		}
		action := strings.ToLower(strings.TrimSpace(value.Action))
		lifecycle, err := softwareService.PreviewServiceLifecycle(ctx, value.Component, action, value.ResolvedPackage, value.Version)
		if err != nil {
			return previewservice.Document{}, "", err
		}
		if lifecycle.Contract {
			if err := applyLifecyclePreviewDocument(&document, lifecycle, action, ""); err != nil {
				return previewservice.Document{}, "", err
			}
			return document, lifecycleTargetVersion(lifecycle), nil
		}
		definition, err := softwareService.ResolveServiceComponent(app.DB(), value.Component)
		if err != nil {
			return previewservice.Document{}, "", err
		}
		if definition.Component == "php" && len(lifecycle.Services) > 0 {
			definition.ServiceName = lifecycle.Services[0]
		}
		unit := previewSystemdUnit(definition.ServiceName)
		if unit == "" {
			return previewservice.Document{}, "", errors.New("service unit is unavailable for this component")
		}
		document.Actions = []previewservice.Action{{
			Type: "service", Name: fmt.Sprintf("对 %s 执行 %s", unit, action),
			DisplayCommand: fmt.Sprintf("systemctl %s %s", action, unit), Service: unit, Verb: action,
		}}
		document.EffectiveValues = []previewservice.EffectiveValue{
			{Key: "component", Value: definition.Component, Source: "installed_state"},
			{Key: "action", Value: action, Source: "request"},
			{Key: "serviceName", Value: unit, Source: "installed_state"},
		}
		switch action {
		case "restart":
			document.Impact.RestartService = true
		case "reload":
			document.Impact.ReloadService = true
		}
		return document, lifecycleTargetVersion(lifecycle), nil
	case "software.configure":
		var value softwareConfigurationPayload
		if err := json.Unmarshal(payload, &value); err != nil {
			return previewservice.Document{}, "", err
		}
		changeSummary := "应用组件配置并保存历史"
		if value.RestoreFromID != "" {
			changeSummary = "恢复历史组件配置并保存历史"
		}
		document.Files = []previewservice.FileChange{{Path: "组件受管配置文件", Action: "update", ChangeSummary: changeSummary}}
		document.Actions = []previewservice.Action{{Type: "command", Name: "校验并应用组件配置", DisplayCommand: "由组件配置动作执行"}}
		document.EffectiveValues = effectiveConfigurationValues(value.Values)
		document.Impact = previewservice.Impact{WriteFiles: true, ModifyDatabase: true, ReloadService: true}
		return document, softwareConfigurationTargetVersion(value.Component, value.Revision, value.Version), nil
	case "firewall.rule_change":
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(payload, &fields); err != nil {
			return previewservice.Document{}, "", err
		}
		if fields["blocked"] != nil {
			var value input.FirewallPingParam
			if err := json.Unmarshal(payload, &value); err != nil {
				return previewservice.Document{}, "", err
			}
			if err := safeservice.NewDefaultService().ValidatePingSetting(value.Blocked); err != nil {
				return previewservice.Document{}, "", err
			}
			document.Actions = []previewservice.Action{{Type: "firewall", Name: "修改防火墙 Ping 响应", DisplayCommand: "由检测到的防火墙后端执行受控 ICMP 规则动作"}}
			document.Impact = previewservice.Impact{NetworkRisk: true}
			document.Rollback = previewservice.Rollback{Supported: true, Summary: "可通过反向设置 Ping 响应状态恢复"}
		} else {
			var value struct {
				Action string              `json:"action"`
				Rule   models.IptablesRule `json:"rule"`
			}
			if err := json.Unmarshal(payload, &value); err != nil {
				return previewservice.Document{}, "", err
			}
			hasRule := hasFirewallRuleFields(fields) || fields["rule"] != nil
			if hasFirewallRuleFields(fields) {
				if err := json.Unmarshal(payload, &value.Rule); err != nil {
					return previewservice.Document{}, "", err
				}
			}
			action := strings.ToLower(strings.TrimSpace(value.Action))
			if action == "create" {
				action = "add"
			}
			if action == "add" || action == "update" || (action == "" && hasRule) {
				if err := safeservice.NewDefaultService().ValidateRule(&value.Rule); err != nil {
					return previewservice.Document{}, "", err
				}
			}
			document.Actions = []previewservice.Action{{Type: "firewall", Name: "修改防火墙规则", DisplayCommand: "由检测到的防火墙后端执行受控规则动作"}}
			document.Impact = previewservice.Impact{ModifyDatabase: true, NetworkRisk: true}
			document.Rollback = previewservice.Rollback{Supported: true, Summary: "失败时恢复已应用的规则操作和持久化状态"}
		}
	case "firewall.port_forward":
		var value struct {
			Action  string                     `json:"action"`
			Forward models.FirewallPortForward `json:"forward"`
		}
		if err := json.Unmarshal(payload, &value); err != nil {
			return previewservice.Document{}, "", err
		}
		action := strings.ToLower(strings.TrimSpace(value.Action))
		if action == "add" || action == "update" {
			if err := safeservice.NewDefaultService().ValidatePortForward(&value.Forward); err != nil {
				return previewservice.Document{}, "", err
			}
		}
		document.Actions = []previewservice.Action{{Type: "firewall", Name: "修改端口转发", DisplayCommand: "由检测到的防火墙后端执行受控转发动作"}}
		document.Impact = previewservice.Impact{ModifyDatabase: true, NetworkRisk: true}
	case "firewall.toggle":
		var value input.FirewallToggleParam
		if err := json.Unmarshal(payload, &value); err != nil {
			return previewservice.Document{}, "", err
		}
		if value.Enabled {
			if err := safeservice.NewDefaultService().ValidateActiveConfiguration(ctx); err != nil {
				return previewservice.Document{}, "", err
			}
		}
		if value.Enabled {
			ports, err := safeservice.NewDefaultService().ProtectedWebsitePorts(ctx)
			if err != nil {
				return previewservice.Document{}, "", err
			}
			document.EffectiveValues = append(document.EffectiveValues, previewservice.EffectiveValue{Key: "protectedWebsitePorts", Value: fmt.Sprint(ports), Source: "实际监听端口与受管网站"})
		}
		document.Actions = []previewservice.Action{{Type: "firewall", Name: "切换防火墙状态并保护网站入口", DisplayCommand: "先预置面板及已监听网站端口的放行规则，再由检测到的防火墙后端执行启停动作"}}
		document.Impact = previewservice.Impact{ModifyDatabase: true, NetworkRisk: true}
		document.Rollback = previewservice.Rollback{Supported: false, Summary: "防火墙启停可能导致当前连接中断，请确认后执行", Unrecoverable: []string{"已断开的外部连接"}}
	case "firewall.ping":
		var value input.FirewallPingParam
		if err := json.Unmarshal(payload, &value); err != nil {
			return previewservice.Document{}, "", err
		}
		if err := safeservice.NewDefaultService().ValidatePingSetting(value.Blocked); err != nil {
			return previewservice.Document{}, "", err
		}
		document.Actions = []previewservice.Action{{Type: "firewall", Name: "修改防火墙 Ping 响应", DisplayCommand: "由检测到的防火墙后端执行受控 ICMP 规则动作"}}
		document.Impact = previewservice.Impact{NetworkRisk: true}
		document.Rollback = previewservice.Rollback{Supported: true, Summary: "可通过反向设置 Ping 响应状态恢复"}
	case "panel.network":
		var value systemservice.UpdatePanelNetworkRequest
		if err := json.Unmarshal(payload, &value); err != nil {
			return previewservice.Document{}, "", err
		}
		if err := systemservice.ValidatePanelNetworkRequest(value); err != nil {
			return previewservice.Document{}, "", err
		}
		document.Files = []previewservice.FileChange{{Path: "面板受管配置文件", Action: "update", ChangeSummary: "更新面板监听、TLS、安全入口和可信代理配置"}}
		document.Actions = []previewservice.Action{{Type: "system", Name: "应用面板访问配置", DisplayCommand: "由面板网络配置事务执行"}, {Type: "firewall", Name: "同步面板端口规则", DisplayCommand: "由受控防火墙适配器执行"}}
		document.Impact = previewservice.Impact{WriteFiles: true, ModifyDatabase: true, RestartService: true, NetworkRisk: true}
		document.Rollback = previewservice.Rollback{Supported: true, Summary: "由面板网络事务恢复配置文件和已准备的端口规则"}
	case "fail2ban.policy_change":
		var value fail2banservice.PolicyChangeRequest
		if err := json.Unmarshal(payload, &value); err != nil {
			return previewservice.Document{}, "", err
		}
		document.Files = []previewservice.FileChange{{Path: "Fail2ban 的 OneinStack 受管规则文件", Action: "create_update_or_delete", ChangeSummary: "原子应用固定模板规则"}}
		document.Actions = []previewservice.Action{{Type: "command", Name: "校验 Fail2ban 配置", DisplayCommand: "fail2ban-client -t"}, {Type: "service", Name: "重新加载 Fail2ban", DisplayCommand: "fail2ban-client reload", Service: "fail2ban"}}
		document.Impact = previewservice.Impact{WriteFiles: true, ModifyDatabase: true, ReloadService: true, NetworkRisk: value.Policy.Enabled && value.Policy.EnforcementMode == "autoBan"}
		return document, value.Policy.BaseRevision, nil
	case "fail2ban.ban", "fail2ban.unban":
		var value fail2banservice.BanRequest
		if err := json.Unmarshal(payload, &value); err != nil {
			return previewservice.Document{}, "", err
		}
		document.Actions = []previewservice.Action{{Type: "firewall", Name: "通过受管 Fail2ban jail 处置单个 IP", DisplayCommand: "fail2ban-client set <managed-jail> banip|unbanip <ip>"}}
		document.Impact = previewservice.Impact{ModifyDatabase: true, NetworkRisk: true}
		document.Rollback = previewservice.Rollback{Supported: true, Summary: "可通过对应的解封或重新封禁任务恢复"}
	}
	return document, "", nil
}

func effectiveConfigurationValues(values map[string]string) []previewservice.EffectiveValue {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	result := make([]previewservice.EffectiveValue, 0, len(keys))
	for _, key := range keys {
		if strings.TrimSpace(values[key]) == "" {
			continue
		}
		result = append(result, previewservice.EffectiveValue{
			Key:    key,
			Value:  values[key],
			Source: "backend_normalized",
		})
	}
	return result
}

func normalizeWebsiteCreatePayload(payload json.RawMessage) (json.RawMessage, error) {
	var value models.Website
	if err := json.Unmarshal(payload, &value); err != nil {
		return nil, err
	}
	service, err := website.DefaultService()
	if err != nil {
		return nil, err
	}
	normalized, err := service.PrepareCreate(&value)
	if err != nil {
		if errors.Is(err, website.ErrWebsiteRootInvalid) {
			return nil, err
		}
		return nil, fmt.Errorf("validate website create payload: %w", err)
	}
	result, err := json.Marshal(normalized)
	if err != nil {
		return nil, fmt.Errorf("normalize website create payload: %w", err)
	}
	return result, nil
}

func executeOperation(ctx context.Context, operation string, payload json.RawMessage, userID int64, requestIP, resourceVersion string) (gin.H, error) {
	switch operation {
	case "redis.key.set", "redis.key.delete":
		var request storageservice.RedisKeyRequest
		if err := json.Unmarshal(payload, &request); err != nil {
			return nil, err
		}
		request.Delete = operation == "redis.key.delete"
		request.ConnectionRevision = strings.Split(resourceVersion, "|")[0]
		task, err := storageservice.QueueRedisMutation(ctx, request, userID)
		if err != nil {
			return nil, err
		}
		return gin.H{"task": task, "taskId": task.ID, "status": task.Status}, nil

	case "process.terminate":
		var plan systemservice.ProcessTerminationPlan
		if err := json.Unmarshal(payload, &plan); err != nil {
			return nil, err
		}
		task, err := controlledjobhandler.SubmitProcessTermination(ctx, plan, userID)
		if err != nil {
			return nil, err
		}
		return gin.H{"operation": operation, "taskId": task.ID, "status": task.Status, "statusUrl": fmt.Sprintf("/v1/sys/processes/tasks/%d", task.ID)}, nil

	case "artifact.cleanup":
		var value struct {
			CandidateID string `json:"candidateId"`
		}
		if err := json.Unmarshal(payload, &value); err != nil {
			return nil, err
		}
		manager, err := artifactcleanupservice.Default(app.DB())
		if err != nil {
			return nil, err
		}
		task, err := manager.Submit(value.CandidateID, userID, false)
		if err != nil {
			return nil, err
		}
		return gin.H{"taskId": task.ID, "operation": operation, "status": task.Status,
			"statusUrl": "/v1/artifacts/tasks"}, nil
	case "website.create":
		var value models.Website
		if err := json.Unmarshal(payload, &value); err != nil {
			return nil, err
		}
		service, err := website.DefaultService()
		if err != nil {
			return nil, err
		}
		if err := service.AddPrepared(ctx, &value); err != nil {
			return nil, err
		}
		return gin.H{"operation": operation, "resourceId": value.ID, "status": "succeeded"}, nil
	case "website.update":
		var discriminator struct {
			Action string `json:"action"`
		}
		if err := json.Unmarshal(payload, &discriminator); err != nil {
			return nil, err
		}
		if strings.EqualFold(strings.TrimSpace(discriminator.Action), "web_server_config") {
			var request website.WebServerConfigUpdate
			if err := json.Unmarshal(payload, &request); err != nil {
				return nil, err
			}
			return executeWebServerConfigUpdate(ctx, operation, request, userID, requestIP)
		}
		if strings.TrimSpace(discriminator.Action) != "" {
			return nil, errUnsupportedWebsiteOperation
		}
		var value models.Website
		if err := json.Unmarshal(payload, &value); err != nil {
			return nil, err
		}
		service, err := website.DefaultService()
		if err != nil {
			return nil, err
		}
		before, err := service.Get(value.ID)
		if err != nil {
			return nil, err
		}
		if err := service.EnsureWebsiteOwnerActive(before); err != nil {
			return nil, err
		}
		beforeConfig, _ := service.ReadManagedConfig(ctx, value.ID)
		snapshot, err := createWebsiteOperationSnapshot("update", value.ID, before, value, []byte(beforeConfig.Content), "website-before.conf", userID)
		if err != nil {
			return nil, err
		}
		if err := service.Update(ctx, &value); err != nil {
			_ = configsnapshot.Default().Mark(snapshot.ID, "failed", err.Error())
			recordWebsiteOperationAudit(snapshot.ID, "failed", err.Error(), userID, requestIP)
			return nil, err
		}
		if err := configsnapshot.Default().MarkWithAfter(snapshot.ID, value, "succeeded", ""); err != nil {
			_ = configsnapshot.Default().Mark(snapshot.ID, "failed", err.Error())
			return nil, err
		}
		recordWebsiteOperationAudit(snapshot.ID, "succeeded", "网站基础配置已发布", userID, requestIP)
		return gin.H{"operation": operation, "resourceId": value.ID, "status": "succeeded", "snapshotId": snapshot.ID}, nil
	case "website.settings.update":
		var request websiteSettingsUpdatePayload
		if err := json.Unmarshal(payload, &request); err != nil {
			return nil, err
		}
		id := websitePayloadID(request.ID, request.WebsiteID)
		service, err := website.DefaultService()
		if err != nil {
			return nil, err
		}
		before, err := service.GetSettings(id)
		if err != nil {
			return nil, err
		}
		request.mergeSettings(before.Settings)
		if err := service.EnsureWebsiteOwnerActive(&before.Website); err != nil {
			return nil, err
		}
		revision, err := service.RuntimeRevision(id)
		if err != nil {
			return nil, err
		}
		manager, err := websitehandler.DefaultWebsiteTaskManager()
		if err != nil {
			return nil, err
		}
		task, err := manager.SubmitSettingsUpdate(id, request.Settings, revision, userID)
		if err != nil {
			return nil, err
		}
		return gin.H{"operation": operation, "resourceId": id, "status": task.Status, "taskId": task.ID, "statusUrl": "/v1/website/tasks/" + task.ID}, nil
	case "website.config.update":
		var request websiteConfigUpdatePayload
		if err := json.Unmarshal(payload, &request); err != nil {
			return nil, err
		}
		id := websitePayloadID(request.ID, request.WebsiteID)
		service, err := website.DefaultService()
		if err != nil {
			return nil, err
		}
		beforeSite, err := service.Get(id)
		if err != nil {
			return nil, err
		}
		if err := service.EnsureWebsiteOwnerActive(beforeSite); err != nil {
			return nil, err
		}
		before, err := service.ReadManagedConfig(ctx, id)
		if err != nil {
			return nil, err
		}
		snapshot, err := createWebsiteOperationSnapshot("config.update", id, before, request, []byte(before.Content), "website-config-before.conf", userID)
		if err != nil {
			return nil, err
		}
		result, err := service.UpdateManagedConfig(ctx, id, request.Content, request.Revision)
		if err != nil {
			_ = configsnapshot.Default().Mark(snapshot.ID, "failed", err.Error())
			recordWebsiteOperationAudit(snapshot.ID, "failed", err.Error(), userID, requestIP)
			return nil, err
		}
		if err := configsnapshot.Default().MarkWithAfter(snapshot.ID, result.WebServerConfigDocument, "succeeded", ""); err != nil {
			_ = configsnapshot.Default().Mark(snapshot.ID, "failed", err.Error())
			return nil, err
		}
		recordWebsiteOperationAudit(snapshot.ID, "succeeded", "网站受管配置已发布", userID, requestIP)
		return gin.H{"operation": operation, "resourceId": id, "status": "succeeded", "snapshotId": snapshot.ID, "config": result}, nil
	case "website.webserver.config.update":
		var request website.WebServerConfigUpdate
		if err := json.Unmarshal(payload, &request); err != nil {
			return nil, err
		}
		return executeWebServerConfigUpdate(ctx, operation, request, userID, requestIP)
	case "website.toggle":
		var value input.WebsiteStatusParam
		var raw struct {
			ID      int64 `json:"id"`
			Enabled bool  `json:"enabled"`
		}
		if err := json.Unmarshal(payload, &raw); err != nil {
			return nil, err
		}
		value.Enabled = raw.Enabled
		service, err := website.DefaultService()
		if err != nil {
			return nil, err
		}
		before, err := service.Get(raw.ID)
		if err != nil {
			return nil, err
		}
		if err := service.EnsureWebsiteOwnerActive(before); err != nil {
			return nil, err
		}
		snapshot, err := createWebsiteOperationSnapshot("toggle", raw.ID, before, raw, nil, "", userID)
		if err != nil {
			return nil, err
		}
		site, err := service.SetEnabled(ctx, raw.ID, value.Enabled)
		if err != nil {
			_ = configsnapshot.Default().Mark(snapshot.ID, "failed", err.Error())
			recordWebsiteOperationAudit(snapshot.ID, "failed", err.Error(), userID, requestIP)
			return nil, err
		}
		if err := configsnapshot.Default().MarkWithAfter(snapshot.ID, site, "succeeded", ""); err != nil {
			_ = configsnapshot.Default().Mark(snapshot.ID, "failed", err.Error())
			return nil, err
		}
		recordWebsiteOperationAudit(snapshot.ID, "succeeded", "网站状态已发布", userID, requestIP)
		return gin.H{"operation": operation, "resourceId": site.ID, "status": "succeeded", "snapshotId": snapshot.ID}, nil
	case "software.web_switch":
		var plan webSwitchPayload
		if err := json.Unmarshal(payload, &plan); err != nil {
			return nil, err
		}
		if plan.Revision != resourceVersion {
			return nil, previewservice.ErrRequestChanged
		}
		manager, err := software.DefaultTaskManager()
		if err != nil {
			return nil, err
		}
		task, err := manager.SubmitWebServerSwitch(plan.Target, plan.Revision, plan.TargetVersion, plan.Package, userID)
		if err != nil {
			return nil, err
		}
		return softwareTaskResult(task), nil
	case "software.nginx_migrate":
		var plan softwareService.NginxMigrationPlan
		if err := json.Unmarshal(payload, &plan); err != nil {
			return nil, err
		}
		manager, err := software.DefaultTaskManager()
		if err != nil {
			return nil, err
		}
		task, err := manager.SubmitNginxMigration(plan.Revision, plan.Version, plan.Package, userID)
		if err != nil {
			return nil, err
		}
		return softwareTaskResult(task), nil
	case "software.tengine_migrate":
		var plan softwareService.TengineMigrationPlan
		if err := json.Unmarshal(payload, &plan); err != nil {
			return nil, err
		}
		manager, err := software.DefaultTaskManager()
		if err != nil {
			return nil, err
		}
		task, err := manager.SubmitTengineMigration(plan.Revision, plan.Version, plan.Package, userID)
		if err != nil {
			return nil, err
		}
		return softwareTaskResult(task), nil
	case "software.redis_migrate":
		var plan softwareService.RedisMigrationPlan
		if err := json.Unmarshal(payload, &plan); err != nil {
			return nil, err
		}
		manager, err := software.DefaultTaskManager()
		if err != nil {
			return nil, err
		}
		task, err := manager.SubmitRedisMigration(plan.Revision, plan.Version, plan.Package, userID)
		if err != nil {
			return nil, err
		}
		return softwareTaskResult(task), nil
	case "software.install":
		var value input.InstallParams
		if err := json.Unmarshal(payload, &value); err != nil {
			return nil, err
		}
		task, err := software.SubmitInstallationTask(value, userID)
		if err != nil {
			return nil, err
		}
		return softwareTaskResult(task), nil
	case "software.uninstall":
		var value input.RemoveParams
		if err := json.Unmarshal(payload, &value); err != nil {
			return nil, err
		}
		manager, err := software.DefaultTaskManager()
		if err != nil {
			return nil, err
		}
		parameters := make(map[string]string, len(value.Parameters)+2)
		for key, parameter := range value.Parameters {
			parameters[key] = parameter
		}
		if strings.TrimSpace(value.DataPolicy) != "" {
			parameters["data-policy"] = value.DataPolicy
		}
		if value.ConfirmDataDeletion {
			parameters["delete-data-confirm"] = "true"
		}
		if value.ExternalRevision != "" {
			parameters["external-revision"] = value.ExternalRevision
		}
		task, err := manager.SubmitUninstallWithResolvedPackage(value.Name, value.Version, parameters, value.ResolvedPackage, userID)
		if err != nil {
			return nil, err
		}
		return softwareTaskResult(task), nil
	case "software.service_action":
		var value softwareServiceActionPayload
		if err := json.Unmarshal(payload, &value); err != nil {
			return nil, err
		}
		manager, err := software.DefaultTaskManager()
		if err != nil {
			return nil, err
		}
		var task *models.SoftwareTask
		if value.ResolvedPackage == nil {
			task, err = manager.SubmitServiceActionWithConfirmation(value.Component, value.Action, value.Switch, value.Confirmation, userID, value.Version)
		} else {
			task, err = manager.SubmitServiceActionWithResolvedPackage(value.Component, value.Action, value.Switch, value.Confirmation, value.ResolvedPackage, userID)
		}
		if err != nil {
			return nil, err
		}
		return softwareTaskResult(task), nil
	case "software.configure":
		var value softwareConfigurationPayload
		if err := json.Unmarshal(payload, &value); err != nil {
			return nil, err
		}
		definition, _, current, err := inspectSoftwareConfigurationTarget(ctx, value.Component, value.Version)
		if err != nil {
			return nil, err
		}
		manager, err := software.DefaultTaskManager()
		if err != nil {
			return nil, err
		}
		task, err := manager.SubmitConfigurationWithConfirmation(
			definition.Component,
			value.Revision,
			current.Values,
			value.Values,
			value.RestoreFromID,
			value.Confirmation,
			userID,
			value.Version,
		)
		if err != nil {
			return nil, err
		}
		return softwareTaskResult(task), nil
	case "firewall.rule_change":
		var value struct {
			Action  string              `json:"action"`
			Rule    models.IptablesRule `json:"rule"`
			ID      int64               `json:"id"`
			Enabled *bool               `json:"enabled"`
			Blocked *bool               `json:"blocked"`
		}
		if err := json.Unmarshal(payload, &value); err != nil {
			return nil, err
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(payload, &fields); err != nil {
			return nil, err
		}
		directRule := hasFirewallRuleFields(fields)
		if directRule {
			if err := json.Unmarshal(payload, &value.Rule); err != nil {
				return nil, err
			}
		}
		service := safeservice.NewDefaultService()
		var err error
		action := strings.ToLower(strings.TrimSpace(value.Action))
		switch action {
		case "create":
			action = "add"
		case "set_ping":
			action = "ping"
		}
		if action == "" {
			switch {
			case value.Blocked != nil:
				action = "ping"
			case value.Enabled != nil && value.ID > 0:
				action = "state"
			case directRule || fields["rule"] != nil:
				if value.Rule.ID > 0 {
					action = "update"
				} else {
					action = "add"
				}
			case value.ID > 0:
				action = "delete"
			}
		}
		switch action {
		case "add":
			err = service.Add(ctx, &value.Rule)
		case "update":
			err = service.Update(ctx, &value.Rule)
		case "delete":
			err = service.Delete(ctx, value.ID)
		case "state":
			if value.Enabled == nil {
				return nil, errors.New("enabled is required")
			}
			err = service.SetRuleState(ctx, value.ID, *value.Enabled)
		case "ping", "block_ping", "blockping":
			if value.Blocked == nil {
				return nil, errors.New("blocked is required")
			}
			err = service.SetPingBlocked(ctx, *value.Blocked)
		default:
			return nil, errors.New("无法识别防火墙规则操作，请提供 action 或有效的规则参数")
		}
		if err != nil {
			return nil, err
		}
		return gin.H{"operation": operation, "status": "succeeded"}, nil
	case "firewall.port_forward":
		var value struct {
			Action  string                     `json:"action"`
			Forward models.FirewallPortForward `json:"forward"`
			ID      int64                      `json:"id"`
			Enabled *bool                      `json:"enabled"`
		}
		if err := json.Unmarshal(payload, &value); err != nil {
			return nil, err
		}
		service := safeservice.NewDefaultService()
		var err error
		switch strings.ToLower(value.Action) {
		case "add":
			err = service.AddPortForward(ctx, &value.Forward)
		case "update":
			err = service.UpdatePortForward(ctx, &value.Forward)
		case "delete":
			err = service.DeletePortForward(ctx, value.ID)
		case "state":
			if value.Enabled == nil {
				return nil, errors.New("enabled is required")
			}
			err = service.SetPortForwardState(ctx, value.ID, *value.Enabled)
		default:
			return nil, errors.New("unsupported port forward action")
		}
		if err != nil {
			return nil, err
		}
		return gin.H{"operation": operation, "status": "succeeded"}, nil
	case "firewall.toggle":
		var value input.FirewallToggleParam
		if err := json.Unmarshal(payload, &value); err != nil {
			return nil, err
		}
		if !value.Enabled && strings.TrimSpace(value.Confirm) == "" {
			value.Confirm = safeservice.DisableConfirmation
		}
		if err := safeservice.NewDefaultService().SetEnabled(ctx, value.Enabled, value.Confirm); err != nil {
			return nil, err
		}
		return gin.H{"operation": operation, "status": "succeeded"}, nil
	case "firewall.ping":
		var value input.FirewallPingParam
		if err := json.Unmarshal(payload, &value); err != nil {
			return nil, err
		}
		if err := safeservice.NewDefaultService().SetPingBlocked(ctx, value.Blocked); err != nil {
			return nil, err
		}
		return gin.H{"operation": operation, "status": "succeeded"}, nil
	case "panel.network":
		var value systemservice.UpdatePanelNetworkRequest
		if err := json.Unmarshal(payload, &value); err != nil {
			return nil, err
		}
		settings, err := systemservice.UpdatePanelNetwork(value)
		if err != nil {
			return nil, err
		}
		return gin.H{"operation": operation, "settings": settings, "status": "succeeded"}, nil
	case "fail2ban.policy_change":
		var value fail2banservice.PolicyChangeRequest
		if err := json.Unmarshal(payload, &value); err != nil {
			return nil, err
		}
		task, err := fail2banservice.DefaultManager().SubmitPolicyChange(value, userID, requestIP, "user")
		if err != nil {
			return nil, err
		}
		return gin.H(fail2banservice.TaskResult(task)), nil
	case "fail2ban.ban", "fail2ban.unban":
		var value fail2banservice.BanRequest
		if err := json.Unmarshal(payload, &value); err != nil {
			return nil, err
		}
		taskOperation := "ban_ip"
		if operation == "fail2ban.unban" {
			taskOperation = "unban_ip"
		}
		task, err := fail2banservice.DefaultManager().SubmitBan(taskOperation, value, userID, requestIP, "user")
		if err != nil {
			return nil, err
		}
		return gin.H(fail2banservice.TaskResult(task)), nil
	default:
		return nil, fmt.Errorf("unsupported operation %s", operation)
	}
}

func executeWebServerConfigUpdate(
	ctx context.Context,
	operation string,
	request website.WebServerConfigUpdate,
	userID int64,
	requestIP string,
) (gin.H, error) {
	manager, err := website.NewDefaultWebServerConfigManager()
	if err != nil {
		return nil, err
	}
	before, err := manager.Read(request.Path)
	if err != nil {
		return nil, err
	}
	snapshotService := configsnapshot.Default()
	snapshot, err := snapshotService.Create(configsnapshot.CreateInput{
		ResourceType: "nginx",
		ResourceID:   request.Path,
		Operation:    "update",
		Before:       before,
		After:        request,
		RequestedBy:  userID,
		Artifact:     []byte(before.Content),
		ArtifactName: "nginx-before.conf",
	})
	if err != nil {
		return nil, err
	}
	result, err := manager.Update(ctx, request)
	if err != nil {
		_ = snapshotService.Mark(snapshot.ID, "failed", err.Error())
		recordWebServerConfigAudit(snapshot.ID, request.Path, "failed", err.Error(), userID, requestIP)
		return nil, err
	}
	if err := snapshotService.MarkWithAfter(snapshot.ID, result.WebServerConfigDocument, "succeeded", ""); err != nil {
		_ = snapshotService.Mark(snapshot.ID, "failed", err.Error())
		return nil, err
	}
	recordWebServerConfigAudit(snapshot.ID, request.Path, "succeeded", "Nginx 受管配置已发布", userID, requestIP)
	return gin.H{
		"operation":  operation,
		"status":     "succeeded",
		"snapshotId": snapshot.ID,
		"config":     result,
	}, nil
}

func createWebsiteOperationSnapshot(operation string, websiteID int64, before, after any, artifact []byte, artifactName string, userID int64) (*models.ConfigurationSnapshot, error) {
	return configsnapshot.Default().Create(configsnapshot.CreateInput{
		ResourceType: "website",
		ResourceID:   fmt.Sprint(websiteID),
		Operation:    operation,
		Before:       before,
		After:        after,
		RequestedBy:  userID,
		Artifact:     artifact,
		ArtifactName: artifactName,
	})
}

func recordWebsiteOperationAudit(snapshotID, status, message string, userID int64, requestIP string) {
	manager := auditservice.Default()
	if manager == nil {
		return
	}
	outcome := "success"
	statusCode := http.StatusAccepted
	if status == "failed" {
		outcome = "failure"
		statusCode = http.StatusInternalServerError
	}
	_, _ = manager.Append(auditservice.EventInput{
		EventType: "configuration",
		Action:    "website.operation.preview_execute",
		Method:    http.MethodPost,
		Route:     "/v1/operations/:previewId/execute",
		Path:      "/v1/operations/execute",
		Status:    statusCode,
		Outcome:   outcome,
		Sensitive: true,
		UserID:    userID,
		RemoteIP:  requestIP,
		Message:   fmt.Sprintf("snapshot=%s status=%s %s", snapshotID, status, strings.TrimSpace(message)),
	})
}

func webServerTargetVersion(path, revision string, server website.WebServerInfo) string {
	return fmt.Sprintf(
		"web-server|path=%s|binary=%s|prefix=%s|config=%s|main=%s|revision=%s",
		path,
		server.BinaryPath,
		server.Prefix,
		server.ConfigRoot,
		server.MainConfigPath,
		revision,
	)
}

func recordWebServerConfigAudit(snapshotID, path, status, message string, userID int64, requestIP string) {
	manager := auditservice.Default()
	if manager == nil {
		return
	}
	outcome := "success"
	httpStatus := http.StatusAccepted
	if status == "failed" {
		outcome = "failure"
		httpStatus = http.StatusInternalServerError
	}
	_, _ = manager.Append(auditservice.EventInput{
		EventType: "configuration",
		Action:    "config.snapshot.update",
		Method:    http.MethodPost,
		Route:     "/v1/operations/:previewId/execute",
		Path:      "/v1/operations/execute",
		Status:    httpStatus,
		Outcome:   outcome,
		Sensitive: true,
		UserID:    userID,
		RemoteIP:  requestIP,
		Message: fmt.Sprintf(
			"snapshot=%s resource=nginx/%s status=%s %s",
			snapshotID,
			path,
			status,
			strings.TrimSpace(message),
		),
	})
}

func hasFirewallRuleFields(fields map[string]json.RawMessage) bool {
	for _, name := range []string{"ruleType", "direction", "protocol", "strategy", "ips", "ports", "state", "remark", "location", "expiresAt"} {
		if _, ok := fields[name]; ok {
			return true
		}
	}
	return false
}

func softwareTaskResult(task *models.SoftwareTask) gin.H {
	return gin.H{"taskId": task.ID, "operation": task.Operation, "component": task.Component, "status": task.Status, "statusUrl": "/v1/soft/tasks/" + task.ID, "streamUrl": "/v1/soft/tasks/" + task.ID + "/events"}
}

func writeConsumeError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, previewservice.ErrNotFound), errors.Is(err, previewservice.ErrExpired), errors.Is(err, previewservice.ErrConsumed), errors.Is(err, previewservice.ErrRequestChanged):
		core.HandleErrorWithStatus(c, http.StatusConflict, core.NewError(core.ErrConflict, "操作预览已失效，请重新预览"))
	default:
		core.HandleError(c, core.WrapError(err, core.ErrInternalError, "读取操作预览失败"))
	}
}

func writeFirewallCollisionError(c *gin.Context, err error) bool {
	info, ok := safeservice.FirewallCollisionInfo(err, middleware.RequestLocale(c))
	if !ok {
		return false
	}
	appErr := core.NewErrorWithDetail(core.ErrConflict, info.Title, info.Detail)
	appErr.StableCode = info.StableCode
	appErr.Field = info.Field
	core.HandleError(c, appErr)
	return true
}

func writeExecutionError(c *gin.Context, err error) {
	var fieldError *core.AppError
	if errors.As(err, &fieldError) {
		core.HandleError(c, fieldError)
		return
	}
	if handleWebsiteRuntimeIdentityError(c, err) {
		return
	}
	if strings.HasPrefix(err.Error(), "NGINX_MIGRATION_UNSUPPORTED: ") {
		appErr := core.NewError(core.ErrConflict, strings.TrimPrefix(err.Error(), "NGINX_MIGRATION_UNSUPPORTED: "))
		appErr.StableCode = "NGINX_MIGRATION_UNSUPPORTED"
		core.HandleErrorWithStatus(c, http.StatusConflict, appErr)
		return
	}
	if strings.HasPrefix(err.Error(), "TENGINE_MIGRATION_UNSUPPORTED: ") {
		appErr := core.NewError(core.ErrConflict, strings.TrimPrefix(err.Error(), "TENGINE_MIGRATION_UNSUPPORTED: "))
		appErr.StableCode = "TENGINE_MIGRATION_UNSUPPORTED"
		core.HandleError(c, appErr)
		return
	}
	if strings.HasPrefix(err.Error(), "REDIS_MIGRATION_UNSUPPORTED: ") {
		appErr := core.NewError(core.ErrConflict, strings.TrimPrefix(err.Error(), "REDIS_MIGRATION_UNSUPPORTED: "))
		appErr.StableCode = "REDIS_MIGRATION_UNSUPPORTED"
		core.HandleErrorWithStatus(c, http.StatusConflict, appErr)
		return
	}
	if software.HandleAdoptedMigrationUnavailable(c, err) {
		return
	}
	if appErr, ok := software.InstallationDependencyAppError(err, middleware.RequestLocale(c)); ok {
		core.HandleError(c, appErr)
		return
	}
	if handleArtifactCleanupError(c, err) {
		return
	}
	if writeFirewallCollisionError(c, err) {
		return
	}
	if appErr, ok := software.RuntimeDependencyBusyAppError(err); ok {
		core.HandleErrorWithStatus(c, http.StatusConflict, appErr)
		return
	}
	if stableCode := softwareStableErrorCode(err); stableCode != "" {
		core.HandleError(c, softwareStableAppError(stableCode, middleware.RequestLocale(c)))
		return
	}
	code, message := core.ErrConfigError, "执行已确认的操作预览失败"
	detail := err.Error()
	var applyErr *website.WebServerConfigApplyError
	var parameterErr *softwareService.InstallParameterError
	switch {
	case errors.As(err, &parameterErr):
		message = parameterErr.InstallationMessage()
		if message == "" {
			message = "安装参数无效，请检查字段类型、格式和取值范围后重试"
		}
		core.HandleSimpleError(c, core.NewError(core.ErrInvalidParameter, message))
		return
	case errors.Is(err, context.DeadlineExceeded):
		code, message = core.ErrTaskTimeout, "操作超时，原配置已尝试恢复"
		detail = "Web Server 配置校验或重载未在限定时间内完成，请检查服务状态和日志后重试。"
	case errors.Is(err, context.Canceled):
		code, message = core.ErrTaskCanceled, "操作已取消，原配置已尝试恢复"
		detail = "当前请求已取消，操作未完成；请确认服务状态后重新预览并执行。"
	case errors.Is(err, website.ErrWebServerConfigConflict):
		code, message = core.ErrConflict, "配置已发生变化，请重新预览后再执行"
		detail = ""
	case errors.Is(err, website.ErrWebServerConfigValidate):
		code, message = core.ErrConfigValidateFailed, "Web Server 配置校验失败，原配置已恢复"
		if diagnostic := website.WebServerConfigErrorDetail(err); diagnostic != "" {
			detail = diagnostic
		}
	case errors.Is(err, website.ErrWebsiteSettingsValidate):
		code, message = core.ErrInvalidParameter, "网站设置格式错误"
		detail = ""
	case errors.Is(err, website.ErrWebsiteRootInvalid):
		code, message = core.ErrInvalidParameter, "网站根目录无效，请填写受管网站根目录下的相对目录"
		detail = ""
	case errors.Is(err, website.ErrWebsiteParameterInvalid):
		code, message = core.ErrInvalidParameter, "网站参数无效"
		detail = ""
	case errors.Is(err, website.ErrWebsiteIDRequired):
		code, message = core.ErrInvalidParameter, "网站操作缺少 websiteId 或 id"
		detail = ""
	case errors.Is(err, website.ErrWebsiteWebServerMismatch):
		code, message = core.ErrResourceStateInvalid, "网站归属 Web Server 不一致"
	case errors.Is(err, website.ErrWebsiteEngineImmutable):
		code, message = core.ErrInvalidParameter, "网站归属 Web Server 不可修改"
	case errors.Is(err, website.ErrWebsiteConfigUnavailable):
		code, message = core.ErrResourceStateInvalid, "网站运行配置不可用"
	case errors.Is(err, website.ErrWebsiteConflict):
		code, message = core.ErrConflict, "网站已存在，请检查网站名称或域名"
		detail = ""
	case errors.Is(err, website.ErrWebsiteExpired):
		code, message = core.ErrResourceStateInvalid, "网站已到期，请先修改到期时间后再启用"
		detail = ""
	case errors.Is(err, gorm.ErrRecordNotFound):
		code, message = core.ErrWebsiteNotFound, "网站不存在或已被删除，请刷新后重试"
		detail = ""
	case errors.Is(err, website.ErrWebServerUnavailable):
		code, message = core.ErrConfigError, "未检测到可管理的 Web Server"
		detail = ""
	case errors.Is(err, errUnsupportedWebsiteOperation):
		code, message = core.ErrBadRequest, "不支持的网站更新操作"
		detail = ""
	case errors.As(err, &applyErr) && applyErr.Status == website.WebServerConfigApplyStatusReloadFailedRolled:
		code, message = core.ErrConfigApplyFailed, "Web Server 重载失败，原配置已回滚"
	case errors.Is(err, fail2banservice.ErrValidation):
		code, message = core.ErrValidationFailed, "入侵防护参数无效，请检查后重试"
		detail = strings.TrimSpace(strings.TrimPrefix(err.Error(), fail2banservice.ErrValidation.Error()+":"))
		if detail == "" {
			detail = "请检查策略动作、模板和参数取值后重试。"
		}
	case errors.Is(err, fail2banservice.ErrRevisionConflict):
		code, message = core.ErrResourceStateInvalid, "规则已被其他操作修改，请刷新后重试"
	case errors.Is(err, fail2banservice.ErrProtectedAddress):
		code, message = core.ErrInsufficientPermissions, "该地址属于系统保护范围，不能封禁"
		detail = fail2banProtectedAddressDetail
	case errors.Is(err, fail2banservice.ErrUnavailable):
		code, message = core.ErrServiceUnavailable, "Fail2ban 未安装、未验证或服务不可用"
	}
	if detail == "" {
		core.HandleError(c, core.NewError(code, message))
		return
	}
	core.HandleError(c, core.NewErrorWithDetail(code, message, detail))
}

func handleArtifactCleanupError(c *gin.Context, err error) bool {
	if err == nil {
		return false
	}
	code, zh, en := "", "", ""
	switch {
	case errors.Is(err, artifactcleanupservice.ErrCandidateChanged), errors.Is(err, previewservice.ErrRequestChanged):
		code, zh, en = "ARTIFACT_CANDIDATE_CHANGED", "清理候选已变化，请刷新清单并重新预览", "Cleanup candidate changed; refresh the inventory and preview again"
	case errors.Is(err, artifactcleanupservice.ErrUnsafeCandidate):
		code, zh, en = "ARTIFACT_UNSAFE_CANDIDATE", "此文件含有不安全内容或未获清理授权", "This artifact is unsafe or not authorized for cleanup"
	case errors.Is(err, artifactcleanupservice.ErrTaskActive):
		code, zh, en = "ARTIFACT_TASK_ACTIVE", "有组件任务正在运行，清理已暂缓", "A component task is active; cleanup is deferred"
	default:
		return false
	}
	message := zh
	if strings.HasPrefix(strings.ToLower(middleware.RequestLocale(c)), "en") {
		message = en
	}
	appErr := core.NewErrorWithDetail(core.ErrConflict, message, message)
	appErr.StableCode = code
	appErr.PublicDetail = true
	core.HandleErrorWithStatus(c, http.StatusConflict, appErr)
	return true
}
