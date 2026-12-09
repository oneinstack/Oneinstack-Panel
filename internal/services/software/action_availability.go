package software

import (
	"slices"
	"strings"

	"oneinstack/internal/models"
	"oneinstack/internal/services/scriptregistry"
	"oneinstack/router/output"
)

// Eligibility only describes the published catalog. It never authorizes a task
// or substitutes for ownership, compatibility, resources or migration preview.
func normalizeActionAvailability(item *output.Software, catalogActive, hostHasPackage bool) {
	if item == nil {
		return
	}
	if item.CatalogManaged {
		versions := make([]string, 0, len(item.VersionOptions))
		for _, option := range item.VersionOptions {
			version := strings.TrimSpace(option.Version)
			if option.Enabled && option.Installable && version != "" && !slices.Contains(versions, version) {
				versions = append(versions, version)
			}
		}
		item.Versions = versions
	}
	blocked := func(code, message string) *output.SoftwareActionAvailability {
		return &output.SoftwareActionAvailability{Code: code, Message: message}
	}
	component := strings.ToLower(strings.TrimSpace(item.Component))
	if component == "" {
		component = strings.ToLower(strings.TrimSpace(item.Key))
	}
	// Firewalld has already performed a fresh signed package and native
	// repository probe. Preserve its qualified stopped-install conflict path
	// and avoid reintroducing the stale-catalog sticky-disabled state.
	hostRepositoryAllowed := component == "firewalld" && item.HostInstallation != nil && firewalldInstallationAllowed(*item.HostInstallation)
	if hostRepositoryAllowed && item.Installable && len(item.Versions) > 0 {
		catalogActive, hostHasPackage = true, true
	}
	// Presentation follows the current component's patch rollback boundary;
	// its precheck still verifies the actual binary, state and data ownership.
	mysqlComponent := component == "mysql" || component == "db"
	mysqlSourceVersion := strings.TrimSpace(item.RuntimeVersion)
	if mysqlSourceVersion == "" {
		mysqlSourceVersion = strings.TrimSpace(item.InstallVersion)
	}
	mysqlPatchSourceUnsupported := mysqlComponent && item.Installed &&
		(!strings.HasPrefix(mysqlSourceVersion, "8.0.") ||
			scriptregistry.ComparePackageVersions(mysqlSourceVersion, "8.0.35") < 0 ||
			scriptregistry.ComparePackageVersions(mysqlSourceVersion, managedMySQLPublishedVersion) > 0)
	if mysqlComponent && item.Installed && mysqlSourceVersion != "" &&
		!strings.HasPrefix(mysqlSourceVersion, "8.0.") && item.SecurityWarning == mysqlEOLWarning {
		item.SecurityWarning = ""
	}
	var reason *output.SoftwareActionAvailability
	switch {
	case component == "minio":
		reason = blocked("security_policy_paused", "当前安全策略暂停 MinIO 社区版的新装和升级，现有服务请先完成安全缓解并单独评估迁移；不能使用历史包绕过暂停。")
	case item.Origin == models.SoftwareOriginOneinstackScript:
		reason = blocked("managed_migration_required", "该实例来自脚本接管，普通升级尚未开放。请使用已提供的显式迁移预检，或先单独验收迁移方案；原有程序、配置和数据保持不变。")
	case item.HostInstallation != nil && item.HostInstallation.Source == "external":
		reason = blocked("external_installation", "检测到外部安装，当前没有已验收的自动接管升级路径；请先核实服务归属并单独评估迁移，原有服务和数据保持不变。")
	case item.HostInstallation != nil && (item.HostInstallation.RepositoryError != "" || (item.HostInstallation.BlockedCode != "" && !hostRepositoryAllowed)):
		reason = blocked("host_repository_unavailable", "当前系统的软件仓库或服务冲突尚未满足安装和升级条件，请先处理主机安装提示，不能使用其他系统的包替代。")
	case component == "nodejs" && isCentOS7Host():
		reason = blocked("newer_os_required", "当前 Node.js 22 组件要求 Linux 4.18+、glibc 2.28+，不支持 CentOS 7。请先迁移到受支持的系统；不提供已停止维护的 Node.js 16 作为替代。")
	case item.CatalogManaged && item.Resource == "bundled" && !catalogActive:
		reason = blocked("offline_bundle_unavailable", "当前内置离线目录没有可执行且匹配本机的组件包，无法从当前来源安装或升级。请导入匹配本机的已验收离线包，或使用已验收的在线组件目录。")
	case item.CatalogManaged && !catalogActive:
		reason = blocked("catalog_paused", "当前软件目录尚未开放该组件的安装和升级版本。即使存在历史组件包，也不能直接用于升级；请等待目录明确开放已验收版本。")
	case item.CatalogManaged && !hostHasPackage:
		reason = blocked("host_not_qualified", "当前系统或架构没有匹配的已验收组件包，暂不能安装或升级。请使用已支持的系统，或等待当前平台的组件包完成验收和发布。")
	case mysqlPatchSourceUnsupported:
		reason = blocked("mysql_patch_migration_required", "当前 MySQL 实例不在组件已开放的 8.0.35–"+managedMySQLPublishedVersion+" 自动补丁升级和回滚路径内，或实际版本尚未确认。请先核实版本并单独评估迁移；不执行降级或跨分支替换，原有数据库保持不变。")
	case !item.Installed && len(item.Versions) == 0:
		reason = blocked("no_safe_version", "当前没有满足安全策略及组件能力要求的可安装版本，请等待已验收的新版本发布；不能使用历史包替代。")
	case len(item.Versions) == 0:
		reason = blocked("upgrade_branch_unavailable", "当前没有符合已安装版本分支和防降级要求的升级目标。请单独评估版本迁移，不能选择更低版本或静默跨越不支持的分支。")
	}
	if reason != nil {
		item.InstallAvailability = reason
		item.UpgradeAvailability = reason
		item.Installable = false
		item.IsUpdate = false
		item.UpdateReason = ""
		item.RecommendedVersion = ""
		clearUnavailableVersionDefaults(item)
		return
	}
	item.InstallAvailability = &output.SoftwareActionAvailability{Allowed: item.Installable}
	if !slices.Contains(item.Versions, item.RecommendedVersion) && !slices.Contains(item.Versions, item.InstallVersion) {
		clearUnavailableVersionDefaults(item)
	}
	if !item.Installed {
		return
	}
	if item.IsUpdate && slices.Contains(item.Versions, item.RecommendedVersion) {
		item.UpgradeAvailability = &output.SoftwareActionAvailability{Allowed: true}
		return
	}
	// An unmaintained branch can expose an explicit migration choice only when
	// the component's own presentation policy retained a forward candidate.
	if item.SecurityWarning != "" {
		for _, version := range item.Versions {
			if scriptregistry.ComparePackageVersions(version, item.InstallVersion) > 0 {
				item.UpgradeAvailability = &output.SoftwareActionAvailability{Allowed: true}
				return
			}
		}
	}
	// A host catalog containing only older branches is not evidence that the
	// installed branch is current. Keep fresh-install choices separate from
	// upgrade eligibility and never offer a downgrade as a recommendation.
	hasCurrentOrForward := false
	for _, version := range item.Versions {
		if scriptregistry.ComparePackageVersions(version, item.InstallVersion) >= 0 {
			hasCurrentOrForward = true
			break
		}
	}
	if !hasCurrentOrForward {
		item.IsUpdate = false
		item.UpdateReason = ""
		item.RecommendedVersion = ""
		clearUnavailableVersionDefaults(item)
		item.UpgradeAvailability = blocked("upgrade_branch_unavailable", "当前没有符合已安装版本分支和防降级要求的升级目标。请单独评估版本迁移，不能选择更低版本或静默跨越不支持的分支。")
		return
	}
	item.UpgradeAvailability = blocked("current_branch_latest", "当前分支已达到已发布版本，没有可执行的普通升级；如需更换版本分支，请单独评估迁移方案。")
}

func clearUnavailableVersionDefaults(item *output.Software) {
	for _, parameter := range item.Params {
		if parameter != nil && strings.EqualFold(strings.TrimSpace(parameter.Key), "software-version") {
			parameter.Default = ""
		}
	}
}
