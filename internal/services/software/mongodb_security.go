package software

import (
	"fmt"
	"strconv"
	"strings"

	"oneinstack/internal/services/scriptregistry"
	"oneinstack/router/output"
)

const mongodbSecurityMessage = "MongoDB 安全升级未完成，数据库和私有命令行运行时均需更新；请选择已发布且匹配当前主机的 8.0.37+（8.0.x）或 9.0.8+（9.0.x）；保持现有大版本，禁止自动跨大版本迁移或降级"

type MongoDBSecurityUpdateError struct{ Version string }

func (e *MongoDBSecurityUpdateError) ErrorCode() string { return "MONGODB_SECURITY_UPDATE_REQUIRED" }
func (e *MongoDBSecurityUpdateError) Error() string {
	return fmt.Sprintf("%s: MongoDB %s; %s", e.ErrorCode(), e.Version, mongodbSecurityMessage)
}
func (e *MongoDBSecurityUpdateError) UserMessage(locale string) string {
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(locale)), "en") {
		return fmt.Sprintf("MongoDB %s requires a published, host-qualified MongoDB 8.0.37+ in 8.0.x or 9.0.8+ in 9.0.x. Keep the installed major branch; automatic major migration and downgrade are unsupported.", e.Version)
	}
	return mongodbSecurityMessage
}
func validateMongoDBInstallationVersion(version string) error {
	parts := strings.Split(strings.TrimSpace(version), ".")
	values := [3]int{}
	if len(parts) != 3 {
		return &MongoDBSecurityUpdateError{Version: version}
	}
	for i, part := range parts {
		n, err := strconv.Atoi(part)
		if err != nil || n < 0 || strconv.Itoa(n) != part {
			return &MongoDBSecurityUpdateError{Version: version}
		}
		values[i] = n
	}
	if values[0] == 8 && values[1] == 0 && values[2] >= 37 || values[0] == 9 && values[1] == 0 && values[2] >= 8 {
		return nil
	}
	return &MongoDBSecurityUpdateError{Version: version}
}
func normalizeMongoDBVersionPresentation(item *output.Software) {
	if item == nil || (!strings.EqualFold(strings.TrimSpace(item.Key), "mongodb") && !strings.EqualFold(strings.TrimSpace(item.Component), "mongodb")) {
		return
	}
	installed := strings.TrimSpace(item.InstallVersion)
	branch := ""
	if item.Installed {
		parts := strings.Split(installed, ".")
		if len(parts) == 3 {
			branch = parts[0] + "." + parts[1] + "."
		}
	}
	options := make([]output.VersionOption, 0, len(item.VersionOptions))
	versions := make([]string, 0, len(item.VersionOptions))
	recommended := ""
	for _, option := range item.VersionOptions {
		version := strings.TrimSpace(option.Version)
		if validateMongoDBInstallationVersion(version) != nil {
			continue
		}
		if item.Installed && (branch == "" || !strings.HasPrefix(version, branch) || scriptregistry.ComparePackageVersions(version, installed) < 0) {
			continue
		}
		options = append(options, option)
		versions = append(versions, option.Version)
		if !option.Enabled || !option.Installable {
			continue
		}
		// Fresh hosts prefer maintained 8.0 when a qualified package is available.
		preferEight := !item.Installed && strings.HasPrefix(version, "8.0.") && !strings.HasPrefix(recommended, "8.0.")
		keepEight := !item.Installed && strings.HasPrefix(recommended, "8.0.") && !strings.HasPrefix(version, "8.0.")
		if !keepEight && (recommended == "" || preferEight || scriptregistry.ComparePackageVersions(version, recommended) > 0) {
			recommended = version
		}
	}
	item.VersionOptions = options
	item.Versions = versions
	item.Installable = false
	for _, option := range options {
		if option.Enabled && option.Installable {
			item.Installable = true
			break
		}
	}
	item.RecommendedVersion = recommended
	for i := range item.VersionOptions {
		item.VersionOptions[i].Recommended = item.VersionOptions[i].Version == recommended
	}
	for _, parameter := range item.Params {
		if parameter != nil && strings.EqualFold(strings.TrimSpace(parameter.Key), "software-version") {
			parameter.Default = recommended
		}
	}
	if item.Installed && (validateMongoDBInstallationVersion(installed) != nil ||
		validateMongoDBInstallationPackage("mongodb", strings.TrimSpace(item.InstalledPackageVersion)) != nil) {
		item.SecurityWarning = mongodbSecurityMessage
	}
	if item.HostInstallation != nil {
		item.HostInstallation.RecommendedVersion = recommended
		item.HostInstallation.AvailableVersions = versions
	}
}

// Apply after resolving any online, cached, fixed or offline manifest. Server
// version alone cannot distinguish the old shell from the repaired composition.
func validateMongoDBInstallationPackage(component, packageVersion string) error {
	if component != "mongodb" {
		return nil
	}
	parts := strings.Split(packageVersion, ".")
	canonical := len(parts) == 3
	for _, part := range parts {
		n, err := strconv.Atoi(part)
		if err != nil || n < 0 || strconv.Itoa(n) != part {
			canonical = false
		}
	}
	if canonical && scriptregistry.ComparePackageVersions(packageVersion, "1.0.46") >= 0 {
		return nil
	}
	return fmt.Errorf("PACKAGE_RESOLVE_FAILED: MongoDB component package %q lacks the fixed private mongosh runtime; refresh cached/offline packages and select a published, host-qualified package 1.0.46+ / 请刷新 MongoDB 缓存或离线包，选择已发布且匹配主机的组件包 1.0.46+", packageVersion)
}
