package software

import (
	"fmt"
	"oneinstack/router/output"
	"strings"
)

const minioSecurityMessage = "MinIO 社区版所有已发布版本均受 GHSA-9c4q-hq6p-c237 影响，官方没有社区修复版；暂停新装和升级，存量服务需按官方公告缓解并评估迁移方案。AIStor 属于另一产品，不能直接替换社区版。"

type MinIOSecurityUpdateError struct{ Version string }

func (e *MinIOSecurityUpdateError) ErrorCode() string { return "MINIO_SECURITY_UPDATE_REQUIRED" }
func (e *MinIOSecurityUpdateError) Error() string {
	return fmt.Sprintf("%s: MinIO %s; %s", e.ErrorCode(), e.Version, minioSecurityMessage)
}
func (e *MinIOSecurityUpdateError) UserMessage(locale string) string {
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(locale)), "en") {
		return "All published MinIO community releases are affected by GHSA-9c4q-hq6p-c237. No fixed community release is qualified; new installs and upgrades are blocked. Existing services require the official request-filtering mitigation and a separately reviewed migration. AIStor is a separate product."
	}
	return minioSecurityMessage
}

func normalizeMinIOVersionPresentation(item *output.Software) {
	if item == nil || (!strings.EqualFold(strings.TrimSpace(item.Key), "minio") && !strings.EqualFold(strings.TrimSpace(item.Component), "minio")) {
		return
	}
	item.Installable = false
	item.IsUpdate = false
	item.UpdateReason = ""
	item.RecommendedVersion = ""
	item.VersionOptions = []output.VersionOption{}
	item.VersionLines = []string{}
	item.Versions = []string{}
	item.SecurityWarning = minioSecurityMessage
	if item.HostInstallation != nil {
		item.HostInstallation.AvailableVersions = []string{}
		item.HostInstallation.RecommendedVersion = ""
		item.HostInstallation.BlockedCode = "MINIO_SECURITY_UPDATE_REQUIRED"
	}
}
