package legacyoneinstack

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"oneinstack/internal/models"
	"oneinstack/internal/services/componentstate"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const MigrationUnavailableNotice = "脚本接管组件可控制已验证的服务，并通过卸载预览保留数据卸载；升级和模板配置需先迁移为受管组件。"

// ScanInstalled also verifies previously adopted custom paths and records
// disappeared executables for the explicit metadata import task to reconcile.
func ScanInstalled(ctx context.Context, db *gorm.DB, sourceDir string) (*Report, error) {
	report, err := Scan(ctx, sourceDir)
	if err != nil || db == nil {
		return report, err
	}
	var rows []models.Software
	if err := db.Where("installed = ? AND origin = ?", true, Origin).Order("id ASC").Find(&rows).Error; err != nil {
		return nil, err
	}
	found := map[string]bool{}
	for _, c := range report.Components {
		found[c.ID] = true
	}
	for _, row := range rows {
		if found[row.Component] {
			continue
		}
		c, err := DecodeComponent(row.LegacyMetadata)
		if err != nil {
			continue
		}
		if ComponentMissing(c) {
			report.MissingComponents = append(report.MissingComponents, row.Id)
			continue
		}
		c, err = RefreshComponent(ctx, c)
		if err != nil {
			continue
		}
		report.Components = append(report.Components, c)
		found[c.ID] = true
		if c.VhostDir != "" {
			report.scanSites(c)
		}
	}
	sort.Slice(report.Components, func(i, j int) bool { return report.Components[i].ID < report.Components[j].ID })
	encoded, _ := json.Marshal(struct {
		Revision   string
		Components []Component
		Sites      []Site
		Missing    []int
	}{report.Revision, report.Components, report.Sites, report.MissingComponents})
	report.Revision = digest(encoded)
	return report, ctx.Err()
}

type MigrationUnavailableError struct {
	Component string
}

func (MigrationUnavailableError) ErrorCode() string { return "EXTERNAL_MIGRATION_REQUIRED" }

func (e MigrationUnavailableError) Error() string {
	return e.ErrorCode() + ": " + e.Notice()
}

func (e MigrationUnavailableError) Notice() string {
	if e.Component == "redis" {
		return "请先在软件商店完成接管 Redis 的显式迁移。"
	}
	return MigrationUnavailableNotice
}

// Import only writes Panel metadata. Existing programs, units, configurations,
// certificates, cron jobs and data directories are never moved or rewritten.
func Import(ctx context.Context, db *gorm.DB, report *Report, taskID string) error {
	if db == nil || report == nil {
		return errors.New("legacy import is not initialized")
	}
	report.ImportedComponents, report.ImportedSites = 0, 0
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if tx.Dialector.Name() == "sqlite" {
			// Reserve SQLite's writer before reading the import snapshot.
			// Startup reporters can otherwise commit between the reads and
			// first insert, making WAL snapshot promotion fail with BUSY.
			// UpdateColumn skips hooks/timestamps and leaves the task intact.
			if err := tx.Model(&models.SoftwareTask{}).Where("id = ?", taskID).UpdateColumn("id", gorm.Expr("id")).Error; err != nil {
				return err
			}
		}
		acceptedWeb := map[string]bool{}
		var busy int64
		if err := tx.Model(&models.SoftwareTask{}).Where("id <> ? AND status IN ?", taskID, models.ActiveSoftwareTaskStatuses()).Count(&busy).Error; err != nil {
			return err
		}
		if busy > 0 {
			return errors.New("COMPONENT_BUSY: wait for active component tasks before importing")
		}
		for _, id := range report.MissingComponents {
			var row models.Software
			if err := tx.Where("id = ? AND installed = ? AND origin = ?", id, true, Origin).First(&row).Error; err != nil {
				return err
			}
			c, err := DecodeComponent(row.LegacyMetadata)
			if err != nil || !ComponentMissing(c) {
				return errors.New("CONFIG_REVISION_CONFLICT: disappeared component changed; scan again")
			}
			if err := tx.Model(&row).Updates(map[string]any{"installed": false, "install_version": "", "http_port": "", "service_name": "", "is_update": false, "status": models.Soft_Status_Default}).Error; err != nil {
				return err
			}
		}
		if tx.Migrator().HasTable(&models.WebsiteTask{}) {
			if err := tx.Model(&models.WebsiteTask{}).Where("status IN ?", []string{"queued", "running", "canceling"}).Count(&busy).Error; err != nil {
				return err
			}
			if busy > 0 {
				return errors.New("COMPONENT_BUSY: wait for active website tasks before importing")
			}
		}
		for _, c := range report.Components {
			var existing models.Software
			err := tx.Where("installed = ? AND (component = ? OR ((component = '' OR component IS NULL) AND `key` = ?))", true, c.ID, c.Key).
				Order(clause.OrderBy{Expression: clause.Expr{SQL: "CASE WHEN service_name = ? THEN 0 ELSE 1 END, install_time DESC, id DESC", Vars: []any{c.Service}}}).First(&existing).Error
			if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
				return err
			}
			if err == nil && existing.Origin != Origin && (existing.Origin != "" || existing.InstalledPackageVersion != "") {
				report.Warnings = append(report.Warnings, "MANAGED_COMPONENT_SKIPPED: "+c.ID+" is already managed by Panel")
				continue
			}
			metadata, _ := json.Marshal(c)
			scopes, _ := json.Marshal(c.Scopes)
			params, _ := json.Marshal(map[string]string{"install-dir": c.InstallDir, "data-dir": c.DataDir, "port": c.Port, "web-root": c.WebRoot, "log-dir": c.LogRoot})
			if errors.Is(err, gorm.ErrRecordNotFound) {
				existing = models.Software{Key: c.Key, Component: c.ID, Name: c.Name, Version: c.Version, Type: "runtime", Origin: Origin, CatalogVisible: true, Installable: false, InstallTime: time.Now(), CreateTime: time.Now()}
			}
			existing.Installed = true
			existing.Origin = Origin
			existing.Component = c.ID
			existing.Key = c.Key
			existing.Status = models.Soft_Status_Suc
			existing.InstallVersion = c.Version
			existing.RuntimeVersion = c.Version
			existing.LegacyMetadata = string(metadata)
			existing.RuntimeParamsJSON = string(params)
			existing.ServiceName = c.Service
			existing.RuntimeGroup = c.RuntimeGroup
			existing.ManageScopesJSON = string(scopes)
			existing.IsUpdate = false
			existing.HttpPort = c.Port
			if err := tx.Save(&existing).Error; err != nil {
				return err
			}
			// GORM applies the catalog's default:true when creating a bool
			// field. Script resources must never become install targets.
			if err := tx.Model(&existing).UpdateColumn("installable", false).Error; err != nil {
				return err
			}
			// Retire only duplicate adopted identities. Catalog versions and
			// separately installed PHP services keep their own records.
			if c.Service != "" {
				var duplicates []models.Software
				if err := tx.Where("id <> ? AND installed = ? AND component = ? AND origin = ? AND service_name = ?",
					existing.Id, true, c.ID, Origin, c.Service).Find(&duplicates).Error; err != nil {
					return err
				}
				for _, duplicate := range duplicates {
					previous, err := DecodeComponent(duplicate.LegacyMetadata)
					if err != nil || previous.Binary != c.Binary {
						continue
					}
					if err := tx.Model(&duplicate).Updates(map[string]any{"installed": false, "status": models.Soft_Status_Default}).Error; err != nil {
						return err
					}
				}
			}
			acceptedWeb[c.ID] = c.VhostDir != ""
			report.ImportedComponents++
		}
		for _, s := range report.Sites {
			if !acceptedWeb[s.Engine] {
				continue
			}
			var existing models.Website
			err := tx.Where("name = ?", s.Name).First(&existing).Error
			if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
				return err
			}
			if err == nil {
				if existing.Origin != Origin || !existing.Enabled {
					continue
				}
				old, decodeErr := DecodeSite(existing.LegacyMetadata)
				if decodeErr != nil || old.Config != s.Config {
					continue
				}
			}
			metadata, _ := json.Marshal(s)
			if errors.Is(err, gorm.ErrRecordNotFound) {
				existing = models.Website{Name: s.Name, Engine: s.Engine, Enabled: true, Origin: Origin, Remark: "Imported from OneinStack script"}
			}
			existing.Domain = s.Domains
			existing.RootDir = s.Root
			existing.Dir = s.Root
			existing.Type = s.Type
			existing.LegacyMetadata = string(metadata)
			existing.SendUrl = s.Proxy
			if err := tx.Save(&existing).Error; err != nil {
				return err
			}
			report.ImportedSites++
		}
		return nil
	})
}

// ImportConnections never reads or tests existing database credentials.
// Users connect adopted databases explicitly through the normal connection UI.
func ImportConnections(ctx context.Context, db *gorm.DB, report *Report) []string {
	warnings := []string{}
	if report == nil {
		return warnings
	}
	for _, c := range report.Components {
		switch c.ID {
		case "mysql", "mariadb", "percona", "postgresql", "mongodb", "redis":
			warnings = append(warnings, "DATABASE_CONNECTION_REQUIRED: "+c.Name+" 已接管；请使用原有账号和密码在数据库页面添加连接。")
		}
	}
	return warnings
}

func regexpPort(value string) bool {
	var p int
	n, err := fmt.Sscanf(value, "%d", &p)
	return err == nil && n == 1 && p > 0 && p < 65536 && fmt.Sprint(p) == value
}

func Installed(db *gorm.DB, value string) (*models.Software, error) {
	if db == nil {
		return nil, nil
	}
	var row models.Software
	// Records created by an older Panel build can carry an empty origin while
	// the installed layout is still the external OneinStack one. Treat an empty
	// origin as legacy so lifecycle/website publishing does not fall through to
	// the managed layout (which ends in a 400 or a succeeded-without-artifacts
	// create). A row explicitly owned by the catalog never matches.
	err := db.Where("installed = ? AND (origin = ? OR origin = '') AND (`key` = ? OR component = ?)", true, Origin, value, value).Order("install_time DESC, id DESC").First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &row, nil
}

func ProtectMutation(db *gorm.DB, value string) error {
	row, err := Installed(db, value)
	if err != nil {
		return err
	}
	if row == nil {
		return nil
	}
	// Installed rows without legacy metadata are Panel-managed even when an
	// older build left origin empty; only adopted rows need migration first.
	if row.Origin != Origin && strings.TrimSpace(row.LegacyMetadata) == "" {
		return nil
	}
	return MigrationUnavailableError{Component: row.Component}
}

// A script-adopted default PHP must not block a separate managed slot.
// Maintenance still requires an exact, already installed managed version.
func ProtectMutationVersion(db *gorm.DB, value, version string) error {
	if strings.EqualFold(strings.TrimSpace(value), "php") && strings.TrimSpace(version) != "" && db != nil {
		var row models.Software
		err := db.Where("installed = ? AND `key` = ? AND (install_version = ? OR ((install_version = '' OR install_version IS NULL) AND version = ?))", true, "php", version, version).
			Order("install_time DESC, id DESC").First(&row).Error
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		if err == nil && row.Origin != Origin {
			return nil
		}
	}
	return ProtectMutation(db, value)
}

func ProtectInstallation(db *gorm.DB, value, version string, parameters map[string]string) error {
	if !strings.EqualFold(strings.TrimSpace(value), "php") || parameters["parallel-runtime"] != "true" {
		return ProtectMutation(db, value)
	}
	// Version-line requests are resolved to an exact catalog version later;
	// this conversion only identifies the isolated directory being protected.
	if len(strings.Split(version, ".")) == 2 {
		version += ".0"
	}
	slot := componentstate.PHPRuntimeSlot(version, parameters)
	if slot == "invalid" || slot == "default" {
		return ProtectMutation(db, value)
	}
	if db == nil {
		return nil
	}
	var rows []models.Software
	if err := db.Where("installed = ? AND origin = ? AND (`key` = ? OR component = ? OR component LIKE ?)", true, Origin, "php", "php", "php-%").Find(&rows).Error; err != nil {
		return err
	}
	for _, row := range rows {
		c, err := DecodeComponent(row.LegacyMetadata)
		if err != nil || c.InstallDir == "/usr/local/php-"+slot || c.Service == "php-fpm-"+slot {
			return MigrationUnavailableError{Component: row.Component}
		}
	}
	return nil
}
