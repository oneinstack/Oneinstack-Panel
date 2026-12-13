package software

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"oneinstack/app"
	"oneinstack/internal/models"
	"oneinstack/internal/services/legacyoneinstack"
	"oneinstack/internal/services/script"
	"oneinstack/internal/services/scriptregistry"
	"oneinstack/internal/services/softwarecatalog"
	"oneinstack/router/input"

	"github.com/shirou/gopsutil/v4/mem"
	"gorm.io/gorm"
)

// InstallParameterError identifies a safe, client-actionable installation
// parameter error. It is returned before a software task is created.
type InstallParameterError struct {
	Field   string
	Message string
	// Set only for resource checks whose messages contain server-owned labels
	// and validated numbers. Other diagnostics keep the existing redaction.
	resourceMessageEN string
}

const (
	mongoDBPasswordRequiredMessage    = "请填写 MongoDB 管理员密码"
	mongoDBPasswordLengthMessage      = "MongoDB 管理员密码必须为 12–128 字节"
	mongoDBPasswordContentMessage     = "MongoDB 管理员密码不能包含换行、回车或 NUL 字符"
	openSearchPasswordRequiredMessage = "请填写 OpenSearch 初始管理员密码"
	openSearchPasswordLengthMessage   = "OpenSearch 管理员密码必须为 12–128 位"
	openSearchPasswordContentMessage  = "OpenSearch 管理员密码仅允许英文字母、数字及 _ @ % + = : , . ! # ? -"
	openSearchPasswordStrengthMessage = "OpenSearch 管理员密码必须同时包含大写字母、小写字母、数字和允许的符号"
)

func (e *InstallParameterError) Error() string {
	if e == nil {
		return "software installation parameters are invalid"
	}
	if strings.TrimSpace(e.Field) == "" {
		return e.Message
	}
	return fmt.Sprintf("%s: %s", e.Field, e.Message)
}

// UserMessage keeps the historical user-facing conversion used by component
// configuration handlers. Installation handlers should use
// InstallationMessage, which covers the complete install validation surface.
func (e *InstallParameterError) UserMessage() string {
	if e == nil {
		return ""
	}
	return installPortUserMessage(strings.TrimSpace(e.Message))
}

// InstallationMessage returns a safe, actionable Chinese message for an
// installation parameter error. The HTTP response layer translates this
// message according to Accept-Language, while the internal validation text
// remains stable for logs and existing callers.
func (e *InstallParameterError) InstallationMessage() string {
	if e == nil {
		return ""
	}
	if e.resourceMessageEN != "" {
		return e.Message
	}

	field := strings.TrimSpace(e.Field)
	message := strings.TrimSpace(e.Message)
	if portMessage := installPortUserMessage(message); portMessage != "" {
		return portMessage
	}

	switch message {
	case "installation parameters are required":
		return "安装请求不能为空，请提供安装参数后重试"
	case "must match version when both fields are provided":
		return "version 与 software-version 参数不一致，请保持两者一致后重试"
	case "must match the port parameter when both fields are provided":
		return "port 与端口参数不一致，请保持两者一致后重试"
	case "is required":
		switch field {
		case "key":
			return "未填写软件标识 key，请提供要安装的软件后重试"
		case "version":
			return "未填写软件版本 version，请提供要安装的版本后重试"
		case "port":
			return "未填写监听端口 port，请提供端口后重试"
		default:
			if field != "" && field != "parameters" {
				return fmt.Sprintf("安装参数 %s 未填写，请补充该参数后重试", field)
			}
			return "安装参数未填写，请补充必填参数后重试"
		}
	case "必须是规范化的绝对路径":
		if field != "" {
			return fmt.Sprintf("安装参数 %s 必须是规范化的绝对路径（以 / 开头且不包含 ..），请修正后重试", field)
		}
		return "安装参数必须是规范化的绝对路径，请修正后重试"
	case "目录范围过宽":
		if field != "" {
			return fmt.Sprintf("安装参数 %s 不能使用过于宽泛的系统目录，请指定更具体的目录后重试", field)
		}
		return "安装参数不能使用过于宽泛的系统目录，请指定更具体的目录后重试"
	case "PHP 版本必须是 x.y.z 精确版本，并且属于 Center 已发布的版本":
		return message
	case mysqlVersionSelectionMessage:
		return message
	case "MariaDB 版本必须是 10.11.19 或 11.4.13":
		return message
	case "Redis password must contain 8-128 characters":
		return "Redis 密码必须为 8-128 个字符，请修改密码后重试"
	case "Redis password contains unsupported characters":
		return "Redis 密码仅允许英文字母、数字及 _ @ % + = : , . ! # ? -，请勿使用空格、引号、反斜杠或其他符号"
	case "Redis password is required for a non-default user":
		return "使用非 default 的 Redis 登录用户时必须设置密码"
	case mongoDBPasswordRequiredMessage, mongoDBPasswordLengthMessage, mongoDBPasswordContentMessage,
		openSearchPasswordRequiredMessage, openSearchPasswordLengthMessage, openSearchPasswordContentMessage, openSearchPasswordStrengthMessage,
		"OpenSearch 版本必须选择 Center 发布的精确版本 3.7.0":
		return message
	case "Adminer 版本必须选择 Center 发布的精确版本 6.1.0":
		return message
	case "PHPMA_WEB_SERVER_NOT_FOUND":
		return "未找到正在运行的受管 Web Server，请先安装并启动一个受支持的 Web Server"
	case "PHPMA_WEB_SERVER_AMBIGUOUS_OR_UNMANAGED":
		return "Web Server 状态不唯一或不是 OneinStack 受管服务，请先处理服务冲突"
	case "PHPMA_DOCUMENT_ROOT_UNAVAILABLE":
		return "无法确认 Web Server 默认站点的实际目录，请检查受管配置和目录是否存在"
	case "PHPMA_PHP_MISSING":
		return "未检测到可执行的 PHP，请先安装 PHP 后重试 phpMyAdmin"
	case "PHPMA_PHP_RUNTIME_UNAVAILABLE":
		return "PHP 命令无法报告运行版本，请检查 PHP 运行环境后重试"
	case "PHPMA_PHP_VERSION_UNSUPPORTED":
		return "当前 PHP 版本与所选 phpMyAdmin 版本不兼容，请选择兼容版本后重试"
	case "Adminer publicPath must be one safe URL segment such as /adminer/":
		return "Adminer 公开路径必须是单层安全 URL 路径，例如 /adminer/"
	case "Adminer accessPolicy must be public, local, or allowlist":
		return "Adminer 访问策略必须是 public、local 或 allowlist"
	case "Adminer allowedCidrs is required when accessPolicy is allowlist":
		return "Adminer 访问策略为 allowlist 时必须填写允许访问的 CIDR"
	case "Adminer allowedCidrs must contain at most 64 IPv4/IPv6 CIDRs":
		return "Adminer 最多允许配置 64 个 IPv4/IPv6 CIDR"
	case "Adminer allowedCidrs contains an empty item or surrounding whitespace",
		"Adminer allowedCidrs contains an invalid IPv4/IPv6 CIDR":
		return "Adminer 允许访问的 CIDR 格式无效，请使用逗号分隔的 IPv4/IPv6 CIDR"
	case "Apache installation directory is fixed":
		return "Apache 安装目录固定为 /usr/local/apache，请使用默认值"
	case "Apache website root is fixed":
		return "Apache 网站根目录固定为 /data/wwwroot，请使用默认值"
	case "Apache virtual host root is fixed":
		return "Apache 虚拟主机目录固定为 /usr/local/one/vhost，请使用默认值"
	case "Adminer defaultDriver must be mysql or pgsql":
		return "Adminer 默认数据库驱动必须是 mysql 或 pgsql"
	case "Adminer defaultServer must be a host or IP with an optional port; credentials and URLs are forbidden",
		"Adminer defaultServer contains an invalid IPv6 address or port",
		"Adminer defaultServer contains an invalid host or port",
		"Adminer defaultServer contains an invalid IPv6 address",
		"Adminer defaultServer contains an invalid IP address",
		"Adminer defaultServer contains an invalid hostname":
		return "Adminer 默认数据库服务器必须是主机名或 IP，可带端口，且不能包含凭据或 URL"
	case "MySQL 运行账户必须以小写字母或下划线开头，仅允许小写字母、数字、下划线和连字符，长度为 1-32 个字符",
		"数据库运行账户必须以小写字母或下划线开头，仅允许小写字母、数字、下划线和连字符，长度为 1-32 个字符",
		"MySQL 登录用户必须以小写字母或下划线开头，仅允许小写字母、数字、下划线和连字符，长度为 1-32 个字符",
		"数据库登录用户必须以小写字母或下划线开头，仅允许小写字母、数字、下划线和连字符，长度为 1-32 个字符",
		"MongoDB 安全安装版本必须是 8.0.38 或 9.0.8",
		"MySQL 密码必须为 12-128 个字符，仅允许字母、数字及 _ @ % + = : , . ! # ? -",
		"数据库密码必须为 12-128 个字符，仅允许字母、数字及 _ @ % + = : , . ! # ? -",
		"MySQL 绑定地址必须是合法 IPv4 或 IPv6 地址",
		"MySQL 运行账号格式无效，仅允许小写字母、数字、下划线和连字符，长度为 1-32 个字符",
		"MySQL 运行用户组格式无效，仅允许小写字母、数字、下划线和连字符，长度为 1-32 个字符":
		return message
	}
	if strings.HasPrefix(message, "MySQL 版本 ") ||
		strings.HasPrefix(message, "当前主机没有可用的 MySQL ") {
		return message
	}
	if strings.HasPrefix(message, "mariadb 版本 ") {
		return "MariaDB " + strings.TrimPrefix(message, "mariadb ")
	}
	if strings.HasPrefix(message, "当前主机没有可用的 mariadb ") {
		version := strings.TrimSuffix(
			strings.TrimPrefix(message, "当前主机没有可用的 mariadb "),
			" 安装制品，请刷新软件目录后重试",
		)
		return fmt.Sprintf("当前主机没有可用的 MariaDB %s 安装制品，请从软件列表选择可安装版本后重试", version)
	}
	if strings.HasPrefix(message, "PHP 版本线 ") && strings.HasSuffix(message, " 尚未由 Center 发布") {
		return message
	}

	if strings.HasPrefix(message, "component parameter ") {
		const prefix = "component parameter "
		parts := strings.SplitN(strings.TrimPrefix(message, prefix), " ", 2)
		if len(parts) == 2 && strings.TrimSpace(parts[0]) != "" {
			parameter := parts[0]
			switch parts[1] {
			case "is required":
				return fmt.Sprintf("安装参数 %s 未填写，请补充该参数后重试", parameter)
			case "must be an integer":
				return fmt.Sprintf("安装参数 %s 必须是整数，请修正后重试", parameter)
			case "must be a valid port":
				return fmt.Sprintf("安装参数 %s 必须是 1 到 65535 之间的有效端口，请修正后重试", parameter)
			case "must be true or false":
				return fmt.Sprintf("安装参数 %s 必须是 true 或 false，请修正后重试", parameter)
			case "must be a normalized absolute path":
				return fmt.Sprintf("安装参数 %s 必须是规范化的绝对路径（以 / 开头且不包含 ..），请修正后重试", parameter)
			case "contains invalid data":
				return fmt.Sprintf("安装参数 %s 包含不允许的内容，请修正后重试", parameter)
			case "is reserved":
				return fmt.Sprintf("安装参数 %s 使用了保留名称，请刷新组件安装包后重试", parameter)
			default:
				if strings.HasPrefix(parts[1], "has unsupported type ") {
					return fmt.Sprintf("安装参数 %s 使用了不支持的类型，请刷新组件安装参数定义后重试", parameter)
				}
			}
		}
	}

	if field == "parameters" {
		return "组件安装参数无效，请检查字段类型、格式和取值范围后重试"
	}
	if field != "" {
		return fmt.Sprintf("安装参数 %s 无效，请检查字段类型、格式和取值范围后重试", field)
	}
	return "安装参数无效，请检查字段类型、格式和取值范围后重试"
}

// PhpMyAdminWebRouteCode identifies the server-owned route preflight failures
// that callers can handle without exposing configuration paths.
func (e *InstallParameterError) PhpMyAdminWebRouteCode() string {
	if e == nil || e.Field != "web-server" {
		return ""
	}
	switch e.Message {
	case "PHPMA_WEB_SERVER_NOT_FOUND", "PHPMA_WEB_SERVER_AMBIGUOUS_OR_UNMANAGED", "PHPMA_DOCUMENT_ROOT_UNAVAILABLE":
		return e.Message
	default:
		return ""
	}
}

func (e *InstallParameterError) InstallationMessageForLocale(locale string) string {
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(locale)), "en") {
		if e.resourceMessageEN != "" {
			return e.resourceMessageEN
		}
		switch strings.TrimSpace(e.Message) {
		case "Redis password must contain 8-128 characters":
			return "Redis password must contain 8-128 characters. Update the password and retry."
		case "Redis password contains unsupported characters":
			return "Redis password may contain only English letters, digits and _ @ % + = : , . ! # ? -. Spaces, quotes, backslashes and other symbols are not supported."
		case "Redis password is required for a non-default user":
			return "A password is required when the Redis login user is not default."
		case mongoDBPasswordRequiredMessage:
			return "Enter the MongoDB admin password."
		case mongoDBPasswordLengthMessage:
			return "The MongoDB admin password must be 12–128 bytes."
		case mongoDBPasswordContentMessage:
			return "The MongoDB admin password cannot contain line breaks, carriage returns, or NUL characters."
		case openSearchPasswordRequiredMessage:
			return "Enter the initial OpenSearch admin password."
		case openSearchPasswordLengthMessage:
			return "The OpenSearch admin password must be 12–128 characters."
		case openSearchPasswordContentMessage:
			return "The OpenSearch admin password may contain only English letters, digits, and _ @ % + = : , . ! # ? -."
		case openSearchPasswordStrengthMessage:
			return "The OpenSearch admin password must include an uppercase letter, a lowercase letter, a digit, and an allowed symbol."
		case "数据库密码必须为 12-128 个字符，仅允许字母、数字及 _ @ % + = : , . ! # ? -":
			return "The database password must be 12–128 characters and may contain only English letters, digits, and _ @ % + = : , . ! # ? -."
		case "PHPMA_PHP_MISSING":
			return "PHP is not installed. Install PHP before installing or upgrading phpMyAdmin."
		case "PHPMA_PHP_RUNTIME_UNAVAILABLE":
			return "PHP cannot report its runtime version. Check the PHP runtime before retrying."
		case "PHPMA_PHP_VERSION_UNSUPPORTED":
			return "The installed PHP version is incompatible with the selected phpMyAdmin version."
		case "Apache installation directory is fixed":
			return "Apache installs to /usr/local/apache. Use the default installation directory."
		case "Apache website root is fixed":
			return "Apache uses /data/wwwroot for managed websites. Use the default website root."
		case "Apache virtual host root is fixed":
			return "Apache uses /usr/local/one/vhost for managed virtual hosts. Use the default virtual host root."
		}
		switch e.PhpMyAdminWebRouteCode() {
		case "PHPMA_WEB_SERVER_NOT_FOUND":
			return "No active managed Web Server was found. Install and start a supported Web Server first."
		case "PHPMA_WEB_SERVER_AMBIGUOUS_OR_UNMANAGED":
			return "The active Web Server is ambiguous or unmanaged. Resolve the service conflict first."
		case "PHPMA_DOCUMENT_ROOT_UNAVAILABLE":
			return "The managed default site's document root could not be confirmed. Check its configuration and directory."
		}
	}
	return e.InstallationMessage()
}

func installPortUserMessage(message string) string {
	const inUseSuffix = " is already in use"
	const availabilitySuffix = " availability could not be confirmed"
	for _, item := range []struct {
		suffix  string
		message string
	}{
		{
			suffix:  inUseSuffix,
			message: "监听端口 %s 已被占用，请更换未占用的端口后重试",
		},
		{
			suffix:  availabilitySuffix,
			message: "无法确认监听端口 %s 是否可用，请检查端口状态后重试",
		},
	} {
		if !strings.HasPrefix(message, "port ") || !strings.HasSuffix(message, item.suffix) {
			continue
		}
		port := strings.TrimSuffix(strings.TrimPrefix(message, "port "), item.suffix)
		if _, err := strconv.Atoi(port); err != nil {
			return ""
		}
		return fmt.Sprintf(item.message, port)
	}
	return ""
}

// EffectiveInstallParameter describes the value that the installation
// pipeline will use after applying common and signed-manifest defaults.
// Sensitive values intentionally do not leave the backend.
type EffectiveInstallParameter struct {
	Key       string
	Value     string
	Sensitive bool
	Source    string
}

var (
	managedMySQLUsernamePattern         = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)
	managedMySQLDatabaseUsernamePattern = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)
	managedMySQLPasswordPattern         = regexp.MustCompile(`^[A-Za-z0-9_@%+=:,.!#?-]{12,128}$`)
	managedRedisPasswordPattern         = regexp.MustCompile(`^[A-Za-z0-9_@%+=:,.!#?-]+$`)
	managedOpenSearchPasswordPattern    = regexp.MustCompile(`^[A-Za-z0-9_@%+=:,.!#?-]{12,128}$`)
	uppercasePasswordPattern            = regexp.MustCompile(`[A-Z]`)
	lowercasePasswordPattern            = regexp.MustCompile(`[a-z]`)
	numericPasswordPattern              = regexp.MustCompile(`[0-9]`)
	symbolPasswordPattern               = regexp.MustCompile(`[_@%+=:,.!#?-]`)
	phpExactVersionPattern              = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)
	openRestyExactVersionPattern        = regexp.MustCompile(`^[0-9]+(?:\.[0-9]+){3}$`)
	phpVersionLinePattern               = regexp.MustCompile(`^[0-9]+\.[0-9]+\.x$`)
	adminerPublicPathPattern            = regexp.MustCompile(`^/[A-Za-z0-9][A-Za-z0-9._-]{0,63}/$`)
	adminerHostnamePattern              = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.-]{0,252}$`)
)

// resolveInstallParams resolves the same package and parameter set used by
// the installer, validates it without executing an action, and returns the
// populated script metadata so preview callers can report effective values.
func (installer *Installer) resolveInstallParams(ctx context.Context, params *input.InstallParams) (*script.ScriptInfo, error) {
	if params == nil {
		return nil, &InstallParameterError{Field: "install", Message: "installation parameters are required"}
	}
	nginxMigration := params.MigrateExistingNginx && (params.Key == "webserver" || params.Key == "nginx")
	tengineMigration := params.TengineMigration != nil && params.Key == "tengine"
	if !nginxMigration && !tengineMigration {
		if err := legacyoneinstack.ProtectInstallation(app.DB(), params.Key, params.Version, params.Parameters); err != nil {
			return nil, err
		}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := validateDockerHostInstallation(ctx, strings.ToLower(strings.TrimSpace(params.Key))); err != nil {
		return nil, err
	}

	flatVersion := strings.TrimSpace(params.Version)
	parameterVersion := installParameterValue(params.Parameters, "software-version", "version")
	flatPort := strings.TrimSpace(params.Port)
	parameterPort := installParameterValue(
		params.Parameters,
		"port",
		"nginx-port",
		"nginxPort",
		"openresty-port",
		"openrestyPort",
		"tengine-port",
		"caddy-port",
		"caddyPort",
		"mysql-port",
		"mysqlPort",
		"mariadb-port",
		"mariadbPort",
		"redis-port",
		"redisPort",
		"mongodb-port",
		"mongodbPort",
		"apache-port",
		"apachePort",
		"tomcat-port",
		"tomcatPort",
	)

	NormalizeInstallParams(params)
	if err := validateApacheInstallPaths(params); err != nil {
		return nil, err
	}
	if flatVersion != "" && parameterVersion != "" && flatVersion != parameterVersion {
		return nil, &InstallParameterError{
			Field:   "software-version",
			Message: "must match version when both fields are provided",
		}
	}
	if flatPort != "" && parameterPort != "" && flatPort != parameterPort {
		return nil, &InstallParameterError{
			Field:   "port",
			Message: "must match the port parameter when both fields are provided",
		}
	}
	if strings.TrimSpace(params.Key) == "" {
		return nil, &InstallParameterError{Field: "key", Message: "is required"}
	}
	if err := resolveFirewalldInstallParams(ctx, params); err != nil {
		return nil, err
	}
	if params.Version == "" {
		return nil, &InstallParameterError{Field: "version", Message: "is required"}
	}
	if err := ValidateManagedMySQLVersion(app.DB(), params.Key, params.Version); err != nil {
		return nil, err
	}
	if strings.EqualFold(strings.TrimSpace(params.Key), "php") {
		resolvedVersion, resolveErr := ResolvePHPVersionLine(app.DB(), params.Version)
		if resolveErr != nil {
			return nil, resolveErr
		}
		params.Version = resolvedVersion
		if err := resolvePHPInstallVersion(params); err != nil {
			return nil, err
		}
		if err := validatePHPParallelTarget(app.DB(), params.Version, params.Parameters); err != nil {
			return nil, err
		}
	}
	if params.Version == "" {
		return nil, &InstallParameterError{Field: "version", Message: "is required"}
	}
	if err := ValidateManagedMySQLInstallParams(params); err != nil {
		return nil, err
	}
	if err := validateMongoDBInstallParams(params); err != nil {
		return nil, err
	}
	if err := validateOpenSearchInstallParams(params); err != nil {
		return nil, err
	}
	if err := validateAdminerInstallParams(params); err != nil {
		return nil, err
	}
	if err := validateClosedLoopCatalogVersion(params); err != nil {
		return nil, err
	}
	if err := validatePHPBuildResources(ctx, params); err != nil {
		return nil, err
	}
	scriptInfo, err := installer.getInstallScriptForPreview(ctx, params, "install")
	if err != nil {
		return nil, err
	}
	if err := requireMigratedRedisPackage(scriptInfo.Name, scriptInfo.PackageVersion); err != nil {
		return nil, err
	}
	installer.setScriptParams(scriptInfo, params)
	if err := validateResourceFields(ctx, params, scriptInfo); err != nil {
		return nil, err
	}
	if err := preparePhpMyAdminWebRoute(ctx, scriptInfo); err != nil {
		return nil, err
	}
	if err := validatePhpMyAdminRuntimeForPreview(ctx, params, scriptInfo); err != nil {
		return nil, err
	}
	if err := validateResolvedMySQLRootPasswordReset(params.Key, scriptInfo); err != nil {
		return nil, err
	}
	if err := validateResolvedInstallPort(ctx, params, scriptInfo); err != nil {
		return nil, err
	}
	if err := script.ValidateParameters(scriptInfo); err != nil {
		return nil, scriptParameterError(err)
	}
	if err := validateResolvedRedisPassword(scriptInfo); err != nil {
		return nil, err
	}
	if err := validateComposeEngineDependency(ctx, params); err != nil {
		return nil, err
	}
	return scriptInfo, nil
}

// InstallDependencyError exposes safe dependency and host-resource failures,
// never stderr, internal paths, remote endpoints, or credentials from the host.
type InstallDependencyError struct {
	Code               string
	AvailableMemoryMiB uint64
	FreeSwapMiB        uint64
}

func (e *InstallDependencyError) Error() string     { return e.Code }
func (e *InstallDependencyError) ErrorCode() string { return e.Code }

func (e *InstallDependencyError) UserMessage(locale string) string {
	english := strings.HasPrefix(strings.ToLower(strings.TrimSpace(locale)), "en")
	switch e.Code {
	case dockerExternalInstallCode:
		if english {
			return "An existing Docker or Compose installation would be overwritten. Manage the current runtime from Containers, or migrate it explicitly before installing."
		}
		return "检测到已有 Docker 或 Compose，直接安装可能覆盖现有环境。请通过容器管理使用原有运行时，或先完成显式迁移。"
	case "HOST_RESOURCE_INSUFFICIENT":
		if english {
			return fmt.Sprintf("PHP installation requires at least 1536 MiB of available memory plus free swap. Currently available: %d MiB memory and %d MiB swap. Free memory or add swap, then preview again.", e.AvailableMemoryMiB, e.FreeSwapMiB)
		}
		return fmt.Sprintf("安装 PHP 需要可用内存与空闲 swap 合计至少 1536 MiB；当前可用内存 %d MiB，空闲 swap %d MiB。请释放内存或增加 swap 后重新预览。", e.AvailableMemoryMiB, e.FreeSwapMiB)
	case "HOST_RESOURCE_PROBE_FAILED":
		if english {
			return "Cannot determine available memory and free swap. Check that the host resource information is readable, then preview again."
		}
		return "无法确认主机可用内存和空闲 swap，请检查系统资源信息是否可读取后重新预览"
	case "DOCKER_ENGINE_MISSING":
		if english {
			return "Docker is not installed or is not in the Panel process PATH. Install Docker before installing Docker Compose."
		}
		return "未找到 Docker 命令，请先安装 Docker，并确认 docker 已加入面板进程的 PATH，再安装 Docker Compose"
	case "DOCKER_ENGINE_UNAVAILABLE":
		if english {
			return "Cannot connect to Docker. Start the Docker service and check the Panel user's Docker socket permissions before retrying."
		}
		return "无法连接 Docker，请先启动 Docker 服务，并检查面板运行用户的 Docker socket 访问权限后重试"
	case "DOCKER_ENGINE_VERSION_MISMATCH":
		if english {
			return "Docker Compose 5.8.1 requires the local Docker29.10.1 security SDK with qualified containerd, runc and static dependencies. Install or upgrade Docker before retrying."
		}
		return "Docker Compose5.8.1 需要本地 Docker29.10.1 安全SDK及合格的 containerd、runc 与静态依赖，请先安装或升级 Docker 后重试"
	default:
		if english {
			return "The Docker status check timed out or was canceled. Check the Docker service and retry."
		}
		return "Docker 状态检查超时或已取消，请检查 Docker 服务后重试"
	}
}

// Match the PHP component's check_build_memory contract (1572864 KiB).
// Preview and direct/confirmed installation share this read-only check before
// a task is created. The component still rechecks before installation/building
// because the host's available memory can change after preview.
func validatePHPBuildResources(ctx context.Context, params *input.InstallParams) error {
	if params == nil || !strings.EqualFold(strings.TrimSpace(params.Key), "php") {
		return nil
	}
	probeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	memory, err := mem.VirtualMemoryWithContext(probeCtx)
	if err != nil || memory == nil {
		return &InstallDependencyError{Code: "HOST_RESOURCE_PROBE_FAILED"}
	}
	swap, err := mem.SwapMemoryWithContext(probeCtx)
	if err != nil || swap == nil || probeCtx.Err() != nil {
		return &InstallDependencyError{Code: "HOST_RESOURCE_PROBE_FAILED"}
	}
	const minimumBytes = uint64(1536 * 1024 * 1024)
	if memory.Available < minimumBytes && swap.Free < minimumBytes-memory.Available {
		return &InstallDependencyError{
			Code:               "HOST_RESOURCE_INSUFFICIENT",
			AvailableMemoryMiB: memory.Available / (1024 * 1024),
			FreeSwapMiB:        swap.Free / (1024 * 1024),
		}
	}
	return nil
}

func validateComposeEngineDependency(ctx context.Context, params *input.InstallParams) error {
	if params == nil || !strings.EqualFold(strings.TrimSpace(params.Key), "docker-compose") {
		return nil
	}
	docker, err := exec.LookPath("docker")
	if err != nil {
		return &InstallDependencyError{Code: "DOCKER_ENGINE_MISSING"}
	}
	if params.Version == "5.8.1" {
		docker = "/usr/local/bin/docker"
	}
	config, err := os.MkdirTemp("", "oneinstack-docker-probe-")
	if err != nil {
		return &InstallDependencyError{Code: "DOCKER_ENGINE_UNAVAILABLE"}
	}
	defer os.RemoveAll(config)
	probeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	version, err := dockerDependencyProbe(probeCtx, docker, config, "version", "--format", "{{json .Server}}")
	if probeCtx.Err() != nil {
		return &InstallDependencyError{Code: "DOCKER_ENGINE_PROBE_TIMEOUT"}
	}
	if err != nil || len(version) == 0 {
		return &InstallDependencyError{Code: "DOCKER_ENGINE_UNAVAILABLE"}
	}
	if params.Version == "5.8.1" && !qualifiedComposeEngine(probeCtx, docker, config, version) {
		if probeCtx.Err() != nil {
			return &InstallDependencyError{Code: "DOCKER_ENGINE_PROBE_TIMEOUT"}
		}
		return &InstallDependencyError{Code: "DOCKER_ENGINE_VERSION_MISMATCH"}
	}
	// Preserve the historical version's dependency contract for its pinned path.
	if params.Version == "5.5.1" {
		var server struct{ Version string }
		if json.Unmarshal(version, &server) != nil || server.Version != "29.8.0" {
			return &InstallDependencyError{Code: "DOCKER_ENGINE_VERSION_MISMATCH"}
		}
	}
	return nil
}

// Match the component precheck's PHP candidate order without executing an
// installation action. The component precheck remains authoritative if the
// runtime changes after preview.
func validatePhpMyAdminRuntimeForPreview(ctx context.Context, params *input.InstallParams, info *script.ScriptInfo) error {
	if info == nil || info.Name != "phpmyadmin" || params == nil {
		return nil
	}
	stateRoot := strings.TrimSpace(info.Params["ONEINSTACK_COMPONENT_STATE"])
	if stateRoot == "" {
		stateRoot = defaultComponentStateRoot
	}
	candidates := make([]string, 0, 3)
	if data, err := os.ReadFile(filepath.Join(stateRoot, "php", "runtime-params")); err == nil {
		for _, line := range strings.Split(string(data), "\n") {
			if !strings.HasPrefix(line, "install-dir=") {
				continue
			}
			installDir := strings.TrimSpace(strings.TrimPrefix(line, "install-dir="))
			if filepath.IsAbs(installDir) && filepath.Clean(installDir) == installDir {
				candidates = append(candidates, filepath.Join(installDir, "bin", "php"))
			}
			break
		}
	}
	candidates = append(candidates, "/usr/local/php/bin/php", "/usr/bin/php")
	for _, candidate := range candidates {
		stat, err := os.Stat(candidate)
		if err != nil || !stat.Mode().IsRegular() || stat.Mode().Perm()&0111 == 0 {
			continue
		}
		probeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		output, err := exec.CommandContext(probeCtx, candidate, "-r", "echo PHP_VERSION;").Output()
		cancel()
		if err != nil || strings.TrimSpace(string(output)) == "" {
			return &InstallParameterError{Field: "php", Message: "PHPMA_PHP_RUNTIME_UNAVAILABLE"}
		}
		version := strings.TrimSpace(string(output))
		parts := strings.Split(version, ".")
		if len(parts) < 2 {
			return &InstallParameterError{Field: "php", Message: "PHPMA_PHP_RUNTIME_UNAVAILABLE"}
		}
		major, majorErr := strconv.Atoi(parts[0])
		minor, minorErr := strconv.Atoi(parts[1])
		if majorErr != nil || minorErr != nil {
			return &InstallParameterError{Field: "php", Message: "PHPMA_PHP_RUNTIME_UNAVAILABLE"}
		}
		supported := false
		switch params.Version {
		case "4.4.15.10":
			supported = major == 5 && minor >= 3 && minor <= 6 || major == 7 && minor == 0
		case "5.2.3":
			supported = major == 7 && minor >= 2 && minor <= 4 || major == 8 && minor <= 5
		default:
			return nil // The signed component manifest validates its own versions.
		}
		if !supported {
			return &InstallParameterError{Field: "php", Message: "PHPMA_PHP_VERSION_UNSUPPORTED"}
		}
		return nil
	}
	return &InstallParameterError{Field: "php", Message: "PHPMA_PHP_MISSING"}
}

func validateApacheInstallPaths(params *input.InstallParams) error {
	if params == nil || !strings.EqualFold(strings.TrimSpace(params.Key), "apache") {
		return nil
	}
	for _, item := range []struct {
		field, expected, message string
		aliases                  []string
	}{
		{"install-dir", "/usr/local/apache", "Apache installation directory is fixed", []string{"install-dir", "apache-install-dir"}},
		{"web-root", "/data/wwwroot", "Apache website root is fixed", []string{"web-root", "apache-web-root"}},
		{"web-vhost-root", "/usr/local/one/vhost", "Apache virtual host root is fixed", []string{"web-vhost-root", "apache-vhost-root"}},
	} {
		for key, value := range params.Parameters {
			for _, alias := range item.aliases {
				if compactInstallParameterName(key) == compactInstallParameterName(alias) &&
					strings.TrimSpace(value) != "" && strings.TrimSpace(value) != item.expected {
					return &InstallParameterError{Field: item.field, Message: item.message}
				}
			}
		}
	}
	return nil
}

func scriptParameterError(err error) *InstallParameterError {
	message := strings.TrimSpace(err.Error())
	field := "parameters"
	const prefix = "component parameter "
	if strings.HasPrefix(message, prefix) {
		remaining := strings.TrimPrefix(message, prefix)
		if separator := strings.IndexByte(remaining, ' '); separator > 0 {
			field = strings.TrimSpace(remaining[:separator])
		}
	}
	return &InstallParameterError{Field: field, Message: message}
}

// Match the Redis component's precheck using the final environment values,
// including manifest defaults and both flat and catalog parameter aliases.
func validateResolvedRedisPassword(scriptInfo *script.ScriptInfo) error {
	if scriptInfo == nil || scriptInfo.Name != "redis" {
		return nil
	}
	password := scriptInfo.Params["REDIS_PASSWORD"]
	username := scriptInfo.Params["REDIS_USERNAME"]
	if password == "" {
		if username != "" && username != "default" {
			return &InstallParameterError{Field: "redis-password", Message: "Redis password is required for a non-default user"}
		}
		return nil
	}
	if len(password) < 8 || len(password) > 128 {
		return &InstallParameterError{Field: "redis-password", Message: "Redis password must contain 8-128 characters"}
	}
	if !managedRedisPasswordPattern.MatchString(password) {
		return &InstallParameterError{Field: "redis-password", Message: "Redis password contains unsupported characters"}
	}
	return nil
}

func validateMongoDBInstallParams(params *input.InstallParams) error {
	if params == nil || !strings.EqualFold(strings.TrimSpace(params.Key), "mongodb") {
		return nil
	}
	if params.Version != "8.0.17" && params.Version != "8.0.32" && params.Version != "8.0.38" && params.Version != "9.0.8" {
		return &InstallParameterError{Field: "version", Message: "MongoDB 安全安装版本必须是 8.0.38 或 9.0.8"}
	}
	if params.Pwd == "" {
		return &InstallParameterError{Field: "mongodb-admin-password", Message: mongoDBPasswordRequiredMessage}
	}
	if len(params.Pwd) < 12 || len(params.Pwd) > 128 {
		return &InstallParameterError{Field: "mongodb-admin-password", Message: mongoDBPasswordLengthMessage}
	}
	if strings.ContainsAny(params.Pwd, "\x00\r\n") {
		return &InstallParameterError{Field: "mongodb-admin-password", Message: mongoDBPasswordContentMessage}
	}
	username := strings.TrimSpace(params.Username)
	if username == "" {
		username = installParameterValue(params.Parameters, "mongodb-admin-username", "mongodbAdminUsername")
	}
	if !mongodbUsernamePattern.MatchString(username) {
		return &InstallParameterError{Field: "mongodb-admin-username", Message: "MongoDB 管理员用户名格式无效"}
	}
	bindIP := installParameterValue(params.Parameters, "mongodb-bind-ip", "mongodbBindIp")
	if bindIP == "" {
		bindIP = "127.0.0.1"
	}
	if strings.ContainsAny(bindIP, " \t\r\n") {
		return &InstallParameterError{Field: "mongodb-bind-ip", Message: "MongoDB 绑定地址不能包含空白或换行"}
	}
	if err := validateMongoDBBindIP(bindIP); err != nil {
		return &InstallParameterError{Field: "mongodb-bind-ip", Message: err.Error()}
	}
	for _, key := range []string{"run-user", "run-group"} {
		value := installParameterValue(params.Parameters, key)
		if value != "" && !systemAccountPattern.MatchString(value) {
			return &InstallParameterError{Field: key, Message: "MongoDB 运行账号或组格式无效"}
		}
	}
	return nil
}

func validateOpenSearchInstallParams(params *input.InstallParams) error {
	if params == nil || !strings.EqualFold(strings.TrimSpace(params.Key), "opensearch") {
		return nil
	}
	if strings.TrimSpace(params.Version) != "3.7.0" {
		return &InstallParameterError{Field: "version", Message: "OpenSearch 版本必须选择 Center 发布的精确版本 3.7.0"}
	}
	password := params.Pwd
	if password == "" {
		password = installParameterValue(params.Parameters, "opensearch-initial-admin-password")
	}
	if password == "" {
		return &InstallParameterError{Field: "opensearch-initial-admin-password", Message: openSearchPasswordRequiredMessage}
	}
	if len(password) < 12 || len(password) > 128 {
		return &InstallParameterError{Field: "opensearch-initial-admin-password", Message: openSearchPasswordLengthMessage}
	}
	if !managedOpenSearchPasswordPattern.MatchString(password) {
		return &InstallParameterError{Field: "opensearch-initial-admin-password", Message: openSearchPasswordContentMessage}
	}
	if !uppercasePasswordPattern.MatchString(password) ||
		!lowercasePasswordPattern.MatchString(password) ||
		!numericPasswordPattern.MatchString(password) ||
		!symbolPasswordPattern.MatchString(password) {
		return &InstallParameterError{Field: "opensearch-initial-admin-password", Message: openSearchPasswordStrengthMessage}
	}
	return nil
}

func validateAdminerInstallParams(params *input.InstallParams) error {
	if params == nil || !strings.EqualFold(strings.TrimSpace(params.Key), "adminer") {
		return nil
	}
	if err := ValidateInstallationSecurity("adminer", params.Version); err != nil {
		return err
	}
	values := map[string]string{
		"publicPath":   installParameterValue(params.Parameters, "adminer-public-path", "adminerPublicPath"),
		"accessPolicy": installParameterValue(params.Parameters, "adminer-access-policy", "adminerAccessPolicy"),
		"allowedCidrs": installParameterValue(params.Parameters, "adminer-allowed-cidrs", "adminerAllowedCidrs"),
		"defaultDriver": installParameterValue(
			params.Parameters, "adminer-default-driver", "adminerDefaultDriver",
		),
		"defaultServer": installParameterValue(params.Parameters, "adminer-default-server", "adminerDefaultServer"),
	}
	if values["publicPath"] == "" {
		values["publicPath"] = "/adminer/"
	}
	if values["accessPolicy"] == "" {
		values["accessPolicy"] = "public"
	}
	if values["defaultDriver"] == "" {
		values["defaultDriver"] = "mysql"
	}
	if values["defaultServer"] == "" {
		values["defaultServer"] = "127.0.0.1"
	}
	if err := validateAdminerConfigurationValues(values); err != nil {
		field := "parameters"
		switch {
		case strings.Contains(err.Error(), "publicPath"):
			field = "adminer-public-path"
		case strings.Contains(err.Error(), "accessPolicy"):
			field = "adminer-access-policy"
		case strings.Contains(err.Error(), "allowedCidrs"):
			field = "adminer-allowed-cidrs"
		case strings.Contains(err.Error(), "defaultDriver"):
			field = "adminer-default-driver"
		case strings.Contains(err.Error(), "defaultServer"):
			field = "adminer-default-server"
		}
		return &InstallParameterError{Field: field, Message: err.Error()}
	}
	return nil
}

func validateAdminerConfigurationValues(values map[string]string) error {
	if err := validateAdminerPublicPath(strings.TrimSpace(values["publicPath"])); err != nil {
		return err
	}
	policy := strings.TrimSpace(values["accessPolicy"])
	if policy != "public" && policy != "local" && policy != "allowlist" {
		return errors.New("Adminer accessPolicy must be public, local, or allowlist")
	}
	cidrs := strings.TrimSpace(values["allowedCidrs"])
	if policy == "allowlist" && cidrs == "" {
		return errors.New("Adminer allowedCidrs is required when accessPolicy is allowlist")
	}
	if err := validateAdminerCIDRs(cidrs); err != nil {
		return err
	}
	driver := strings.TrimSpace(values["defaultDriver"])
	if driver != "mysql" && driver != "pgsql" {
		return errors.New("Adminer defaultDriver must be mysql or pgsql")
	}
	if err := validateAdminerDefaultServer(strings.TrimSpace(values["defaultServer"])); err != nil {
		return err
	}
	return nil
}

func validateAdminerPublicPath(value string) error {
	if !adminerPublicPathPattern.MatchString(value) {
		return errors.New("Adminer publicPath must be one safe URL segment such as /adminer/")
	}
	return nil
}

func validateAdminerCIDRs(value string) error {
	if value == "" {
		return nil
	}
	parts := strings.Split(value, ",")
	if len(parts) > 64 {
		return errors.New("Adminer allowedCidrs must contain at most 64 IPv4/IPv6 CIDRs")
	}
	for _, raw := range parts {
		item := strings.TrimSpace(raw)
		if item == "" || item != raw {
			return errors.New("Adminer allowedCidrs contains an empty item or surrounding whitespace")
		}
		if _, _, err := net.ParseCIDR(item); err != nil {
			return errors.New("Adminer allowedCidrs contains an invalid IPv4/IPv6 CIDR")
		}
	}
	return nil
}

func validateAdminerDefaultServer(value string) error {
	if value == "" || len(value) > 255 || strings.ContainsAny(value, "\x00\r\n\t @/?#") ||
		strings.Contains(value, "://") {
		return errors.New("Adminer defaultServer must be a host or IP with an optional port; credentials and URLs are forbidden")
	}
	if strings.HasPrefix(value, "[") {
		if strings.HasSuffix(value, "]") && net.ParseIP(strings.TrimSuffix(strings.TrimPrefix(value, "["), "]")) != nil {
			return nil
		}
		parsedHost, port, err := net.SplitHostPort(value)
		if err != nil || net.ParseIP(parsedHost) == nil || !validAdminerPort(port) {
			return errors.New("Adminer defaultServer contains an invalid IPv6 address or port")
		}
		return nil
	}
	if net.ParseIP(value) != nil {
		return nil
	}
	if strings.Count(value, ":") == 1 {
		parsedHost, port, err := net.SplitHostPort(value)
		if err != nil || !validAdminerHost(parsedHost) || !validAdminerPort(port) {
			return errors.New("Adminer defaultServer contains an invalid host or port")
		}
		return nil
	}
	if strings.Contains(value, ":") {
		return errors.New("Adminer defaultServer contains an invalid IPv6 address")
	}
	host := strings.TrimSuffix(value, ".")
	if strings.Trim(host, "0123456789.") == "" {
		return errors.New("Adminer defaultServer contains an invalid IP address")
	}
	if !validAdminerHost(host) {
		return errors.New("Adminer defaultServer contains an invalid hostname")
	}
	return nil
}

func validAdminerHost(value string) bool {
	return adminerHostnamePattern.MatchString(value) && !strings.Contains(value, "..") &&
		!strings.HasPrefix(value, ".") && !strings.HasSuffix(value, ".")
}

func validAdminerPort(value string) bool {
	port, err := strconv.Atoi(value)
	return err == nil && port >= 1 && port <= 65535
}

// ValidateManagedMySQLVersion keeps the MySQL installation contract aligned
// with the Panel application list. The version line remains available to the
// signed component manifest, but it is never accepted as a user-facing
// installation version.
func ValidateManagedMySQLVersion(db *gorm.DB, key, version string) error {
	if !isManagedMySQLInstallKey(key) {
		return nil
	}
	version = strings.TrimSpace(version)
	if !mysqlInstallationVersionAllowed(version) {
		return &InstallParameterError{Field: "version", Message: mysqlVersionSelectionMessage}
	}
	if db == nil {
		return nil
	}
	var row models.Software
	result := db.Where(
		"(`key` = ? OR component = ?) AND version = ?",
		"db", "mysql", version,
	).Order("catalog_managed DESC, catalog_visible DESC, id DESC").First(&row)
	if errors.Is(result.Error, gorm.ErrRecordNotFound) {
		return &InstallParameterError{
			Field:   "version",
			Message: fmt.Sprintf("MySQL 版本 %s 尚未由 Center 发布，请刷新软件目录后重试", version),
		}
	}
	if result.Error != nil {
		return fmt.Errorf("read MySQL catalog entry: %w", result.Error)
	}
	if row.CatalogManaged && (!row.CatalogVisible || !row.Installable) {
		return &InstallParameterError{
			Field:   "version",
			Message: fmt.Sprintf("MySQL 版本 %s 当前不可安装，请刷新软件目录后重试", version),
		}
	}
	if row.CatalogManaged && strings.TrimSpace(row.LatestPackageVersion) == "" {
		return &InstallParameterError{
			Field:   "version",
			Message: fmt.Sprintf("当前主机没有可用的 MySQL %s 安装制品，请刷新软件目录后重试", version),
		}
	}
	return nil
}

// resolvePHPInstallVersion validates the exact PHP patch shape after a
// catalog version line has been resolved. The published Center component
// version line is the source of truth for whether this patch is allowed;
// package resolution performs that line check before the task is queued.
func resolvePHPInstallVersion(params *input.InstallParams) error {
	if params == nil || !strings.EqualFold(strings.TrimSpace(params.Key), "php") {
		return nil
	}
	requested := strings.TrimSpace(params.Version)
	if !phpExactVersionPattern.MatchString(requested) {
		return &InstallParameterError{Field: "version", Message: "PHP 版本必须是 x.y.z 精确版本，并且属于 Center 已发布的版本"}
	}
	return ValidatePHPInstallationVersion(requested)
}

func phpVersionLineForExact(version string) string {
	version = strings.TrimSpace(version)
	if !phpExactVersionPattern.MatchString(version) {
		return ""
	}
	parts := strings.Split(version, ".")
	return strings.Join(parts[:2], ".")
}

// ResolvePHPVersionLine resolves a PHP version line using the synced Center
// catalog, with the signed component's current release policy as the offline
// fallback. It is called before durable task creation so task fields never
// retain an unresolved version line.
func ResolvePHPVersionLine(db *gorm.DB, version string) (string, error) {
	version = strings.TrimSpace(version)
	if !phpVersionLinePattern.MatchString(version) {
		return version, nil
	}
	if db != nil {
		var row models.Software
		result := db.Where(
			"`key` = ? AND version_line = ? AND catalog_managed = ? AND catalog_visible = ? AND installable = ?",
			"php", version, true, true, true,
		).Order("recommended DESC, version_order ASC, id ASC").First(&row)
		if result.Error == nil && strings.TrimSpace(row.Version) != "" {
			if err := ValidatePHPInstallationVersion(row.Version); err != nil {
				return "", err
			}
			return strings.TrimSpace(row.Version), nil
		}
		if result.Error != nil && !errors.Is(result.Error, gorm.ErrRecordNotFound) {
			return "", fmt.Errorf("read PHP version line from Center catalog: %w", result.Error)
		}
	}
	resolved := map[string]string{
		"8.2.x": "8.2.36",
		"8.3.x": "8.3.37",
		"8.4.x": "8.4.28",
		"8.5.x": "8.5.13",
	}[version]
	if resolved == "" {
		return "", &PHPSecurityUpdateError{Version: version}
	}
	return resolved, nil
}

// validateClosedLoopCatalogVersion prevents a catalog-managed component from
// falling back to a legacy script or a version line after the request has
// entered the task pipeline. The catalog row is also the Panel-side proof that
// Center has published a package identity for this exact runtime version.
func validateClosedLoopCatalogVersion(params *input.InstallParams) error {
	if params == nil {
		return nil
	}
	key := strings.ToLower(strings.TrimSpace(params.Key))
	catalogKey, catalogComponent, ok := closedLoopCatalogIdentity(key)
	if !ok || key == "firewalld" {
		// Firewalld is host-runtime-versioned. Its exact version is resolved by
		// the host probe and pinned to the Center component package separately.
		return nil
	}
	version := strings.TrimSpace(params.Version)
	versionPattern := phpExactVersionPattern
	versionShape := "x.y.z"
	if key == "openresty" {
		versionPattern = openRestyExactVersionPattern
		versionShape = "x.y.z.w"
	} else if key == "minio" {
		versionPattern = minioReleasePattern
		versionShape = "RELEASE.YYYY-MM-DDThh-mm-ssZ"
	}
	if isManagedMySQLInstallKey(key) {
		if !mysqlInstallationVersionAllowed(version) {
			return &InstallParameterError{Field: "version", Message: mysqlVersionSelectionMessage}
		}
	} else if !versionPattern.MatchString(version) {
		return &InstallParameterError{Field: "version", Message: fmt.Sprintf("版本必须是 %s 精确版本，并且属于 Center 已发布的可安装版本", versionShape)}
	}
	db := app.DB()
	if db == nil {
		return nil
	}
	var row models.Software
	query := db.Where("catalog_managed = ? AND catalog_visible = ? AND installable = ? AND version = ?", true, true, true, version)
	if catalogComponent != "" {
		query = query.Where("(`key` = ? OR component = ?)", catalogKey, catalogComponent)
	} else {
		query = query.Where("`key` = ?", catalogKey)
	}
	result := query.Order("recommended DESC, version_order ASC, id ASC").First(&row)
	if errors.Is(result.Error, gorm.ErrRecordNotFound) {
		return &InstallParameterError{
			Field:   "version",
			Message: fmt.Sprintf("%s 版本 %s 尚未由 Center 发布可安装制品，请刷新软件目录后重试", key, version),
		}
	}
	if result.Error != nil {
		return fmt.Errorf("read %s catalog entry: %w", key, result.Error)
	}
	if strings.TrimSpace(row.LatestPackageVersion) == "" {
		return &InstallParameterError{
			Field:   "version",
			Message: fmt.Sprintf("当前主机没有可用的 %s %s 安装制品，请刷新软件目录后重试", key, version),
		}
	}
	return nil
}

func closedLoopCatalogIdentity(key string) (catalogKey, catalogComponent string, ok bool) {
	switch strings.ToLower(strings.TrimSpace(key)) {
	case "db", "mysql":
		return "db", "mysql", true
	case "mariadb":
		return "mariadb", "mariadb", true
	case "mongodb":
		return "mongodb", "mongodb", true
	case "minio":
		return "minio", "minio", true
	case "opensearch":
		return "opensearch", "opensearch", true
	case "webserver", "nginx":
		return "webserver", "nginx", true
	case "tengine":
		return "tengine", "tengine", true
	case "openresty":
		return "openresty", "openresty", true
	case "caddy":
		return "caddy", "caddy", true
	case "apache":
		return "apache", "apache", true
	case "php":
		return "php", "php", true
	case "firewalld":
		return "firewalld", "firewalld", true
	default:
		return "", "", false
	}
}

// validateResolvedInstallPort validates a port only when the resolved
// component declares a port parameter or the caller supplied one explicitly.
// Legacy scripts have no manifest metadata and many of them do not listen on
// a TCP port, so a missing port must remain valid for that compatibility path.
func validateResolvedInstallPort(ctx context.Context, params *input.InstallParams, scriptInfo *script.ScriptInfo) error {
	// PHP-FPM is configured through its Unix socket in the managed PHP
	// component. Ignore an accidental legacy/default TCP port from a generic
	// manifest unless the caller explicitly supplied a port for PHP.
	if params != nil && strings.EqualFold(strings.TrimSpace(params.Key), "php") &&
		!explicitPHPInstallPort(params) {
		return nil
	}
	port := ""
	portDeclared := false
	portRequired := false
	if scriptInfo != nil {
		for _, spec := range scriptInfo.ParameterSpecs {
			if !strings.EqualFold(strings.TrimSpace(spec.Type), "port") {
				continue
			}
			portDeclared = true
			portRequired = spec.Required
			envName := installParameterEnvironmentName(spec)
			port = strings.TrimSpace(scriptInfo.Params[envName])
			break
		}
	}
	if params != nil && strings.TrimSpace(params.Port) != "" {
		port = strings.TrimSpace(params.Port)
		portDeclared = true
	}
	if port == "" {
		if portRequired {
			return &InstallParameterError{Field: "port", Message: "is required"}
		}
		return nil
	}
	if !portDeclared {
		return nil
	}
	portNumber, err := strconv.Atoi(port)
	if err != nil || portNumber < 1 || portNumber > 65535 {
		return &InstallParameterError{Field: "port", Message: "must be a valid port between 1 and 65535"}
	}
	// An upgrade/reinstall may explicitly submit the existing managed Tomcat
	// port again. That listener is expected and must not block the task before
	// the component can stop and restart its own service.
	if managedTomcatInstallPort(params, port) {
		return nil
	}
	// A component precheck remains authoritative for other components. Tomcat
	// is also checked here so the Panel can reject an occupied port before a
	// durable task is created; the host-side precheck remains the final guard.
	if scriptInfo != nil && strings.TrimSpace(scriptInfo.PrecheckPath) != "" &&
		(params == nil || !strings.EqualFold(strings.TrimSpace(params.Key), "tomcat")) {
		return nil
	}
	return validatePortAvailable(ctx, portNumber)
}

func managedTomcatInstallPort(params *input.InstallParams, requestedPort string) bool {
	if params == nil || !strings.EqualFold(strings.TrimSpace(params.Key), "tomcat") ||
		strings.TrimSpace(requestedPort) == "" {
		return false
	}
	row, err := installedSoftwareRow(params.Key, "tomcat")
	if err != nil {
		return false
	}
	managedPort := strings.TrimSpace(row.HttpPort)
	if managedPort == "" && strings.TrimSpace(row.RuntimeParamsJSON) != "" {
		var runtime map[string]string
		if json.Unmarshal([]byte(row.RuntimeParamsJSON), &runtime) == nil {
			managedPort = installParameterValue(runtime, "port", "tomcat-port", "tomcatPort")
		}
	}
	return managedPort != "" && managedPort == strings.TrimSpace(requestedPort)
}

func explicitPHPInstallPort(params *input.InstallParams) bool {
	if params == nil {
		return false
	}
	if strings.TrimSpace(params.Port) != "" {
		return true
	}
	return strings.TrimSpace(installParameterValue(params.Parameters, "port")) != ""
}

// ValidateInstallParams resolves the component package and validates its
// manifest parameters without executing any component action. Version is a
// common install input; port validation follows the resolved package's
// declaration while preserving legacy scripts without manifest metadata.
func (installer *Installer) ValidateInstallParams(ctx context.Context, params *input.InstallParams) error {
	_, err := installer.resolveInstallParams(ctx, params)
	return err
}

// PreviewInstallationParams validates an installation request and returns the
// effective values used by the installer. Values from the signed package
// manifest are included after default resolution. Password values are marked
// sensitive and are never returned.
func PreviewInstallationParams(ctx context.Context, params *input.InstallParams) ([]EffectiveInstallParameter, error) {
	values, _, err := PreviewInstallationPackage(ctx, params)
	return values, err
}

// PreviewInstallationPackage validates the installation and returns the
// immutable package identity that must be embedded in the operation preview.
// Catalog-managed installations retain the package identity selected by the
// preview, including a verified bundled package during a Center outage.
func PreviewInstallationPackage(ctx context.Context, params *input.InstallParams) ([]EffectiveInstallParameter, scriptregistry.PackagePin, error) {
	provided := installParameterPresence(params)
	installer := NewInstaller()
	scriptInfo, err := installer.resolveInstallParams(ctx, params)
	if err != nil {
		return nil, scriptregistry.PackagePin{}, err
	}

	values := make([]EffectiveInstallParameter, 0, len(scriptInfo.ParameterSpecs)+4)
	seen := make(map[string]struct{}, len(scriptInfo.ParameterSpecs)+4)
	appendValue := func(key, value, source string, sensitive bool) {
		key = strings.TrimSpace(key)
		if key == "" || strings.TrimSpace(value) == "" && !sensitive {
			return
		}
		if _, exists := seen[key]; exists {
			return
		}
		seen[key] = struct{}{}
		if sensitive {
			value = ""
		}
		values = append(values, EffectiveInstallParameter{
			Key:       key,
			Value:     value,
			Sensitive: sensitive,
			Source:    source,
		})
	}

	appendValue("key", params.Key, "request", false)
	versionSource := "request"
	if !installParameterWasProvided(provided, "version") && !installParameterWasProvided(provided, "software-version") {
		versionSource = "server_resolved"
	}
	appendValue("version", params.Version, versionSource, false)
	portSource := "request"
	if installParameterWasRestored(params, "port") {
		portSource = "previous_install"
	} else if !installParameterWasProvided(provided, "port") {
		portSource = "server_default"
	}
	appendValue("port", params.Port, portSource, false)
	usernameSource := "request"
	if installParameterWasRestored(params, "username") {
		usernameSource = "previous_install"
	} else if !installParameterWasProvided(provided, "username") {
		usernameSource = "server_default"
	}
	appendValue("username", params.Username, usernameSource, false)

	for _, spec := range scriptInfo.ParameterSpecs {
		if serverOwnedInstallParameterForComponent(params.Key, spec.Name) {
			continue
		}
		envName := installParameterEnvironmentName(spec)
		value := strings.TrimSpace(scriptInfo.Params[envName])
		sensitive := spec.Secret || strings.EqualFold(strings.TrimSpace(spec.Type), "password")
		if value == "" {
			if sensitive && isDatabaseInstallKey(params.Key) && isPasswordParameter(spec.Name) && strings.TrimSpace(params.Pwd) == "" {
				appendValue(spec.Name, "", "server_resolved", true)
			}
			continue
		}
		source := "derived"
		if isManagedMySQLInstallKey(params.Key) &&
			(spec.Name == "reset-existing-root-password" || spec.Name == "reset-existing-root-password-confirm") &&
			!explicitMySQLRootResetParameter(params.ExplicitParameters, spec.Name) {
			source = "server_default"
		} else if installParameterWasRestored(params, spec.Name) {
			source = "previous_install"
		} else if installParameterWasProvided(provided, spec.Name) {
			source = "request"
		} else if strings.TrimSpace(spec.Default) != "" {
			source = "manifest_default"
		}
		if strings.EqualFold(params.Key, "firewalld") && spec.Name == "software-version" && versionSource == "server_resolved" {
			source = versionSource
		}
		appendValue(spec.Name, value, source, sensitive)
	}
	// Server-owned paths are not editable, but a preview must still show the
	// paths that the verified component package will write.
	if strings.EqualFold(params.Key, "caddy") {
		appendValue("install-dir", scriptInfo.Params["INSTALL_DIR"], "manifest_default", false)
	}
	if strings.EqualFold(params.Key, "phpmyadmin") {
		appendValue("install-dir", "/data/wwwroot/phpMyAdmin", "component_contract", false)
		appendValue("web-document-root", scriptInfo.Params["ONEINSTACK_WEB_DOCUMENT_ROOT"], "runtime_probe", false)
	}
	if strings.EqualFold(params.Key, "adminer") || strings.EqualFold(params.Key, "caddy") || strings.EqualFold(params.Key, "firewalld") || strings.EqualFold(params.Key, "phpmyadmin") {
		appendValue("component-state-dir", scriptInfo.Params["ONEINSTACK_COMPONENT_STATE"], "manifest_default", false)
	}
	var pin scriptregistry.PackagePin
	if scriptInfo.PackagePin != nil {
		pin = *scriptInfo.PackagePin
	}
	if pin.PackageSource == "bundled" {
		if err := validateBundledCatalogIdentity(params, pin); err != nil {
			return nil, scriptregistry.PackagePin{}, err
		}
	}
	expectedComponent, required := closedLoopPackageComponent(params.Key)
	if !required && declaresManagedPackageTransport(scriptInfo.ParameterSpecs) {
		expectedComponent = strings.TrimSpace(scriptInfo.Name)
		required = expectedComponent != ""
	}
	if required &&
		(pin.Component != expectedComponent ||
			(pin.PackageSource != "remote" && pin.PackageSource != "cache" && pin.PackageSource != "offline" && pin.PackageSource != "bundled") ||
			pin.SoftwareVersion != strings.TrimSpace(params.Version) || pin.PackageSHA256 == "") {
		return nil, scriptregistry.PackagePin{}, fmt.Errorf("PACKAGE_RESOLVE_FAILED: %s requires a verified fixed package pin", params.Key)
	}
	return values, pin, nil
}

func validateBundledCatalogIdentity(params *input.InstallParams, pin scriptregistry.PackagePin) error {
	if params == nil || app.DB() == nil {
		return errors.New("CATALOG_STALE: no trusted Center catalog snapshot is available")
	}
	var state models.SoftwareCatalogState
	if err := app.DB().First(&state, 1).Error; err != nil || state.Revision == "" {
		return errors.New("CATALOG_STALE: no verified software catalog is available")
	}
	if state.Mode == "bundled" {
		if !softwarecatalog.BundledCatalogPackage(app.ONE_CONFIG.ScriptCenter.BundledPath, state.Revision, pin.Component, pin.ResolvedVersion, pin.PackageSHA256) {
			return errors.New("CATALOG_STALE: bundled production inventory has changed")
		}
	} else if state.Mode != "center" || state.LastSyncedAt == nil {
		return errors.New("CATALOG_STALE: no trusted Center catalog snapshot is available")
	}
	keys := []string{strings.ToLower(strings.TrimSpace(params.Key))}
	switch pin.Component {
	case "mysql":
		keys = []string{"db", "mysql"}
	case "nginx":
		keys = []string{"webserver", "nginx"}
	}
	var row models.Software
	query := app.DB().Where(
		"`key` IN ? AND component = ? AND catalog_channel = ? AND catalog_revision = ? AND catalog_managed = ? AND catalog_visible = ? AND installable = ?",
		keys, pin.Component, pin.Channel, state.Revision, true, true, true,
	)
	if pin.Component != "firewalld" {
		query = query.Where("version = ?", pin.SoftwareVersion)
	}
	err := query.First(&row).Error
	if err != nil || strings.TrimSpace(row.LatestPackageVersion) == "" ||
		(state.Mode == "bundled" && row.LatestPackageVersion != pin.ResolvedVersion) {
		return errors.New("PACKAGE_UNPUBLISHED: requested version is absent from the verified software catalog")
	}
	return nil
}

func declaresManagedPackageTransport(parameters []script.ParameterSpec) bool {
	hasInstallMode := false
	hasOfflinePath := false
	for _, parameter := range parameters {
		envName := strings.ToUpper(strings.TrimSpace(parameter.Env))
		if envName == "" {
			envName = strings.ToUpper(strings.NewReplacer("-", "_", ".", "_").Replace(strings.TrimSpace(parameter.Name)))
		}
		switch envName {
		case "ONEINSTACK_INSTALL_MODE":
			hasInstallMode = true
		case "ONEINSTACK_OFFLINE_PACKAGE_PATH":
			hasOfflinePath = true
		}
	}
	return hasInstallMode && hasOfflinePath
}

func installParameterWasRestored(params *input.InstallParams, name string) bool {
	if params == nil {
		return false
	}
	target := compactInstallParameterName(name)
	for key, restored := range params.RestoredParameters {
		if !restored {
			continue
		}
		candidate := compactInstallParameterName(key)
		if candidate == target || (target == "port" && strings.HasSuffix(candidate, "port")) ||
			(target == "username" && strings.HasSuffix(candidate, "username")) {
			return true
		}
	}
	return false
}

func closedLoopPackageComponent(key string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(key)) {
	case "adminer", "clamav", "halo", "phpmyadmin", "webdav":
		return strings.ToLower(strings.TrimSpace(key)), true
	case "docker":
		return "docker", true
	case "docker-compose":
		return "docker-compose", true
	case "fail2ban":
		return "fail2ban", true
	case "firewalld":
		return "firewalld", true
	case "db", "mysql":
		return "mysql", true
	case "mariadb":
		return "mariadb", true
	case "mongodb":
		return "mongodb", true
	case "opensearch":
		return "opensearch", true
	case "webserver", "nginx":
		return "nginx", true
	case "tengine":
		return "tengine", true
	case "openresty":
		return "openresty", true
	case "caddy":
		return "caddy", true
	case "apache":
		return "apache", true
	case "php":
		return "php", true
	case "redis":
		return "redis", true
	case "nodejs":
		return "nodejs", true
	case "tomcat":
		return "tomcat", true
	default:
		return "", false
	}
}

func installParameterEnvironmentName(spec script.ParameterSpec) string {
	if env := strings.TrimSpace(spec.Env); env != "" {
		return env
	}
	return strings.ToUpper(strings.NewReplacer("-", "_", ".", "_").Replace(strings.TrimSpace(spec.Name)))
}

func installParameterPresence(params *input.InstallParams) map[string]bool {
	result := make(map[string]bool)
	if params == nil {
		return result
	}
	mark := func(value string) {
		if strings.TrimSpace(value) != "" {
			result[compactInstallParameterName(value)] = true
		}
	}
	if strings.TrimSpace(params.Version) != "" {
		mark("version")
		mark("software-version")
	}
	if strings.TrimSpace(params.Port) != "" {
		mark("port")
	}
	if strings.TrimSpace(params.Username) != "" {
		mark("username")
	}
	if params.Pwd != "" {
		mark("pwd")
		mark("password")
		mark("mysql-password")
	}
	for key, value := range params.Parameters {
		if strings.TrimSpace(value) != "" {
			mark(key)
		}
	}
	return result
}

func installParameterWasProvided(presence map[string]bool, name string) bool {
	target := compactInstallParameterName(name)
	if presence[target] {
		return true
	}
	switch {
	case target == "softwareversion":
		return presence["version"]
	case target == "port":
		if presence["port"] {
			return true
		}
		for key := range presence {
			if strings.HasSuffix(key, "port") {
				return true
			}
		}
		return false
	case target == "mysqlport" || strings.HasSuffix(target, "port"):
		return presence["port"]
	case target == "mysqlpassword" || strings.HasSuffix(target, "password"):
		return presence["pwd"] || presence["password"]
	case target == "runuser" || target == "user" || target == "username":
		return presence["username"] || presence["runuser"]
	default:
		return false
	}
}

func explicitMySQLRootResetParameter(explicit map[string]bool, name string) bool {
	target := compactInstallParameterName(name)
	for key, present := range explicit {
		if present && compactInstallParameterName(key) == target {
			return true
		}
	}
	return false
}

func isPasswordParameter(name string) bool {
	target := compactInstallParameterName(name)
	return target == "password" || strings.HasSuffix(target, "password") || target == "pwd"
}

func isDatabaseInstallKey(key string) bool {
	switch strings.ToLower(strings.TrimSpace(key)) {
	case "db", "mysql", "mariadb", "percona":
		return true
	default:
		return false
	}
}

func isManagedMySQLInstallKey(key string) bool {
	switch strings.ToLower(strings.TrimSpace(key)) {
	case "db", "mysql":
		return true
	default:
		return false
	}
}

func isManagedMySQLProtocolInstallKey(key string) bool {
	switch strings.ToLower(strings.TrimSpace(key)) {
	case "db", "mysql", "mariadb":
		return true
	default:
		return false
	}
}

// ManagedMySQLDatabaseUsername resolves the SQL login account configured for
// the managed MySQL component. It is deliberately separate from Username,
// which represents the Linux service runtime account.
func ManagedMySQLDatabaseUsername(params *input.InstallParams) string {
	if params != nil {
		if username := installParameterValue(
			params.Parameters,
			"mysql-username",
			"mysqlUsername",
			"database-username",
			"databaseUsername",
		); username != "" {
			return username
		}
	}
	return "root"
}

// ValidateManagedMySQLInstallParams validates the aliases shared by the
// legacy flat install request and the Center MySQL component parameters.
// The top-level username is the component's OS runtime account; the SQL
// login account is configured separately through mysql-username.
func ValidateManagedMySQLInstallParams(params *input.InstallParams) error {
	if params == nil || !isManagedMySQLProtocolInstallKey(params.Key) {
		return nil
	}
	if bindAddress := installParameterValue(params.Parameters, "mysql-bind-address", "mysqlBindAddress"); bindAddress != "" && net.ParseIP(bindAddress) == nil {
		return &InstallParameterError{Field: "mysql-bind-address", Message: "MySQL 绑定地址必须是合法 IPv4 或 IPv6 地址"}
	}
	for _, field := range []string{"install-dir", "data-dir", "log-dir"} {
		if value := installParameterValue(params.Parameters, field); value != "" {
			if err := validateManagedMySQLPath(field, value); err != nil {
				return err
			}
		}
	}
	if runUser := installParameterValue(params.Parameters, "run-user", "runUser"); runUser != "" &&
		!managedMySQLUsernamePattern.MatchString(runUser) {
		return &InstallParameterError{Field: "run-user", Message: "MySQL 运行账号格式无效，仅允许小写字母、数字、下划线和连字符，长度为 1-32 个字符"}
	}
	if runGroup := installParameterValue(params.Parameters, "run-group", "runGroup"); runGroup != "" &&
		!managedMySQLUsernamePattern.MatchString(runGroup) {
		return &InstallParameterError{Field: "run-group", Message: "MySQL 运行用户组格式无效，仅允许小写字母、数字、下划线和连字符，长度为 1-32 个字符"}
	}
	if username := strings.TrimSpace(params.Username); username != "" && !managedMySQLUsernamePattern.MatchString(username) {
		return &InstallParameterError{
			Field:   "username",
			Message: "数据库运行账户必须以小写字母或下划线开头，仅允许小写字母、数字、下划线和连字符，长度为 1-32 个字符",
		}
	}
	if username := ManagedMySQLDatabaseUsername(params); !managedMySQLDatabaseUsernamePattern.MatchString(username) {
		return &InstallParameterError{
			Field:   "mysql-username",
			Message: "数据库登录用户必须以小写字母或下划线开头，仅允许小写字母、数字、下划线和连字符，长度为 1-32 个字符",
		}
	}
	if params.Pwd != "" && !managedMySQLPasswordPattern.MatchString(params.Pwd) {
		field := "pwd"
		if installParameterValue(params.Parameters, "mysql-password", "mysqlPassword") != "" {
			field = "mysql-password"
		}
		return &InstallParameterError{
			Field:   field,
			Message: "数据库密码必须为 12-128 个字符，仅允许字母、数字及 _ @ % + = : , . ! # ? -",
		}
	}
	if strings.EqualFold(strings.TrimSpace(params.Key), "mariadb") {
		if params.Version != "10.11.19" && params.Version != "11.4.13" {
			return &InstallParameterError{Field: "version", Message: "MariaDB 版本必须是 10.11.19 或 11.4.13"}
		}
		bindAddress := installParameterValue(params.Parameters, "mariadb-bind-address", "mariadbBindAddress")
		if bindAddress != "" && net.ParseIP(bindAddress) == nil {
			return &InstallParameterError{Field: "mariadb-bind-address", Message: "MariaDB 绑定地址必须是合法 IPv4 或 IPv6 地址"}
		}
		if runGroup := installParameterValue(params.Parameters, "run-group", "runGroup"); runGroup != "" && !managedMySQLUsernamePattern.MatchString(runGroup) {
			return &InstallParameterError{Field: "run-group", Message: "MariaDB 运行用户组格式无效"}
		}
	}
	return nil
}

func validateManagedMySQLPath(field, value string) error {
	cleaned := filepath.Clean(value)
	if !filepath.IsAbs(value) || cleaned != value || cleaned == string(filepath.Separator) {
		return &InstallParameterError{Field: field, Message: "必须是规范化的绝对路径"}
	}
	switch cleaned {
	case "/usr", "/usr/local", "/etc", "/var", "/data", "/home", "/root":
		return &InstallParameterError{Field: field, Message: "目录范围过宽"}
	default:
		return nil
	}
}

func validateResolvedMySQLRootPasswordReset(key string, scriptInfo *script.ScriptInfo) error {
	if !isManagedMySQLInstallKey(key) || scriptInfo == nil {
		return nil
	}
	resetRequested := strings.EqualFold(strings.TrimSpace(scriptInfo.Params["RESET_EXISTING_ROOT_PASSWORD"]), "true")
	resetConfirmed := strings.EqualFold(strings.TrimSpace(scriptInfo.Params["RESET_EXISTING_ROOT_PASSWORD_CONFIRM"]), "true")
	if resetRequested == resetConfirmed {
		return nil
	}
	return &InstallParameterError{
		Field:   "reset-existing-root-password-confirm",
		Message: "重置已有 MySQL root 密码必须同时启用重置和确认重置",
	}
}

// ValidateInstallationParams validates an installation request using the
// same package and parameter rules as the production installer.
func ValidateInstallationParams(ctx context.Context, params *input.InstallParams) error {
	return NewInstaller().ValidateInstallParams(ctx, params)
}

// validatePortAvailable checks the requested TCP port before an installation
// task is persisted. The action scripts still need to check again at runtime,
// because another process can claim the port after this short probe closes its
// temporary listeners.
func validatePortAvailable(ctx context.Context, port int) error {
	if ctx == nil {
		ctx = context.Background()
	}

	address := net.JoinHostPort("", strconv.Itoa(port))
	for _, network := range []string{"tcp4", "tcp6"} {
		listener, err := (&net.ListenConfig{}).Listen(ctx, network, address)
		if err == nil {
			if closeErr := listener.Close(); closeErr != nil {
				return &InstallParameterError{
					Field:   "port",
					Message: fmt.Sprintf("port %d availability could not be confirmed", port),
				}
			}
			continue
		}
		if errors.Is(err, syscall.EADDRINUSE) {
			return &InstallParameterError{
				Field:   "port",
				Message: fmt.Sprintf("port %d is already in use", port),
			}
		}
		if network == "tcp6" && (errors.Is(err, syscall.EAFNOSUPPORT) ||
			errors.Is(err, syscall.EPROTONOSUPPORT) || errors.Is(err, syscall.EADDRNOTAVAIL)) {
			continue
		}
		return &InstallParameterError{
			Field:   "port",
			Message: fmt.Sprintf("port %d availability could not be confirmed", port),
		}
	}
	return nil
}
