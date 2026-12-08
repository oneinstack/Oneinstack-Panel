package software

import (
	"fmt"
	"strconv"
	"strings"

	"oneinstack/internal/services/scriptregistry"
	"oneinstack/router/output"
)

const tomcatSecurityMessage = "Tomcat 安全升级需同步更新私有 JDK，并检查集群加密配置；请选择当前分支已发布且匹配主机的 9.0.124+、10.1.62+ 或 11.0.29+；7/8.5 已停止维护，禁止自动跨分支迁移或降级"

type TomcatSecurityUpdateError struct{ Version string }

func (e *TomcatSecurityUpdateError) ErrorCode() string { return "TOMCAT_SECURITY_UPDATE_REQUIRED" }
func (e *TomcatSecurityUpdateError) Error() string {
	return fmt.Sprintf("%s: Tomcat %s; %s", e.ErrorCode(), e.Version, tomcatSecurityMessage)
}
func (e *TomcatSecurityUpdateError) UserMessage(locale string) string {
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(locale)), "en") {
		return fmt.Sprintf("Tomcat %s requires a published, host-qualified Tomcat 9.0.124+, 10.1.62+ or 11.0.29+ in the installed branch, with an updated private JDK and cluster configuration checks. Automatic branch migration and downgrade are unsupported.", e.Version)
	}
	return tomcatSecurityMessage
}
func validateTomcatInstallationVersion(version string) error {
	parts := strings.Split(strings.TrimSpace(version), ".")
	values := [3]int{}
	if len(parts) != 3 {
		return &TomcatSecurityUpdateError{Version: version}
	}
	for i, part := range parts {
		n, err := strconv.Atoi(part)
		if err != nil || n < 0 || strconv.Itoa(n) != part {
			return &TomcatSecurityUpdateError{Version: version}
		}
		values[i] = n
	}
	if values[0] == 9 && values[1] == 0 && values[2] >= 124 || values[0] == 10 && values[1] == 1 && values[2] >= 62 || values[0] == 11 && values[1] == 0 && values[2] >= 29 {
		return nil
	}
	return &TomcatSecurityUpdateError{Version: version}
}
func normalizeTomcatVersionPresentation(item *output.Software) {
	if item == nil || (!strings.EqualFold(strings.TrimSpace(item.Key), "tomcat") && !strings.EqualFold(strings.TrimSpace(item.Component), "tomcat")) {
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
		if validateTomcatInstallationVersion(version) != nil {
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
		if recommended == "" || scriptregistry.ComparePackageVersions(version, recommended) > 0 {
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
	if item.Installed && (validateTomcatInstallationVersion(installed) != nil ||
		validateTomcatInstallationPackage("tomcat", strings.TrimSpace(item.InstalledPackageVersion)) != nil) {
		item.SecurityWarning = tomcatSecurityMessage
	}
	if item.HostInstallation != nil {
		item.HostInstallation.RecommendedVersion = recommended
		item.HostInstallation.AvailableVersions = versions
	}
}

// Apply after resolving any online, cached, fixed or offline manifest. Server
// version alone cannot distinguish the old private JDK and missing cluster guard.
func validateTomcatInstallationPackage(component, packageVersion string) error {
	if component != "tomcat" {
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
	if canonical && scriptregistry.ComparePackageVersions(packageVersion, "2.0.34") >= 0 {
		return nil
	}
	return fmt.Errorf("PACKAGE_RESOLVE_FAILED: Tomcat component package %q lacks the fixed private JDK, cluster guard, safe uninstall and safe rollback, verification-scoped ACL recovery and configuration/data metadata preservation; refresh cached/offline packages and select a published, host-qualified package 2.0.34+ / 请刷新 Tomcat 缓存或离线包，选择已发布且匹配主机的组件包 2.0.34+", packageVersion)
}
