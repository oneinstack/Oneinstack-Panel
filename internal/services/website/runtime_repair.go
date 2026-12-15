package website

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"oneinstack/app"
	"oneinstack/internal/models"
	"oneinstack/internal/services/legacyoneinstack"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// ReconcileWebRuntimeMetadata runs only inside the explicitly confirmed repair
// task. Unit identity and executable must agree; an arbitrary existing path or
// an installed flag alone is never sufficient to claim a runtime.
func ReconcileWebRuntimeMetadata(ctx context.Context, taskID string) error {
	server, err := DetectWebServer()
	if err != nil {
		return err
	}
	if server.ServiceName == "" || server.BinaryPath == "" || server.Version == "" {
		return errors.New("EXTERNAL_SERVICE_CONFLICT: 当前 Web 服务缺少可验证的单元、二进制或版本")
	}
	var rows []models.Software
	if err := app.DB().Where("installed = ? AND component = ? AND installed_package_version <> ''", true, server.Component).Order("install_time DESC,id DESC").Find(&rows).Error; err != nil {
		return err
	}
	for _, row := range rows {
		if row.Origin == legacyoneinstack.Origin || server.ServiceName != webServiceName(server.Component) {
			continue
		}
		values, err := systemctlShowProperties(server.ServiceName+".service", "LoadState", "ExecStart")
		if err != nil || values["LoadState"] != "loaded" || canonicalPath(parseSystemdExecStartBinary(values["ExecStart"])) != canonicalPath(server.BinaryPath) {
			return errors.New("EXTERNAL_SERVICE_CONFLICT: 当前 Web 单元的二进制归属未验证")
		}
		if row.InstallVersion != "" && row.InstallVersion != server.Version {
			return errors.New("RUNTIME_VERSION_DRIFT: 当前 Web 版本与受管包记录不一致，请先显式迁移")
		}
		// Older installed rows can retain the fixed package and catalog version
		// while losing install_version. Only restore it when that exact row and
		// the verified unit executable agree; never use a recommended version.
		if row.InstallVersion == "" && row.Version != server.Version {
			return errors.New("RUNTIME_VERSION_DRIFT: 当前 Web 版本与原安装版本无法核对，请先显式迁移")
		}
		params := map[string]string{}
		if row.RuntimeParamsJSON != "" {
			if err := json.Unmarshal([]byte(row.RuntimeParamsJSON), &params); err != nil {
				return errors.New("LEGACY_METADATA_UNAVAILABLE: 受管 Web 参数无法解析，未改动原记录")
			}
		}
		params["install-dir"] = server.Prefix
		encoded, err := json.Marshal(params)
		if err != nil {
			return err
		}
		return app.DB().WithContext(ctx).Model(&row).Updates(map[string]any{"service_name": server.ServiceName, "install_version": server.Version, "runtime_version": server.Version, "runtime_params": string(encoded)}).Error
	}
	report, err := legacyoneinstack.ScanInstalled(ctx, app.DB(), "")
	if err != nil {
		return err
	}
	components := report.Components[:0]
	for _, component := range report.Components {
		if component.ID != server.Component || canonicalPath(component.Binary) != canonicalPath(server.BinaryPath) || component.Service != server.ServiceName {
			continue
		}
		if _, err := legacyoneinstack.VerifyService(ctx, component); err != nil {
			return err
		}
		components = append(components, component)
	}
	if len(components) != 1 {
		return errors.New("EXTERNAL_SERVICE_CONFLICT: 无法唯一确认当前 Web 组件，请先刷新发现并检查原脚本安装目录")
	}
	report.Components = components
	sites := report.Sites[:0]
	for _, site := range report.Sites {
		if site.Engine == server.Component {
			sites = append(sites, site)
		}
	}
	report.Sites = sites
	report.MissingComponents = nil
	return legacyoneinstack.Import(ctx, app.DB(), report, taskID)
}

// WebRuntimeRevision is read-only. A queued repair must still target the same
// executable, unit and main configuration that the administrator confirmed.
func WebRuntimeRevision() (string, error) {
	server, err := DetectWebServer()
	if err != nil {
		return "", err
	}
	content, err := legacyoneinstack.ReadFile(server.MainConfigPath)
	if err != nil {
		return "", err
	}
	unitRevision := ""
	if server.ServiceName != "" {
		unitRevision, err = legacyoneinstack.ServiceRevision(context.Background(), server.ServiceName)
		if err != nil {
			return "", err
		}
	}
	value, err := json.Marshal(struct {
		Server       WebServerInfo
		Config       []byte
		UnitRevision string
	}{server, content, unitRevision})
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(value)
	return hex.EncodeToString(digest[:]), nil
}

func nginxCompatible(engine string) bool {
	return engine == "nginx" || engine == "openresty" || engine == "tengine"
}

type runtimeActionError string

func (err runtimeActionError) Error() string { return string(err) }
func (err runtimeActionError) ErrorCode() string {
	code, _, _ := strings.Cut(string(err), ":")
	return code
}

// MigrateManagedWebsites is called only by confirmed repair/install tasks.
// Preserve complete Nginx-family vhosts (including TLS and custom directives).
// Cross-syntax conversion accepts only a complete reproducible Panel template;
// handwritten configuration and adopted sites require explicit manual migration.
func (service *Service) MigrateManagedWebsites(ctx context.Context) (int, error) {
	return service.migrateManagedWebsites(ctx, nil)
}

type webMigrationCutover struct {
	taskID     string
	check      func(context.Context) error
	activate   func(context.Context) error
	verify     func(context.Context) error
	checkpoint func(string, []models.Website) error
}

func (service *Service) migrateManagedWebsites(ctx context.Context, cutover *webMigrationCutover) (int, error) {
	if err := service.validate(); err != nil {
		return 0, err
	}
	engine := service.Publisher.Engine
	if service.VhostRoot == "" {
		return 0, nil
	}
	if _, err := normalizeWebsiteEngine(engine); err != nil {
		return 0, err
	}
	root, err := normalizedBasePath(service.VhostRoot, "Web server vhost root")
	if err != nil {
		return 0, err
	}
	if filepath.Clean(service.Publisher.ConfigDir) != filepath.Join(root, engine) {
		return 0, errors.New("Web runtime migration destination does not match its managed layout")
	}
	webServerConfigMu.Lock()
	defer webServerConfigMu.Unlock()
	if cutover != nil {
		if err := cutover.check(ctx); err != nil {
			return 0, err
		}
	}
	var sites []models.Website
	if err := service.DB.Where("(origin <> ? OR origin IS NULL) AND engine IN ? AND engine <> ?",
		legacyoneinstack.Origin, []string{"nginx", "openresty", "tengine", "apache", "caddy"}, engine).Find(&sites).Error; err != nil {
		return 0, err
	}
	if len(sites) == 0 {
		backup, err := os.MkdirTemp(root, ".web-runtime-switch-")
		if err != nil {
			return 0, err
		}
		if cutover != nil {
			if err := service.Publisher.runEngine(ctx, "validate"); err != nil {
				return 0, err
			}
			if err := cutover.checkpoint(backup, nil); err != nil {
				return 0, err
			}
			if err := cutover.activate(ctx); err != nil {
				return 0, err
			}
			if err := cutover.verify(ctx); err != nil {
				return 0, err
			}
		}
		_, err = service.refreshOwnedLogRotation(ctx, backup)
		if err == nil && cutover != nil {
			if err := os.WriteFile(filepath.Join(backup, "committed"), []byte(engine+"\n"), 0600); err != nil {
				return 0, runtimeActionError("STATE_REPAIR_REQUIRED: Web 引擎已切换，恢复记录写入失败")
			}
		}
		entries, _ := os.ReadDir(backup)
		if len(entries) == 0 {
			_ = os.Remove(backup)
		}
		return 0, err
	}
	locks := make([]models.WebsiteOperationLock, 0, len(sites))
	if err := service.DB.Transaction(func(tx *gorm.DB) error {
		for _, site := range sites {
			taskID := uuid.NewString()
			if cutover != nil {
				taskID = cutover.taskID
			}
			lock := models.WebsiteOperationLock{WebsiteID: site.ID, TaskID: taskID, AcquiredAt: time.Now().UTC(), HeartbeatAt: time.Now().UTC()}
			if err := tx.Create(&lock).Error; err != nil {
				return fmt.Errorf("%w: website has an active operation", ErrWebsiteConflict)
			}
			locks = append(locks, lock)
		}
		return nil
	}); err != nil {
		return 0, err
	}
	defer func() {
		for _, lock := range locks {
			service.DB.Where("website_id = ? AND task_id = ?", lock.WebsiteID, lock.TaskID).Delete(&models.WebsiteOperationLock{})
		}
	}()
	changes := make(map[string]*string)
	sources := make([]string, 0)
	sourceHashes := make(map[string]string)
	targets := make(map[string]string)
	targetLinks := make(map[string]string)
	digest := func(data []byte) string { sum := sha256.Sum256(data); return hex.EncodeToString(sum[:]) }
	for _, site := range sites {
		name := site.Name + ".conf"
		if !configNamePattern.MatchString(name) || filepath.Base(name) != name {
			return 0, errors.New("stored website has an unsafe config name")
		}
		source := filepath.Join(root, site.Engine, name)
		if err := legacyoneinstack.ValidatePath(source); err != nil {
			return 0, err
		}
		data, readErr := legacyoneinstack.ReadFile(source)
		if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
			return 0, readErr
		}
		if readErr == nil {
			sources = append(sources, source)
			sourceHashes[source] = digest(data)
			if nginxCompatible(site.Engine) {
				for _, sibling := range []string{"nginx", "openresty", "tengine"} {
					if sibling == site.Engine || sibling == engine {
						continue
					}
					path := filepath.Join(root, sibling, name)
					old, err := legacyoneinstack.ReadFile(path)
					if errors.Is(err, os.ErrNotExist) {
						continue
					}
					if err != nil {
						return 0, err
					}
					if cutover != nil {
						return 0, runtimeActionError("WEB_CONFIG_TARGET_CONFLICT: 第三个引擎目录含同名站点，请先核对配置归属")
					}
					if string(old) != string(data) {
						return 0, runtimeActionError("WEB_CONFIG_TARGET_CONFLICT: another engine contains a different configuration for this website; originals were preserved")
					}
					sources = append(sources, path)
					sourceHashes[path] = digest(old)
				}
			}
		}
		changes[name] = nil
		targetPath := filepath.Join(service.Publisher.ConfigDir, name)
		if err := legacyoneinstack.ValidatePath(filepath.Dir(targetPath)); err != nil {
			return 0, err
		}
		var target []byte
		var targetErr error
		if info, err := os.Lstat(targetPath); err == nil && info.Mode()&os.ModeSymlink != 0 {
			if cutover != nil {
				return 0, runtimeActionError("WEB_CONFIG_TARGET_CONFLICT: 切换前需要处理目标目录中的站点符号链接")
			}
			link, err := os.Readlink(targetPath)
			if err != nil {
				return 0, err
			}
			resolved := link
			if !filepath.IsAbs(resolved) {
				resolved = filepath.Join(filepath.Dir(targetPath), resolved)
			}
			canonicalTarget, resolveErr := filepath.EvalSymlinks(targetPath)
			if resolveErr != nil || canonicalTarget != source || filepath.Clean(resolved) != source || readErr != nil || !site.Enabled || !nginxCompatible(engine) || !nginxCompatible(site.Engine) {
				return 0, runtimeActionError("WEB_CONFIG_TARGET_CONFLICT: target symlink does not point to this verified managed source; original link was preserved")
			}
			targetLinks[targetPath] = link
			target = data
		} else {
			target, targetErr = legacyoneinstack.ReadFile(targetPath)
		}
		if targetErr != nil && !errors.Is(targetErr, os.ErrNotExist) {
			return 0, targetErr
		}
		if readErr != nil && targetErr == nil {
			return 0, runtimeActionError("WEB_CONFIG_TARGET_CONFLICT: original source is missing while target configuration exists; restore the private migration journal before retrying")
		}
		if !site.Enabled {
			if targetErr == nil {
				return 0, runtimeActionError("WEB_CONFIG_TARGET_CONFLICT: disabled website has a target configuration; originals were preserved")
			}
			continue
		}
		if readErr != nil || !nginxCompatible(engine) || !nginxCompatible(site.Engine) {
			_, settings, err := service.loadSettings(site.ID)
			if err != nil {
				return 0, err
			}
			tls, err := service.activeTLSOptions(site.ID, site.Domain)
			if err != nil {
				return 0, err
			}
			if readErr == nil {
				original, err := prepareWebsiteWithTLSAndSettings(&site, service.WebRoot, service.LogRoot, service.challengeRoot(), tls, settings)
				if err != nil || strings.TrimSpace(original.config) != strings.TrimSpace(string(data)) {
					return 0, runtimeActionError("WEB_CONFIG_MANUAL_MIGRATION_REQUIRED: handwritten configuration cannot be converted between Web server syntaxes; original sites were preserved")
				}
			}
			site.Engine = engine
			prepared, err := prepareWebsiteWithTLSAndSettings(&site, service.WebRoot, service.LogRoot, service.challengeRoot(), tls, settings)
			if err != nil {
				return 0, err
			}
			data = []byte(prepared.config)
		}
		if engine == "caddy" {
			if err := ensureCaddyRuntimeLogAccess(websiteAccessLogPath(service.LogRoot, site)); err != nil {
				return 0, err
			}
		}
		if targetErr == nil && string(target) != string(data) {
			return 0, runtimeActionError("WEB_CONFIG_TARGET_CONFLICT: target contains a different configuration; originals were preserved")
		}
		content := string(data)
		targets[name] = digest(data)
		changes[name] = &content
	}
	backup, err := os.MkdirTemp(root, ".web-runtime-switch-")
	if err != nil {
		return 0, err
	}
	// Keep an auditable private rollback copy, never an active *.conf twin.
	moved := make(map[string]string)
	restoreSources := func() error {
		var result error
		for source, saved := range moved {
			if _, err := os.Lstat(source); !errors.Is(err, os.ErrNotExist) {
				result = errors.Join(result, errors.New("migration source changed; rollback copy retained"))
				continue
			}
			result = errors.Join(result, os.Rename(saved, source))
		}
		return result
	}
	planned := make(map[string]string)
	for index, source := range sources {
		planned[source] = filepath.Join(backup, fmt.Sprintf("%d.conf.bak", index))
	}
	plannedLinks := make(map[string]string)
	for target := range targetLinks {
		plannedLinks[target] = filepath.Join(backup, fmt.Sprintf("bridge-%d.symlink.bak", len(plannedLinks)))
	}
	manifest, err := json.Marshal(struct {
		Schema       int               `json:"schema"`
		Files        map[string]string `json:"files"`
		Sites        []models.Website  `json:"sites"`
		TargetEngine string            `json:"targetEngine"`
		Targets      map[string]string `json:"targets"`
		SourceHashes map[string]string `json:"sourceHashes"`
		TargetLinks  map[string]string `json:"targetLinks,omitempty"`
		LinkFiles    map[string]string `json:"linkFiles,omitempty"`
	}{2, planned, sites, engine, targets, sourceHashes, targetLinks, plannedLinks})
	if err != nil {
		return 0, err
	}
	journal, err := os.OpenFile(filepath.Join(backup, "sources.json"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return 0, err
	}
	_, writeErr := journal.Write(manifest)
	syncErr := journal.Sync()
	closeErr := journal.Close()
	if err := errors.Join(writeErr, syncErr, closeErr); err != nil {
		return 0, err
	}
	if cutover != nil {
		if err := cutover.checkpoint(backup, sites); err != nil {
			return 0, err
		}
	}
	parkedLinks := make(map[string]string)
	restoreLinks := func() error {
		var result error
		for target, saved := range parkedLinks {
			if _, err := os.Lstat(target); !errors.Is(err, os.ErrNotExist) {
				result = errors.Join(result, runtimeActionError("RECOVERY_REQUIRED: bridge target changed; private rollback link retained"))
				continue
			}
			result = errors.Join(result, os.Rename(saved, target))
		}
		return result
	}
	for target, expected := range targetLinks {
		current, err := os.Readlink(target)
		if err != nil || current != expected {
			return 0, errors.Join(ErrWebsiteConflict, err, restoreLinks())
		}
		saved := plannedLinks[target]
		if err := os.Rename(target, saved); err != nil {
			return 0, errors.Join(err, restoreLinks())
		}
		parkedLinks[target] = saved
		parked, err := os.Readlink(saved)
		if err != nil || parked != expected {
			return 0, errors.Join(ErrWebsiteConflict, err, restoreLinks())
		}
	}
	// Publish and validate the replacement before retiring any original file.
	publisher := *service.Publisher
	publisher.layoutLockHeld = true
	if cutover != nil {
		publisher.ensureManagedInclude = true
		publisher.activatePrepared = cutover.activate
	}
	restoreBridgeRuntime := func() error {
		err := restoreLinks()
		if err == nil && len(parkedLinks) > 0 {
			err = publisher.runEngine(context.Background(), "validate")
			if err == nil {
				err = publisher.runEngine(context.Background(), "reload")
			}
		}
		return err
	}
	publication, err := publisher.publishWithLayoutRepair(ctx, changes)
	if err != nil {
		if recoveryErr := restoreBridgeRuntime(); recoveryErr != nil {
			return 0, errors.Join(runtimeActionError("RECOVERY_REQUIRED: bridge rollback requires review; private copies retained"), err, recoveryErr)
		}
		return 0, err
	}
	rollback := func(cause error) error {
		restoreErr := restoreSources()
		rollbackErr := publication.Rollback(context.Background())
		linkErr := restoreBridgeRuntime()
		if restoreErr != nil || rollbackErr != nil || linkErr != nil {
			return errors.Join(runtimeActionError("RECOVERY_REQUIRED: migration rollback requires review; private journal and original copies retained"), cause, restoreErr, rollbackErr, linkErr)
		}
		return cause
	}
	for _, source := range sources {
		current, err := legacyoneinstack.ReadFile(source)
		if err != nil || digest(current) != sourceHashes[source] {
			return 0, rollback(errors.Join(ErrWebsiteConflict, err))
		}
		saved := planned[source]
		if err := os.Rename(source, saved); err != nil {
			return 0, rollback(err)
		}
		moved[source] = saved
	}
	if err := publisher.runEngine(ctx, "validate"); err != nil {
		return 0, rollback(err)
	}
	if err := publisher.runEngine(ctx, "reload"); err != nil {
		return 0, rollback(err)
	}
	if cutover != nil {
		if err := cutover.verify(ctx); err != nil {
			return 0, rollback(err)
		}
	}
	rollbackRotation, err := service.refreshOwnedLogRotation(ctx, backup)
	if err != nil {
		return 0, rollback(err)
	}
	err = service.DB.Transaction(func(tx *gorm.DB) error {
		for _, site := range sites {
			result := tx.Model(&models.Website{}).Where("id = ? AND engine = ?", site.ID, site.Engine).Update("engine", engine)
			if result.Error != nil {
				return result.Error
			}
			if result.RowsAffected != 1 {
				return ErrWebsiteConflict
			}
		}
		return nil
	})
	if err != nil {
		rotationErr := rollbackRotation()
		if rotationErr != nil {
			err = errors.Join(runtimeActionError("RECOVERY_REQUIRED: log rotation rollback requires review"), err, rotationErr)
		}
		return 0, rollback(err)
	}
	if err := os.WriteFile(filepath.Join(backup, "committed"), []byte(engine+"\n"), 0600); err != nil {
		return len(sites), errors.Join(runtimeActionError("STATE_REPAIR_REQUIRED: migration committed but completion marker could not be saved"), err)
	}
	return len(sites), nil
}
