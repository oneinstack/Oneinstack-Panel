package software

import (
	"fmt"
	"oneinstack/internal/services/scriptregistry"
	"regexp"
	"strings"
)

type ClamAVSecurityUpdateError struct{ Version string }

func (e *ClamAVSecurityUpdateError) ErrorCode() string { return "CLAMAV_SECURITY_UPDATE_REQUIRED" }
func (e *ClamAVSecurityUpdateError) Error() string {
	return fmt.Sprintf("%s: use a qualified ClamAV native/container lifecycle package1.0.46+", e.ErrorCode())
}
func (e *ClamAVSecurityUpdateError) UserMessage(locale string) string {
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(locale)), "en") {
		return "Select the published ClamAV security component1.0.46+ for this host. Historical packages remain available for maintenance."
	}
	return "请选择适用于当前主机的ClamAV安全组件包1.0.46+；历史包仍可维护"
}
func clamavPackageQualified(document scriptregistry.Manifest) bool {
	if document.Component.ID != "clamav" {
		return true
	}
	version := document.Component.Version
	return regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`).MatchString(version) && scriptregistry.ComparePackageVersions(version, "1.0.46") >= 0
}
