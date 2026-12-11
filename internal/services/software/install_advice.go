package software

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/shirou/gopsutil/v4/cpu"
	"github.com/shirou/gopsutil/v4/disk"
	"github.com/shirou/gopsutil/v4/mem"
	"oneinstack/app"
	"oneinstack/internal/models"
	"oneinstack/internal/services/script"
	"oneinstack/internal/services/scriptregistry"
	"oneinstack/internal/services/softwarecatalog"
	"oneinstack/router/input"
)

type InstallAdviceRequest struct {
	Key        string            `json:"key"`
	Version    string            `json:"version"`
	InstallDir string            `json:"installDir"`
	DataDir    string            `json:"dataDir"`
	Values     map[string]string `json:"values"`
}
type AdviceField struct {
	Key       string `json:"key"`
	Unit      string `json:"unit"`
	Effective *int64 `json:"effective,omitempty"`
	Suggested int64  `json:"suggested"`
	Min       int64  `json:"min"`
	Max       int64  `json:"max"`
}
type InstallAdvice struct {
	Version               string        `json:"version"`
	Recommended           string        `json:"recommended"`
	Versions              []string      `json:"versions"`
	ReasonMetric          string        `json:"reasonMetric,omitempty"`
	ReasonThreshold       int64         `json:"reasonThreshold,omitempty"`
	ChannelVersion        string        `json:"channelVersion,omitempty"`
	Reason                string        `json:"reason"`
	SampledAt             time.Time     `json:"sampledAt"`
	Cores                 int           `json:"cores"`
	AvailableMiB          int64         `json:"availableMiB"`
	InstallFreeMiB        int64         `json:"installFreeMiB"`
	BuildPeakMiB          int64         `json:"buildPeakMiB,omitempty"`
	PreferredBuildDiskMiB int64         `json:"preferredBuildDiskMiB,omitempty"`
	BuildFreeMiB          int64         `json:"buildFreeMiB"`
	DataFreeMiB           *int64        `json:"dataFreeMiB,omitempty"`
	RemainingMiB          *int64        `json:"remainingMiB,omitempty"`
	Fields                []AdviceField `json:"fields"`
	Warning               string        `json:"warning,omitempty"`
	Block                 string        `json:"block,omitempty"`
}

func adviceDisk(ctx context.Context, dir string, freeByDevice map[uint64]int64) (int64, error) {
	if err := validateManagedMySQLPath("directory", dir); err != nil {
		return 0, err
	}
	// Do not create the requested directory while previewing a fresh install.
	for {
		info, err := os.Stat(dir)
		if err == nil {
			if !info.IsDir() {
				return 0, errors.New("目标路径不是目录")
			}
			stat, known := info.Sys().(*syscall.Stat_t)
			if known {
				if free, ok := freeByDevice[uint64(stat.Dev)]; ok {
					return free, nil
				}
			}
			usage, err := disk.UsageWithContext(ctx, dir)
			if err != nil {
				return 0, err
			}
			free := int64(usage.Free >> 20)
			if known {
				freeByDevice[uint64(stat.Dev)] = free
			}
			return free, nil
		}
		if !os.IsNotExist(err) || dir == "/" {
			return 0, err
		}
		dir = filepath.Dir(dir)
	}
}

func (result InstallAdvice) withProbeError(reason string, profiles map[string]softwarecatalog.ResourceRule) InstallAdvice {
	if result.Version == "" {
		result.Version = result.Recommended
	}
	if _, ok := profiles[result.Version]; !ok {
		result.Warning = "noProfile"
		return result
	}
	result.Block = reason
	return result
}

func (result *InstallAdvice) sampleVolumes(ctx context.Context, component, installDir, dataDir string) error {
	if installDir == "" {
		installDir = "/usr/local/" + component
	}
	var err error
	freeByDevice := make(map[uint64]int64)
	result.InstallFreeMiB, err = adviceDisk(ctx, installDir, freeByDevice)
	if err != nil {
		return errors.New("无法读取安装目录所在分区的空间")
	}
	result.BuildFreeMiB, err = adviceDisk(ctx, "/usr/local/src", freeByDevice)
	if err != nil {
		return errors.New("无法读取构建目录所在分区的空间")
	}
	if component != "php" {
		if dataDir == "" {
			dataDir = "/data/" + component
		}
		free, err := adviceDisk(ctx, dataDir, freeByDevice)
		if err != nil {
			return errors.New("无法读取数据目录所在分区的空间")
		}
		result.DataFreeMiB = &free
	}
	return nil
}

func (result InstallAdvice) volumeProblem(installMinimum int64) string {
	switch {
	case result.InstallFreeMiB < installMinimum:
		return fmt.Sprintf("安装分区至少需要 %d MiB 可用空间，当前为 %d MiB", installMinimum, result.InstallFreeMiB)
	case result.BuildFreeMiB == 0:
		return "构建分区可用空间不足 1 MiB"
	case result.DataFreeMiB != nil && *result.DataFreeMiB == 0:
		return "数据分区可用空间不足 1 MiB"
	}
	return ""
}

func hostResourceRules(ctx context.Context, manager *softwarecatalog.Manager, revision string) []softwarecatalog.ResourceRule {
	rules, err := manager.ResourceRules(ctx, revision)
	if err != nil || len(rules) == 0 {
		return nil
	}
	registry, err := scriptregistry.New(app.ONE_CONFIG.ScriptCenter)
	if err != nil {
		return nil
	}
	host := registry.Host()
	target := strings.Join([]string{host.SystemID, host.SystemVersion, host.Architecture}, ":")
	var matched []softwarecatalog.ResourceRule
	for _, rule := range rules {
		if slices.Contains(rule.Targets, target) {
			matched = append(matched, rule)
		}
	}
	return matched
}

func findResourceRule(rules []softwarecatalog.ResourceRule, component, version, pkg string) (softwarecatalog.ResourceRule, bool) {
	for _, rule := range rules {
		if rule.Component == component && slices.Contains(rule.Versions, version) && slices.Contains(rule.PackageVersions, pkg) {
			return rule, true
		}
	}
	return softwarecatalog.ResourceRule{}, false
}

func GetInstallAdvice(ctx context.Context, req InstallAdviceRequest) (InstallAdvice, error) {
	var result InstallAdvice
	switch req.Key {
	case "redis", "php", "db":
	default:
		return result, errors.New("该应用没有安装推荐")
	}
	manager, err := defaultCatalogManager()
	if err != nil {
		return result, err
	}
	status, err := manager.Status()
	if err != nil {
		return result, err
	}
	if status.Stale {
		return result, errors.New("软件目录已过期，请刷新目录")
	}
	var rows []models.Software
	err = app.DB().WithContext(ctx).Where("`key` = ? AND catalog_revision = ? AND catalog_managed = ? AND catalog_visible = ? AND installable = ? AND latest_package_version <> '' AND catalog_channel = ?", req.Key, status.Revision, true, true, true, status.Channel).Order("recommended DESC, version_order, version").Find(&rows).Error
	if err != nil {
		return result, err
	}
	rules := hostResourceRules(ctx, manager, status.Revision)
	profiles := map[string]softwarecatalog.ResourceRule{}
	for _, row := range rows {
		if req.Key == "db" && !mysqlInstallationVersionAllowed(row.Version) {
			continue
		}
		if req.Key == "php" && ValidatePHPInstallationVersion(row.Version) != nil {
			continue
		}
		if slices.Contains(result.Versions, row.Version) {
			continue
		}
		result.Versions = append(result.Versions, row.Version)
		if row.Recommended && result.Recommended == "" {
			result.Recommended = row.Version
		}
		if rule, ok := findResourceRule(rules, row.Component, row.Version, row.LatestPackageVersion); ok {
			profiles[row.Version] = rule
		}
	}
	if len(result.Versions) == 0 {
		return result, errors.New("当前主机没有已解析的可安装版本")
	}
	if req.Key == "db" {
		preferred := mysqlPreferredInstallVersion(result.Versions)
		if result.Recommended == "" || result.Recommended == managedMySQLPublishedVersion {
			result.Recommended = preferred
		}
	}
	if result.Recommended == "" {
		result.Recommended = result.Versions[0]
		result.Reason = "available"
	} else {
		result.Reason = "channel"
	}
	if len(result.Versions) == 1 {
		result.Reason = "only"
	}
	result.Version = req.Version
	if result.Version != "" && !slices.Contains(result.Versions, result.Version) {
		return result, errors.New("所选版本已不可安装")
	}
	memory, err := mem.VirtualMemoryWithContext(ctx)
	if err != nil {
		return result.withProbeError("无法读取主机可用内存", profiles), nil
	}
	result.Cores, err = cpu.CountsWithContext(ctx, true)
	if err != nil || result.Cores < 1 {
		return result.withProbeError("无法读取主机 CPU 核数", profiles), nil
	}
	result.SampledAt = time.Now().UTC()
	result.AvailableMiB = int64(memory.Available >> 20)
	if err := result.sampleVolumes(ctx, rows[0].Component, req.InstallDir, req.DataDir); err != nil {
		return result.withProbeError(err.Error(), profiles), nil
	}
	// Only change the channel recommendation when both candidates have matching
	// signed profiles and there is evidence of a difference.
	swap, _ := mem.SwapMemoryWithContext(ctx)
	buildMiB := result.AvailableMiB
	if swap != nil {
		buildMiB += int64(swap.Free >> 20)
	}
	constraint := func(rule softwarecatalog.ResourceRule) (string, int64) {
		switch {
		case result.InstallFreeMiB < rule.InstallDiskMiB:
			return "installSpace", rule.InstallDiskMiB
		case buildMiB < rule.BuildMemoryMiB:
			return "buildMemory", rule.BuildMemoryMiB
		case result.BuildFreeMiB < rule.PreferredBuildDiskMiB:
			return "buildSpace", rule.PreferredBuildDiskMiB
		case result.AvailableMiB < rule.PreferredMemoryMiB:
			return "runMemory", rule.PreferredMemoryMiB
		case result.Cores < rule.PreferredCores:
			return "cpuCount", int64(rule.PreferredCores)
		}
		return "", 0
	}
	if initial, known := profiles[result.Recommended]; known {
		if metric, threshold := constraint(initial); metric != "" {
			for _, v := range result.Versions {
				if req.Key == "db" && v == managedMySQLPublishedVersion {
					continue
				}
				candidate, ok := profiles[v]
				if !ok {
					continue
				}
				if limit, _ := constraint(candidate); limit == "" {
					result.ChannelVersion = result.Recommended
					result.Recommended = v
					result.Reason, result.ReasonMetric, result.ReasonThreshold = "resources", metric, threshold
					break
				}
			}
		}
	}
	if result.Version == "" {
		result.Version = result.Recommended
	}
	profile, ok := profiles[result.Version]
	if !ok {
		result.Warning = "noProfile"
		return result, nil
	}
	result.BuildPeakMiB = profile.BuildPeakMiB
	result.PreferredBuildDiskMiB = profile.PreferredBuildDiskMiB
	result.Block = result.volumeProblem(profile.InstallDiskMiB)
	if buildMiB < profile.BuildMemoryMiB {
		result.Block = fmt.Sprintf("构建需要 %d MiB 可用内存和交换空间", profile.BuildMemoryMiB)
	}
	// Budget in whole MiB. Leave 25% of current headroom and reserve separate
	// shares of total physical RAM for other services, irrespective of install order.
	budget := min(int64(memory.Total>>20)*profile.BudgetPercent/100, result.AvailableMiB*3/4)
	usable := budget * 100 / (100 + profile.OverheadPercent)
	result.Fields = resourceFields(req.Key, usable, result.Cores, profile.WorkerMiB)
	if req.Key == "php" && len(result.Fields) > 0 {
		if edited, ok := req.Values[result.Fields[0].Key]; ok {
			if n, err := strconv.ParseInt(edited, 10, 64); err == nil && n >= 1 && n <= 10000 {
				suggested := result.Fields[0].Suggested
				result.Fields = phpPoolFields(n)
				result.Fields[0].Suggested = suggested
			}
		}
	}
	effective := make(map[string]int64)
	if len(result.Fields) == 0 {
		result.Warning = "noProfile"
		return result, nil
	}
	var footprint int64
	for i, field := range result.Fields {
		value := field.Suggested
		if s, changed := req.Values[field.Key]; changed {
			value, err = strconv.ParseInt(s, 10, 64)
			if err != nil || strconv.FormatInt(value, 10) != s || value < field.Min || value > field.Max {
				result.Block = fmt.Sprintf("%s 允许范围为 %d 至 %d", field.Key, field.Min, field.Max)
				return result, nil
			}
		}
		if req.Key == "db" {
			rounded := alignedBufferPool(value, true)
			if rounded != value {
				result.Fields[i].Effective = &rounded
				value = rounded
			}
		}
		effective[field.Key] = value
		if i == 0 {
			if req.Key == "redis" && value == 0 {
				result.Warning = "unlimited"
				return result, nil
			}
			footprint = value
			if req.Key == "php" {
				footprint *= profile.WorkerMiB
			}
		}
	}
	if req.Key == "php" && !validPoolOrder(effective) {
		result.Block = "PHP-FPM 进程数须满足：最小空闲 ≤ 启动 ≤ 最大空闲 ≤ 最大子进程数"
	}
	footprint = footprint * (100 + profile.OverheadPercent) / 100
	remaining := result.AvailableMiB - footprint
	result.RemainingMiB = &remaining
	if footprint > budget {
		result.Warning = "reserve"
	}
	return result, nil
}

func resourceFields(key string, usable int64, cores int, workerMiB int64) []AdviceField {
	switch key {
	case "redis":
		return []AdviceField{suggestedField("redis-maxmemory-mib", max(1, usable))}
	case "db", "mysql":
		return []AdviceField{suggestedField("mysql-buffer-pool-mib", alignedBufferPool(usable, false))}
	case "php":
		if workerMiB <= 0 {
			return nil
		}
		return phpPoolFields(max(1, min(int64(cores)*4, usable/workerMiB, 10000)))
	}
	return nil
}

// Fresh MySQL 8.0.45 installations use default 128 MiB chunks, with one
// pool instance below 1 GiB and eight above it. Verify the engine's bytes.
func alignedBufferPool(value int64, roundUp bool) int64 {
	step := int64(128)
	if value >= 1024 {
		step = 1024
	}
	if roundUp {
		value += step - 1
	}
	return value / step * step
}

func phpPoolFields(children int64) []AdviceField {
	return []AdviceField{
		suggestedField("php-fpm-max-children", children),
		suggestedField("php-fpm-start-servers", min(4, children)),
		suggestedField("php-fpm-min-spare", min(2, children)),
		suggestedField("php-fpm-max-spare", min(8, children)),
	}
}

func validPoolOrder(values map[string]int64) bool {
	return values["php-fpm-min-spare"] <= values["php-fpm-start-servers"] && values["php-fpm-start-servers"] <= values["php-fpm-max-spare"] && values["php-fpm-max-spare"] <= values["php-fpm-max-children"]
}

// Installation suggestions belong to the confirmed fresh install. Restoring
// them on upgrade could overwrite a later configuration change.
var installResourceBounds = map[string]AdviceField{
	"redismaxmemorymib":  {Key: "redis-maxmemory-mib", Unit: "MiB", Min: 0, Max: 1048576},
	"mysqlbufferpoolmib": {Key: "mysql-buffer-pool-mib", Unit: "MiB", Min: 128, Max: 1048576},
	"phpfpmmaxchildren":  {Key: "php-fpm-max-children", Min: 1, Max: 10000},
	"phpfpmstartservers": {Key: "php-fpm-start-servers", Min: 1, Max: 10000},
	"phpfpmminspare":     {Key: "php-fpm-min-spare", Min: 1, Max: 10000},
	"phpfpmmaxspare":     {Key: "php-fpm-max-spare", Min: 1, Max: 10000},
}

func isInstallResourceParameter(name string) bool {
	_, ok := installResourceBounds[compactInstallParameterName(name)]
	return ok
}

func suggestedField(key string, value int64) AdviceField {
	field := installResourceBounds[compactInstallParameterName(key)]
	field.Suggested = max(field.Min, min(value, field.Max))
	return field
}

func resourceParameterError(field, zh, en string) *InstallParameterError {
	return &InstallParameterError{Field: field, Message: zh, resourceMessageEN: en}
}

// The resolved signed manifest is authoritative, including on task recovery.
// Explicit resource values must never be silently dropped by an older package.
func validateResourceFields(ctx context.Context, params *input.InstallParams, info *script.ScriptInfo) error {
	counts := map[string]int64{}
	for _, f := range phpPoolFields(32) {
		counts[f.Key] = f.Suggested
	}
	hasResourceValue := false
	for name, value := range params.Parameters {
		field, ok := installResourceBounds[compactInstallParameterName(name)]
		if !ok {
			continue
		}
		hasResourceValue = true
		if name != field.Key {
			return resourceParameterError(field.Key, "请使用清单中的安装字段名称",
				"Use the installation field name declared in the package manifest.")
		}
		found := slices.ContainsFunc(info.ParameterSpecs, func(spec script.ParameterSpec) bool { return spec.Name == name && spec.Type == "integer" })
		n, err := strconv.ParseInt(value, 10, 64)
		if !found || err != nil || strconv.FormatInt(n, 10) != value || n < field.Min || n > field.Max {
			return resourceParameterError(name, "选定的组件包不支持此参数或数值超出允许范围",
				"The selected package does not support this parameter, or the value is outside its allowed range.")
		}
		if name == "mysql-buffer-pool-mib" && alignedBufferPool(n, true) != n {
			mib := alignedBufferPool(n, true)
			return resourceParameterError(name, fmt.Sprintf("此版本的实际生效档位为 %d MiB，请确认该值", mib),
				fmt.Sprintf("Confirm the effective buffer pool size of %d MiB for this version.", mib))
		}
		counts[name] = n
	}
	if !hasResourceValue {
		return nil
	}
	if params.Key == "php" && !validPoolOrder(counts) {
		return resourceParameterError("php-fpm-max-children", "PHP-FPM 进程数须满足：最小空闲 ≤ 启动 ≤ 最大空闲 ≤ 最大子进程数",
			"PHP-FPM requires min_spare_servers ≤ start_servers ≤ max_spare_servers ≤ max_children.")
	}

	component := params.Key
	if component == "db" {
		component = "mysql"
	}
	var volumes InstallAdvice
	if err := volumes.sampleVolumes(ctx, component, info.Params["INSTALL_DIR"], info.Params["DATA_DIR"]); err != nil {
		return resourceParameterError("install-dir", err.Error(),
			"Check that the installation, build and data filesystems can be read, then preview again.")
	}
	// Resolve against the actual pinned package at preview and again in the
	// task. Older/offline Centers retain the component's native precheck.
	minimum := installVolumeMinimum(ctx, component, params.Version, info.PackageVersion)
	if problem := volumes.volumeProblem(minimum); problem != "" {
		messageEN := "Free space on the build and data filesystems, then preview again."
		if volumes.InstallFreeMiB < minimum {
			messageEN = fmt.Sprintf("The installation filesystem requires %d MiB. Only %d MiB is available. Free space and preview again.", minimum, volumes.InstallFreeMiB)
		}
		return resourceParameterError("install-dir", problem, messageEN)
	}

	return nil
}

func installVolumeMinimum(ctx context.Context, component, version, pkg string) int64 {
	manager, err := defaultCatalogManager()
	if err != nil {
		return 0
	}
	status, err := manager.Status()
	if err != nil || status.Stale {
		return 0
	}
	rule, _ := findResourceRule(hostResourceRules(ctx, manager, status.Revision), component, version, pkg)
	return rule.InstallDiskMiB
}
