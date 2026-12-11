package software

import (
	"fmt"
	"strconv"
	"strings"

	"oneinstack/internal/services/scriptregistry"
)

const (
	managedMySQLPublishedVersion = "8.0.46"
	mysql84LTSVersion            = "8.4.13.1"
	mysql97LTSVersion            = "9.7.4.1"
	mysqlEOLWarning              = "MySQL 8.0 已停止支持；8.0.46 仅为过渡补丁。迁移到 LTS 需单独验收。"
	mysqlVersionSelectionMessage = "MySQL 版本必须选择 Panel 返回的精确可安装版本"
)

func mysqlInstallationVersionAllowed(version string) bool {
	switch strings.TrimSpace(version) {
	case managedMySQLPublishedVersion, mysql84LTSVersion, mysql97LTSVersion:
		return true
	default:
		return false
	}
}

func mysqlPatchUpgradeSourceSupported(version string) bool {
	return strings.HasPrefix(version, "8.0.") &&
		scriptregistry.ComparePackageVersions(version, "8.0.35") >= 0 &&
		scriptregistry.ComparePackageVersions(version, managedMySQLPublishedVersion) <= 0
}

func mysqlPreferredInstallVersion(versions []string) string {
	for _, version := range []string{mysql84LTSVersion, mysql97LTSVersion, managedMySQLPublishedVersion} {
		for _, available := range versions {
			if available == version {
				return version
			}
		}
	}
	return ""
}

type MySQLSecurityUpdateError struct {
	Version        string
	PackageVersion string
}

func (e *MySQLSecurityUpdateError) ErrorCode() string { return "MYSQL_SECURITY_UPDATE_REQUIRED" }
func (e *MySQLSecurityUpdateError) Error() string {
	if e.Version != "" {
		return fmt.Sprintf("%s: MySQL runtime %q requires an exact host-qualified CPU package", e.ErrorCode(), e.Version)
	}
	return fmt.Sprintf("%s: MySQL package %q requires an exact host-qualified CPU package", e.ErrorCode(), e.PackageVersion)
}
func (e *MySQLSecurityUpdateError) UserMessage(locale string) string {
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(locale)), "en") {
		return "Refresh the component index or offline bundle and select an exact MySQL release qualified for this host. MySQL 8.0 is end-of-life; migrating existing databases to LTS requires separate qualification."
	}
	return "请刷新组件索引或离线包，选择已发布且匹配当前主机的 MySQL 精确版本。" + mysqlEOLWarning
}

func validateMySQLInstallationPackage(component, version string) error {
	if component != "mysql" {
		return nil
	}
	parts := strings.Split(version, ".")
	if len(parts) == 3 {
		canonical := true
		for _, part := range parts {
			n, err := strconv.Atoi(part)
			if err != nil || n < 0 || strconv.Itoa(n) != part {
				canonical = false
			}
		}
		minimum := map[string]string{"1": "1.0.53", "2": "2.0.27"}[parts[0]]
		if canonical && minimum != "" && scriptregistry.ComparePackageVersions(version, minimum) >= 0 {
			return nil
		}
	}
	return &MySQLSecurityUpdateError{PackageVersion: version}
}
