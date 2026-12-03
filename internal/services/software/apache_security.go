package software

import (
	"fmt"
	"strconv"
	"strings"
)

const apacheSecurityMessage = "Apache 安全升级未完成，请选择已发布的 Apache 2.4.71+ 组件包，并同步更新 nghttp2 和 APR-util 依赖"

type ApacheSecurityUpdateError struct{ Version string }

func (e *ApacheSecurityUpdateError) ErrorCode() string { return "APACHE_SECURITY_UPDATE_REQUIRED" }
func (e *ApacheSecurityUpdateError) Error() string {
	return fmt.Sprintf("%s: Apache %s; %s", e.ErrorCode(), e.Version, apacheSecurityMessage)
}
func (e *ApacheSecurityUpdateError) UserMessage(locale string) string {
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(locale)), "en") {
		return fmt.Sprintf("Apache %s is blocked by the official security policy including CVE-2026-119618. Select a published Apache 2.4.71+ package with updated nghttp2 and APR-util dependencies.", e.Version)
	}
	return fmt.Sprintf("Apache %s 已被官方安全策略禁止安装（包含 CVE-2026-119618）；请选择已发布的 Apache 2.4.71+ 及已更新依赖的组件包", e.Version)
}
func validateApacheInstallationVersion(version string) error {
	parts := strings.Split(strings.TrimSpace(version), ".")
	values := [3]int{}
	if len(parts) != 3 {
		return &ApacheSecurityUpdateError{Version: version}
	}
	for i, part := range parts {
		value, err := strconv.Atoi(part)
		if err != nil || value < 0 || strconv.Itoa(value) != part {
			return &ApacheSecurityUpdateError{Version: version}
		}
		values[i] = value
	}
	minimum := [3]int{2, 4, 71}
	for i := range values {
		if values[i] > minimum[i] {
			return nil
		}
		if values[i] < minimum[i] {
			return &ApacheSecurityUpdateError{Version: version}
		}
	}
	return nil
}
