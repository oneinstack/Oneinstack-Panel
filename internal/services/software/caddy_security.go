package software

import (
	"fmt"
	"strconv"
	"strings"

	"oneinstack/internal/services/scriptregistry"
	"oneinstack/router/output"
)

const caddySecurityMessage = "Caddy 安全升级需要更新运行时和包含 Go 工具链及依赖修复的组件包；请选择已发布且匹配主机的 2.11.9+（2.11.x）；禁止降级"

type CaddySecurityUpdateError struct{ Version string }

func (e *CaddySecurityUpdateError) ErrorCode() string {
	return "OPENRESTY_SECURITY_UPDATE_REQUIRED"
}
func (e *CaddySecurityUpdateError) Error() string {
	return fmt.Sprintf("%s: Caddy %s; %s", e.ErrorCode(), e.Version, caddySecurityMessage)
}
func (e *CaddySecurityUpdateError) UserMessage(locale string) string {
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(locale)), "en") {
		return fmt.Sprintf("Caddy %s requires a published, host-qualified Caddy 2.11.9+ in 2.11.x with the pinned Go1.27.4/dependency security build. Downgrades are unsupported.", e.Version)
	}
	return caddySecurityMessage
}
func validateCaddyInstallationVersion(version string) error {
	parts := strings.Split(strings.TrimSpace(version), ".")
	values := [3]int{}
	if len(parts) != 3 {
		return &CaddySecurityUpdateError{Version: version}
	}
	for i, part := range parts {
		n, err := strconv.Atoi(part)
		if err != nil || n < 0 || strconv.Itoa(n) != part {
			return &CaddySecurityUpdateError{Version: version}
		}
		values[i] = n
	}
	if values[0] == 2 && values[1] == 11 && values[2] >= 9 {
		return nil
	}
	return &CaddySecurityUpdateError{Version: version}
}
func normalizeCaddyVersionPresentation(item *output.Software) {
	if item == nil || (!strings.EqualFold(strings.TrimSpace(item.Key), "caddy") && !strings.EqualFold(strings.TrimSpace(item.Component), "caddy")) {
		return
	}
	installed := strings.TrimSpace(item.InstallVersion)
	branch := ""
	if item.Installed {
		parts := strings.Split(installed, ".")
		if len(parts) == 3 {
			branch = parts[0] + "."
		}
	}
	options := make([]output.VersionOption, 0, len(item.VersionOptions))
	versions := make([]string, 0, len(item.VersionOptions))
	recommended := ""
	for _, option := range item.VersionOptions {
		version := strings.TrimSpace(option.Version)
		if validateCaddyInstallationVersion(version) != nil {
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
	if item.Installed && (validateCaddyInstallationVersion(installed) != nil ||
		validateCaddyInstallationPackage("caddy", strings.TrimSpace(item.InstalledPackageVersion)) != nil) {
		item.SecurityWarning = caddySecurityMessage
	}
	if item.HostInstallation != nil {
		item.HostInstallation.RecommendedVersion = recommended
		item.HostInstallation.AvailableVersions = versions
	}
}

// Apply after resolving any online, cached, fixed or offline manifest. Server
// version alone cannot distinguish the unpatched embedded Nginx core.
func validateCaddyInstallationPackage(component, packageVersion string) error {
	if component != "caddy" {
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
	if canonical && scriptregistry.ComparePackageVersions(packageVersion, "1.0.38") >= 0 {
		return nil
	}
	return fmt.Errorf("PACKAGE_RESOLVE_FAILED: Caddy component package %q does not provide the paired secure offline parameter contract; refresh cached/offline packages and select a published, host-qualified package 1.0.38+ / 请刷新 Caddy 缓存或离线包，选择已发布且匹配主机的组件包 1.0.38+", packageVersion)
}
