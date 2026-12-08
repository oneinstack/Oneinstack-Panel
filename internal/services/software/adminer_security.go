package software

import (
	"fmt"
	"strconv"
	"strings"
)

const adminerSecurityMessage = "Adminer 安全升级未完成，请选择已发布的 Adminer 6.3.1+，并使用 PHP 5.4+；旧版本存在 SQLite 文件写入及 HTML 属性注入风险"

type AdminerSecurityUpdateError struct{ Version string }

func (e *AdminerSecurityUpdateError) ErrorCode() string { return "ADMINER_SECURITY_UPDATE_REQUIRED" }
func (e *AdminerSecurityUpdateError) Error() string {
	return fmt.Sprintf("%s: Adminer %s; %s", e.ErrorCode(), e.Version, adminerSecurityMessage)
}
func (e *AdminerSecurityUpdateError) UserMessage(locale string) string {
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(locale)), "en") {
		return fmt.Sprintf("Adminer %s is blocked by the official security policy (GHSA-r9r5-j5q8-8c59 / GHSA-5xfm-7vgj-3f39 / GHSA-qjv8-pw8g-jw65). Select a published Adminer 6.3.1+ release with PHP 5.4+.", e.Version)
	}
	return fmt.Sprintf("Adminer %s 已被官方安全策略禁止安装（GHSA-r9r5-j5q8-8c59 / GHSA-5xfm-7vgj-3f39 / GHSA-qjv8-pw8g-jw65）；请选择已发布的 Adminer 6.3.1+，并使用 PHP 5.4+", e.Version)
}

// ValidateInstallationSecurity also protects cached previews, offline packages
// and recovered install tasks. Maintenance keeps the installed version usable.
func ValidateInstallationSecurity(component, version string) error {
	switch strings.ToLower(strings.TrimSpace(component)) {
	case "mysql":
		if strings.TrimSpace(version) != managedMySQLPublishedVersion {
			return &MySQLSecurityUpdateError{Version: version}
		}
		return nil
	case "mongodb":
		return validateMongoDBInstallationVersion(version)
	case "tomcat":
		return validateTomcatInstallationVersion(version)
	case "openresty":
		return validateOpenRestyInstallationVersion(version)
	case "tengine":
		return validateTengineInstallationVersion(version)
	case "caddy":
		return validateCaddyInstallationVersion(version)
	case "docker", "docker-compose":
		return validateDockerInstallationVersion(strings.ToLower(strings.TrimSpace(component)), version)
	case "minio":
		return &MinIOSecurityUpdateError{Version: version}
	case "redis":
		return validateRedisInstallationVersion(version)
	case "nodejs":
		return validateNodeJSInstallationVersion(version)
	case "nginx":
		return validateNginxInstallationVersion(version)
	case "apache":
		return validateApacheInstallationVersion(version)
	case "php":
		return ValidatePHPInstallationVersion(version)
	case "adminer":
		parts := strings.Split(strings.TrimSpace(version), ".")
		values := [3]int{}
		if len(parts) == 3 {
			for i, part := range parts {
				n, err := strconv.Atoi(part)
				if err != nil || n < 0 || strconv.Itoa(n) != part {
					return &AdminerSecurityUpdateError{Version: version}
				}
				values[i] = n
			}
			minimum := [3]int{6, 3, 1}
			for i := range values {
				if values[i] > minimum[i] {
					return nil
				}
				if values[i] < minimum[i] {
					return &AdminerSecurityUpdateError{Version: version}
				}
			}
			return nil
		}
		return &AdminerSecurityUpdateError{Version: version}
	}
	return nil
}
