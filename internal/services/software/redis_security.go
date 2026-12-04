package software

import (
	"fmt"
	"oneinstack/internal/services/scriptregistry"
	"oneinstack/router/output"
	"strconv"
	"strings"
)

const redisSecurityMessage = "Redis 安全升级未完成，请选择已发布的 7.4.12+（7.4.x）或 8.12.x；现有 7.4 默认保持同分支，8.4 已停止维护，其数据不可降级至 7.4"

type RedisSecurityUpdateError struct{ Version string }

func (e *RedisSecurityUpdateError) ErrorCode() string { return "REDIS_SECURITY_UPDATE_REQUIRED" }
func (e *RedisSecurityUpdateError) Error() string {
	return fmt.Sprintf("%s: Redis %s; %s", e.ErrorCode(), e.Version, redisSecurityMessage)
}
func (e *RedisSecurityUpdateError) UserMessage(locale string) string {
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(locale)), "en") {
		return fmt.Sprintf("Redis %s is below the security floor or outside this component's qualified maintained branches. Select a published Redis 7.4.12+ in 7.4.x or Redis 8.12.x. Keep installed 7.4 on its branch by default. Redis 8.4 is end-of-life; never downgrade its persistent data to 7.4.", e.Version)
	}
	return fmt.Sprintf("Redis %s 已被安装安全策略禁止；%s", e.Version, redisSecurityMessage)
}
func validateRedisInstallationVersion(version string) error {
	parts := strings.Split(strings.TrimSpace(version), ".")
	values := [3]int{}
	if len(parts) != 3 {
		return &RedisSecurityUpdateError{Version: version}
	}
	for i, part := range parts {
		n, err := strconv.Atoi(part)
		if err != nil || n < 0 || strconv.Itoa(n) != part {
			return &RedisSecurityUpdateError{Version: version}
		}
		values[i] = n
	}
	if values[0] == 7 && values[1] == 4 && values[2] >= 12 || values[0] == 8 && values[1] == 12 {
		return nil
	}
	return &RedisSecurityUpdateError{Version: version}
}
func normalizeRedisVersionPresentation(item *output.Software) {
	if item == nil || (!strings.EqualFold(strings.TrimSpace(item.Key), "redis") && !strings.EqualFold(strings.TrimSpace(item.Component), "redis")) {
		return
	}
	installed := strings.TrimSpace(item.InstallVersion)
	if item.Installed {
		options := make([]output.VersionOption, 0, len(item.VersionOptions))
		versions := make([]string, 0, len(item.VersionOptions))
		for _, option := range item.VersionOptions {
			if scriptregistry.ComparePackageVersions(option.Version, installed) < 0 {
				continue
			}
			options = append(options, option)
			versions = append(versions, option.Version)
		}
		item.VersionOptions = options
		item.Versions = versions
		item.Installable = len(options) > 0
	}
	prefix := "8.12."
	if item.Installed && strings.HasPrefix(installed, "7.4.") {
		prefix = "7.4."
	}
	// A package-only update cannot resurrect a blocked version or downgrade data.
	recommended := ""
	for _, option := range item.VersionOptions {
		version := strings.TrimSpace(option.Version)
		if !option.Enabled || !option.Installable || !strings.HasPrefix(version, prefix) || validateRedisInstallationVersion(version) != nil {
			continue
		}
		if item.Installed && scriptregistry.ComparePackageVersions(version, installed) < 0 {
			continue
		}
		if recommended == "" || scriptregistry.ComparePackageVersions(version, recommended) > 0 {
			recommended = version
		}
	}
	// A qualified fresh CentOS 7 host offers only maintained Redis 7.4.
	if !item.Installed && recommended == "" {
		for _, option := range item.VersionOptions {
			version := strings.TrimSpace(option.Version)
			if option.Enabled && option.Installable && validateRedisInstallationVersion(version) == nil &&
				(recommended == "" || scriptregistry.ComparePackageVersions(version, recommended) > 0) {
				recommended = version
			}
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
	if item.Installed && validateRedisInstallationVersion(installed) != nil {
		item.SecurityWarning = redisSecurityMessage
	}
	if item.HostInstallation != nil {
		item.HostInstallation.RecommendedVersion = recommended
	}
}
