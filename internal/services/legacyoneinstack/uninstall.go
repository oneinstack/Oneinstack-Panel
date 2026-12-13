package legacyoneinstack

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"oneinstack/internal/models"

	"gorm.io/gorm"
)

//go:embed uninstall.sh
var UninstallScript string

type UninstallPlan struct {
	Component Component
	UnitPath  string
	Revision  string
	Missing   bool
}

// UninstallBlockedError contains only a safe, actionable preflight reason.
// Database and OS errors remain internal and are not returned as public detail.
type UninstallBlockedError struct{ Message string }

func (e UninstallBlockedError) Error() string   { return e.Message }
func (UninstallBlockedError) ErrorCode() string { return "EXTERNAL_UNINSTALL_BLOCKED" }
func uninstallBlocked(message string) error     { return UninstallBlockedError{Message: message} }

func pathsOverlap(a, b string) bool {
	return a != "" && b != "" && (a == b || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/"))
}

// ComponentMissing requires both a missing executable and no live process
// using it. An executable unlinked while running is still an installation.
func ComponentMissing(c Component) bool {
	if _, err := os.Lstat(c.Binary); !errors.Is(err, os.ErrNotExist) {
		return false
	}
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if entry.Name() == "" || entry.Name()[0] < '0' || entry.Name()[0] > '9' {
			continue
		}
		exe, err := os.Readlink(filepath.Join("/proc", entry.Name(), "exe"))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return false
		}
		if strings.TrimSuffix(exe, " (deleted)") == c.Binary {
			return false
		}
	}
	return true
}

// PlanUninstall uses discovered ownership, never client-provided paths. It is
// shared by preview, task submission and execution, with no host mutations.
func PlanUninstall(ctx context.Context, db *gorm.DB, value, version, policy string, checkPHPDependencies func(context.Context, *gorm.DB, Component) error) (*UninstallPlan, error) {
	row, err := Installed(db, value)
	if err != nil || row == nil {
		return nil, err
	}
	if value == "php" && version != "" && row.InstallVersion != version {
		var exact models.Software
		err := db.WithContext(ctx).Where("installed = ? AND `key` = ? AND origin = ? AND install_version = ?", true, value, Origin, version).
			Order("install_time DESC, id DESC").First(&exact).Error
		switch {
		case err == nil:
			row = &exact
		case !errors.Is(err, gorm.ErrRecordNotFound):
			return nil, err
		case ProtectMutationVersion(db, value, version) == nil:
			// A managed parallel slot has its own component lifecycle.
			return nil, nil
		}
	}
	if policy != "" && policy != "preserve" {
		return nil, uninstallBlocked("接管组件仅支持保留数据卸载；网站、配置和数据库数据不会删除")
	}
	if row.Origin != Origin && strings.TrimSpace(row.LegacyMetadata) == "" {
		// Installed by the Panel (or imported before origins were recorded):
		// there is no external service to archive, so the managed uninstall
		// path owns this row.
		return nil, nil
	}
	c, err := DecodeComponent(row.LegacyMetadata)
	if err != nil {
		return nil, uninstallBlocked("接管信息无效，请先刷新发现后重新预览卸载")
	}
	if version != "" && version != c.Version {
		return nil, uninstallBlocked("接管组件版本已变化，请刷新后重新预览")
	}
	plan := &UninstallPlan{Component: c, Missing: ComponentMissing(c)}
	if plan.Missing {
		// Only remove stale Panel metadata. Never touch a remaining directory.
		plan.Revision = digest([]byte(row.LegacyMetadata + "\nmissing"))
		return plan, nil
	}
	parent := filepath.Dir(c.InstallDir)
	if (parent != "/usr/local" && parent != "/opt") || c.InstallDir == "/usr/local/one" ||
		!strings.HasPrefix(c.Binary, c.InstallDir+"/") {
		return nil, uninstallBlocked("接管组件的自定义安装目录无法安全归档，请人工核对后卸载")
	}
	values, err := VerifyService(ctx, c)
	if err != nil {
		return nil, uninstallBlocked("请先刷新发现并验证服务归属，再卸载接管组件")
	}
	if actual := RuntimeVersion(ctx, c); actual == "" || actual != c.Version {
		return nil, uninstallBlocked("接管组件运行版本已变化，请先刷新发现")
	}
	if values["DropInPaths"] != "" {
		return nil, uninstallBlocked("接管服务存在自定义 systemd 覆盖配置，请人工核对后卸载")
	}
	unitPath := values["SourcePath"]
	if unitPath == "" {
		unitPath = values["FragmentPath"]
	}
	unitPath, err = filepath.EvalSymlinks(unitPath)
	if err != nil {
		return nil, err
	}
	if filepath.Dir(unitPath) != "/etc/init.d" && filepath.Dir(unitPath) != "/etc/systemd/system" && filepath.Dir(unitPath) != "/usr/lib/systemd/system" {
		return nil, uninstallBlocked("服务文件不在支持的 systemd/SysV 目录，无法安全卸载")
	}
	data, err := ReadFile(unitPath)
	if err != nil || (!strings.Contains(string(data), c.Binary) && !strings.Contains(string(data), c.InstallDir+"/")) {
		return nil, uninstallBlocked("服务文件无法确认属于当前组件，请先刷新发现")
	}
	plan.UnitPath = unitPath
	var others []models.Software
	if err := db.Where("installed = ? AND id <> ?", true, row.Id).Find(&others).Error; err != nil {
		return nil, err
	}
	for _, other := range others {
		if other.ServiceName != "" && strings.TrimSuffix(other.ServiceName, ".service") == c.Service {
			// Catalog sync can leave the generic service name on a parallel row.
			// Only disregard it after verifying a distinct systemd unit and binary.
			if c.Key != "php" || VerifiedParallelPHPService(ctx, other, values["Id"]) == "" {
				return nil, uninstallBlocked("其他已安装组件共用此服务，不能单独卸载")
			}
		}
		var params map[string]string
		_ = json.Unmarshal([]byte(other.RuntimeParamsJSON), &params)
		if other.Origin == Origin {
			var peer Component
			if json.Unmarshal([]byte(other.LegacyMetadata), &peer) != nil {
				return nil, uninstallBlocked("其他接管组件信息无效，请先刷新发现")
			}
			if pathsOverlap(c.InstallDir, peer.InstallDir) {
				return nil, uninstallBlocked("其他组件共用此安装目录，不能单独卸载")
			}
		}
		for key, path := range params {
			if strings.Contains(key, "dir") || strings.Contains(key, "root") {
				if pathsOverlap(c.InstallDir, path) {
					return nil, uninstallBlocked("其他组件共用此安装目录，不能单独卸载")
				}
			}
		}
	}
	var sites []models.Website
	if err := db.Find(&sites).Error; err != nil {
		return nil, err
	}
	for _, site := range sites {
		if pathsOverlap(c.InstallDir, site.RootDir) || pathsOverlap(c.InstallDir, site.Dir) ||
			(c.RuntimeGroup == "web-server" && (site.Engine == c.ID || (site.Enabled && values["ActiveState"] == "active"))) ||
			(checkPHPDependencies == nil && c.Key == "php" && site.Type == "php" && site.Enabled) {
			return nil, uninstallBlocked("仍有网站依赖该组件，请先迁移或删除相关网站，再重新预览卸载")
		}
	}
	if c.Key == "php" && checkPHPDependencies != nil {
		if err := checkPHPDependencies(ctx, db, c); err != nil {
			return nil, uninstallBlocked(err.Error())
		}
	}
	plan.Revision = digest([]byte(row.LegacyMetadata + "\n" + plan.UnitPath + "\n" + digest(data)))
	return plan, nil
}
