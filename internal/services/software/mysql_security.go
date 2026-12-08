package software

import (
	"fmt"
	"strconv"
	"strings"

	"oneinstack/internal/services/scriptregistry"
)

const mysqlEOLWarning = "MySQL 8.0 已停止支持；8.0.46 仅为 April 2026 CPU 过渡补丁，迁移受支持的 LTS 需单独验收。"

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
		return "Refresh the component index or offline bundle and select a published, host-qualified MySQL 8.0.46 transitional CPU package. MySQL 8.0 is end-of-life; a supported LTS migration requires separate qualification."
	}
	return "请刷新组件索引或离线包，选择匹配主机且已通过验收的 MySQL 8.0.46 过渡补丁包。" + mysqlEOLWarning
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
