package software

import (
	"fmt"
	"strconv"
	"strings"

	"oneinstack/internal/services/scriptregistry"
	"oneinstack/router/output"
)

const nginxSecurityMessage = "请选择匹配主机且已发布的 Nginx 1.30.8+（1.30.x）或 1.31.10+（1.31.x），并刷新旧缓存及离线包；CVE-2026-132779 影响开启 ssl_early_data 的配置"

type NginxSecurityUpdateError struct{ Version string }

func (e *NginxSecurityUpdateError) ErrorCode() string { return "NGINX_SECURITY_UPDATE_REQUIRED" }
func (e *NginxSecurityUpdateError) Error() string {
	return fmt.Sprintf("%s: Nginx %s; %s", e.ErrorCode(), e.Version, nginxSecurityMessage)
}
func (e *NginxSecurityUpdateError) UserMessage(locale string) string {
	if strings.HasPrefix(e.Version, "component package ") {
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(locale)), "en") {
			return "This Nginx installation package has not passed security qualification. Refresh the component index or offline package and use a host-qualified security package."
		}
		return "当前 Nginx 安装包尚未通过安全验收。请刷新组件索引或离线包，使用匹配主机的已验证安全包。"
	}
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(locale)), "en") {
		return "Select a published, host-qualified Nginx 1.30.8+ (1.30.x) or 1.31.10+ (1.31.x), and refresh old cached/offline packages. CVE-2026-132779 affects configurations with ssl_early_data enabled."
	}
	return nginxSecurityMessage
}
func validateNginxInstallationVersion(version string) error {
	parts := strings.Split(strings.TrimSpace(version), ".")
	if len(parts) == 3 && parts[0] == "1" {
		patch, err := strconv.Atoi(parts[2])
		if err == nil && strconv.Itoa(patch) == parts[2] &&
			(parts[1] == "30" && patch >= 8 || parts[1] == "31" && patch >= 10) {
			return nil
		}
	}
	return &NginxSecurityUpdateError{Version: version}
}
func validateNginxInstallationPackage(component, version string) error {
	if component != "nginx" {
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
		minimum := map[string]string{"1": "1.0.45"}[parts[0]]
		if canonical && minimum != "" && scriptregistry.ComparePackageVersions(version, minimum) >= 0 {
			return nil
		}
	}
	return &NginxSecurityUpdateError{Version: "component package " + version}
}

// Keep automatic security recommendations on the installed maintained branch.
// Older unmaintained branches retain explicit choices, without an automatic
// migration recommendation. Existing maintenance actions remain available.
func normalizeNginxVersionPresentation(item *output.Software) {
	if item == nil || !item.Installed ||
		(!strings.EqualFold(strings.TrimSpace(item.Component), "nginx") && !strings.EqualFold(strings.TrimSpace(item.Key), "nginx")) {
		return
	}
	installed := strings.TrimSpace(item.InstallVersion)
	parts := strings.Split(installed, ".")
	branch := ""
	if len(parts) == 3 && parts[0] == "1" && (parts[1] == "30" || parts[1] == "31") {
		patch, err := strconv.Atoi(parts[2])
		if err == nil && patch >= 0 && strconv.Itoa(patch) == parts[2] {
			branch = parts[0] + "." + parts[1] + "."
		}
	}
	options := make([]output.VersionOption, 0, len(item.VersionOptions))
	versions := make([]string, 0, len(item.VersionOptions))
	recommended := ""
	item.Installable = false
	for _, option := range item.VersionOptions {
		version := strings.TrimSpace(option.Version)
		if validateNginxInstallationVersion(version) != nil ||
			(branch != "" && (!strings.HasPrefix(version, branch) || scriptregistry.ComparePackageVersions(version, installed) < 0)) {
			continue
		}
		option.Recommended = false
		options = append(options, option)
		versions = append(versions, version)
		if option.Enabled && option.Installable {
			item.Installable = true
			if branch != "" && (recommended == "" || scriptregistry.ComparePackageVersions(version, recommended) > 0) {
				recommended = version
			}
		}
	}
	item.VersionOptions, item.Versions, item.RecommendedVersion = options, versions, recommended
	for i := range item.VersionOptions {
		item.VersionOptions[i].Recommended = item.VersionOptions[i].Version == recommended
	}
	for _, parameter := range item.Params {
		if parameter != nil && strings.EqualFold(strings.TrimSpace(parameter.Key), "software-version") {
			parameter.Default = recommended
		}
	}
	if validateNginxInstallationVersion(installed) != nil || validateNginxInstallationPackage("nginx", item.InstalledPackageVersion) != nil {
		item.SecurityWarning = nginxSecurityMessage
	}
	if item.HostInstallation != nil {
		item.HostInstallation.RecommendedVersion = recommended
		item.HostInstallation.AvailableVersions = versions
	}
}
