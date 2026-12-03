package software

import (
	"fmt"
	"strconv"
	"strings"
)

const nodejsSecurityMessage = "Node.js 安全升级未完成，请选择已发布的 Node.js 22.23.5+（22.x 分支），并先升级至受支持系统；Node.js 16 已停止安全维护，CentOS 7 不支持新装"

type NodeJSSecurityUpdateError struct{ Version string }

func (e *NodeJSSecurityUpdateError) ErrorCode() string { return "NODEJS_SECURITY_UPDATE_REQUIRED" }
func (e *NodeJSSecurityUpdateError) Error() string {
	return fmt.Sprintf("%s: Node.js %s; %s", e.ErrorCode(), e.Version, nodejsSecurityMessage)
}
func (e *NodeJSSecurityUpdateError) UserMessage(locale string) string {
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(locale)), "en") {
		return fmt.Sprintf("Node.js %s is blocked by the November 2026 security policy or is an unqualified major. Select a published Node.js 22.23.5+ release in the 22.x branch on a qualified OS (Linux 4.18+, glibc 2.28+). Node.js 16 is end-of-life; migrate CentOS 7 before installing.", e.Version)
	}
	return fmt.Sprintf("Node.js %s 已被安全策略禁止安装；%s", e.Version, nodejsSecurityMessage)
}
func validateNodeJSInstallationVersion(version string) error {
	parts := strings.Split(strings.TrimSpace(version), ".")
	values := [3]int{}
	if len(parts) != 3 {
		return &NodeJSSecurityUpdateError{Version: version}
	}
	for i, part := range parts {
		value, err := strconv.Atoi(part)
		if err != nil || value < 0 || strconv.Itoa(value) != part {
			return &NodeJSSecurityUpdateError{Version: version}
		}
		values[i] = value
	}
	if values[0] == 22 && (values[1] > 23 || values[1] == 23 && values[2] >= 5) {
		return nil
	}
	return &NodeJSSecurityUpdateError{Version: version}
}
