package i18n

import (
	"fmt"
	"regexp"
	"strings"
	"unicode"
)

const secondFactorFormatErrorText = "请输入6位数字动态口令，或完整的10位恢复码（显示为5位-5位，横杠可省略）"

var (
	positiveIntegerPattern            = regexp.MustCompile(`^(.+?)\s*必须是(?:有效的)?正整数$`)
	nonNegativePattern                = regexp.MustCompile(`^(.+?)\s*必须是(?:大于等于 0 的|非负)整数$`)
	rangePattern                      = regexp.MustCompile(`^(.+?)\s*必须(?:是|为|在)\s*([0-9]+)\s*(?:到|至|-)\s*([0-9]+)\s*(个字符|个文件名|个域名|个|项|条|行|字节|秒|分钟|小时|天|年|KB|KiB|MB|MiB|GB|GiB)?\s*之间(?:的整数)?$`)
	maxLengthPattern                  = regexp.MustCompile(`^(.+?)\s*最长为\s*([0-9]+)\s*个字符$`)
	lengthRangePattern                = regexp.MustCompile(`^(.+?)\s*长度必须为\s*([0-9]+)\s*(?:-|至|到)\s*([0-9]+)\s*个字符$`)
	exceedsPattern                    = regexp.MustCompile(`^(.+?)\s*(?:不能|不得)超过\s*([0-9]+)\s*(个字符|个文件名|个域名|个|项|条|行|字节|秒|分钟|小时|天|年|KB|KiB|MB|MiB|GB|GiB)$`)
	rfc3339Pattern                    = regexp.MustCompile(`^(.+?)\s*必须(?:使用\s*RFC3339\s*格式|是\s*RFC3339\s*时间)$`)
	notBeforePattern                  = regexp.MustCompile(`^(.+?)\s*不能早于\s*(.+)$`)
	booleanPattern                    = regexp.MustCompile(`^(.+?)\s*必须是\s*(true 或 false)$`)
	supportedPattern                  = regexp.MustCompile(`^(.+?)\s*不是支持的(.+)$`)
	validHTTPStatusPattern            = regexp.MustCompile(`^(.+?)\s*必须是有效的 HTTP 状态码$`)
	retryAfterPattern                 = regexp.MustCompile(`^请在 ([0-9]+) 秒后重试。?$`)
	fail2banRatePattern               = regexp.MustCompile(`^(封禁|解封)预览请求过于频繁：(.+)$`)
	confirmationPattern               = regexp.MustCompile(`^确认文本必须为 (.+)$`)
	ruleExpiryPattern                 = regexp.MustCompile(`^第 ([0-9]+) 条规则的过期时间格式错误$`)
	softwareConfigurationFieldPattern = regexp.MustCompile(`^组件配置字段 ([A-Za-z0-9_-]+) (.+)$`)
	installParameterPattern           = regexp.MustCompile(`^安装参数 ([A-Za-z][A-Za-z0-9_-]{1,63}) (.+)$`)
	portInUsePattern                  = regexp.MustCompile(`^监听端口 ([0-9]+) 已被占用，请更换未占用的端口后重试$`)
	portAvailabilityPattern           = regexp.MustCompile(`^无法确认监听端口 ([0-9]+) 是否可用，请检查端口状态后重试$`)
)

var (
	runtimeDependencyBusyDetailPattern     = regexp.MustCompile(`^PHP-FPM 正被运行中的 Web 服务器 (.+?) 使用；停止 PHP-FPM 会导致 PHP 网站和 phpMyAdmin 返回 502。$`)
	runtimeDependencyBusySuggestionPattern = regexp.MustCompile(`^请先停止 Web 服务器 (.+?)，或者移除其 PHP-FPM 配置，再重新停止 PHP-FPM。$`)
)

var (
	websiteWebServerMismatchPattern        = regexp.MustCompile(`^WEBSITE_WEB_SERVER_MISMATCH: 网站 (.+) 属于 (.+)，当前运行 Web Server 为 (.+)，请切换回 (.+) 后操作$`)
	websiteEngineImmutablePattern          = regexp.MustCompile(`^WEBSITE_ENGINE_IMMUTABLE: 网站 (.+) 的 Engine 已固定为 (.+)，不能修改为 (.+)$`)
	websiteConfigUnavailablePattern        = regexp.MustCompile(`^WEBSITE_CONFIG_UNAVAILABLE: 网站 (.+) 属于 (.+)，当前没有可用的该归属运行配置文件$`)
	policyTemplateConflictPattern          = regexp.MustCompile(`^策略模板“(.+?)”（(.+?)）已存在，请直接编辑现有策略，不要重复添加。$`)
	containerRiskConfirmationPattern       = regexp.MustCompile(`^(.+?)。确认后请提交 confirmHighRisk=true。$`)
	configRollbackPattern                  = regexp.MustCompile(`^回滚资源类型=(.+?)、原操作=(.+?)，在(.+?)阶段失败；具体原因：(.+)$`)
	certificateDNSPattern                  = regexp.MustCompile(`^域名 (.+) 没有有效的 A/AAAA DNS 记录，请先将域名解析到本服务器后再申请 HTTP-01 证书。$`)
	certificateHTTP403Pattern              = regexp.MustCompile(`^域名 (.+) 的 HTTP-01 验证地址返回 403，请检查 DNS 是否指向本服务器，以及 CDN/WAF 是否拦截了验证请求。$`)
	certificateHTTP404Pattern              = regexp.MustCompile(`^域名 (.+) 的 HTTP-01 验证地址返回 404，请检查网站是否启用、80 端口是否可访问，以及 CDN/WAF 是否拦截了验证请求。$`)
	certificateBindDetailPattern           = regexp.MustCompile(`^证书绑定(资源读取|校验|部署)失败：(.*)$`)
	composePostgresMountPattern            = regexp.MustCompile(`^服务 (.+) 使用了 PostgreSQL 18\+ 的旧数据目录挂载；PostgreSQL 18\+ 官方镜像的数据卷应只挂载到 /var/lib/postgresql；旧路径 /var/lib/postgresql/data 会被视为未使用挂载$`)
	firewallConfirmationPattern            = regexp.MustCompile(`^关闭防火墙需要输入确认文本 (.+)$`)
	webServerSyntaxDiagnosticPattern       = regexp.MustCompile(`^(.+?) 配置语法错误：(?:文件 (.+?) )?第 ([0-9]+) 行；诊断：(.*)。(.+)$`)
	webServerSyntaxLinePattern             = regexp.MustCompile(`^(.+?) 配置语法错误：(?:文件 (.+?) )?第 ([0-9]+) 行。(.*)$`)
	webServerSyntaxFailurePattern          = regexp.MustCompile(`^(.+?) 配置语法校验失败：(.+)。(.+)$`)
	webServerLegacySyntaxDiagnosticPattern = regexp.MustCompile(`^Web Server 配置语法错误：第 ([0-9]+) 行；Nginx 诊断：(.*)。(.+)$`)
	webServerLegacySyntaxLinePattern       = regexp.MustCompile(`^Web Server 配置语法错误：第 ([0-9]+) 行。(.*)$`)
	webServerPreflightPattern              = regexp.MustCompile(`^(.+?) 配置预检失败：(.*)。(.+)$`)
	softwareInstallConflictPattern         = regexp.MustCompile(`^不能安装 (.+)，因为已安装 (.+)；请先卸载冲突组件后重试。$`)
)

// LocalizeText translates API response text that predates message keys.
// It intentionally targets response messages only; persisted task, audit, and
// runtime logs keep their original text for historical consistency.
const phpSecurityFailureSuffix = "；PHP 安全升级未完成，原版本可能仍受 GHSA-658j-r8rw-q6mx / CVE-2026-109618 / CVE-2026-109619 影响"

func LocalizeText(locale, text string) string {
	if Canonical(locale) != LocaleEnUS || strings.TrimSpace(text) == "" {
		return text
	}
	if strings.HasSuffix(text, phpSecurityFailureSuffix) {
		return LocalizeText(locale, strings.TrimSuffix(text, phpSecurityFailureSuffix)) + ". PHP security remediation is incomplete; the previous runtime may still be affected by GHSA-658j-r8rw-q6mx / CVE-2026-109618 / CVE-2026-109619."
	}
	if translated, ok := englishErrorTexts[text]; ok {
		return translated
	}
	if translated, ok := englishOperationPreviewErrorTexts[text]; ok {
		return translated
	}
	if translated := translateContainerErrorText(text); translated != "" {
		return translated
	}
	if translated, ok := translateValidationText(text); ok {
		return translated
	}
	if translated, ok := translateDynamicErrorText(text); ok {
		return translated
	}
	if translated, ok := translateStructuredErrorText(text); ok {
		return translated
	}
	return text
}

func translateContainerErrorText(text string) string {
	switch text {
	case "Docker内置网络不可删除":
		return "Built-in Docker networks cannot be deleted"
	case "bridge、host 和 none 是 Docker 创建的内置网络，不能删除。请删除自定义网络，或使用“清理无用网络”清理未使用的自定义网络。":
		return "bridge, host, and none are built-in Docker networks and cannot be deleted. Delete a custom network instead, or use Prune unused networks to remove unused custom networks."
	case "Docker运行时不可用，无法推送镜像":
		return "The Docker runtime is unavailable, so the image cannot be pushed"
	case "Docker镜像推送失败":
		return "Failed to push the Docker image"
	case "Docker镜像推送超时":
		return "Docker image push timed out"
	case "镜像引用格式无效，请检查仓库地址、命名空间、镜像名称和标签。":
		return "The image reference is invalid. Check the registry address, namespace, image name, and tag."
	case "本地不存在要推送的镜像，请先确认镜像名称和标签。":
		return "The local image to push does not exist. Verify the image name and tag before retrying."
	case "镜像仓库认证失败或当前账号没有推送权限，请检查 Registry 凭据、目标仓库名称以及账号的 push 权限。":
		return "The image registry authentication failed or the account cannot push to the target repository. Check the Registry credentials, repository name, and account push permission."
	case "目标镜像仓库或仓库内镜像不存在，请检查 Registry 地址、命名空间和镜像名称。":
		return "The target image registry or repository image does not exist. Check the Registry address, namespace, and image name."
	case "无法连接目标镜像仓库，请检查仓库地址、面板服务器网络、DNS 和防火墙配置。":
		return "The target image registry could not be reached. Check the registry address, the Panel server network, DNS, and firewall configuration."
	case "目标镜像仓库的 TLS 证书校验失败，请检查证书有效期、域名匹配和信任链。":
		return "The target image registry TLS certificate could not be verified. Check the certificate validity, domain match, and trust chain."
	case "Docker 镜像推送未在限定时间内完成，请检查仓库服务和网络连通性后重试。":
		return "The Docker image push did not finish within the allowed time. Check the registry service and network connectivity, then retry."
	case "已保存的镜像仓库凭据无法读取，请重新保存 Registry 凭据后重试。":
		return "The saved image registry credentials could not be read. Save the Registry credentials again and retry."
	case "Docker 未返回可分类的推送错误，请结合请求时间查看面板日志。":
		return "Docker did not return a classifiable push error. Check the Panel logs using the request time."
	default:
		return ""
	}
}

func translateDynamicErrorText(text string) (string, bool) {
	if matches := runtimeDependencyBusyDetailPattern.FindStringSubmatch(text); len(matches) == 2 {
		return fmt.Sprintf(
			"PHP-FPM is used by active Web server %s; stopping PHP-FPM would cause PHP sites and phpMyAdmin to return 502.",
			matches[1],
		), true
	}
	if matches := runtimeDependencyBusySuggestionPattern.FindStringSubmatch(text); len(matches) == 2 {
		return fmt.Sprintf(
			"Stop Web server %s first, or remove its PHP-FPM configuration, then try stopping PHP-FPM again.",
			matches[1],
		), true
	}
	if matches := softwareInstallConflictPattern.FindStringSubmatch(text); len(matches) == 3 {
		return fmt.Sprintf(
			"Cannot install %s while %s is installed; uninstall the conflicting component first and retry.",
			matches[1], matches[2],
		), true
	}

	if matches := installParameterPattern.FindStringSubmatch(text); len(matches) == 3 {
		parameter, reason := matches[1], matches[2]
		switch reason {
		case "未填写，请补充该参数后重试":
			return fmt.Sprintf("Installation parameter %s is empty. Provide a value and retry.", parameter), true
		case "必须是整数，请修正后重试":
			return fmt.Sprintf("Installation parameter %s must be an integer. Correct it and retry.", parameter), true
		case "必须是 1 到 65535 之间的有效端口，请修正后重试":
			return fmt.Sprintf("Installation parameter %s must be a valid port from 1 to 65535. Correct it and retry.", parameter), true
		case "必须是 true 或 false，请修正后重试":
			return fmt.Sprintf("Installation parameter %s must be true or false. Correct it and retry.", parameter), true
		case "必须是规范化的绝对路径（以 / 开头且不包含 ..），请修正后重试":
			return fmt.Sprintf("Installation parameter %s must be a normalized absolute path that starts with / and does not contain a '..' path segment. Correct it and retry.", parameter), true
		case "包含不允许的内容，请修正后重试":
			return fmt.Sprintf("Installation parameter %s contains disallowed content. Correct it and retry.", parameter), true
		case "使用了保留名称，请刷新组件安装包后重试":
			return fmt.Sprintf("Installation parameter %s uses a reserved name. Refresh the component package and retry.", parameter), true
		case "使用了不支持的类型，请刷新组件安装参数定义后重试":
			return fmt.Sprintf("Installation parameter %s uses an unsupported type. Refresh the component parameter definition and retry.", parameter), true
		case "不能使用过于宽泛的系统目录，请指定更具体的目录后重试":
			return fmt.Sprintf("Installation parameter %s cannot use an overly broad system directory. Specify a more specific directory and retry.", parameter), true
		case "无效，请检查字段类型、格式和取值范围后重试":
			return fmt.Sprintf("Installation parameter %s is invalid. Check its type, format, and allowed range, then retry.", parameter), true
		}
	}
	if strings.HasPrefix(text, "PHP 版本线 ") && strings.HasSuffix(text, " 尚未由 Center 发布") {
		version := strings.TrimSuffix(strings.TrimPrefix(text, "PHP 版本线 "), " 尚未由 Center 发布")
		return fmt.Sprintf("The PHP version line %s has not been published by Center.", version), true
	}
	if matches := softwareConfigurationFieldPattern.FindStringSubmatch(text); len(matches) == 3 {
		field, reason := matches[1], matches[2]
		switch reason {
		case "未填写，请补充该字段后重试。":
			return fmt.Sprintf("Component configuration field %s is empty. Provide a value and retry.", field), true
		case "包含不允许的内容（空字节、换行或长度超过 128 个字符），请修正后重试。":
			return fmt.Sprintf("Component configuration field %s contains disallowed content (a NUL byte, a line break, or more than 128 characters). Correct it and retry.", field), true
		case "的数值超出当前版本允许范围，请按照页面显示的最小值和最大值填写后重试。":
			return fmt.Sprintf("The value of component configuration field %s is outside the range allowed by the current version. Use the minimum and maximum shown on the page and retry.", field), true
		case "只能填写 true 或 false，请修正后重试。":
			return fmt.Sprintf("Component configuration field %s must be true or false. Correct it and retry.", field), true
		case "的取值不受当前组件版本支持，请从当前版本提供的选项中选择后重试。":
			return fmt.Sprintf("The value of component configuration field %s is not supported by the current component version. Choose one of the options provided by the current version and retry.", field), true
		case "必须是规范化的绝对路径，请使用以 / 开头且不含 .. 的路径后重试。":
			return fmt.Sprintf("Component configuration field %s must be a normalized absolute path. Use a path that starts with / and does not contain .., then retry.", field), true
		case "不能使用过于宽泛的系统目录，请指定更具体的目录后重试。":
			return fmt.Sprintf("Component configuration field %s cannot use an overly broad system directory. Specify a more specific directory and retry.", field), true
		case "使用了不受支持的字段类型，请刷新配置定义后重试。":
			return fmt.Sprintf("Component configuration field %s uses an unsupported field type. Refresh the configuration definition and retry.", field), true
		case "参数无效，请检查类型、格式和取值范围后重试。":
			return fmt.Sprintf("Component configuration field %s is invalid. Check its type, format, and allowed range, then retry.", field), true
		case "必须是 1 到 65535 之间的有效端口，请修正后重试。":
			return fmt.Sprintf("Component configuration field %s must be a valid port from 1 to 65535. Correct it and retry.", field), true
		}
	}
	if matches := portInUsePattern.FindStringSubmatch(text); len(matches) == 2 {
		return fmt.Sprintf("The listening port %s is already in use. Choose an unused port and retry.", matches[1]), true
	}
	if matches := portAvailabilityPattern.FindStringSubmatch(text); len(matches) == 2 {
		return fmt.Sprintf("The listening port %s could not be confirmed as available. Check the port status and retry.", matches[1]), true
	}
	if matches := composePostgresMountPattern.FindStringSubmatch(text); len(matches) == 2 {
		return fmt.Sprintf("Service %s uses the legacy data-directory mount for PostgreSQL 18+. Official PostgreSQL 18+ images should mount data only at /var/lib/postgresql; the old path /var/lib/postgresql/data is treated as an unused mount.", matches[1]), true
	}
	if translated, ok := translateWebServerConfigDetail(text); ok {
		return translated, true
	}
	if matches := websiteWebServerMismatchPattern.FindStringSubmatch(text); len(matches) == 5 {
		return fmt.Sprintf("Website %s belongs to %s, but the current Web Server is %s. Switch back to %s before continuing", matches[1], matches[2], matches[3], matches[4]), true
	}
	if translated, ok := translatePanelBackupWebServerMismatch(text); ok {
		return translated, true
	}
	if matches := websiteEngineImmutablePattern.FindStringSubmatch(text); len(matches) == 4 {
		return fmt.Sprintf("Website %s has its Engine fixed to %s and cannot be changed to %s", matches[1], matches[2], matches[3]), true
	}
	if matches := websiteConfigUnavailablePattern.FindStringSubmatch(text); len(matches) == 3 {
		return fmt.Sprintf("Website %s belongs to %s, but no runtime configuration is currently available for that owner", matches[1], matches[2]), true
	}
	if matches := policyTemplateConflictPattern.FindStringSubmatch(text); len(matches) == 3 {
		return fmt.Sprintf("Policy template \"%s\" (%s) already exists. Edit the existing policy instead of adding a duplicate.", matches[1], matches[2]), true
	}
	if matches := containerRiskConfirmationPattern.FindStringSubmatch(text); len(matches) == 2 {
		parts := strings.Split(matches[1], "；")
		localized := make([]string, 0, len(parts))
		for _, part := range parts {
			translated, ok := englishErrorTexts[strings.TrimSpace(part)]
			if !ok {
				return "", false
			}
			localized = append(localized, translated)
		}
		return fmt.Sprintf("%s. Submit confirmHighRisk=true after confirming.", strings.Join(localized, "; ")), true
	}
	if matches := configRollbackPattern.FindStringSubmatch(text); len(matches) == 5 {
		phase := parameterName(matches[3])
		cause := LocalizeText(LocaleEnUS, strings.TrimSpace(matches[4]))
		if ContainsHan(phase) {
			phase = "the current"
		}
		if ContainsHan(cause) {
			cause = "see the Panel logs for the underlying cause"
		}
		return fmt.Sprintf("Configuration rollback failed for resource type %s and original operation %s during %s phase. Reason: %s", matches[1], matches[2], phase, cause), true
	}
	if matches := certificateDNSPattern.FindStringSubmatch(text); len(matches) == 2 {
		return fmt.Sprintf("Domain %s has no valid A/AAAA DNS record. Point it to this server before requesting an HTTP-01 certificate.", matches[1]), true
	}
	if matches := certificateHTTP403Pattern.FindStringSubmatch(text); len(matches) == 2 {
		return fmt.Sprintf("The HTTP-01 validation URL for domain %s returned 403. Check that DNS points to this server and that the CDN/WAF is not blocking the validation request.", matches[1]), true
	}
	if matches := certificateHTTP404Pattern.FindStringSubmatch(text); len(matches) == 2 {
		return fmt.Sprintf("The HTTP-01 validation URL for domain %s returned 404. Check that the website is enabled, port 80 is reachable, and the ACME validation route is published.", matches[1]), true
	}
	if matches := certificateBindDetailPattern.FindStringSubmatch(text); len(matches) == 3 {
		stage := map[string]string{"资源读取": "resource lookup", "校验": "validation", "部署": "deployment"}[matches[1]]
		cause := LocalizeText(LocaleEnUS, strings.TrimSpace(matches[2]))
		if ContainsHan(cause) {
			cause = "see the task log for the underlying cause"
		}
		return fmt.Sprintf("Certificate binding %s failed: %s", stage, cause), true
	}
	if matches := firewallConfirmationPattern.FindStringSubmatch(text); len(matches) == 2 {
		return fmt.Sprintf("Disabling the firewall requires the confirmation text %s", matches[1]), true
	}
	if matches := fail2banRatePattern.FindStringSubmatch(text); len(matches) == 3 {
		action := "Ban"
		if matches[1] == "解封" {
			action = "Unban"
		}
		return fmt.Sprintf("%s preview requests for %s are too frequent", action, matches[2]), true
	}
	if matches := confirmationPattern.FindStringSubmatch(text); len(matches) == 2 {
		return fmt.Sprintf("The confirmation text must be %s", matches[1]), true
	}
	if matches := ruleExpiryPattern.FindStringSubmatch(text); len(matches) == 2 {
		return fmt.Sprintf("Rule %s has an invalid expiration-time format", matches[1]), true
	}
	prefixes := []struct {
		zh string
		en string
	}{
		{"计划任务服务未初始化，无法执行当前操作；具体原因：", "The scheduled-task service is not initialized, so the operation cannot be performed."},
		{"令牌校验失败：", "Token validation failed."},
		{"当前接口要求权限：", "The endpoint requires permission: "},
		{"读取当前用户权限失败：", "Failed to load the current user permissions."},
		{"未找到与当前 HTTP 方法和路径匹配的接口路由：", "No API route matches the current HTTP method and path."},
	}
	for _, prefix := range prefixes {
		if !strings.HasPrefix(text, prefix.zh) {
			continue
		}
		if prefix.zh == "当前接口要求权限：" {
			return prefix.en + strings.TrimSpace(strings.TrimPrefix(text, prefix.zh)), true
		}
		return prefix.en, true
	}
	return "", false
}

func translateWebServerConfigDetail(text string) (string, bool) {
	if matches := webServerSyntaxDiagnosticPattern.FindStringSubmatch(text); len(matches) == 6 {
		location := ""
		if strings.TrimSpace(matches[2]) != "" {
			location = fmt.Sprintf(" in %s", strings.TrimSpace(matches[2]))
		}
		return fmt.Sprintf(
			"%s configuration syntax error at line %s%s; diagnostic: %s. %s",
			localizeWebServerEngine(matches[1]), matches[3], location, localizeWebServerConfigFragment(matches[4]), localizeWebServerConfigFragment(matches[5]),
		), true
	}
	if matches := webServerSyntaxLinePattern.FindStringSubmatch(text); len(matches) == 5 {
		location := ""
		if strings.TrimSpace(matches[2]) != "" {
			location = fmt.Sprintf(" in %s", strings.TrimSpace(matches[2]))
		}
		return fmt.Sprintf(
			"%s configuration syntax error at line %s%s. %s",
			localizeWebServerEngine(matches[1]), matches[3], location, localizeWebServerConfigFragment(matches[4]),
		), true
	}
	if matches := webServerSyntaxFailurePattern.FindStringSubmatch(text); len(matches) == 4 {
		return fmt.Sprintf(
			"%s configuration validation failed: %s. %s",
			localizeWebServerEngine(matches[1]), localizeWebServerConfigFragment(matches[2]), localizeWebServerConfigFragment(matches[3]),
		), true
	}
	if matches := webServerLegacySyntaxDiagnosticPattern.FindStringSubmatch(text); len(matches) == 4 {
		return fmt.Sprintf(
			"Web Server configuration syntax error at line %s; Nginx diagnostic: %s. %s",
			matches[1], matches[2], localizeWebServerConfigFragment(matches[3]),
		), true
	}
	if matches := webServerLegacySyntaxLinePattern.FindStringSubmatch(text); len(matches) == 3 {
		return fmt.Sprintf(
			"Web Server configuration syntax error at line %s. %s",
			matches[1], localizeWebServerConfigFragment(matches[2]),
		), true
	}
	if matches := webServerPreflightPattern.FindStringSubmatch(text); len(matches) == 4 {
		return fmt.Sprintf(
			"%s configuration preflight failed: %s. %s",
			localizeWebServerEngine(matches[1]), localizeWebServerConfigFragment(matches[2]), localizeWebServerConfigFragment(matches[3]),
		), true
	}
	return "", false
}

func localizeWebServerEngine(value string) string {
	switch strings.TrimSpace(value) {
	case "Nginx", "OpenResty", "Tengine", "Apache", "Caddy", "Web Server":
		return strings.TrimSpace(value)
	default:
		return "Web Server"
	}
}

func localizeWebServerConfigFragment(value string) string {
	if translated, ok := englishOperationPreviewErrorTexts[value]; ok {
		return translated
	}
	return value
}

func ContainsHan(text string) bool {
	for _, value := range text {
		if unicode.Is(unicode.Han, value) {
			return true
		}
	}
	return false
}

func translateValidationText(text string) (string, bool) {
	if matches := positiveIntegerPattern.FindStringSubmatch(text); len(matches) == 2 {
		return fmt.Sprintf("%s must be a positive integer", parameterName(matches[1])), true
	}
	if matches := nonNegativePattern.FindStringSubmatch(text); len(matches) == 2 {
		return fmt.Sprintf("%s must be a non-negative integer", parameterName(matches[1])), true
	}
	if matches := rangePattern.FindStringSubmatch(text); len(matches) == 5 {
		unit := validationUnit(matches[4])
		if unit != "" {
			unit = " " + unit
		}
		return fmt.Sprintf("%s must be between %s and %s%s", parameterName(matches[1]), matches[2], matches[3], unit), true
	}
	if matches := lengthRangePattern.FindStringSubmatch(text); len(matches) == 4 {
		return fmt.Sprintf("%s must be between %s and %s characters", parameterName(matches[1]), matches[2], matches[3]), true
	}
	if matches := maxLengthPattern.FindStringSubmatch(text); len(matches) == 3 {
		return fmt.Sprintf("%s must not exceed %s characters", parameterName(matches[1]), matches[2]), true
	}
	if matches := exceedsPattern.FindStringSubmatch(text); len(matches) == 4 {
		unit := validationUnit(matches[3])
		if unit != "" {
			unit = " " + unit
		}
		return fmt.Sprintf("%s must not exceed %s%s", parameterName(matches[1]), matches[2], unit), true
	}
	if matches := rfc3339Pattern.FindStringSubmatch(text); len(matches) == 2 {
		return fmt.Sprintf("%s must use RFC3339 format", parameterName(matches[1])), true
	}
	if matches := notBeforePattern.FindStringSubmatch(text); len(matches) == 3 {
		return fmt.Sprintf("%s must not be earlier than %s", parameterName(matches[1]), parameterName(matches[2])), true
	}
	if matches := booleanPattern.FindStringSubmatch(text); len(matches) == 3 {
		return fmt.Sprintf("%s must be true or false", parameterName(matches[1])), true
	}
	if matches := supportedPattern.FindStringSubmatch(text); len(matches) == 3 {
		return fmt.Sprintf("%s is not a supported %s", parameterName(matches[1]), parameterName(matches[2])), true
	}
	if matches := validHTTPStatusPattern.FindStringSubmatch(text); len(matches) == 2 {
		return fmt.Sprintf("%s must be a valid HTTP status code", parameterName(matches[1])), true
	}
	if matches := retryAfterPattern.FindStringSubmatch(text); len(matches) == 2 {
		return fmt.Sprintf("Retry after %s seconds.", matches[1]), true
	}
	return "", false
}

func validationUnit(value string) string {
	switch strings.TrimSpace(value) {
	case "个字符":
		return "characters"
	case "个文件名":
		return "filenames"
	case "个域名":
		return "domains"
	case "个", "项":
		return "items"
	case "条":
		return "entries"
	case "行":
		return "lines"
	case "字节":
		return "bytes"
	case "秒":
		return "seconds"
	case "分钟":
		return "minutes"
	case "小时":
		return "hours"
	case "天":
		return "days"
	case "年":
		return "years"
	case "KB", "KiB", "MB", "MiB", "GB", "GiB":
		return value
	default:
		return ""
	}
}

func parameterName(value string) string {
	value = strings.TrimSpace(value)
	if translated, ok := englishTerms[value]; ok {
		return translated
	}
	return value
}

func translateStructuredErrorText(text string) (string, bool) {
	patterns := []struct {
		suffix string
		format string
	}{
		{"参数格式不正确", "The %s parameters have an invalid format"},
		{"参数格式错误", "The %s parameters have an invalid format"},
		{"参数无效", "The %s parameters are invalid"},
		{"不存在", "%s does not exist"},
		{"不可用，请稍后重试", "%s is unavailable. Please try again later"},
		{"不可用", "%s is unavailable"},
		{"无效", "%s is invalid"},
		{"不能为空", "%s must not be empty"},
		{"不完整", "%s is incomplete"},
		{"超时", "%s timed out"},
	}
	for _, pattern := range patterns {
		if !strings.HasSuffix(text, pattern.suffix) {
			continue
		}
		subject := strings.TrimSpace(strings.TrimSuffix(text, pattern.suffix))
		if translated, ok := englishTerms[subject]; ok {
			return fmt.Sprintf(pattern.format, translated), true
		}
	}

	if strings.HasSuffix(text, "失败") {
		body := strings.TrimSpace(strings.TrimSuffix(text, "失败"))
		for _, action := range englishActions {
			if !strings.HasPrefix(body, action.zh) {
				continue
			}
			resource := strings.TrimSpace(strings.TrimPrefix(body, action.zh))
			if translated, ok := englishTerms[resource]; ok {
				return fmt.Sprintf("Failed to %s %s", action.en, translated), true
			}
		}
	}
	return "", false
}

var englishActions = []struct {
	zh string
	en string
}{
	{"批量删除", "delete in batch"},
	{"彻底删除", "permanently delete"},
	{"远程下载", "download"},
	{"重新生成", "regenerate"},
	{"读取", "read"},
	{"查询", "query"},
	{"获取", "retrieve"},
	{"创建", "create"},
	{"更新", "update"},
	{"删除", "delete"},
	{"保存", "save"},
	{"打开", "open"},
	{"关闭", "close"},
	{"取消", "cancel"},
	{"执行", "execute"},
	{"同步", "synchronize"},
	{"启动", "start"},
	{"发布", "publish"},
	{"生成", "generate"},
	{"校验", "validate"},
	{"导出", "export"},
	{"导入", "import"},
	{"清理", "clean up"},
	{"清空", "empty"},
	{"修改", "modify"},
	{"新增", "create"},
	{"订阅", "subscribe to"},
	{"搜索", "search for"},
	{"移动", "move"},
	{"复制", "copy"},
	{"重命名", "rename"},
	{"恢复", "restore"},
	{"分配", "assign"},
	{"测试", "test"},
	{"处理", "process"},
	{"构建", "build"},
	{"拉取", "pull"},
	{"推送", "push"},
	{"撤销", "revoke"},
	{"停止", "stop"},
	{"安装", "install"},
	{"发送", "send"},
	{"检查", "check"},
}

var englishTerms = map[string]string{
	"page":           "page",
	"pageSize":       "pageSize",
	"offset":         "offset",
	"limit":          "limit",
	"cursor":         "cursor",
	"lines":          "lines",
	"pid":            "pid",
	"id":             "id",
	"websiteId":      "websiteId",
	"页码":             "page",
	"每页数量":           "page size",
	"统计天数":           "statistics day count",
	"计划任务 ID":        "scheduled task ID",
	"执行记录 ID":        "execution record ID",
	"审计日志 ID":        "audit event ID",
	"备忘录 ID":         "note ID",
	"请求":             "request",
	"请求参数":           "request",
	"用户":             "user",
	"用户身份":           "user identity",
	"用户组":            "user group",
	"权限":             "permission",
	"权限格式":           "permission format",
	"权限上下文":          "authorization context",
	"登录状态":           "login session",
	"登录会话":           "login session",
	"主登录会话":          "primary login session",
	"会话":             "session",
	"会话标识":           "session identifier",
	"会话服务":           "session service",
	"访问令牌":           "access token",
	"终端票据":           "terminal ticket",
	"终端票据声明":         "terminal ticket claims",
	"终端隔离环境":         "terminal isolation environment",
	"终端审计链":          "terminal audit chain",
	"Web 终端":         "Web terminal",
	"服务器":            "server",
	"服务器连接":          "server connection",
	"数据库":            "database",
	"数据库服务":          "database service",
	"数据库连接":          "database connection",
	"数据库连接列表":        "database connection list",
	"数据库连接参数":        "database connection",
	"数据库连接请求":        "database connection request",
	"数据库连接标识":        "database connection identifier",
	"数据库连接测试":        "database connection test",
	"数据库实例":          "database instance",
	"数据库实例列表":        "database instance list",
	"数据库实例请求":        "database instance request",
	"封禁或解封原因":        "ban or unban reason",
	"规则名称":           "rule name",
	"数据库实例删除":        "database deletion",
	"数据库标识":          "database identifier",
	"数据库查询":          "database query",
	"数据库同步":          "database synchronization",
	"数据库凭据更新":        "database credential update",
	"数据库任务":          "database task",
	"数据库任务服务":        "database task service",
	"数据库任务日志":        "database task log",
	"数据库备份":          "database backup",
	"数据库恢复":          "database restore",
	"Redis 查询":       "Redis query",
	"Redis 键列表":      "Redis key list",
	"网站":             "website",
	"网站列表":           "website list",
	"网站服务":           "website service",
	"网站任务":           "website task",
	"网站任务服务":         "website task service",
	"网站任务日志":         "website task log",
	"网站备份":           "website backup",
	"网站恢复":           "website restore",
	"网站证书":           "website certificate",
	"网站设置":           "website settings",
	"网站日志":           "website log",
	"网站配置":           "website configuration",
	"网站当前配置":         "current website configuration",
	"网站配置快照状态":       "website configuration snapshot status",
	"网站状态切换":         "website status change",
	"证书任务":           "certificate task",
	"证书任务服务":         "certificate task service",
	"证书任务日志":         "certificate task log",
	"证书签发":           "certificate issuance",
	"软件":             "software",
	"软件分类":           "software categories",
	"软件列表":           "software list",
	"软件安装":           "software installation",
	"软件卸载":           "software removal",
	"软件探测":           "software inspection",
	"软件任务":           "software task",
	"软件任务服务":         "software task service",
	"软件任务日志":         "software task log",
	"软件任务统计":         "software task statistics",
	"软件安装日志":         "software installation log",
	"软件商城同步状态":       "software catalog synchronization status",
	"软件数量":           "software count",
	"组件":             "component",
	"组件服务":           "component service",
	"组件服务状态":         "component service status",
	"组件健康状态":         "component health status",
	"组件安装记录":         "component installation record",
	"组件配置":           "component configuration",
	"组件配置历史":         "component configuration history",
	"组件配置应用":         "component configuration apply",
	"组件配置预览":         "component configuration preview",
	"组件配置任务":         "component configuration task",
	"服务控制":           "service control",
	"服务控制任务":         "service control task",
	"服务动作":           "service action",
	"容器":             "container",
	"容器任务":           "container task",
	"容器任务日志":         "container task log",
	"容器创建任务":         "container creation task",
	"容器资源":           "container resource",
	"容器配置":           "container configuration",
	"容器管理请求":         "container management request",
	"容器列表":           "container list",
	"容器详情":           "container details",
	"容器实时指标":         "container real-time metrics",
	"容器日志":           "container logs",
	"容器状态操作":         "container state operation",
	"容器批量操作":         "container batch operation",
	"容器任务列表":         "container task list",
	"容器任务详情":         "container task details",
	"容器任务事件":         "container task events",
	"容器镜像":           "container image",
	"容器镜像列表":         "container image list",
	"容器镜像详情":         "container image details",
	"容器镜像标签":         "container image tag",
	"容器镜像构建缓存":       "container image build cache",
	"未使用容器镜像":        "unused container images",
	"容器网络":           "container network",
	"容器网络列表":         "container network list",
	"容器网络详情":         "container network details",
	"未使用容器网络":        "unused container networks",
	"容器存储卷":          "container volume",
	"容器存储卷列表":        "container volume list",
	"容器存储卷详情":        "container volume details",
	"未使用容器存储卷":       "unused container volumes",
	"容器镜像仓库":         "container registry",
	"容器镜像仓库列表":       "container registry list",
	"容器镜像仓库连接":       "container registry connection",
	"容器运行配置":         "container runtime configuration",
	"Docker 运行时状态":   "Docker runtime status",
	"Docker 运行时服务操作": "Docker runtime service operation",
	"Compose 项目列表":   "Compose project list",
	"Compose 模板":     "Compose template",
	"Compose 模板列表":   "Compose template list",
	"Compose 模板详情":   "Compose template details",
	"Docker操作":       "Docker operation",
	"Docker镜像拉取":     "Docker image pull",
	"Docker运行时":      "Docker runtime",
	"配置":             "configuration",
	"配置内容":           "configuration content",
	"配置文件":           "configuration file",
	"配置快照":           "configuration snapshot",
	"配置快照状态":         "configuration snapshot status",
	"配置差异":           "configuration diff",
	"配置历史":           "configuration history",
	"配置恢复预览":         "configuration restore preview",
	"配置恢复任务":         "configuration restore task",
	"当前配置":           "current configuration",
	"当前实际配置":         "current effective configuration",
	"当前组件配置":         "current component configuration",
	"回滚预览":           "rollback preview",
	"回滚快照":           "rollback snapshot",
	"回滚请求":           "rollback request",
	"操作":             "operation",
	"操作预览":           "operation preview",
	"预览请求":           "preview request",
	"审批单":            "approval request",
	"审批通过":           "approval approval",
	"审批拒绝":           "approval rejection",
	"审批请求":           "approval request",
	"审计服务":           "audit service",
	"审计日志":           "audit log",
	"审计统计":           "audit statistics",
	"审计链校验":          "audit chain verification",
	"导出审计日志":         "audit log export",
	"运行日志":           "runtime log",
	"运行日志服务":         "runtime log service",
	"运行日志统计":         "runtime log statistics",
	"运行日志查询":         "runtime log query",
	"计划任务":           "scheduled task",
	"计划任务服务":         "scheduled task service",
	"计划任务查询":         "scheduled task query",
	"计划任务日志":         "scheduled task log",
	"计划任务日志查询":       "scheduled task log query",
	"运行中任务":          "running tasks",
	"执行记录":           "execution record",
	"执行配置回滚":         "configuration rollback",
	"监控":             "monitoring",
	"监控操作":           "monitoring operation",
	"监控服务":           "monitoring service",
	"监控请求":           "monitoring request",
	"监控摘要":           "monitoring summary",
	"监控指标":           "monitoring metrics",
	"监控历史":           "monitoring history",
	"监控指标查询":         "monitoring metrics query",
	"监控历史查询":         "monitoring history query",
	"告警规则":           "alert rule",
	"告警规则列表":         "alert rule list",
	"告警规则更新":         "alert rule update",
	"告警规则静默":         "alert rule silence",
	"告警规则静默状态":       "alert rule silence state",
	"告警事件":           "alert event",
	"告警事件查询":         "alert event query",
	"通知通道":           "notification channel",
	"通知通道列表":         "notification channel list",
	"通知通道更新":         "notification channel update",
	"通知投递记录":         "notification delivery record",
	"通知投递记录查询":       "notification delivery record query",
	"测试通知":           "test notification",
	"组件健康检查":         "component health check",
	"组件健康静默状态":       "component health silence state",
	"组件健康静默":         "component health silence",
	"防火墙":            "firewall",
	"防火墙操作":          "firewall operation",
	"防火墙状态":          "firewall status",
	"防火墙规则列表":        "firewall rule list",
	"防火墙规则批量操作":      "firewall rule batch operation",
	"防火墙服务":          "firewall service",
	"防火墙 Ping 响应设置":  "firewall ping response setting",
	"防火墙请求":          "firewall request",
	"防火墙参数":          "firewall",
	"防火墙规则":          "firewall rule",
	"防火墙规则创建":        "firewall rule creation",
	"防火墙规则更新":        "firewall rule update",
	"防火墙规则删除":        "firewall rule deletion",
	"防火墙规则状态":        "firewall rule state",
	"防火墙批量操作":        "firewall batch operation",
	"防火墙停止":          "firewall stop",
	"防火墙 Ping 设置":    "firewall ping setting",
	"端口转发":           "port forwarding",
	"端口转发查询":         "port forwarding query",
	"端口转发创建":         "port forwarding creation",
	"端口转发更新":         "port forwarding update",
	"端口转发删除":         "port forwarding deletion",
	"端口转发状态":         "port forwarding state",
	"端口转发列表":         "port forwarding list",
	"自动封禁配置":         "automatic blocking configuration",
	"自动封禁任务":         "automatic blocking task",
	"堡垒机":            "bastion host",
	"堡垒机操作":          "bastion host operation",
	"堡垒机服务":          "bastion host service",
	"堡垒机请求":          "bastion host request",
	"堡垒机请求处理":        "bastion host request processing",
	"堡垒机服务器":         "bastion host server",
	"堡垒机服务器列表":       "bastion host server list",
	"堡垒机服务器详情":       "bastion host server details",
	"堡垒机服务器 SSH 连接":  "bastion host server SSH connection",
	"堡垒机服务器监控指标":     "bastion host server monitoring metrics",
	"Panel 备份":       "Panel backup",
	"Panel 备份服务":     "Panel backup service",
	"Panel 恢复状态":     "Panel restore status",
	"面板访问配置":         "Panel access configuration",
	"面板访问配置快照状态":     "Panel access configuration snapshot status",
	"访问配置应用状态":       "access configuration apply status",
	"访问配置应用任务":       "access configuration apply task",
	"面板更新":           "Panel update",
	"面板更新操作":         "Panel update operation",
	"面板更新检查":         "Panel update check",
	"面板更新请求":         "Panel update request",
	"面板更新状态":         "Panel update status",
	"面板可用更新":         "available Panel updates",
	"面板更新任务":         "Panel update task",
	"面板基础信息":         "Panel basic information",
	"系统信息":           "system information",
	"系统监控信息":         "system monitoring information",
	"系统标题":           "system title",
	"磁盘信息":           "disk information",
	"进程列表":           "process list",
	"进程详情":           "process details",
	"进程":             "process",
	"备忘录":            "note",
	"备忘录列表":          "note list",
	"备忘录数量":          "note count",
	"字典":             "dictionary",
	"字典列表":           "dictionary list",
	"字典项":            "dictionary item",
	"文件":             "file",
	"文件或目录":          "file or directory",
	"文件服务":           "file service",
	"文件操作记录服务":       "file operation history service",
	"文件操作记录":         "file operation history",
	"文件信息":           "file information",
	"文件属性":           "file attributes",
	"文件内容":           "file content",
	"文件当前版本":         "current file version",
	"目录":             "directory",
	"目录树":            "directory tree",
	"回收站":            "trash",
	"存储容量":           "storage capacity",
	"分享":             "share",
	"分享记录":           "share record",
	"分享信息":           "share information",
	"分享文件":           "shared file",
	"分享下载记录":         "share download record",
	"分享令牌":           "share token",
	"收藏":             "favorite",
	"收藏列表":           "favorite list",
	"收藏记录":           "favorite record",
	"收藏文件":           "favorite file",
	"收藏路径":           "favorite path",
	"压缩包":            "archive",
	"压缩源":            "archive source",
	"复制源":            "copy source",
	"目标文件":           "target file",
	"上传文件":           "uploaded file",
	"下载文件":           "downloaded file",
	"下载文件信息":         "download file information",
	"图片":             "image",
	"图片信息":           "image information",
	"图片内容":           "image content",
	"预览图片":           "preview image",
	"图片预览票据":         "image preview ticket",
	"角色清单":           "role list",
	"用户列表":           "user list",
	"用户资料":           "user profile",
	"用户创建":           "user creation",
	"用户角色":           "user roles",
	"用户密码重置":         "user password reset",
	"密码修改":           "password change",
	"密码校验":           "password verification",
	"二次认证状态":         "secondary authentication status",
	"二次认证":           "secondary authentication",
	"动态口令认证":         "TOTP authentication",
	"动态口令设置":         "TOTP setup",
	"动态口令恢复码":        "TOTP recovery codes",
	"账号安全设置":         "account security settings",
	"账号安全请求":         "account security request",
	"登录会话列表":         "login session list",
	"其他登录会话":         "other login sessions",
	"指定登录会话":         "the specified login session",
	"已确认的操作预览":       "the confirmed operation preview",
	"网站列表查询":         "website list query",
	"网站创建":           "website creation",
	"网站更新":           "website update",
	"网站删除":           "website deletion",
	"网站状态更新":         "website status update",
	"登录请求":           "login request",
	"终端会话":           "terminal session",
	"终端会话票据":         "terminal session ticket",
	"CPU权重":          "CPU weight",
	"CPU限制":          "CPU limit",
	"内存限制":           "memory limit",
	"网站端口":           "website port",
	"面板端口":           "Panel port",
	"转发端口":           "forwarding port",
	"镜像文件大小":         "image file size",
	"统计周期":           "statistics period",
	"时间":             "time",
	"开始时间":           "start time",
	"结束时间":           "end time",
	"审批状态":           "approval status",
	"审批模块":           "approval module",
	"历史样本查询范围":       "historical sample query range",
	"历史样本查询结束时间":     "historical sample query end time",
	"密码长度":           "password length",
	"备注":             "remark",
	"IP 归属地":         "IP geolocation",
	"伪静态规则":          "rewrite rules",
	"IP 规则":          "IP rules",
	"域名":             "domain names",
	"自签证书域名":         "self-signed certificate domains",
	"自签证书有效期":        "self-signed certificate validity period",
	"续期提前天数":         "renewal lead time in days",
	"编排模板描述":         "orchestration template description",
	"编排模板内容":         "orchestration template content",
	"Docker 配置":      "Docker configuration",
	"读取当前配置":         "read current configuration",
	"创建回滚快照":         "create rollback snapshot",
	"应用目标配置":         "apply target configuration",
}

var englishErrorTexts = map[string]string{
	"选择的 Nginx 安装目录已被 Tengine 使用，请选择独立目录。现有 Tengine 文件和服务未被修改。": "Tengine is using the selected Nginx installation directory. Choose a separate directory. Existing Tengine files and services were preserved.",
	"检测到 Tengine 正在使用原 Nginx 服务的运行路径，请核对安装目录；现有服务受保护":           "Tengine was detected at the original Nginx service path. Check the installation directory. The existing service is protected.",
	"network 不能为空，请填写网络名称":         "Enter a network name in network.",
	"network 和 networks 必须指定同一个网络": "network and networks must specify the same single network.",

	"id 与 userId 必须指向同一用户": "id and userId must identify the same user",
	"id 必须是正整数":            "id must be a positive integer",
	"只有超级管理员可以重置其他用户的密码":   "Only a super administrator can reset another user's password",
	"目标用户无效":               "Invalid target user",
	"彻底删除需要确认同一文件路径":       "Permanent deletion requires confirmation of the same file path",
	"彻底删除文件或目录失败":          "Failed to permanently delete the file or directory",
	"读取 PHP 运行时失败":         "Failed to read PHP runtimes",
	"组件脚本被系统信号终止，请查看任务阶段及日志，并核对主机是否重启、进程被手动终止或触发资源限制；终止信号本身不能确定根因": "The component script was terminated by a system signal. Check task logs, host restarts, manual termination and resource limits; the signal alone does not identify the cause.",

	"无权执行数据库备份任务": "You do not have permission to run database backup tasks.",
	"请选择有效的数据库连接；本机服务已运行时，请先添加并测试本机连接":        "Select a valid database connection. If the local service is running, add and test its connection first.",
	"数据库连接不存在，请刷新连接列表或添加并测试本机连接":              "Database connection does not exist. Refresh the connection list or add and test the local connection.",
	"数据库名称已存在，请使用其他名称或同步已有数据库":                "Database name already exists. Choose another name or sync the existing database.",
	"同名数据库账号已存在，请使用其他数据库名称":                   "A database account with this name already exists. Choose another database name.",
	"系统数据库名称保留，不能用于创建数据库":                     "System database names are reserved.",
	"请选择有效的数据库连接":                             "Select a valid database connection.",
	"数据库类型仅支持 mysql 或 redis":                  "Database type must be mysql or redis.",
	"请选择有效的 Redis 连接及逻辑数据库":                   "Select a valid Redis connection and logical database.",
	"数据库密码必须为 12–128 字节，且不能包含空字符或首尾空白":        "Database passwords must contain 12\u2013128 bytes, without null bytes or leading/trailing whitespace.",
	"当前仅支持恢复到原数据库；跨库导入请使用经过审核的迁移流程":           "Restore currently supports the original database only. Use a reviewed migration process for cross-database imports.",
	"phpMyAdmin 文件不存在，请从软件商店安装或修复 phpMyAdmin": "phpMyAdmin files are missing. Install or repair phpMyAdmin from Software store.",
	"phpMyAdmin 入口检查失败":                       "phpMyAdmin entry check failed.",
	"phpMyAdmin Web 入口不可用":                    "phpMyAdmin web entry is unavailable.",
	"请在软件商店修复 phpMyAdmin，并检查默认站点、PHP-FPM 和 Web 服务配置；安装记录或目录存在不代表入口可访问。": "Repair phpMyAdmin from Software store and check the default site, PHP-FPM and web server configuration. Installation records and directories do not prove the entry works.",
	"无权创建数据库备份任务":            "You do not have permission to create database backup tasks.",
	"请选择有效的 MySQL 数据库":       "Select a valid MySQL database.",
	"请选择已同步的 MySQL 数据库":      "Select a synced MySQL database.",
	"数据库备份任务缺少操作者，请重新保存计划任务": "The backup schedule has no operator. Save the schedule again.",
	"数据库备份任务操作者已无执行权限":       "The backup schedule operator no longer has the required permissions.",

	"安全入口路径必须以 / 开头，后接 10–20 位大小写字母或数字；不能使用保留路径 /v1、/health 或 /favicon.ico": "The secure entry path must start with / followed by 10\u201320 case-sensitive letters or digits. Reserved paths /v1, /health and /favicon.ico are not allowed.",
	"无法获取组件操作保护锁，尚未执行任何系统变更；请检查 Panel 运行目录权限和磁盘空间后重试":                       "The component operation lock could not be acquired. No system changes have started; check Panel runtime directory permissions and disk space before retrying.",
	"Panel 正在更新，组件操作尚未执行；请等待面板更新完成后重试":                                      "Panel is being updated. The component operation has not started; retry after the Panel update finishes.",
	"已有面板更新或组件操作正在执行，请等待完成后再更新面板":                                           "A Panel update or component operation is running. Wait for it to finish before updating Panel.",

	"容器未保存请求的内存限制，已停止创建，请检查 Docker 资源限制支持": "The requested container memory limit was not saved. Creation stopped; check Docker resource limit support.",
	"容器未保存请求的重启策略，已停止创建，请检查 Docker 配置":     "The requested container restart policy was not saved. Creation stopped; check Docker configuration.",
	"重启策略重试次数无效": "Invalid restart policy retry count",

	"容器内存限制冲突": "Conflicting container memory limits",
	"memoryLimitMB、memoryLimit 和 memory 的单位均为 MB，同时提供时必须相同": "memoryLimitMB, memoryLimit and memory are all measured in MB and must agree when supplied together.",
	"容器重启策略冲突":                          "Conflicting container restart policies",
	"restart 与 restartPolicy 同时提供时必须相同": "restart and restartPolicy must agree when supplied together.",
	"数据库名称必须以字母开头，仅允许字母、数字和下划线，不能包含连字符，最长 64 个字符": "The database name must start with a letter and contain only letters, digits or underscores (no hyphens), with at most 64 characters.",
	"数据库名称用于创建同名专用用户，最长 32 个字符":                   "The database name is also used for its dedicated user and must be at most 32 characters.",
	"数据库编码仅支持 utf8mb4、utf8mb3、utf8、gbk 或 big5":    "The database encoding must be utf8mb4, utf8mb3, utf8, gbk or big5.",
	"软件卸载参数无效":             "Invalid software uninstall parameters",
	"卸载参数 name 与 key 必须相同": "Uninstall parameters name and key must agree.",
	"请提供待卸载软件的 name 或 key，例如 fail2ban；version 可省略并使用已安装版本":                               "Provide name or key for the software to uninstall, for example fail2ban. Omit version to use the installed version.",
	"日志参数 fn、id 和 taskId 必须指向同一任务":                                                       "Log parameters fn, id and taskId must refer to the same task.",
	"请提供软件任务 ID，例如 id 或 taskId；不接受日志文件路径":                                                "Provide a software task ID using id or taskId. Log file paths are not accepted.",
	"待卸载软件没有已安装版本，请刷新软件状态后重试":                                                            "No installed version was found for this software. Refresh the software status and retry.",
	"组件脚本被信号终止，尚未确认操作成功；请查看任务日志并核对 Panel 重启、任务取消或外部进程终止情况后重试":                            "The component script was terminated by a signal; success has not been confirmed. Review the task log for Panel restarts, cancellation or external process termination before retrying.",
	"宿主机端口已被占用，请为 Compose 服务分配不同的宿主机端口后重试":                                               "A host port is already in use. Assign distinct host ports to the Compose services and retry.",
	"Fail2ban 服务已运行，但尚未启用防护规则；请创建并启用 SSH 或其他防护策略，当前尚未提供自动防护":                             "Fail2ban is running but no protection rules are enabled. Create and enable an SSH or other protection policy; automatic protection is not active.",
	"无法读取 Fail2ban 防护规则状态，请检查任务日志和 fail2ban-client status":                               "Unable to read Fail2ban protection rules. Check the task log and fail2ban-client status.",
	"启用 SSH 基础防护（可能封禁远程登录 IP）":                                                           "Enable basic SSH protection (may ban remote login IPs)",
	"根路径 / 由网站类型管理，不能在附加路径规则中覆盖；整站反代请创建反向代理类型的网站":                                        "The root path / is managed by the website type and cannot be overridden by additional path rules. For a whole-site proxy, create a Proxy website.",
	"站点路径必须以 / 开头，例如 /app，且不能包含空白、越界或配置控制字符":                                             "The path must start with /, for example /app, and cannot contain whitespace, traversal or configuration control characters.",
	"不能覆盖 ACME 证书验证路径":                                                                   "The ACME certificate validation path cannot be overridden.",
	"反向代理目标必须包含 http:// 或 https:// 和主机，例如 http://127.0.0.1:9000":                         "The proxy target must include http:// or https:// and a host, for example http://127.0.0.1:9000.",
	"反向代理目标包含不安全字符":                                                                      "The proxy target contains unsafe characters. Remove whitespace and configuration control characters.",
	"反向代理 Host 必须是域名、IP、$host 或 $http_host":                                              "The proxy Host must be a domain, IP, $host or $http_host.",
	"Redis 安全升级未完成，请选择已发布的 7.4.12+（7.4.x）或 8.12.x；现有 7.4 默认保持同分支，8.4 已停止维护，其数据不可降级至 7.4": "Redis security remediation is incomplete. Select a published Redis 7.4.12+ in 7.4.x or Redis 8.12.x. Keep installed 7.4 on its branch by default. Redis 8.4 is end-of-life; never downgrade its data to 7.4.",
	"Redis 版本被安装安全策略禁止":                                                                  "The Redis version is blocked by the installation security policy",
	"Node.js 版本被安装安全策略禁止":                                                                "The Node.js version is blocked by the installation security policy",
	"Apache 版本被安装安全策略禁止":                                                                 "The Apache version is blocked by the installation security policy",
	"Adminer 版本被安装安全策略禁止":                                                                "The Adminer version is blocked by the installation security policy",
	"PHP 版本被安装安全策略禁止":                                                                    "The PHP version is blocked by the installation security policy",
	"组件操作失败":                                                                             "The component operation failed",
	"请刷新软件目录并选择已发布的受支持安全版本。":                                                             "Refresh the software catalog and select a published, supported security release.",
	"请刷新软件目录并选择已发布的受支持安全版本；不要降低现有数据的版本。":                                                 "Refresh the software catalog and select a published, supported security release; do not downgrade existing data.",
	"Node.js 安全升级未完成，请选择已发布的 Node.js 22.23.5+（22.x 分支），并先升级至受支持系统；Node.js 16 已停止安全维护，CentOS 7 不支持新装": "Node.js security remediation is incomplete. Select a published Node.js 22.23.5+ package in the 22.x branch on a qualified OS. Node.js 16 is end-of-life; migrate CentOS 7 before installing.",
	"Apache 安全升级未完成，请选择已发布的 Apache 2.4.72+ 组件包，并同步更新 nghttp2 和 APR-util 依赖":                          "Apache security remediation is incomplete. Select a published Apache 2.4.72+ component package with updated nghttp2 and APR-util dependencies.",
	"Adminer 安全升级未完成，请选择已发布的 Adminer 6.3.1+，并使用 PHP 5.4+；旧版本存在 SQLite 文件写入及 HTML 属性注入风险":             "Adminer security remediation is incomplete. Select a published Adminer 6.3.1+ release with PHP 5.4+; older releases have SQLite file-write and login-page injection risks.",
	"PHP-FPM 不支持平滑重载，请先修复托管服务的重载能力，再安装或配置 Adminer":                                                   "PHP-FPM does not support graceful reload. Repair the managed service reload capability before installing or configuring Adminer.",
	"PHP-FPM 平滑重载失败，Adminer 正在恢复原文件和访问策略，请检查服务日志后重试":                                                 "PHP-FPM graceful reload failed. Adminer is restoring the previous files and access policy. Check the service logs before retrying.",

	"path 必须包含目标名称，例如 /tmp/example.txt；不接受单独的 name 字段":                                                                                             "path must include the target name, for example /tmp/example.txt; a separate name field is not accepted",
	"请仅使用 type=file 或 type=dir 指定创建类型；不接受 isDir 字段":                                                                                                "Use type=file or type=dir to select the object type; isDir is not accepted",
	"path 指向已有目录；请填写包含新文件名的完整目标路径":                                                                                                                 "path points to an existing directory; provide the complete target path including the new file name",
	"运行组操作锁已被占用，请等待相关任务结束后重试；若持续占用，请核对任务和锁记录，勿直接删除锁":                                                                                               "The runtime group operation lock is held. Wait for the related task to finish before retrying. If it remains held, inspect the task and lock records; do not delete the lock directly.",
	"无法获取运行组操作锁，组件操作尚未执行；请检查 Panel 服务日志、数据库写入权限和磁盘空间后重试":                                                                                           "The runtime group operation lock could not be acquired. The component operation has not started. Check the Panel service logs, database write permissions, and disk space before retrying.",
	"PHP Session upload progress 存在冲突配置，请关闭额外 INI 或 FPM 池中的启用项后重试安全升级":                                                                             "Conflicting PHP Session upload progress settings were found. Disable the enabling overrides in additional INI files or FPM pools, then retry the security upgrade.",
	"检测到需要迁移的 PHP 扩展，请先准备与目标 PHP ABI 兼容的扩展；原配置和服务未替换":                                                                                              "PHP extensions require migration. Prepare extensions compatible with the target PHP ABI before upgrading; the existing configuration and service were preserved.",
	"PHP 安全升级未完成，当前版本可能仍受 GHSA-658j-r8rw-q6mx / CVE-2026-109618 / CVE-2026-109619 影响；请选择已发布的 PHP 8.2.36+、8.3.37+、8.4.28+ 或 8.5.13+，旧分支迁移需显式选择目标版本": "PHP security remediation is incomplete. The runtime may still be affected by GHSA-658j-r8rw-q6mx / CVE-2026-109618 / CVE-2026-109619. Select a published PHP 8.2.36+, 8.3.37+, 8.4.28+ or 8.5.13+ release; migration from an older branch requires an explicit target.",
	"历史快照未保存可恢复的结构化正文，不能执行回滚":                                                                                                                      "The historical snapshot does not contain restorable structured content and cannot be rolled back.",
	"任务 ID 必须是正整数":                                "Task ID must be a positive integer",
	"节点任务不存在":                                     "The cluster node task does not exist",
	"读取节点任务详情失败":                                  "Failed to read the cluster node task details",
	"节点名称不能为空":                                    "Node name must not be empty",
	"Panel 地址必须是有效的 HTTP 或 HTTPS URL":             "The Panel address must be a valid HTTP or HTTPS URL",
	"Panel 地址已存在，请勿重复添加节点":                        "The Panel address is already registered. Do not add the same node again.",
	"节点名称、分组或标签长度超过限制":                            "The node name, group, or tags exceed the allowed length",
	"节点参数无效":                                      "The node parameters are invalid",
	"节点身份暂不可用，请稍后重试":                              "The node identity is temporarily unavailable. Try again later.",
	"地址身份验证失败，请稍后重试":                              "Address identity verification failed. Try again later.",
	"无法停止 PHP-FPM：运行中的 Web 服务器仍依赖该服务":             "PHP-FPM cannot be stopped because an active Web server still depends on it",
	"安装请求不能为空，请提供安装参数后重试":                         "The installation request cannot be empty. Provide the installation parameters and retry.",
	"version 与 software-version 参数不一致，请保持两者一致后重试": "version and software-version do not match. Keep both values identical and retry.",
	"port 与端口参数不一致，请保持两者一致后重试":                    "port and the port parameter do not match. Keep both values identical and retry.",
	"未填写软件标识 key，请提供要安装的软件后重试":                    "The software identifier key is empty. Provide the software to install and retry.",
	"未填写软件版本 version，请提供要安装的版本后重试":                "The software version is empty. Provide the version to install and retry.",
	"Web 服务器安装存在互斥冲突，请刷新软件状态后重试":                  "The Web server installation conflicts with an installed component. Refresh the software status and retry.",
	"未填写监听端口 port，请提供端口后重试":                       "The listening port is empty. Provide a port and retry.",
	"安装参数未填写，请补充必填参数后重试":                          "A required installation parameter is empty. Provide it and retry.",
	"PHP 版本必须是 8.x.y 格式，并且属于 Center 已发布的版本线":      "The PHP version must use the 8.x.y format and belong to a version line published by Center.",
	"MySQL 运行账户必须以小写字母或下划线开头，仅允许小写字母、数字、下划线和连字符，长度为 1-32 个字符":  "The MySQL runtime user must start with a lowercase letter or underscore, contain only lowercase letters, digits, underscores, and hyphens, and be 1-32 characters long.",
	"MySQL 登录用户必须以小写字母或下划线开头，仅允许小写字母、数字、下划线和连字符，长度为 1-32 个字符":  "The MySQL login user must start with a lowercase letter or underscore, contain only lowercase letters, digits, underscores, and hyphens, and be 1-32 characters long.",
	"MySQL 密码必须为 12-128 个字符，仅允许字母、数字及 _ @ % + = : , . ! # ? -": "The MySQL password must be 12-128 characters and contain only letters, digits, and _ @ % + = : , . ! # ? -.",
	"组件安装参数无效，请检查字段类型、格式和取值范围后重试":                              "The component installation parameters are invalid. Check their types, formats, and allowed ranges, then retry.",
	"MongoDB 版本必须是 8.0.17、8.0.32 或 9.0.8":                      "MongoDB version must be 8.0.17, 8.0.32, or 9.0.8.",
	"安装参数必须是规范化的绝对路径，请修正后重试":                                   "The installation parameter must be a normalized absolute path. Correct it and retry.",
	"安装参数不能使用过于宽泛的系统目录，请指定更具体的目录后重试":                           "The installation parameter cannot use an overly broad system directory. Specify a more specific directory and retry.",
	"角色、菜单或用户不存在":      "The role, menu, or user does not exist",
	"角色或菜单参数不合法":       "The role or menu parameters are invalid",
	"角色或菜单当前状态不允许此操作":  "The current role or menu state does not allow this operation",
	"内置资源或超级管理员身份不可修改": "Built-in resources and super administrator identity cannot be modified",
	"角色描述不合法":          "The role description is invalid",
	"容器标识无效":           "The container identifier is invalid",
	"容器标识不能为空、不能包含换行符，且不能以短横线开头。": "The container identifier must not be empty, contain line breaks, or start with a hyphen.",
	"Docker stats 读取超时":      "Docker stats timed out while reading container metrics",
	"Docker stats 权限不足":      "The Panel process does not have permission to read Docker stats",
	"目标容器不存在或已被删除":           "The target container does not exist or has been removed",
	"Docker stats 未返回指标":     "Docker stats returned no container metrics",
	"Docker 运行时不可用，无法读取实时指标": "The Docker runtime is unavailable, so real-time metrics cannot be read",
	"Docker stats 读取失败":      "Docker stats failed while reading container metrics",
	"容器详情正在刷新，请稍后重试":         "Container details are refreshing. Please try again later",
	"Docker 在容器重启期间未返回完整详情；请保留当前详情并稍后重新加载。": "Docker did not return complete details while the container was restarting. Keep the current details and reload them later.",
	"Docker日志不可读取": "The Docker logs cannot be read",
	"该容器使用的 Docker 日志驱动不支持通过 docker logs 读取，请检查 Docker 日志驱动配置或改用主机日志查看。": "The Docker log driver used by this container does not support docker logs. Check the Docker log-driver configuration or use the host logs instead.",
	"容器日志查询参数格式不正确": "The container log query parameters have an invalid format",
	"Docker 未返回完整容器实时指标，容器可能正在重启或 Docker daemon 尚未完成统计采样。": "Docker did not return complete real-time container metrics. The container may be restarting or the Docker daemon may not have completed a stats sample.",
	"Docker 未返回可用的错误摘要，请结合请求时间查看 Docker daemon 日志。":        "Docker did not return a usable error summary. Check the Docker daemon logs using the request time.",
	"Docker 未返回可用的容器启动错误摘要，请结合容器状态和 Docker daemon 日志继续诊断。": "Docker did not return a usable container-startup error summary. Continue diagnosing with the container state and Docker daemon logs.",
	"容器以 privileged 模式运行": "The container runs in privileged mode",
	"容器挂载了 Docker socket": "The container mounts the Docker socket",
	"容器挂载了宿主机根目录":         "The container mounts the host root directory",
	"容器使用了宿主机命名空间":        "The container uses the host namespace",
	"Docker stats 未在限定时间内返回容器实时指标，请检查 Docker daemon 状态、容器运行状态和面板请求超时设置后重试。":      "Docker stats did not return container metrics within the allowed time. Check the Docker daemon, container state, and Panel request timeout before retrying.",
	"面板进程无权访问 Docker daemon 或 Docker socket，请检查面板运行用户、Docker socket 所属用户组和访问权限。": "The Panel process cannot access the Docker daemon or Docker socket. Check the Panel user, the socket group, and its access permissions.",
	"Docker 未找到该容器，请刷新容器列表后重新打开详情。":                                              "Docker could not find the container. Refresh the container list and reopen its details.",
	"Docker 未返回容器实时指标，容器可能已停止或 Docker daemon 尚未完成统计采样。":                          "Docker returned no real-time container metrics. The container may have stopped or the Docker daemon may not have completed a stats sample.",
	"Docker daemon 当前不可用，请确认 Docker 服务已启动，并检查面板运行用户是否有访问 Docker socket 的权限。":     "The Docker daemon is currently unavailable. Verify that Docker is running and that the Panel process user can access the Docker socket.",
	"Docker 未能返回容器实时指标，请检查 Docker daemon、容器状态和面板运行用户权限后重试。":                      "Docker could not return real-time container metrics. Check the Docker daemon, container state, and Panel process permissions, then retry.",
	"镜像推送未在限定时间内完成，请检查目标 Registry 服务、网络连通性和镜像大小后重试。":                             "The image push did not finish within the allowed time. Check the target Registry service, network connectivity, and image size before retrying.",
	"容器镜像仓库域名解析失败":                     "Failed to resolve the container registry domain",
	"容器镜像仓库拒绝连接":                       "The container registry refused the connection",
	"容器镜像仓库网络不可达":                      "The container registry network is unreachable",
	"容器镜像仓库连接测试超时":                     "The container registry connection test timed out",
	"容器镜像仓库 TLS 证书校验失败":                "The container registry TLS certificate validation failed",
	"容器镜像仓库身份认证失败":                     "Container registry authentication failed",
	"容器镜像仓库拒绝当前访问":                     "The container registry denied access",
	"容器镜像仓库接口响应异常":                     "The container registry API returned an unexpected response",
	"容器镜像仓库连接测试失败":                     "The container registry connection test failed",
	"无法解析仓库域名，请检查仓库地址以及面板服务器的 DNS 配置。": "The registry domain could not be resolved. Check the registry address and the Panel server DNS configuration.",
	"目标地址可访问，但仓库服务未接受连接；请检查服务、端口和防火墙配置。":       "The target address is reachable, but the registry service refused the connection. Check the service, port, and firewall configuration.",
	"面板服务器当前没有到仓库的可用网络路由，请检查网络、路由和防火墙配置。":      "The Panel server has no network route to the registry. Check the network, routing, and firewall configuration.",
	"仓库未在限定时间内响应，请检查网络连通性和仓库服务状态。":             "The registry did not respond in time. Check network connectivity and the registry service status.",
	"请检查仓库证书的有效期、域名匹配和证书信任链。":                  "Check the registry certificate validity, domain match, and trust chain.",
	"仓库要求有效身份凭据，请检查是否启用认证以及用户名和密码是否正确。":        "The registry requires valid credentials. Check whether authentication is enabled and verify the username and password.",
	"仓库已收到请求但拒绝访问，请检查账号权限和仓库访问策略。":             "The registry received the request but denied access. Check the account permissions and registry access policy.",
	"目标地址未返回可接受的 Registry V2 响应，请确认地址和仓库服务配置。": "The target did not return an acceptable Registry V2 response. Verify the address and registry service configuration.",
	"请检查仓库地址、网络连通性和仓库服务状态后重试。":                 "Check the registry address, network connectivity, and service status, then try again.",
	"读取入侵防护数据失败":                 "Failed to read intrusion-protection data",
	"入侵防护参数无效，请检查后重试":            "The intrusion-protection parameters are invalid. Review them and try again",
	"规则已被其他操作修改，请刷新后重试":          "The policy was modified by another operation. Refresh it and try again",
	"该地址属于系统保护范围，不能封禁":           "This address is protected by the system and cannot be banned",
	"Fail2ban 未安装、未验证或服务不可用":     "Fail2ban is not installed, verified, or available",
	"目标入侵防护资源不存在":                "The requested intrusion-protection resource does not exist",
	"当前服务不支持任务事件流":               "The current service does not support task event streaming",
	"不允许指定私钥路径，请直接提交 privateKey": "A private-key path cannot be specified. Submit privateKey directly",
	"计划任务服务未初始化，无法执行当前操作；具体原因：":  "The scheduled-task service is not initialized, so the operation cannot be performed.",
	"实时订阅不支持 beforeId":           "Real-time streaming does not support beforeId",
	"指标查询范围必须为 0 到 31 天":         "The metrics query range must be between 0 and 31 days",
	"静默时间必须在 0 到 43200 分钟之间":     "The silence duration must be between 0 and 43200 minutes",
	"时间必须使用 RFC3339 格式":          "Time must use RFC3339 format",
	"历史样本查询结束时间不能早于开始时间":         "The historical sample query end time must not be earlier than the start time",
	"历史样本查询范围不能超过 31 天":          "The historical sample query range must not exceed 31 days",
	"eventType 无效":    "eventType is invalid",
	"severity 无效":     "severity is invalid",
	"resourceType 无效": "resourceType is invalid",
	"resourceId 过长":   "resourceId is too long",
	"status 无效":       "status is invalid",
	"第 ":              "Rule ",
	" 条规则的过期时间格式错误":   " has an invalid expiration-time format",
	"读取数据库账号失败":       "Failed to read the database account",
	"该数据库没有可读取的托管 MySQL 账号":   "The database has no readable Panel-managed MySQL account",
	"数据库账号凭据无法解密，可能已损坏或密钥已变更": "The database account credential cannot be decrypted and may be damaged or encrypted with a different key",
	"任务凭据已消费":     "The task credential has already been consumed",
	"任务凭据不可用":     "The task credential is unavailable",
	"确认文本必须为 ":    "The confirmation text must be ",
	"令牌校验失败：":     "Token validation failed: ",
	"当前接口要求权限：":   "The endpoint requires permission: ",
	"读取当前用户权限失败：": "Failed to load the current user permissions: ",
	"请在 %d 秒后重试。": "Retry after %d seconds.",
	"未找到与当前 HTTP 方法和路径匹配的接口路由：":         "No API route matches the current HTTP method and path: ",
	"从回收站恢复文件或目录失败":                     "Failed to restore the file or directory from the trash",
	"网站配置发布失败":                          "Failed to publish the website configuration",
	"网站配置更新失败":                          "Failed to update the website configuration",
	"网站已停用，无法读取运行配置":                    "The website is disabled, so its runtime configuration cannot be read",
	"网站已停用，当前没有运行配置文件":                  "The website is disabled and has no runtime configuration file",
	"未检测到可用 Nginx，请先安装并确保服务可执行文件可被面板访问": "No usable Nginx installation was detected. Install Nginx and make sure its executable is accessible to the Panel process",
	"数据库参数无效":                           "The database parameters are invalid",
	"未检测到可用 MySQL 实例，请先安装或修复 MySQL":     "No usable MySQL instance was detected. Install or repair MySQL first",
	"配置参数校验失败":                          "Configuration parameter validation failed",
	"配置已被其他操作修改，请刷新后重试":                 "The configuration was modified by another operation. Refresh it before retrying",
	"未找到 Docker 可执行文件（docker），请安装 Docker CLI/Engine，并确认 docker 已加入面板进程的 PATH。":             "The Docker executable was not found. Install Docker CLI/Engine and make sure docker is available in the Panel process PATH.",
	"Docker 客户端已安装，但无法连接 Docker 守护进程；请确认 Docker 服务已启动，并检查当前面板运行用户是否有访问 Docker socket 的权限。": "The Docker client is installed, but the daemon cannot be reached. Verify that Docker is running and that the Panel process user can access the Docker socket.",
	"无法确认 Docker 运行时状态；请检查 Docker 是否安装、服务是否启动，以及面板进程的 PATH 和 Docker socket 权限。":            "The Docker runtime status could not be determined. Check the installation, service status, Panel process PATH, and Docker socket permissions.",
	"请安装与当前 Docker CLI 兼容的 Compose 插件后重试。":                                                 "Install a Compose plugin compatible with the current Docker CLI, then retry.",
	"请确认 Docker 服务已启动，并检查面板运行用户是否有访问 Docker socket 的权限。":                                   "Verify that Docker is running and that the Panel process user can access the Docker socket.",
	"请检查 Docker daemon、网络、代理和镜像仓库状态后重试。":                                                   "Check the Docker daemon, network, proxy, and image registry status, then retry.",
	"请检查 Compose 项目状态、配置文件权限和 Docker 运行时后重试。":                                              "Check the Compose project state, configuration-file permissions, and Docker runtime, then retry.",

	"检测到 PostgreSQL 初始化目录挂载；官方镜像只会在空数据目录首次启动时执行脚本，已有数据卷或后续升级请使用 migrate 服务确保业务表完成迁移":                                                       "A PostgreSQL initialization-directory mount was detected. The official image runs those scripts only on the first start with an empty data directory. Use a migrate service for existing volumes or later upgrades to ensure application tables are migrated.",
	"检测到 PostgreSQL 服务，但未发现数据库迁移服务；POSTGRES_USER/POSTGRES_PASSWORD/POSTGRES_DB 只会初始化库和用户，不会创建业务表，请提供初始化 SQL 或 migrate 服务并让 backend 等待迁移完成": "A PostgreSQL service was detected without a database migration service. POSTGRES_USER/POSTGRES_PASSWORD/POSTGRES_DB initialize only the database and user, not application tables. Provide an initialization SQL script or a migrate service and make the backend wait for its completion.",
	"检测到数据库迁移服务，但没有业务服务通过 depends_on.condition=service_completed_successfully 等待迁移完成；请先完成建表再启动 backend":                                    "A database migration service was detected, but no application service waits for it with depends_on.condition=service_completed_successfully. Complete the schema migration before starting the backend.",
	"Compose 数据库迁移服务执行失败，业务表未完成初始化；请查看迁移服务日志并修复迁移命令":                                                                                       "The Compose database migration service failed, so application tables were not initialized. Check the migration-service logs and fix the migration command.",
	"数据库迁移服务执行失败，业务表未完成初始化，请查看迁移服务日志后重试":                                                                                                   "The database migration service failed, so application tables were not initialized. Check the migration-service logs and retry.",
	"数据库迁移顺序未配置，backend 必须等待 migrate 成功后再启动":                                                                                               "The database migration order is not configured. The backend must wait for migrate to succeed before starting.",
	"通道名称长度必须在 1 到 120 个字符之间":                    "The channel name must contain between 1 and 120 characters",
	"通知通道类型无效，目前仅支持 Webhook":                     "The notification channel type is invalid. Only Webhook is currently supported",
	"Webhook URL 格式不正确，请填写完整的 HTTPS 地址":          "The Webhook URL has an invalid format. Enter a complete HTTPS URL",
	"Webhook URL 必须使用公网 HTTPS 地址":                "The Webhook URL must be a publicly reachable HTTPS address",
	"Webhook URL 不能包含用户名、密码或片段标识（#）":             "The Webhook URL cannot contain a username, password, or fragment identifier (#)",
	"Webhook URL 不能使用 localhost 或本地域名":           "The Webhook URL cannot use localhost or a local domain",
	"Webhook URL 目标地址必须是公网可访问地址，不能使用内网、回环或保留 IP": "The Webhook URL target must be publicly reachable; private, loopback, or reserved IP addresses are not allowed",
	"规则不能为空": "The rule must not be empty",
	"规则类型必须是 port、ip、region 或 auto_block":  "The rule type must be one of port, ip, region, or auto_block",
	"规则方向必须是 in 或 out":                     "The rule direction must be either in or out",
	"协议必须是 tcp、udp、icmp 或 all":             "The protocol must be one of tcp, udp, icmp, or all",
	"策略必须是 allow 或 deny":                   "The policy must be either allow or deny",
	"地区规则必须填写地区名称":                         "A region rule must include a region name",
	"过期时间必须晚于当前时间":                         "The expiration time must be later than the current time",
	"单条规则展开后不能超过 100 个 IP/端口组合":            "A single rule must not expand to more than 100 IP/port combinations",
	"网站名称不能为空":                             "The website name must not be empty",
	"转发协议必须是 tcp 或 udp":                    "The forwarding protocol must be either tcp or udp",
	"自动封禁配置不能为空":                           "The automatic-blocking configuration must not be empty",
	"统计周期必须在 1-1440 分钟之间":                  "The statistics period must be between 1 and 1440 minutes",
	"过期时间格式必须是 RFC3339":                    "The expiration time must use RFC3339 format",
	"IP 仅支持 IPv4 地址或 CIDR 网段":              "IP values must be IPv4 addresses or CIDR networks",
	"不能创建会阻断全部 IPv4 入站流量的规则":               "A rule that blocks all IPv4 inbound traffic cannot be created",
	"过期规则不能重新启用，请先修改过期时间":                  "An expired rule cannot be enabled again. Update its expiration time first.",
	"请选择至少一条规则":                            "Select at least one rule",
	"单次批量操作不能超过 500 条规则":                   "A single batch operation cannot include more than 500 rules",
	"批量操作仅支持 enable、disable 或 delete":      "Batch operations support only enable, disable, or delete",
	"导入文件中没有规则":                            "The import file contains no rules",
	"单次最多导入 500 条规则":                       "At most 500 rules can be imported at once",
	"端口转发 ID 无效":                           "The port-forwarding ID is invalid",
	"端口转发不能为空":                             "Port forwarding must not be empty",
	"不能转发当前面板管理端口":                         "The current Panel management port cannot be forwarded",
	"目标地址必须是有效的 IPv4 地址":                   "The target address must be a valid IPv4 address",
	"UFW echo-request 规则缺少 ACCEPT/DROP 动作": "The UFW echo-request rule is missing an ACCEPT/DROP action",
	"未找到 UFW echo-request 规则":              "The UFW echo-request rule was not found",
	"下载容器任务日志失败":                           "Failed to download the container task log",
	"停用动态口令认证失败":                           "Failed to disable TOTP authentication",
	"创建安全模板任务失败":                           "Failed to create the security-template task",
	"启用动态口令认证失败":                           "Failed to enable TOTP authentication",
	"堡垒机请求处理失败":                            "Failed to process the bastion host request",
	"操作失败":                                 "The operation failed",
	"操作异常":                                 "The operation encountered an error",
	"操作执行失败，请稍后重试":                         "The operation failed. Please try again later",
	"更新安全模板任务失败":                           "Failed to update the security-template task",
	"系统处理异常，请稍后重试":                         "The server encountered an error. Please try again later",
	"系统错误":                                 "Server error",
	"请求参数无效，请检查提交内容":                       "The request parameters are invalid. Check the submitted data",
	"请求参数格式不正确，请检查字段类型和格式":                 "The request parameters have an invalid format. Check field types and formats",
	"请求参数错误":                               "Invalid request parameters",
	"请求失败":                                 "The request failed",
	"Cookie 会话请求的 Origin 与当前面板地址不匹配。":      "The Origin of the cookie-authenticated request does not match the current Panel address.",
	"Docker操作失败":                           "The Docker operation failed",
	"Docker运行时不可用，请先安装并启动 Docker 后重试":      "The Docker runtime is unavailable. Install and start Docker before retrying",
	"Docker镜像拉取失败":                         "Failed to pull the Docker image",
	"SSH 会话票据参数格式不正确":                      "The SSH session ticket parameters have an invalid format",
	"Web 终端未启用":                            "The Web terminal is not enabled",
	"order 仅支持 asc 或 desc":                 "order must be either asc or desc",
	"page 必须是大于等于 1 的整数":                   "page must be an integer greater than or equal to 1",
	"sort 仅支持 pid、cpu、memory 或 name":       "sort must be one of pid, cpu, memory, or name",
	"type 仅支持 access 或 error":              "type must be either access or error",
	"上传文件过大":                               "The uploaded file is too large",
	"上传路径无效":                               "The upload path is invalid",
	"不支持的操作类型":                             "The operation type is not supported",
	"不支持的组件服务":                             "The component service is not supported",
	"不支持的证书审批动作":                           "The certificate approval action is not supported",
	"不能修改文件根目录属性":                          "The file-management root attributes cannot be modified",
	"不能修改符号链接属性":                           "Symbolic-link attributes cannot be modified",
	"不能覆盖文件根目录":                            "The file-management root cannot be overwritten",
	"不能预览文件根目录":                            "The file-management root cannot be previewed",
	"主域名确认不匹配":                             "The primary-domain confirmation does not match",
	"二次认证失败":                               "Secondary authentication failed",
	"二进制文件不支持在线编辑":                         "Binary files cannot be edited online",
	"此文件不支持预览/编辑":                          "This file does not support preview or editing",
	"仅支持下载普通文件":                            "Only regular files can be downloaded",
	"仅支持保存普通文件":                            "Only regular files can be saved",
	"仅支持分享普通文件":                            "Only regular files can be shared",
	"仅支持读取普通文件":                            "Only regular files can be read",
	"仅支持预览普通图片文件":                          "Only regular image files can be previewed",
	"任务日志不存在或已按保留策略清理":                     "The task log does not exist or was removed by the retention policy",
	"会话不存在或已经失效":                           "The session does not exist or is no longer valid",
	"保存 Web 服务器配置失败":                       "Failed to save the Web server configuration",
	"修改属性失败":                               "Failed to modify the attributes",
	"修改数据库账号密码失败":                          "Failed to change the database account password",
	"停用动态口令的验证参数格式不正确":                     "The verification parameters for disabling TOTP have an invalid format",
	"关闭网站 SSL 失败":                          "Failed to disable SSL for the website",
	"分享不存在或已经取消":                           "The share does not exist or has been revoked",
	"分享文件已发生变化，请重新创建分享":                    "The shared file has changed. Create the share again",
	"分享链接无效或已失效":                           "The share link is invalid or has expired",
	"分配角色失败":                               "Failed to assign roles",
	"创建 Web 服务器配置快照失败":                     "Failed to create the Web server configuration snapshot",
	"创建 firewalld 安装任务失败":                  "Failed to create the firewalld installation task",
	"创建卸载任务失败":                             "Failed to create the removal task",
	"创建压缩包所需存储容量不足":                        "There is not enough storage to create the archive",
	"创建失败":                                 "Failed to create the file or directory",
	"创建安装任务失败":                             "Failed to create the installation task",
	"创建快照参数错误":                             "The snapshot creation parameters are invalid",
	"创建恢复请求失败":                             "Failed to create the restore request",
	"创建数据库凭据审批失败":                          "Failed to create the database credential approval request",
	"创建数据库备份任务失败":                          "Failed to create the database backup task",
	"创建数据库恢复任务失败":                          "Failed to create the database restore task",
	"创建数据库恢复审批失败":                          "Failed to create the database restore approval request",
	"创建数据库连接删除审批失败":                        "Failed to create the database connection deletion approval request",
	"创建网站删除审批失败":                           "Failed to create the website deletion approval request",
	"创建网站备份任务失败":                           "Failed to create the website backup task",
	"创建网站安全删除任务失败":                         "Failed to create the safe website deletion task",
	"创建网站恢复任务失败":                           "Failed to create the website restore task",
	"创建网站恢复审批失败":                           "Failed to create the website restore approval request",
	"创建网站配置快照失败":                           "Failed to create the website configuration snapshot",
	"创建计划任务参数格式不正确":                        "The scheduled-task creation parameters have an invalid format",
	"创建证书禁用审批失败":                           "Failed to create the certificate-disable approval request",
	"创建证书签发任务失败":                           "Failed to create the certificate issuance task",
	"创建证书签发审批失败":                           "Failed to create the certificate issuance approval request",
	"创建证书续签任务失败":                           "Failed to create the certificate renewal task",
	"创建证书续签审批失败":                           "Failed to create the certificate renewal approval request",
	"创建面板访问配置快照失败":                         "Failed to create the Panel access configuration snapshot",
	"删除备份需要明确确认":                           "Deleting the backup requires explicit confirmation",
	"删除用户需要显式确认":                           "Deleting a user requires explicit confirmation",
	"删除角色需要显式确认":                           "Deleting a role requires explicit confirmation",
	"内置角色不能删除":                             "Built-in roles cannot be deleted",
	"角色仍被用户引用":                             "The role is still assigned to users",
	"用户创建成功，未分配角色":                         "User created without roles",
	"面板数据库损坏，请从经过验证的备份恢复":                  "The panel database is corrupt. Restore it from a verified backup.",
	"同名告警规则已存在":                            "An alert rule with this name already exists",
	"name 必须包含 1–128 个字符":                  "name must contain 1–128 characters",
	"command 必须包含 1–65536 个有效字符":           "command must contain 1–65536 valid characters",
	"task_type 只能是 shell 或 template":       "task_type must be shell or template",
	"description 不能超过 512 个字符":             "description cannot exceed 512 characters",
	"timeout_seconds 必须在 1–86400 秒之间":      "timeout_seconds must be between 1 and 86400 seconds",
	"concurrency_policy 目前只支持 forbid":      "concurrency_policy currently supports only forbid",
	"删除文件或目录失败":                            "Failed to delete the file or directory",
	"不能删除当前登录账号":                           "The currently signed-in account cannot be deleted",
	"不能删除最后一个超级管理员":                        "The last super administrator cannot be deleted",
	"删除计划任务参数格式不正确":                        "The scheduled-task deletion parameters have an invalid format",
	"动态口令认证尚未配置":                           "TOTP authentication is not configured",
	"动态口令认证已经启用":                           "TOTP authentication is already enabled",
	"卸载任务服务不可用":                            "The removal task service is unavailable",
	"取消执行失败":                               "Failed to cancel the execution",
	"只能恢复发布成功的配置历史":                        "Only successfully published configuration history can be restored",
	"同步 Center 软件商城失败":                     "Failed to synchronize the Center software catalog",
	"同步数据库信息失败":                            "Failed to synchronize database information",
	"启动独立恢复服务失败":                           "Failed to start the standalone restore service",
	"启动独立更新服务: %w":                         "Failed to start the standalone update service: %w",
	"启用动态口令的验证参数格式不正确":                     "The verification parameters for enabling TOTP have an invalid format",
	"启用计划任务参数格式不正确":                        "The scheduled-task enable parameters have an invalid format",
	"启用计划任务失败":                             "Failed to enable the scheduled task",
	"回滚请求格式错误":                             "The rollback request has an invalid format",
	"图片为空或超过 30 MB 预览上限":                   "The image is empty or exceeds the 30 MB preview limit",
	"图片路径无效":                               "The image path is invalid",
	"图片预览链接无效或已过期":                         "The image preview link is invalid or expired",
	"堡垒机操作失败":                              "The bastion host operation failed",
	"堡垒机服务不可用，请先启用堡垒机模块":                   "The bastion host service is unavailable. Enable the bastion host module first",
	"堡垒机模块未启用或服务管理器未初始化，请先在面板配置中启用堡垒机模块。": "The bastion host module is disabled or its service manager is not initialized. Enable the module in Panel settings.",
	"备份上传请求无效":                       "The backup upload request is invalid",
	"备份包格式、完整性或兼容性校验失败":              "The backup package failed format, integrity, or compatibility validation",
	"备份密码错误或不符合要求":                   "The backup password is incorrect or does not meet the requirements",
	"备份与当前 Web Server 不兼容":           "The backup is incompatible with the current Web Server",
	"备份恢复预检失败":                       "The backup restore preflight check failed",
	"复制失败":                           "Failed to copy the file or directory",
	"复制所需存储容量不足":                     "There is not enough storage to copy the selected content",
	"存储容量不足":                         "There is not enough storage capacity",
	"存在中断的恢复事务":                      "An interrupted restore transaction exists",
	"安全模板任务必须选择模板":                   "A security-template task must specify a template",
	"安全设置操作失败":                       "The security settings operation failed",
	"审批拒绝失败":                         "Failed to reject the approval request",
	"审批通过失败":                         "Failed to approve the approval request",
	"审批单已过期，请重新发起申请":                 "This approval request has expired. Submit a new request.",
	"审批单当前不是待审批状态，请刷新后重试":            "This approval request is no longer pending. Refresh its status and try again.",
	"审批单不存在或已被删除":                    "This approval request does not exist or has been deleted.",
	"请求体必须为 JSON 对象；不填写审批意见时请传入 {}。": "The request body must be a JSON object. Send {} when no review comment is needed.",
	"该审批单已超过有效期，无法继续处理。请重新发起审批申请。":            "This approval request has passed its validity period and cannot be processed. Submit a new request.",
	"该审批单可能已被其他人员处理。请刷新页面以获取最新状态。":            "This approval request may have been handled by another user. Refresh the page to get its latest status.",
	"请刷新审批列表后重新选择需要处理的审批单。":                   "Refresh the approval list and select the request again.",
	"审批处理未完成。请刷新审批单确认当前状态；如仍失败，请联系管理员检查服务日志。": "The approval was not completed. Refresh the request to confirm its current status; if the issue continues, ask an administrator to check the service logs.",
	"申请人不能审批自己的申请":                            "The requester cannot approve their own approval request",
	"审计日志 ID 无效，请提供正整数":                       "The audit event ID is invalid. Provide a positive integer",
	"审计日志不存在或已被清理":                            "The audit event does not exist or has been cleaned up",
	"审计日志筛选条件无效，请检查页码、时间范围和数量限制":              "The audit-log filters are invalid. Check the page, time range, and result limit",
	"审计服务尚未初始化，请稍后重试":                         "The audit service is not initialized. Try again later",
	"审计链校验失败，请检查审计服务状态":                       "Audit-chain verification failed. Check the audit service status",
	"密码不能为空": "The password must not be empty",
	"密码修改失败": "Failed to change the password",
	"密码校验失败次数过多，请稍后再试":                      "Too many password verification failures. Try again later",
	"导入文件格式错误":                              "The imported file has an invalid format",
	"导出审计日志失败，请稍后重试":                        "Failed to export the audit log. Try again later",
	"导出筛选参数无效":                              "The export filters are invalid",
	"已有 Panel 恢复任务正在执行":                     "A Panel restore task is already running",
	"已有访问配置正在应用，请稍后重试":                      "An access configuration is already being applied. Try again later",
	"已有面板更新正在执行":                            "A Panel update is already running",
	"应使用 Bearer <token> 格式传递访问令牌。":          "Pass the access token using the Bearer <token> format.",
	"当前会话缺少安全标识，请退出后重新登录":                   "The current session is missing its security identifier. Sign out and sign in again",
	"当前文件搜索任务较多，请稍后重试":                      "Too many file searches are running. Try again later",
	"当前没有可安装的新版本":                           "No newer installable version is available",
	"当前请求的 User-Agent 与签发终端票据时不一致，请重新打开终端。": "The current User-Agent does not match the one used to issue the terminal ticket. Reopen the terminal.",
	"当前账号仍使用初始密码，完成密码修改前不能访问该管理接口。":         "The account is still using its initial password. Change it before accessing this management endpoint.",
	"当前配置已经与该历史版本一致":                        "The current configuration already matches this history version",
	"当前防火墙不支持此操作":                           "The current firewall does not support this operation",
	"彻底删除失败":                                "Failed to permanently delete the selected item",
	"必须确认操作预览后才能执行":                         "The operation preview must be confirmed before execution",
	"恢复参数不完整":                               "The restore parameters are incomplete",
	"恢复失败":                                  "Failed to restore the selected item",
	"打开任务日志失败":                              "Failed to open the task log",
	"执行配置回滚失败":                              "Failed to execute the configuration rollback",
	"操作已取消":                                 "The operation was canceled",
	"操作预览已失效，请重新预览":                         "The operation preview has expired. Generate a new preview",
	"收藏服务未初始化":                              "The favorite service is not initialized",
	"数据库确认名称不匹配":                            "The database confirmation name does not match",
	"数据库连接标识格式不正确":                          "The database connection identifier has an invalid format",
	"数据库连接超时":                               "The database connection timed out",
	"数据库连接被拒绝":                              "The database connection was refused",
	"数据库地址解析失败":                             "The database address could not be resolved",
	"数据库网络不可达":                              "The database network is unreachable",
	"数据库认证失败":                               "Database authentication failed",
	"数据库连接已存在":                              "The database connection already exists",
	"数据库连接失败":                               "The database connection failed",
	"数据库连接测试失败":                             "The database connection test failed",
	"目标数据库在 5 秒内未响应，请检查地址、端口、防火墙和数据库服务状态后重试。":                                                 "The target database did not respond within 5 seconds. Check the address, port, firewall, and database service status before retrying.",
	"目标数据库拒绝连接，请确认服务已启动、监听地址和端口配置正确。":                                                         "The target database refused the connection. Confirm that the service is running and that the listening address and port are correct.",
	"无法解析目标数据库地址，请检查地址和 DNS 配置后重试。":                                                           "The target database address could not be resolved. Check the address and DNS configuration before retrying.",
	"面板服务器当前无法访问目标数据库网络，请检查路由、安全组和防火墙配置。":                                                     "The Panel server cannot currently reach the target database network. Check the routing, security-group, and firewall configuration.",
	"目标数据库已响应，但用户名或密码未通过认证，请核对登录凭据。":                                                          "The target database responded, but the username or password was not accepted. Check the login credentials.",
	"无法连接到目标数据库，请检查地址、端口、登录凭据和网络访问策略后重试。":                                                     "The target database could not be reached. Check the address, port, login credentials, and network access policy before retrying.",
	"恢复前安全备份失败：当前数据库账号没有导出所需权限，恢复操作尚未开始，原数据库未修改。请检查 SELECT、SHOW VIEW、TRIGGER、EVENT 等权限后重试。":   "The pre-restore safety backup failed: the database account lacks the privileges required for export. The restore has not started and the original database was not modified. Check SELECT, SHOW VIEW, TRIGGER, EVENT, and related privileges, then retry.",
	"数据库备份失败：当前数据库账号没有导出所需权限，请检查 SELECT、SHOW VIEW、TRIGGER、EVENT 等权限后重试。数据库内容不会因本次备份失败被删除或修改。": "Database backup failed: the database account lacks the privileges required for export. Check SELECT, SHOW VIEW, TRIGGER, EVENT, and related privileges, then retry. The database content is not deleted or modified by a failed backup.",
	"数据库恢复失败：当前数据库账号没有恢复所需权限，请检查账号权限后重试；恢复前安全备份已保留。":                                          "Database restore failed: the database account lacks the privileges required for restore. Check the account privileges and retry. The pre-restore safety backup has been retained.",
	"数据库备份失败：未找到 mysqldump 客户端，请安装 MySQL 客户端并确认组件路径或 PATH 配置后重试。":                             "Database backup failed: the mysqldump client was not found. Install the MySQL client and check the component path or PATH configuration, then retry.",
	"数据库恢复失败：未找到 mysql 客户端，请安装 MySQL 客户端并确认组件路径或 PATH 配置后重试。":                                 "Database restore failed: the mysql client was not found. Install the MySQL client and check the component path or PATH configuration, then retry.",
	"恢复前安全备份失败：未找到 mysqldump 客户端，恢复操作尚未开始，原数据库未修改。请安装 MySQL 客户端并确认组件路径或 PATH 配置后重试。":          "The pre-restore safety backup failed: mysqldump was not found. The restore has not started and the original database was not modified. Install the MySQL client and check the component path or PATH configuration, then retry.",
	"恢复前安全备份失败：备份目录可用空间不足，恢复操作尚未开始，原数据库未修改。请释放磁盘空间后重试。":                                       "The pre-restore safety backup failed: the backup directory does not have enough free space. The restore has not started and the original database was not modified. Free disk space and retry.",
	"数据库备份失败：备份目录可用空间不足，数据库内容不会因本次备份失败被删除或修改。请释放磁盘空间后重试。":                                     "Database backup failed: the backup directory does not have enough free space. The database content is not deleted or modified by a failed backup. Free disk space and retry.",
	"恢复前安全备份失败：无法创建或发布安全备份文件，恢复操作尚未开始，原数据库未修改。请检查备份目录权限和磁盘状态后重试。":                             "The pre-restore safety backup failed: the safety-backup file could not be created or published. The restore has not started and the original database was not modified. Check the backup-directory permissions and disk status, then retry.",
	"数据库备份失败：无法创建或发布备份文件，数据库内容不会因本次备份失败被删除或修改。请检查备份目录权限和磁盘状态后重试。":                             "Database backup failed: the backup file could not be created or published. The database content is not deleted or modified by a failed backup. Check the backup-directory permissions and disk status, then retry.",
	"数据库备份失败：无法保存备份记录，未登记的备份文件已清理。数据库内容不会因本次备份失败被删除或修改。请检查 Panel 数据库状态和任务日志后重试。":              "Database backup failed: the backup record could not be saved, and the unregistered backup file was cleaned up. The database content is not deleted or modified by a failed backup. Check the Panel database status and task log, then retry.",
	"数据库恢复失败：恢复源备份不存在、已损坏或与当前数据库不匹配；恢复操作尚未开始，原数据库未修改。请重新生成或选择其他备份。":                           "Database restore failed: the source backup does not exist, is corrupted, or does not match the current database. The restore has not started and the original database was not modified. Generate a new backup or choose another one.",
	"恢复前安全备份登记失败：恢复操作尚未开始，原数据库未修改。请检查 Panel 数据库状态和任务日志后重试。":                                   "The pre-restore safety backup could not be registered. The restore has not started and the original database was not modified. Check the Panel database status and task log, then retry.",
	"恢复前安全备份失败：恢复操作尚未开始，原数据库未修改。请查看任务日志中的具体原因，修正后重试。":                                         "The pre-restore safety backup failed. The restore has not started and the original database was not modified. Check the task log for the specific cause, fix it, and retry.",
	"数据库恢复失败：恢复过程未完成，恢复前安全备份已保留。请查看任务日志确认失败原因，并优先使用安全备份恢复。":                                   "Database restore failed: the restore did not complete, and the pre-restore safety backup has been retained. Check the task log for the cause and restore from the safety backup first.",
	"数据库备份失败：MySQL 导出未完成，数据库内容不会因本次备份失败被删除或修改。请查看任务日志末尾的具体错误，修正后重试。":                          "Database backup failed: the MySQL export did not complete. The database content is not deleted or modified by a failed backup. Check the final error in the task log, fix it, and retry.",
	"数据库恢复失败：请查看任务日志确认失败阶段和具体原因；如果任务已生成恢复前安全备份，请优先使用该备份恢复。":                                   "Database restore failed: check the task log for the failed stage and specific cause. If a pre-restore safety backup was created, restore from it first.",
	"恢复前安全备份失败：恢复操作尚未开始，原数据库未修改。请查看任务日志确认具体原因后重试。":                                            "The pre-restore safety backup failed. The restore has not started and the original database was not modified. Check the task log for the cause and retry.",
	"数据库备份失败：数据库内容不会因本次备份失败被删除或修改。请查看任务日志确认具体原因后重试。":                                          "Database backup failed: the database content is not deleted or modified by a failed backup. Check the task log for the cause and retry.",
	"文件内容不是受支持的图片格式":         "The file content is not a supported image format",
	"文件内容超过在线编辑限制":           "The file content exceeds the online editing limit",
	"文件大小超过在线编辑限制，请缩小文件后重试。": "The file exceeds the online editing size limit. Reduce the file size and retry.",
	"文件名无效": "The file name is invalid",
	"文件已被其他进程修改，请重新读取":          "The file was modified by another process. Read it again before saving",
	"文件操作记录服务未初始化":              "The file operation history service is not initialized",
	"文件服务初始化失败":                 "The file service failed to initialize",
	"文件过大，无法在线编辑":               "The file is too large for online editing",
	"上传文件超过允许大小，请选择较小的文件后重试。":   "The uploaded file exceeds the allowed size. Choose a smaller file and retry.",
	"图片超过在线预览大小限制，请选择较小的图片后重试。": "The image exceeds the online preview size limit. Choose a smaller image and retry.",
	"远程文件超过允许大小，请选择较小的文件后重试。":   "The remote file exceeds the allowed size. Choose a smaller file and retry.",
	"无权下载该任务日志":                 "You do not have permission to download this task log",
	"无权取消该容器任务":                 "You do not have permission to cancel this container task",
	"无权取消该数据库任务":                "You do not have permission to cancel this database task",
	"无权取消该网站任务":                 "You do not have permission to cancel this website task",
	"无权取消该软件任务":                 "You do not have permission to cancel this software task",
	"无权审批":                      "You do not have permission to review this approval request",
	"无权查看该审批单":                  "You do not have permission to view this approval request",
	"无权查看该数据库任务":                "You do not have permission to view this database task",
	"无权查看该数据库任务日志":              "You do not have permission to view this database task log",
	"无权查看该网站任务":                 "You do not have permission to view this website task",
	"无权查看该网站任务日志":               "You do not have permission to view this website task log",
	"无权查看该软件任务":                 "You do not have permission to view this software task",
	"无法从嵌入资源中读取 index.html，前端资源可能未构建或部署不完整。": "index.html could not be read from the embedded resources. The frontend may not be built or deployed completely.",
	"无法识别当前用户":                                  "The current user could not be identified",
	"更新清单校验失败":                                  "Update-manifest validation failed",
	"更新计划任务参数格式不正确":                             "The scheduled-task update parameters have an invalid format",
	"更新面板端口失败":                                  "Failed to update the Panel port",
	"服务动作只能是 start、stop、restart 或 reload":       "The service action must be start, stop, restart, or reload",
	"服务器已安装受支持的防火墙":                             "A supported firewall is already installed",
	"服务端数据库未初始化，无法校验终端来源会话。":                    "The server database is not initialized, so the terminal source session cannot be validated.",
	"未检测到可管理的 Nginx 或 OpenResty":                "No manageable Nginx or OpenResty installation was detected",
	"未配置文件管理根目录":                                "The file-management root is not configured",
	"权限服务不可用，请稍后重试":                             "The authorization service is unavailable. Try again later",
	"查询审计日志失败，请稍后重试":                            "Failed to query the audit log. Try again later",
	"查询审计统计失败，请稍后重试":                            "Failed to query audit statistics. Try again later",
	"查询计划任务列表失败":                                "Failed to query the scheduled-task list",
	"检查恢复事务失败":                                  "Failed to inspect the restore transaction",
	"检测到中断的更新事务，请先执行 one update rollback --yes": "An interrupted update transaction was detected. Run one update rollback --yes first",
	"检测到配置已被外部修改，请先确认强制回滚":                      "The configuration was modified externally. Confirm a forced rollback before continuing",
	"每页数量必须在 1 到 100 之间":                        "The page size must be between 1 and 100",
	"用户安全版本与会话记录不一致，可能是密码或安全配置已变更。":             "The user security version does not match the session record. The password or security settings may have changed.",
	"用户不存在或已被删除":                                "The user does not exist or was already deleted",
	"用户资料格式不正确":                                 "The user profile has an invalid format",
	"监控操作失败":                                    "The monitoring operation failed",
	"监控服务未初始化，无法读取监控指标或执行监控操作。":                 "The monitoring service is not initialized, so metrics and monitoring operations are unavailable.",
	"禁用计划任务参数格式不正确":                             "The scheduled-task disable parameters have an invalid format",
	"禁用计划任务失败":                                  "Failed to disable the scheduled task",
	"移动失败":                                      "Failed to move the file or directory",
	"系统保护规则不可修改":                                "System-protected rules cannot be modified",
	"组件安装版本缺失":                                  "The component installation version is missing",
	"组件尚未安装":                                    "The component is not installed",
	"该组件当前不支持托管配置":                              "This component does not currently support managed configuration",
	"终端会话启动失败":                                  "Failed to start the terminal session",
	"终端并发会话已达到上限":                               "The terminal concurrent-session limit has been reached",
	"终端来源会话已过期或撤销，请重新打开终端":                      "The terminal source session has expired or was revoked. Reopen the terminal",
	"终端来源会话无效，请重新打开终端":                          "The terminal source session is invalid. Reopen the terminal",
	"终端票据关联的用户或安全版本与当前服务端记录不一致。":                "The user or security version in the terminal ticket does not match the current server record.",
	"终端票据无效或已过期":                                "The terminal ticket is invalid or expired",
	"终端票据校验失败，请重新打开终端并获取新的票据。":                  "Terminal ticket validation failed. Reopen the terminal to obtain a new ticket.",
	"统计天数必须在 1 到 3650 之间":                       "The statistics day count must be between 1 and 3650",
	"网站恢复参数不完整":                                 "The website restore parameters are incomplete",
	"网站不存在或已被删除，请刷新后重试":                         "The website does not exist or was removed. Refresh and retry.",
	"网站已到期，请先修改到期时间后再启用":                        "The website has expired. Update its expiration time before enabling it.",
	"网站已存在，请检查网站名称或域名":                          "The website already exists. Check the website name or domain.",
	"网站操作参数格式错误":                                "The website operation payload has an invalid format",
	"网站操作缺少 websiteId 或 id":                     "The website operation must include websiteId or id",
	"网站参数无效":                                    "The website parameters are invalid",
	"网站根目录无效，请填写受管网站根目录下的相对目录":                  "The website root directory is invalid. Enter a relative directory under the managed website root.",
	"网站状态切换失败":                                  "Failed to change the website status",
	"网站确认名称不匹配":                                 "The website confirmation name does not match",
	"网站设置格式错误":                                  "The website settings have an invalid format",
	"网站配置校验或发布失败":                               "Website configuration validation or publishing failed",
	"网站配置格式错误":                                  "The website configuration has an invalid format",
	"配置已发生变化，请重新预览后再执行":                         "The configuration has changed. Create a new preview before executing it.",
	"不支持的网站更新操作":                                "This website update action is not supported",
	"自定义 Shell 以面板权限执行，必须显式确认风险":                "Custom Shell commands run with Panel privileges and require explicit risk confirmation",
	"获取网站数量失败":                                  "Failed to retrieve the website count",
	"等待系统资源采样超时，请稍后重试":                          "Timed out waiting for system resource data. Please retry shortly.",
	"等待网络和磁盘采样超时，请稍后重试":                         "Timed out waiting for network and disk data. Please retry shortly.",
	"获取进程列表超时":                                  "Retrieving the process list timed out",
	"获取进程详情超时":                                  "Retrieving the process details timed out",
	"证书签发参数不完整":                                 "The certificate issuance parameters are incomplete",
	"该历史配置与当前版本不兼容":                             "This historical configuration is incompatible with the current version",
	"该组件不支持安全重载，请使用重启":                          "This component does not support safe reload. Use restart instead",
	"该进程可能已结束，请刷新进程列表后重试。":                      "The process may have exited. Refresh the process list and retry.",
	"请先修改初始密码后再访问此接口":                           "Change the initial password before accessing this endpoint",
	"请提供要取消的收藏路径或编号":                            "Provide the favorite path or identifier to cancel",
	"请输入主域名确认关闭 SSL":                            "Enter the primary domain to confirm disabling SSL",
	"请输入备份加密密码":                                 "Enter the backup encryption password",
	"请输入当前面板密码":                                 "Enter the current Panel password",
	"请输入数据库名称确认删除":                              "Enter the database name to confirm deletion",
	"请输入网站名称确认删除":                               "Enter the website name to confirm deletion",
	"请退出后重新登录，以签发包含服务端会话标识的新令牌。":                "Sign out and sign in again to issue a token containing the server-side session identifier.",
	"请选择 .onebak 备份文件":                          "Select a .onebak backup file",
	"请选择要备份的数据库":                                "Select the database to back up",
	"请选择要备份的网站":                                 "Select the website to back up",
	"请选择要执行的计划任务":                               "Select the scheduled task to execute",
	"请选择配置文件":                                   "Select a configuration file",
	"请重新登录后再打开终端。":                              "Sign in again before opening the terminal.",
	"请重新登录后再继续操作。":                              "Sign in again before continuing.",
	"读取 Web 服务器配置失败":                            "Failed to read the Web server configuration",
	"读取任务日志失败":                                  "Failed to read the task log",
	"读取可选 Nginx 配置失败":                           "Failed to read the available Nginx configurations",
	"读取外链分享失败":                                  "Failed to read external file shares",
	"读取当前 Web 服务器配置失败":                          "Failed to read the current Web server configuration",
	"读取当前防火墙规则: %w":                             "Failed to read the current firewall rules: %w",
	"读取面板当前访问配置失败":                              "Failed to read the current Panel access configuration",
	"路径不是目录":                                    "The path is not a directory",
	"路径无效":                                      "The path is invalid",
	"运行日志服务未初始化，无法查询、统计或订阅运行日志。":                "The runtime log service is not initialized, so runtime logs cannot be queried, summarized, or streamed.",
	"进程不存在或已退出":                                 "The process does not exist or has exited",
	"远程下载失败":                                    "The remote download failed",
	"远程下载路径无效":                                  "The remote download path is invalid",
	"配置内容格式错误":                                  "The configuration content has an invalid format",
	"配置文件已发生变化，请重新读取后再保存":                       "The configuration file has changed. Read it again before saving",
	"配置没有发生变化":                                  "The configuration has not changed",
	"重命名失败":                                     "Failed to rename the file or directory",
	"重新生成恢复码的验证参数格式不正确":                         "The verification parameters for regenerating recovery codes have an invalid format",
	"重置密码失败":                                    "Failed to reset the password",
	"防火墙操作失败":                                   "The firewall operation failed",
	"面板更新中心未启用，请先在配置中开启更新中心":                    "The Panel update center is disabled. Enable it in the configuration first",
	"面板更新操作失败":                                  "The Panel update operation failed",
	"面板页面暂不可用，请检查前端资源部署":                        "The Panel page is temporarily unavailable. Check the frontend resource deployment",
	"页码必须是正整数":                                  "The page number must be a positive integer",
	"预览请求格式错误":                                  "The preview request has an invalid format",
	"请求参数格式错误":                                  "The request parameters have an invalid format",
	"请求的接口不存在":                                  "The requested API endpoint does not exist",
	"请求的面板资源不存在":                                "The requested Panel resource does not exist",
	"请求过于频繁，请在稍后重试":                             "Too many requests. Please try again later",
	"端口列表不能包含空项":                                "The port list must not contain empty items",
	"端口格式必须是单个端口或 start-end":                    "A port must be a single value or a start-end range",
	"端口必须在 1-65535 之间":                          "Ports must be between 1 and 65535",
	"端口范围无效":                                    "The port range is invalid",
	"ICMP 或全协议规则不能指定端口":                         "ICMP and all-protocol rules cannot specify ports",
	"自动封禁未启用，不能立即检测":                            "Automatic blocking is disabled, so an immediate scan cannot run",
	"用户名或密码错误":                                  "The username or password is incorrect",
	"当前密码错误":                                    "The current password is incorrect",
	"当前面板密码错误":                                  "The current Panel password is incorrect",
	"动态口令或恢复码无效":                                "The one-time password or recovery code is invalid",
	secondFactorFormatErrorText:                 "Enter a 6-digit authenticator code or the complete 10-character recovery code (displayed as 5-5; the hyphen is optional)",
	"登录会话已失效，请重新登录":                             "The login session is no longer valid. Sign in again",
	"登录会话已过期或已撤销，请重新登录":                         "The login session has expired or was revoked. Sign in again",
	"访问令牌无效或已过期，请重新登录":                          "The access token is invalid or expired. Sign in again",
	"请先登录后再访问此接口":                               "Sign in before accessing this endpoint",
	"只有超级管理员可以访问该接口。":                           "Only a super administrator can access this endpoint.",
	"当前用户没有执行此操作的权限":                            "The current user does not have permission to perform this operation",
	"没有执行该操作的权限":                                "You do not have permission to perform this operation",
	"当前操作需要管理员权限":                               "This operation requires administrator privileges",
	"当前操作需要超级管理员权限":                             "This operation requires super administrator privileges",
	"当前用户未加载有效的管理员权限，无法访问该接口。":                  "The current user does not have a valid administrator authorization context.",
	"服务端数据库未初始化，无法加载当前用户权限。":                    "The server database is not initialized, so the current user permissions cannot be loaded.",
	"服务端数据库未初始化，无法校验当前登录会话。":                    "The server database is not initialized, so the current login session cannot be validated.",
	"请求来源无效，请刷新页面后重试":                           "The request origin is invalid. Refresh the page and try again",
	"当前请求未通过面板入口路径校验，或 Origin/Referer 与面板入口不匹配。":            "The request failed the Panel entry-path check, or its Origin/Referer does not match the Panel address.",
	"Authorization 请求头格式无效，请使用 Bearer Token":                "The Authorization header is invalid. Use a Bearer token",
	"Authorization 请求头未提供有效的 Bearer 令牌。":                    "The Authorization header does not contain a valid Bearer token.",
	"请在请求中提供有效的 Bearer 令牌或登录会话 Cookie。":                     "Provide a valid Bearer token or login-session cookie.",
	"目标服务器 SSH 端口拒绝连接":                                      "The target server refused the SSH connection",
	"目标服务器可访问，但 SSH 端口未接受连接；请确认 SSH 服务已启动，并检查端口、安全组和防火墙配置。": "The target server is reachable, but its SSH port did not accept the connection. Verify that SSH is running and check the port, security-group, and firewall rules.",
	"目标服务器地址解析失败":                                           "Failed to resolve the target server address",
	"无法解析目标服务器地址，请检查主机名或 IP 配置以及面板服务器的 DNS 设置。":             "The target server address could not be resolved. Check the hostname or IP address and the DNS settings on the Panel server.",
	"目标服务器网络不可达":                                            "The target server network is unreachable",
	"面板服务器当前没有到目标服务器的可用网络路由，请检查网络、路由、安全组和防火墙配置。":            "The Panel server has no usable network route to the target server. Check networking, routing, security-group, and firewall rules.",
	"目标服务器 SSH 连接测试超时":                                      "The target server SSH connection test timed out",
	"目标服务器在限定时间内未完成连接或探测，请检查 SSH 端口、安全组、防火墙和服务器负载后重试。":      "The target server did not complete the connection or probe in time. Check the SSH port, security-group, firewall, and server load before retrying.",
	"SSH 身份认证失败": "SSH authentication failed",
	"已连接到目标 SSH 服务，但用户名、密码或私钥未通过认证，请核对登录账号和认证凭据。": "The SSH service was reached, but the username, password, or private key was rejected. Verify the login account and credential.",
	"SSH 认证配置无效": "The SSH authentication configuration is invalid",
	"当前服务器记录缺少有效的 SSH 用户名、密码或托管私钥，请完善认证配置后重试。": "The server record does not contain a valid SSH username, password, or managed private key. Complete the authentication settings and retry.",
	"SSH 会话创建失败": "Failed to create the SSH session",
	"SSH 连接已建立，但无法创建远程会话；请检查目标账号的登录权限和 SSH 服务策略。":   "The SSH connection was established, but a remote session could not be created. Check the target account login permissions and SSH policy.",
	"服务器已连接，但系统信息探测失败":                              "The server is connected, but system information probing failed",
	"SSH 会话已建立，但只读系统信息命令无法执行；请检查目标账号的命令执行权限和服务器环境。": "The SSH session was established, but the read-only system information command could not run. Check the account command permissions and server environment.",
	"目标服务器 SSH 连接测试失败":                              "The target server SSH connection test failed",
	"连接测试未完成，请核对服务器地址、SSH 端口、认证方式和网络访问策略后重试。":       "The connection test did not complete. Verify the server address, SSH port, authentication method, and network access policy before retrying.",
	"目标资源不存在、已被删除或状态已变化，请刷新列表并确认资源标识后重试。":           "The target resource does not exist, was removed, or changed state. Refresh the list and verify the resource identifier before retrying.",
	"当前数据库没有可用的面板托管账号，请重新同步数据库连接或重置托管账号凭据后重试。":      "The database has no usable Panel-managed account. Synchronize the database connection again or reset the managed credential before retrying.",
	"已保存的凭据无法读取，可能是加密配置已变更或记录已损坏，请重新设置该凭据。":         "The saved credential cannot be read. Its encryption configuration may have changed or the record may be damaged; save the credential again.",
	"操作在限定时间内未完成，请检查目标服务状态和网络连通性后重试。":               "The operation did not finish in time. Check the target service and network connectivity before retrying.",
	"请求已取消，当前操作未完成；请确认页面或网络连接稳定后重试。":                "The request was canceled before the operation completed. Make sure the page and network connection are stable, then retry.",
	"目标服务拒绝连接，请确认服务已启动、监听地址和端口配置正确。":                "The target service refused the connection. Verify that it is running and that its listen address and port are correct.",
	"目标主机解析失败，请检查主机地址和 DNS 配置后重试。":                  "The target host could not be resolved. Check the host address and DNS settings before retrying.",
	"面板进程缺少完成该操作所需的系统权限，请检查运行用户和目标资源权限。":            "The Panel process lacks the required system permission. Check its runtime user and the target resource permissions.",
	"服务器缺少执行该操作所需的命令，请安装对应依赖并确认命令可被面板进程访问。":         "A command required by this operation is missing. Install the dependency and make sure the Panel process can access it.",
	"操作依赖的文件或目录不存在，请确认相关组件已正确安装并完成配置。":              "A required file or directory does not exist. Verify that the related component is installed and configured.",
	"面板数据库尚未初始化，请检查面板启动状态和数据库配置后重试。":                "The Panel database is not initialized. Check the Panel startup status and database configuration before retrying.",
	"目标资源正被其他操作占用，请等待当前操作完成后重试。":                    "The target resource is being used by another operation. Wait for it to finish before retrying.",
	"相同名称或标识的资源已存在，请更换后重试，或刷新列表后操作现有资源。":            "A resource with the same name or identifier already exists. Use another value or refresh the list and operate on the existing resource.",
	"请求 JSON 中存在类型或格式不正确的字段，请按接口定义检查提交内容。":          "The request JSON contains a field with an invalid type or format. Check the payload against the API contract.",
	"请求中缺少必填字段，请按接口定义补充完整后重试。":                      "The request is missing a required field. Complete the payload according to the API contract and retry.",
	"请求字段未通过格式或取值范围校验，请按接口定义修正后重试。":                 "A request field failed format or range validation. Correct it according to the API contract and retry.",
	"请求内容超过接口允许的大小，请缩减提交内容后重试。":                     "The request exceeds the allowed size. Reduce the payload and retry.",
	"请求体为空或 JSON 内容不完整，请提交完整的请求数据。":                 "The request body is empty or contains incomplete JSON. Submit a complete request payload.",
	"请检查请求字段是否完整，并确认字段类型、格式和取值范围符合接口要求。":            "Check that all required fields are present and that their types, formats, and value ranges match the API contract.",
	"当前登录凭据无效或已过期，请重新登录后再执行该操作。":                    "The current login credential is invalid or expired. Sign in again before performing this operation.",
	"当前账号缺少执行该操作所需的权限或安全条件，请联系管理员授权后重试。":            "The current account does not meet the permission or security requirements for this operation. Contact an administrator if access is required.",
	"目标资源不存在或已被删除，请刷新列表并确认资源标识后重试。":                 "The target resource does not exist or was removed. Refresh the list and verify the resource identifier before retrying.",
	"资源当前状态不允许该操作，请刷新最新状态并按提示完成前置步骤后重试。":            "The resource is not in a state that allows this operation. Refresh its status and complete any required prerequisite before retrying.",
	"请求过于频繁，请等待一段时间后重试。":                            "Requests are being sent too frequently. Wait before retrying.",
	"服务器可用存储空间不足，请释放空间或调整存储位置后重试。":                  "The server does not have enough available storage. Free space or select another storage location before retrying.",
	"依赖服务尚未启动或初始化失败，请检查服务状态和面板配置后重试。":               "A required service is not running or failed to initialize. Check the service status and Panel configuration before retrying.",
	"任务在限定时间内未完成，请检查目标服务状态和网络连通性后重试。":               "The task did not finish in time. Check the target service and network connectivity before retrying.",
	"受控系统命令执行失败，请检查相关组件状态、运行权限和服务器日志。":              "A controlled system command failed. Check the component status, process permissions, and server logs.",
	"配置或凭据无法读取，请检查配置是否存在、权限是否正确，必要时重新保存配置。":         "The configuration or credential could not be read. Verify that it exists and has the correct permissions, or save it again.",
	"配置应用失败，请检查配置内容和目标服务状态，修正后重新提交。":                "The configuration could not be applied. Check its contents and the target service status, then retry.",
	"服务器处理当前操作时发生异常，请稍后重试；若持续失败，请结合请求时间查看服务器日志。":    "The server encountered an error while processing this operation. Retry later and check the server logs using the request time if the problem continues.",
	"当前操作未完成，请刷新状态后重试；若持续失败，请查看服务器日志。":              "The operation did not complete. Refresh the status and retry; check the server logs if the problem continues.",

	"该执行当前无法取消":           "The execution cannot currently be canceled",
	"该执行已结束，无法取消":         "The execution has already ended and cannot be canceled",
	"请刷新执行记录，确认任务状态后再操作。": "Refresh the execution records and confirm the task status before trying again.",
	"上传证书参数格式不正确":         "The certificate-upload parameters have an invalid format",
	"自签证书参数格式不正确":         "The self-signed certificate parameters have an invalid format",
	"申请 ACME 证书参数格式不正确":   "The ACME certificate request parameters have an invalid format",
	"网站绑定参数不完整":           "The website-binding parameters are incomplete",
	"DNS 账号参数格式不正确":       "The DNS-account parameters have an invalid format",
	"证书任务服务不可用":           "The certificate-task service is unavailable",
	"证书部署服务不可用":           "The certificate-deployment service is unavailable",
	"证书操作失败，请查看任务日志。":     "The certificate operation failed. Check the task log.",
	"网站所属 Web Server 与当前运行实例不一致，请切换回网站所属 Web Server 后重试。":        "The website's Web Server does not match the current runtime instance. Switch back to the website's Web Server and retry.",
	"证书或私钥文件为空，请重新上传包含证书和私钥的完整材料。":                               "The certificate or private-key file is empty. Upload complete certificate and private-key material again.",
	"证书文件格式不可用，请上传 PEM 编码的有效证书文件。":                               "The certificate file format is invalid. Upload a valid PEM-encoded certificate file.",
	"证书已过期，请重新申请或上传未过期的证书。":                                      "The certificate has expired. Request a new certificate or upload one that has not expired.",
	"证书尚未生效，请检查服务器时间或稍后重试。":                                      "The certificate is not valid yet. Check the server time or retry later.",
	"证书与私钥不匹配，请重新上传同一证书对应的私钥。":                                   "The certificate and private key do not match. Upload the private key for the same certificate again.",
	"证书资源文件位置无效，请重新导入证书资源。":                                      "The certificate resource file location is invalid. Import the certificate resource again.",
	"Caddy 配置目录或主配置文件不可用，请检查 Caddy 安装、服务配置和目录权限后重试。":             "The Caddy configuration directory or main configuration file is unavailable. Check the Caddy installation, service configuration, and directory permissions, then retry.",
	"Web Server 配置校验失败，请检查当前站点配置及证书文件后重试。":                       "Web Server configuration validation failed. Check the current site configuration and certificate files, then retry.",
	"Web Server 重载失败，当前配置已回滚，请检查服务状态和错误日志后重试。":                   "Web Server reload failed and the current configuration was rolled back. Check the service status and error log, then retry.",
	"网站已停用，请先启用网站后再绑定证书。":                                        "The website is disabled. Enable it before binding a certificate.",
	"域名没有有效的 A/AAAA DNS 记录，请先将域名解析到本服务器后再申请 HTTP-01 证书。":         "The domain has no valid A/AAAA DNS record. Point it to this server before requesting an HTTP-01 certificate.",
	"HTTP-01 验证地址返回 403，请检查 DNS 是否指向本服务器，以及 CDN/WAF 是否拦截了验证请求。":  "The HTTP-01 validation URL returned 403. Check that DNS points to this server and that the CDN/WAF is not blocking the validation request.",
	"HTTP-01 验证地址返回 404，请检查网站是否启用、80 端口是否可访问，以及 ACME 验证路由是否已发布。": "The HTTP-01 validation URL returned 404. Check that the website is enabled, port 80 is reachable, and the ACME validation route is published.",
	"HTTP-01 验证路由发布失败，请检查网站所属 Web Server、配置校验和服务状态后重试。":          "Publishing the HTTP-01 validation route failed. Check the website's Web Server, configuration validation, and service status, then retry.",
	"证书文件或存储目录不可写，请检查面板运行用户的目录权限后重试。":                            "The certificate file or storage directory is not writable. Check the Panel user's directory permissions, then retry.",
	"证书存储目录或依赖文件不存在，请检查证书目录配置和磁盘状态后重试。":                          "The certificate storage directory or a dependency file does not exist. Check the certificate-directory configuration and disk status, then retry.",
	"证书资源正被其他操作占用，请等待当前任务完成后重试。":                                 "The certificate resource is being used by another operation. Wait for the current task to finish, then retry.",
	"证书存储目录配置无效，请检查目录是否为绝对路径并且可用。":                               "The certificate storage-directory configuration is invalid. Check that it is an available absolute path.",
	"证书数据库尚未初始化，请检查面板启动状态和数据库配置。":                                "The certificate database is not initialized. Check the Panel startup status and database configuration.",
	"证书签发器未配置，请检查证书任务服务配置后重试。":                                   "The certificate issuer is not configured. Check the certificate-task service configuration, then retry.",
	"证书部署器未配置，请检查证书任务服务配置后重试。":                                   "The certificate deployer is not configured. Check the certificate-task service configuration, then retry.",
	"DNS 账号或 DNS 挑战处理失败，请检查账号凭据、权限及域名 DNS 托管是否匹配后重试。":            "The DNS account or DNS challenge failed. Check the account credentials, permissions, and domain DNS hosting, then retry.",
	"ACME 域名验证失败，请检查域名解析、验证方式和 CA 服务状态后重试。":                      "ACME domain validation failed. Check the domain resolution, validation method, and CA service status, then retry.",
	"ACME 目录地址未配置，证书任务服务无法启动，请检查 ACME 配置后重试。":                    "The ACME directory URL is not configured, so the certificate-task service cannot start. Check the ACME configuration, then retry.",
	"ACME 任务超时配置无效，请将超时时间设置为 1 到 120 分钟。":                        "The ACME task-timeout configuration is invalid. Set the timeout to between 1 and 120 minutes.",
	"ACME 挑战目录配置无效，请检查目录是否为可用的绝对路径。":                             "The ACME challenge-directory configuration is invalid. Check that it is an available absolute path.",
	"证书任务队列已满，请等待已有任务完成后重试。":                                     "The certificate-task queue is full. Wait for existing tasks to finish, then retry.",
	"证书任务服务正在停止，请稍后重试。":                                          "The certificate-task service is stopping. Retry later.",
	"当前已有证书任务正在执行，请等待任务完成后重试。":                                   "A certificate task is already running. Wait for it to finish, then retry.",
	"现有证书不包含目标域名，请重新上传覆盖该域名的证书。":                                 "The existing certificate does not cover the target domain. Upload a certificate that covers it again.",
	"证书资源创建失败，请查看证书任务详情或任务日志获取具体原因。":                             "Certificate resource creation failed. Check the certificate-task details or task log for the specific cause.",
	"证书绑定失败，请查看任务日志。":                                            "Certificate binding failed. Check the task log.",
	"证书资源或目标网站不存在，请刷新资源列表后重试。":                                   "The certificate resource or target website does not exist. Refresh the resource list and retry.",
	"证书绑定资源读取失败，请检查证书资源和目标网站是否仍然存在。":                             "Reading the certificate-binding resource failed. Check that the certificate resource and target website still exist.",
	"证书绑定校验失败，请检查证书格式、私钥匹配关系、有效期和网站域名范围。":                        "Certificate-binding validation failed. Check the certificate format, private-key match, validity period, and website domain coverage.",
	"证书材料校验已通过，但 Web Server 部署失败，请检查 Web Server 错误日志。":           "The certificate material passed validation, but Web Server deployment failed. Check the Web Server error log.",
	"Web Server 已完成证书部署，但绑定关系保存失败，系统已回滚部署，请检查数据库状态后重试。":          "Web Server deployed the certificate, but saving the binding failed and the deployment was rolled back. Check the database status, then retry.",
	"自签证书至少需要填写一个域名":                                             "Enter at least one domain for the self-signed certificate.",
	"自签证书域名不能为空，请至少填写一个有效域名":                                     "Self-signed certificate domains must not be empty. Enter at least one valid domain.",
	"自签证书域名不能超过 100 个":                                           "Self-signed certificate domains must not exceed 100 items.",
	"自签证书域名格式不正确，请检查域名是否包含空格或格式不完整":                              "The self-signed certificate domain format is invalid. Check for spaces or incomplete domain names.",
	"不支持当前自签证书密钥算法，请从算法列表中选择":                                    "The selected self-signed certificate key algorithm is not supported. Choose an algorithm from the list.",
	"自签证书有效期必须是 1 到 30 年之间的整数":                                   "Self-signed certificate validity must be an integer between 1 and 30 years.",
	"续期提前天数必须是 1 到 90 之间的整数":                                     "The renewal lead time must be an integer between 1 and 90 days.",
	"当前 Panel 进程未持有该执行的活动上下文，请刷新执行记录；如果仍显示运行中，" +
		"请检查 Panel 是否发生重启或采用多实例部署。": "The current Panel process does not own the active execution context. Refresh the execution records. If it still appears to be running, check whether Panel restarted or is deployed with multiple instances.",
}

var englishOperationPreviewErrorTexts = map[string]string{
	"组件配置预览缺少 component 字段，请提供组件标识后重试。":                                        "The component configuration preview is missing the component field. Provide a component identifier and retry.",
	"当前组件不支持受管配置预览，请选择支持配置管理的已安装组件后重试。":                                        "The current component does not support managed configuration preview. Choose an installed component with configuration-management support and retry.",
	"面板数据库尚未初始化，无法读取组件配置；请检查面板启动状态和数据库配置后重试。":                                  "The Panel database is not initialized, so the component configuration cannot be read. Check the Panel startup status and database configuration, then retry.",
	"当前组件未安装，无法读取受管配置；请先安装组件并确认软件状态后重试。":                                       "The current component is not installed, so its managed configuration cannot be read. Install the component and confirm its software state, then retry.",
	"当前组件缺少已安装版本信息，无法确定配置脚本；请刷新软件状态或重新同步安装信息后重试。":                              "The current component has no installed-version information, so its configuration script cannot be determined. Refresh the software state or synchronize the installation information again, then retry.",
	"组件配置预览同时收到两个不一致的历史配置标识，请只保留一个标识，或确保两个标识完全一致后重试。":                          "The component configuration preview received two different history identifiers. Keep only one identifier, or make both identifiers identical, and retry.",
	"恢复历史组件配置时不能同时提交 revision 或 values，请仅提交 component 与历史配置标识。":                "A historical component-configuration restore cannot include revision or values. Submit only component and the history identifier.",
	"无法读取当前组件配置，组件可能未安装、版本信息缺失或配置脚本不可用；请刷新软件状态并确认组件安装后重试。":                     "The current component configuration could not be read. The component may be uninstalled, missing version information, or unavailable configuration scripts. Refresh the software state, confirm the installation, and retry.",
	"无法读取当前组件配置，配置读取脚本或组件运行状态异常；请确认组件服务、配置脚本和运行权限后重试。":                         "The current component configuration could not be read because the configuration script or component runtime state is abnormal. Check the component service, configuration script, and process permissions, then retry.",
	"要恢复的配置历史不存在、已被删除或不属于当前组件，请刷新配置历史后重新选择。":                                   "The configuration history to restore does not exist, was deleted, or belongs to another component. Refresh the configuration history and choose a record again.",
	"读取配置历史失败，历史记录可能暂时不可用；请刷新配置历史后重试。":                                         "The configuration history could not be read and may be temporarily unavailable. Refresh the configuration history and retry.",
	"只能恢复已成功发布的配置历史，当前记录尚未成功发布；请刷新列表后选择“已发布”记录。":                               "Only successfully published configuration history can be restored. The current record was not successfully published. Refresh the list and choose a published record.",
	"当前组件配置已与所选历史记录的发布前内容一致，无需恢复；请刷新历史后选择确实不同的记录。":                             "The current component configuration already matches the selected history record's pre-publish content, so no restore is needed. Refresh the history and choose a record with different content.",
	"当前组件配置版本已发生变化，当前请求基于旧版本；请重新读取当前配置后再预览。":                                   "The current component configuration version has changed, and this request is based on an older version. Reload the current configuration and create a new preview.",
	"组件配置预览请求格式不正确，请检查 component、revision、values 和历史配置标识的类型与格式后重试。":            "The component configuration preview request has an invalid format. Check the types and formats of component, revision, values, and the history identifier, then retry.",
	"组件配置预览校验失败，请检查当前配置版本、字段取值和组件状态后重试。":                                       "The component configuration preview validation failed. Check the current configuration version, field values, and component state, then retry.",
	"组件配置参数无效，请检查类型、格式和取值范围后重试。":                                               "The component configuration parameters are invalid. Check their types, formats, and allowed ranges, then retry.",
	"组件配置字段集合不完整或包含未知字段，请按照当前配置定义完整提交 values，不能增删字段后重试。":                       "The component configuration field set is incomplete or contains unknown fields. Submit values for exactly the fields defined by the current configuration, then retry.",
	"组件配置字段 workerProcesses 必须是 auto 或 1 到 99 之间的整数，请修正后重试。":                   "The component configuration field workerProcesses must be auto or an integer from 1 to 99. Correct it and retry.",
	"组件配置字段 postMaxSize 必须大于或等于 uploadMaxFilesize，请调整两个值的关系后重试。":               "The component configuration field postMaxSize must be greater than or equal to uploadMaxFilesize. Adjust the two values and retry.",
	"PHP-FPM 进程数必须满足 min spare ≤ start ≤ max spare ≤ max children，请调整相关参数后重试。": "PHP-FPM process counts must satisfy min spare <= start <= max spare <= max children. Adjust the related parameters and retry.",
	"action 必须是 create、update 或 delete": "action must be create, update, or delete",
	"无法识别规则操作者":                         "The rule operator could not be identified",
	"规则 ID 无效":                          "The rule ID is invalid",
	"规则模板只支持 sshd、panel-login、nginx-http-auth、nginx-botsearch、mysql-auth、redis-auth 或 vsftpd-auth": "The rule template must be one of sshd, panel-login, nginx-http-auth, nginx-botsearch, mysql-auth, redis-auth, or vsftpd-auth",
	"规则名称长度必须为 1-64 个字符":                    "The rule name must be between 1 and 64 characters",
	"处置模式必须是 observe 或 autoBan":             "The enforcement mode must be observe or autoBan",
	"触发次数必须在 3-100 之间":                      "The trigger count must be between 3 and 100",
	"统计窗口必须在 60-86400 秒之间":                  "The observation window must be between 60 and 86400 seconds",
	"封禁时间必须在 300-31536000 秒之间":              "The ban duration must be between 300 and 31536000 seconds",
	"规则模板不可用":                               "The rule template is unavailable",
	"目标规则尚未启用":                              "The target rule is not enabled",
	"封禁目标必须是单个有效 IP 地址":                     "The ban target must be a single valid IP address",
	"banTimeSeconds 与 banMinutes 不能同时指定不同值": "banTimeSeconds and banMinutes must not specify different values at the same time",
	"异常事件 ID 无效":                            "The incident ID is invalid",
	"自定义白名单最多包含 64 个地址或网段":                  "The custom allowlist can contain at most 64 addresses or networks",
	"白名单包含无效的 IP 网段":                        "The allowlist contains an invalid IP network",
	"白名单包含无效的 IP 地址":                        "The allowlist contains an invalid IP address",
	"入侵防护预览参数无效":                            "The intrusion-protection preview parameters are invalid",
	"入侵防护参数格式错误":                            "The intrusion-protection parameters have an invalid format",
	"请检查策略动作、模板和参数取值后重试。":                   "Check the policy action, template, and parameter values before retrying.",
	"目标入侵防护策略不存在，请刷新后重试":                    "The target intrusion-protection policy does not exist. Refresh and try again",
	"目标地址属于私网、回环、链路本地、可信代理、Panel 监听地址或当前请求来源 IP，不能封禁。": "The target address is private, loopback, link-local, a trusted proxy, a Panel listening address, or the current request IP, and cannot be banned.",
	"权限上下文不可用":               "The authorization context is unavailable",
	"权限上下文无效":                "The authorization context is invalid",
	"服务控制组件参数不正确":            "The service-control component parameters are invalid",
	"当前角色无权控制该组件服务":          "The current role cannot control this component service",
	"网站创建参数无效":               "The website creation parameters are invalid",
	"请检查网站设置字段后重试。":          "Check the website settings fields and retry.",
	"请检查网站名称、域名、类型和相关参数后重试。": "Check the website name, domain, type, and related parameters, then retry.",
	"网站根目录必须是受管网站根目录下的相对目录，不能越界或包含符号链接": "The website root directory must be relative to the managed website root and must not escape it or contain symbolic links",
	"网站归属 Web Server 不一致":                "The website belongs to a different Web Server",
	"网站归属 Web Server 不可修改":               "The website's Web Server cannot be changed",
	"网站运行配置不可用":                          "The website runtime configuration is unavailable",
	"Web Server 配置语法校验失败，请根据诊断信息修正后重新预览": "Web Server configuration validation failed. Correct the diagnostic issues and create a new preview.",
	"预览阶段未写入原配置，请修正后重新预览。":               "The original configuration was not written during preview. Correct the configuration and create a new preview.",
	"原配置已自动恢复，请修正后重新预览。":                 "The original configuration was restored automatically. Correct the configuration and create a new preview.",
	"配置内容超过允许大小限制":                       "The configuration content exceeds the allowed size limit",
	"配置内容包含不允许的 NUL 字节":                  "The configuration content contains a disallowed NUL byte",
	"include 指令未提供文件路径":                  "The include directive does not provide a file path",
	"不支持包含变量的动态 include，请改用固定文件路径":       "Dynamic includes containing variables are not supported. Use a fixed file path instead",
	"include 嵌套层级超过允许限制":                 "The include nesting depth exceeds the allowed limit",
	"include 依赖文件数量超过允许限制":               "The number of include dependencies exceeds the allowed limit",
	"include 依赖文件不存在":                    "An include dependency does not exist",
	"include 依赖文件超出受管配置目录范围":             "An include dependency is outside the managed configuration directory",
	"include 路径逃逸受管配置目录":                 "The include path escapes the managed configuration directory",
	"include 依赖文件不能是符号链接":                "An include dependency cannot be a symbolic link",
	"include 文件路径格式无效":                   "The include file path has an invalid format",
	"include 依赖文件无法读取":                   "An include dependency cannot be read",
	"include 依赖文件无法暂存到预览目录":              "An include dependency cannot be staged in the preview directory",
	"原配置恢复失败，请立即检查配置文件和 Web Server 状态。":  "The original configuration could not be restored. Check the configuration file and Web Server status immediately.",
	"Web Server 配置语法校验失败，原配置已自动恢复；请检查当前 Web Server 指令格式后重新预览。":    "Web Server configuration validation failed. The original configuration was restored automatically. Check the current Web Server directive syntax and create a new preview.",
	"Web Server 配置语法校验失败，预览阶段未写入原配置；请检查当前 Web Server 指令格式后重新预览。":  "Web Server configuration validation failed. The original configuration was not written during preview. Check the current Web Server directive syntax and create a new preview.",
	"Web Server 配置语法校验失败，原配置已自动恢复；请检查 Nginx/OpenResty 指令格式后重新预览。": "Web Server configuration validation failed. The original configuration was restored automatically. Check the Nginx/OpenResty directive syntax and create a new preview.",
	"组件回滚失败":         "Component rollback failed",
	"组件需要人工恢复":       "The component requires manual recovery",
	"组件服务启动失败":       "The component service failed to start",
	"组件服务停止失败":       "The component service failed to stop",
	"组件服务重启失败":       "The component service failed to restart",
	"组件服务重载失败":       "The component service failed to reload",
	"组件配置校验失败":       "Component configuration validation failed",
	"主机实际组件版本与请求不一致": "The installed component version does not match the request",
	"请检查组件服务状态、系统日志和依赖冲突后重试。":                                       "Check the component service, system logs and dependency conflicts, then retry.",
	"请检查组件服务状态和系统日志后重试。":                                            "Check the component service and system logs, then retry.",
	"请检查组件配置、服务日志和依赖冲突后重试。":                                         "Check the component configuration, service logs and dependency conflicts, then retry.",
	"请检查组件配置校验结果后重试。":                                               "Check the component configuration validation results, then retry.",
	"请检查组件配置字段和参数取值后重试。":                                            "Check the component configuration fields and parameter values, then retry.",
	"请检查发行版、架构、软件源和组件依赖冲突后重试。":                                      "Check the distribution, architecture, package repositories and component dependency conflicts, then retry.",
	"请检查组件实际版本、配置、服务状态和原生命令接口。":                                     "Check the component runtime version, configuration, service state and native command interface.",
	"重建本机数据库连接失败":                                                   "Failed to rebuild the local database connection",
	"请选择 MySQL 或 Redis":                                             "Select MySQL or Redis",
	"只支持重建本机 MySQL 或 Redis 连接":                                      "Only local MySQL and Redis connections can be rebuilt",
	"未找到已接管或受管的本机数据库，请先安装或接管实例":                                     "No adopted or managed local database was found. Install or adopt an instance first.",
	"未找到可验证的本机数据库凭据，请添加本机连接并填写现有密码；原数据库密码未修改":                       "No verifiable local database credential was found. Add a local connection with the existing password. The database password was not changed.",
	"本机数据库连接验证失败，请检查服务、端口及现有凭据后重试；原数据库密码未修改":                        "The local database connection could not be verified. Check the service, port and existing credentials. The database password was not changed.",
	"配置文件包含 UTF-8 BOM，请以 UTF-8（无 BOM）编码保存后重试":                       "The configuration contains a UTF-8 BOM. Save it as UTF-8 without BOM and retry.",
	"Web Server 配置预检失败":                                             "Web Server configuration preflight failed",
	"Web Server 配置语法错误":                                             "Web Server configuration syntax error",
	"Web Server 配置语法校验失败，预览阶段未写入原配置；请检查 Nginx/OpenResty 指令格式后重新预览。": "Web Server configuration validation failed. The original configuration was not written during preview. Check the Nginx/OpenResty directive syntax and create a new preview.",
	"防火墙参数无效":                   "The firewall parameters are invalid",
	"当前主机软件源没有请求的 firewalld 版本": "The requested firewalld version is unavailable in this host's package repository",
	"请刷新软件列表并选择本机推荐版本；手动指定的版本不会自动替换。":                           "Refresh the software list and select the host-recommended version. An explicitly requested version will not be replaced automatically.",
	"无法读取主机软件源中的 firewalld 候选版本":                                "Cannot read firewalld candidates from the host package repository",
	"请检查当前系统的软件源并刷新包索引，再重新预览。":                                  "Check this system's package repositories and refresh their metadata, then create a new preview.",
	"无法探测当前主机适用的 firewalld 版本":                                  "Cannot detect a suitable firewalld version for this host",
	"请发布支持主机版本探测的 firewalld 组件包（1.0.5 或以上），刷新软件目录后重试。":          "Publish a firewalld component package with host version discovery (1.0.5 or later), refresh the software catalog, and retry.",
	"请先备份现有规则并确认 SSH、Panel 及业务端口的放行规则，完成防火墙切换后再重试；修改版本无法解决此冲突。": "Back up the existing rules and confirm that SSH, Panel and application ports are allowed before switching firewall backends. Changing the version does not resolve this conflict.",
	"当前主机软件源没有请求的 firewalld 版本，请选择本机推荐版本":                       "The requested firewalld version is unavailable in the host repository. Select a host-recommended version.",
	"无法读取 firewalld 候选版本，请检查主机软件源并刷新包索引":                        "Cannot query firewalld candidates. Check the host repositories and refresh their metadata.",
	"无法探测主机 firewalld 版本，请更新组件包并刷新目录":                           "Cannot discover the host firewalld version. Update the component package and refresh the catalog.",
	"主机 firewalld 版本探测执行失败":                                     "The firewalld host version probe failed to execute",
	"请检查 Panel 运行用户、组件缓存、bash 和主机包管理器后刷新软件列表重试。":                "Check the Panel runtime user, component cache, bash, and host package manager, then refresh the software list and retry.",
	"生成操作预览失败":      "Failed to generate the operation preview",
	"保存操作预览失败":      "Failed to save the operation preview",
	"读取操作预览失败":      "Failed to read the operation preview",
	"执行已确认的操作预览失败":  "Failed to execute the confirmed operation preview",
	"操作超时，原配置已尝试恢复": "The operation timed out. The original configuration was restored if possible.",
	"Web Server 配置校验或重载未在限定时间内完成，请检查服务状态和日志后重试。": "Web Server configuration validation or reload did not finish within the allowed time. Check the service status and logs before retrying.",
	"操作已取消，原配置已尝试恢复":                             "The operation was canceled. The original configuration was restored if possible.",
	"当前请求已取消，操作未完成；请确认服务状态后重新预览并执行。":             "The current request was canceled before the operation completed. Check the service status, then create a new preview and execute it.",
	"Web Server 配置校验失败，原配置已恢复":                   "Web Server configuration validation failed. The original configuration was restored.",
	"未检测到可管理的 Web Server":                        "No manageable Web Server was detected",
	"Web Server 重载失败，原配置已回滚":                     "Web Server reload failed. The original configuration was rolled back.",
}
