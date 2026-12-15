package software

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"oneinstack/app"
	"oneinstack/core"
	"oneinstack/internal/i18n"
	"oneinstack/internal/models"
	accessservice "oneinstack/internal/services/access"
	"oneinstack/internal/services/legacyoneinstack"
	"oneinstack/internal/services/scriptregistry"
	softwareService "oneinstack/internal/services/software"
	"oneinstack/internal/services/softwaretask"
	storageService "oneinstack/internal/services/storage"
	websiteService "oneinstack/internal/services/website"
	"oneinstack/router/input"
	"oneinstack/router/middleware"
	"oneinstack/utils"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

var (
	taskManagerMu sync.Mutex
	taskManagerDB *gorm.DB
	taskManager   *softwaretask.Manager
)

func getTaskManager() (*softwaretask.Manager, error) {
	taskManagerMu.Lock()
	defer taskManagerMu.Unlock()
	db := app.DB()
	if db == nil {
		return nil, errors.New("database is not initialized")
	}
	if taskManager == nil || taskManagerDB != db {
		logDir := strings.TrimSpace(os.Getenv("ONEINSTACK_INSTALL_LOG_DIR"))
		if logDir == "" {
			logDir = filepath.Join(app.GetBasePath(), "logs", "install")
		}
		taskManager = softwaretask.NewManager(
			db,
			logDir,
			func(
				ctx context.Context,
				request softwaretask.InstallRequest,
				logPath string,
				reporter *softwaretask.Reporter,
			) error {
				if request.Operation == "web_switch" {
					if err := os.WriteFile(logPath, []byte("Web switch: validating source and standby runtimes\n"), 0600); err != nil {
						return err
					}
					target := request.Key
					if target == "webserver" {
						target = "nginx"
					}
					prepare := func(ctx context.Context, port int) error {
						if !softwareService.SupportsWebSwitchStandby(request.ResolvedPackage) {
							return errors.New("WEB_SWITCH_PACKAGE_UNAVAILABLE: 目标组件缺少已确认的待机制品")
						}
						_, err := softwareService.NewInstaller().InstallTask(ctx, &input.InstallParams{
							Key: request.Key, Version: request.Version, Port: strconv.Itoa(port),
							ExplicitParameters: map[string]bool{"port": true}, ResolvedPackage: request.ResolvedPackage,
							InstallMode: "center", WebSwitchStandby: true,
						}, logPath, reporter)
						return err
					}
					err := websiteService.ApplyWebServerSwitch(ctx, request.TaskID, target, request.Revision, prepare, reporter)
					if logFile, openErr := os.OpenFile(logPath, os.O_APPEND|os.O_WRONLY, 0600); openErr == nil {
						if err == nil {
							_, _ = fmt.Fprintln(logFile, "Web switch: original listeners, HTTP responses and HTTPS certificate chains verified")
						} else {
							_, _ = fmt.Fprintln(logFile, "Web switch: task failed; see task error and rollback status")
						}
						_ = logFile.Close()
					}
					return err
				}
				if request.Operation == "nginx_migrate" {
					return softwareService.ApplyNginxMigration(ctx, request.Revision, request.Version, request.ResolvedPackage, logPath, reporter)
				}
				if request.Operation == "tengine_migrate" {
					return softwareService.ApplyTengineMigration(ctx, request.Revision, request.Version, request.ResolvedPackage, logPath, reporter)
				}
				if request.Operation == "redis_migrate" {
					plan := softwareService.RedisMigrationPlan{Revision: request.Revision, Version: request.Version, Package: request.ResolvedPackage}
					if err := os.WriteFile(logPath, []byte("Redis migration: verifying adopted instance and retained data paths\n"), 0600); err != nil {
						return err
					}
					reporter.OnActionStart("verify")
					if err := softwareService.ApplyRedisMigration(ctx, plan, request.TaskID); err != nil {
						return err
					}
					reporter.OnActionComplete("verify")
					return nil
				}
				if request.Operation == "adopt" {
					ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
					defer cancel()
					reporter.OnActionStart("precheck")
					if expected := request.Parameters["web-runtime-revision"]; expected != "" {
						current, err := websiteService.WebRuntimeRevision()
						if err != nil || current != expected {
							return errors.New("CONFIG_REVISION_CONFLICT: Web runtime changed after confirmation; retry discovery")
						}
						reporter.OnActionComplete("precheck")
						if request.Parameters["web-action"] != "log-rotation" {
							if err := websiteService.ReconcileWebRuntimeMetadata(ctx, request.TaskID); err != nil {
								return err
							}
						}
						resolve := websiteService.DefaultService
						if request.Parameters["web-action"] == "log-rotation" {
							resolve = websiteService.InspectDefaultService
						}
						service, err := resolve()
						if err != nil {
							return err
						}
						repaired := 0
						if request.Parameters["web-action"] == "log-rotation" {
							err = service.ConfigureLogRotation(ctx)
						} else {
							repaired, err = service.MigrateManagedWebsites(ctx)
						}
						if err != nil {
							return err
						}
						data, _ := json.Marshal(map[string]any{"websites": repaired, "action": request.Parameters["web-action"]})
						if err := os.WriteFile(logPath, append(data, '\n'), 0600); err != nil {
							return err
						}
						reporter.OnActionStart("verify")
						reporter.OnActionComplete("verify")
						return nil
					}
					report, err := legacyoneinstack.ScanInstalled(ctx, db, request.Parameters["source-dir"])
					if err != nil {
						return err
					}
					if report.Revision != request.Parameters["source-revision"] {
						return errors.New("CONFIG_REVISION_CONFLICT: OneinStack environment changed after discovery; retry import")
					}
					reporter.OnActionComplete("precheck")
					if err := legacyoneinstack.Import(ctx, db, report, request.TaskID); err != nil {
						return err
					}
					warnings := append(report.Warnings, legacyoneinstack.ImportConnections(ctx, db, report)...)
					data, _ := json.Marshal(map[string]any{"components": report.ImportedComponents, "websites": report.ImportedSites, "warnings": warnings})
					if err := os.WriteFile(logPath, append(data, '\n'), 0600); err != nil {
						return err
					}
					reporter.OnActionStart("verify")
					reporter.OnActionComplete("verify")
					return nil
				}
				installer := softwareService.NewInstaller()
				if request.Operation == "uninstall" {
					_, err := installer.UninstallTask(
						ctx,
						&input.RemoveParams{
							Name:            request.Key,
							Version:         request.Version,
							Parameters:      request.Parameters,
							ResolvedPackage: request.ResolvedPackage,
							TaskID:          request.TaskID,
						},
						logPath,
						reporter,
					)
					return err
				}
				if softwareService.IsServiceAction(request.Operation) {
					if request.SwitchRequested {
						_, err := installer.SwitchServiceActionTaskWithPackage(
							ctx,
							request.Key,
							request.Version,
							request.Operation,
							request.ResolvedPackage,
							logPath,
							reporter,
						)
						return err
					}
					_, err := installer.ServiceActionTaskWithPackage(
						ctx,
						request.Key,
						request.Version,
						request.Operation,
						request.ResolvedPackage,
						logPath,
						reporter,
					)
					if err != nil {
						return err
					}
					if isManagedMySQLConnectionKey(request.Key) &&
						(request.Operation == "start" || request.Operation == "restart") {
						return registerMissingStartedMySQLConnection(request.Version)
					}
					return nil
				}
				if request.Operation == "configure" {
					_, err := installer.ApplyServiceConfigurationTask(
						ctx,
						request.Key,
						request.Version,
						request.Revision,
						request.Configuration,
						logPath,
						reporter,
					)
					if err == nil && (strings.EqualFold(strings.TrimSpace(request.Key), "db") || strings.EqualFold(strings.TrimSpace(request.Key), "mysql") || strings.EqualFold(strings.TrimSpace(request.Key), "mariadb")) {
						portKey := "mysqlPort"
						if strings.EqualFold(strings.TrimSpace(request.Key), "mariadb") {
							portKey = "mariadbPort"
						}
						previousPort := strings.TrimSpace(request.PreviousConfiguration[portKey])
						targetPort := strings.TrimSpace(request.Configuration[portKey])
						if err = storageService.MoveManagedLocalMySQLConnection(previousPort, targetPort); err != nil {
							return fmt.Errorf("move managed local MySQL connection: %w", err)
						}
					}
					return err
				}
				params := &input.InstallParams{
					Key:                request.Key,
					Version:            request.Version,
					Port:               request.Port,
					Username:           request.Username,
					Pwd:                request.Password,
					Parameters:         request.Parameters,
					ExplicitParameters: request.ExplicitParameters,
					ResolvedPackage:    request.ResolvedPackage,
					InstallMode:        request.InstallMode,
					OfflinePackageID:   request.OfflinePackageID,
					OfflinePackagePath: request.OfflinePackagePath,
				}
				stoppedMySQLBefore := false
				if isManagedMySQLConnectionKey(params.Key) && params.ResolvedPackage != nil {
					probeCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
					probe, probeErr := installer.InspectInstallationService(probeCtx, params)
					cancel()
					stoppedMySQLBefore = probeErr == nil && isVerifiedStoppedMySQLProbe(probe) && probe.RuntimeVersion != ""
				}
				if _, err := installer.InstallTask(ctx, params, logPath, reporter); err != nil {
					return err
				}
				componentKey := strings.ToLower(strings.TrimSpace(params.Key))
				if componentKey == "opensearch" {
					// OpenSearch's verify action already checks the exact runtime
					// version. Re-running status here starts a second JVM-backed
					// probe after verification and can unnecessarily hold the task
					// at 96% on otherwise successful installations.
					reporter.OnRuntimeVersion(params.Version)
				} else if componentKey == "firewalld" || componentKey == "webserver" || componentKey == "nginx" {
					runtimeVersionCtx, cancelRuntimeVersionRefresh := context.WithTimeout(ctx, 15*time.Second)
					runtimeVersion, runtimeErr := installer.RefreshInstalledRuntimeVersion(runtimeVersionCtx, params.Key, params.Version)
					cancelRuntimeVersionRefresh()
					if runtimeErr == nil {
						reporter.OnRuntimeVersion(runtimeVersion)
					}
				}
				if isManagedWebServerKey(params.Key) {
					if err := restoreManagedWebsiteConfigs(ctx); err != nil {
						return fmt.Errorf("restore managed website configurations: %w", err)
					}
				}
				if slices.Contains(models.DatabaseSoftwareKeys, params.Key) && params.Pwd != "" {
					if stoppedMySQLBefore {
						probeCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
						probe, probeErr := installer.InspectInstallationService(probeCtx, params)
						cancel()
						if probeErr == nil && isVerifiedStoppedMySQLProbe(probe) && probe.RuntimeVersion == params.Version {
							// The signed component verified the replacement while preserving
							// the stopped service. Do not undo that policy just to ping SQL.
							reporter.OnActionProgress("verify", 100, "mysql.connection.deferred", "数据库保持停止；启动后登记托管连接")
							return nil
						}
					}
					// The managed SQL credential is separate from the Linux runtime
					// account and follows the component's mysql-username parameter.
					if err := storageService.EnsureManagedLocalMySQLConnection(
						params.Port,
						request.DatabaseUsername,
						params.Pwd,
					); err != nil {
						return fmt.Errorf("register managed local MySQL connection: %w", err)
					}
				}
				if params.Key == "redis" {
					if err := storageService.EnsureManagedLocalRedisConnection(
						params.Port,
						params.Username,
						params.Pwd,
					); err != nil {
						return fmt.Errorf("register managed local Redis connection: %w", err)
					}
				}
				return nil
			},
		)
		taskManager.SetInstallValidator(func(
			ctx context.Context,
			request softwaretask.InstallRequest,
		) error {
			return softwareService.NewInstaller().ValidateInstallParams(ctx, &input.InstallParams{
				Key:                request.Key,
				Version:            request.Version,
				Port:               request.Port,
				Username:           request.Username,
				Pwd:                request.Password,
				Parameters:         request.Parameters,
				ExplicitParameters: request.ExplicitParameters,
				ResolvedPackage:    request.ResolvedPackage,
				InstallMode:        request.InstallMode,
				OfflinePackageID:   request.OfflinePackageID,
				OfflinePackagePath: request.OfflinePackagePath,
			})
		})
		taskManager.SetRecoveryInspector(func(
			ctx context.Context,
			task *models.SoftwareTask,
		) softwaretask.RecoveryInspection {
			if task.Operation == "web_switch" {
				status, message := websiteService.RecoverWebServerSwitch(ctx, task.ID)
				if status != "" {
					return softwaretask.RecoveryInspection{Status: status, Message: message}
				}
			}
			if task.Operation == "redis_migrate" {
				status, message := softwareService.RecoverRedisMigration(ctx, db, task.ID)
				return softwaretask.RecoveryInspection{Status: status, Message: message}
			}
			recoveryOperation := task.Operation
			switch recoveryOperation {
			case "nginx_migrate", "tengine_migrate":
				recoveryOperation = "upgrade"
			case "web_switch":
				// Without a cutover checkpoint, the source was never stopped.
				// Inspect any interrupted first-time standby installation.
				recoveryOperation = "install"
			}
			status, message := softwareService.InspectTaskRecovery(
				ctx,
				recoveryOperation,
				task.SoftwareKey,
				task.Component,
				task.RequestedVersion,
			)
			return softwaretask.RecoveryInspection{Status: status, Message: message}
		})
		taskManagerDB = db
	}
	if err := taskManager.Start(); err != nil {
		return nil, err
	}
	return taskManager, nil
}

// GetTaskManagerForLocalLifecycle exposes the same durable component executor
// to the trusted local CLI. Keeping purge on this manager prevents the CLI from
// growing a second, unaudited component-uninstall path.
func GetTaskManagerForLocalLifecycle() (*softwaretask.Manager, error) {
	return getTaskManager()
}

func restoreManagedWebsiteConfigs(ctx context.Context) error {
	var enabledSites int64
	if err := app.DB().Model(&models.Website{}).
		Where("enabled = ?", true).
		Count(&enabledSites).Error; err != nil {
		return fmt.Errorf("count enabled websites: %w", err)
	}
	if enabledSites == 0 {
		return nil
	}

	webServerKeys := []string{"webserver", "nginx", "openresty", "tengine", "apache", "caddy"}
	var installed models.Software
	if err := app.DB().
		Where("`key` IN ? AND installed = ?", webServerKeys, true).
		Order("id DESC").
		First(&installed).Error; err != nil {
		return fmt.Errorf("read installed Web server: %w", err)
	}
	component := strings.ToLower(strings.TrimSpace(installed.Component))
	if component == "" {
		component = strings.ToLower(strings.TrimSpace(installed.Key))
		if component == "" || component == "webserver" {
			component = "nginx"
		}
	}
	if !isManagedWebServerComponent(component) {
		return nil
	}
	service, err := websiteService.DefaultService()
	if err != nil {
		return err
	}
	if _, err := service.MigrateManagedWebsites(ctx); err != nil {
		return err
	}
	count, err := service.RestoreMissingManagedConfigs(ctx)
	if err != nil {
		return err
	}
	if count == 0 {
		return service.ReloadManagedConfiguration(ctx)
	}
	return nil
}

func isManagedWebServerKey(key string) bool {
	switch strings.ToLower(strings.TrimSpace(key)) {
	case "webserver", "nginx", "openresty", "tengine", "apache", "caddy":
		return true
	default:
		return false
	}
}

func isManagedWebServerComponent(component string) bool {
	switch strings.ToLower(strings.TrimSpace(component)) {
	case "nginx", "openresty", "tengine", "apache", "caddy":
		return true
	default:
		return false
	}
}

// DefaultTaskManager initializes the durable task service at server startup so
// interrupted task reconciliation and scheduled retention do not depend on the
// first API request.
func DefaultTaskManager() (*softwaretask.Manager, error) {
	return getTaskManager()
}

// RecordInstallPreviewFailure records package-resolution failures from the
// synchronous install preview without entering the execution queue. The
// caller intentionally supplies only safe, user-visible error fields.
func RecordInstallPreviewFailure(
	req input.InstallParams,
	requestedBy int64,
	failurePhase string,
	errorCode string,
	errorMessage string,
) error {
	version := strings.TrimSpace(req.Version)
	if version == "" {
		for key, value := range req.Parameters {
			compact := strings.NewReplacer("-", "", "_", "", ".", "", " ", "").Replace(strings.ToLower(strings.TrimSpace(key)))
			if compact == "softwareversion" || compact == "version" {
				version = strings.TrimSpace(value)
				if version != "" {
					break
				}
			}
		}
	}
	manager, err := getTaskManager()
	if err != nil {
		return err
	}
	_, err = manager.RecordPreviewFailure(softwaretask.InstallRequest{
		Key:     req.Key,
		Version: version,
	}, requestedBy, failurePhase, errorCode, errorMessage)
	return err
}

// SubmitInstallationTask exposes the same durable installation pipeline used
// by the software store to other trusted panel modules. Callers still provide
// a fixed, validated software key and version; no shell command is accepted.
func SubmitInstallationTask(
	req input.InstallParams,
	requestedBy int64,
) (*models.SoftwareTask, error) {
	req.InstallMode = "center"
	req.OfflinePackageID = ""
	req.OfflinePackagePath = ""
	return submitInstallationTask(req, requestedBy)
}

// SubmitOfflineInstallationTask imports and validates the uploaded component
// bundle before creating the same durable installation task as an online
// install. Bundle identity is generated from its SHA-256 and remains internal.
func SubmitOfflineInstallationTask(
	req input.InstallParams,
	bundle io.Reader,
	requestedBy int64,
) (*models.SoftwareTask, error) {
	softwareService.NormalizeInstallParams(&req)
	if err := legacyoneinstack.ProtectInstallation(app.DB(), req.Key, req.Version, req.Parameters); err != nil {
		return nil, err
	}
	registry, err := scriptregistry.New(app.ONE_CONFIG.ScriptCenter)
	if err != nil {
		return nil, err
	}
	componentKey := strings.ToLower(strings.TrimSpace(req.Key))
	switch componentKey {
	case "fail2ban", "clamav", "docker", "docker-compose", "phpmyadmin", "redis", "mongodb", "minio", "opensearch", "firewalld", "db", "mysql", "mariadb", "webserver", "nginx", "openresty", "tengine", "caddy", "apache", "php", "nodejs", "tomcat":
	default:
		return nil, fmt.Errorf("offline installation is not supported for component %s", componentKey)
	}
	offlineComponent := offlineBundleComponent(componentKey)
	pin, err := registry.ImportOfflineBundle(context.Background(), offlineComponent, req.Version, bundle)
	if err != nil {
		return nil, err
	}
	req.InstallMode = "offline"
	req.OfflinePackageID = "sha256:" + pin.PackageSHA256
	req.OfflinePackagePath = filepath.Join(app.ONE_CONFIG.ScriptCenter.CachePath, "components", offlineComponent, "offline", pin.PackageSHA256)
	req.ResolvedPackage = &pin
	return submitInstallationTask(req, requestedBy)
}

func submitInstallationTask(
	req input.InstallParams,
	requestedBy int64,
) (*models.SoftwareTask, error) {
	if err := legacyoneinstack.ProtectInstallation(app.DB(), strings.TrimSpace(req.Key), req.Version, req.Parameters); err != nil {
		return nil, err
	}
	explicitParameters := explicitInstallParameters(req)
	req.ExplicitParameters = explicitParameters
	if err := softwareService.RestoreInstalledParameters(&req, explicitParameters); err != nil {
		return nil, err
	}
	softwareService.NormalizeInstallParams(&req)
	if req.InstallMode == "" {
		req.InstallMode = "center"
	}
	if requiresClosedLoopPackage(req.Key) {
		effectiveValues, pin, err := softwareService.PreviewInstallationPackage(context.Background(), &req)
		if err != nil {
			return nil, err
		}
		req.ResolvedPackage = &pin
		for _, parameter := range effectiveValues {
			switch parameter.Key {
			case "reset-existing-root-password", "reset-existing-root-password-confirm":
				if req.Parameters == nil {
					req.Parameters = make(map[string]string)
				}
				req.Parameters[parameter.Key] = parameter.Value
			}
		}
	}
	if err := softwareService.ValidateManagedMySQLInstallParams(&req); err != nil {
		return nil, err
	}
	databaseUsername := softwareService.ManagedMySQLDatabaseUsername(&req)
	generatedSecret := false
	if slices.Contains(models.DatabaseSoftwareKeys, req.Key) {
		if strings.TrimSpace(req.Port) == "" {
			req.Port = "3306"
		}
		if strings.TrimSpace(req.Username) == "" {
			req.Username = "root"
		}
		resetExistingRootPassword := strings.EqualFold(
			installTaskParameterValue(req.Parameters, "reset-existing-root-password"),
			"true",
		) && strings.EqualFold(
			installTaskParameterValue(req.Parameters, "reset-existing-root-password-confirm"),
			"true",
		)
		username, password, found, err := storageService.ManagedLocalMySQLCredential(req.Port)
		if err != nil {
			return nil, err
		}
		if found {
			databaseUsername = username
			if strings.TrimSpace(req.Pwd) == "" {
				req.Pwd = password
			}
		} else if strings.TrimSpace(req.Pwd) == "" {
			var installed int64
			if err := app.DB().Model(&models.Software{}).
				Where("`key` IN ? AND installed = ?", models.DatabaseSoftwareKeys, true).
				Count(&installed).Error; err != nil {
				return nil, fmt.Errorf("check current MySQL installation: %w", err)
			}
			if installed > 0 && !resetExistingRootPassword {
				return nil, fmt.Errorf("MySQL is installed but its managed SQL credential is unavailable")
			}
			dataInitialized, inspectErr := mysqlDataDirectoryInitialized(req)
			if inspectErr != nil {
				return nil, inspectErr
			}
			migrationRequested := strings.EqualFold(
				installTaskParameterValue(req.Parameters, "migrate-external-mysql", "migrateExternalMysql"),
				"true",
			)
			if resetExistingRootPassword || (!dataInitialized && !migrationRequested) {
				password, err := utils.GenerateSecurePassword(24)
				if err != nil {
					return nil, err
				}
				req.Pwd = password
				generatedSecret = true
			}
		}
		if req.Parameters == nil {
			req.Parameters = make(map[string]string)
		}
		req.Parameters["mysql-username"] = databaseUsername
	}
	manager, err := getTaskManager()
	if err != nil {
		return nil, err
	}
	return manager.Submit(softwaretask.InstallRequest{
		IdempotencyKey:     req.IdempotencyKey,
		Key:                req.Key,
		Version:            req.Version,
		Port:               req.Port,
		Username:           req.Username,
		DatabaseUsername:   databaseUsername,
		Password:           req.Pwd,
		GeneratedSecret:    generatedSecret,
		Parameters:         req.Parameters,
		ExplicitParameters: explicitParameters,
		ResolvedPackage:    req.ResolvedPackage,
		InstallMode:        req.InstallMode,
		OfflinePackageID:   req.OfflinePackageID,
		OfflinePackagePath: req.OfflinePackagePath,
	}, requestedBy)
}

func requiresClosedLoopPackage(key string) bool {
	switch strings.ToLower(strings.TrimSpace(key)) {
	case "adminer", "clamav", "halo", "phpmyadmin", "webdav", "docker", "docker-compose", "fail2ban", "firewalld", "db", "mysql", "mariadb", "mongodb", "minio", "opensearch", "redis", "webserver", "nginx", "openresty", "tengine", "caddy", "apache", "php", "nodejs", "tomcat":
		return true
	default:
		return false
	}
}

func offlineBundleComponent(key string) string {
	switch strings.ToLower(strings.TrimSpace(key)) {
	case "db", "mysql":
		return "mysql"
	case "webserver", "nginx":
		return "nginx"
	case "tengine":
		return "tengine"
	case "openresty":
		return "openresty"
	case "caddy":
		return "caddy"
	case "tomcat":
		return "tomcat"
	default:
		return strings.ToLower(strings.TrimSpace(key))
	}
}

func explicitInstallParameters(req input.InstallParams) map[string]bool {
	result := make(map[string]bool)
	if strings.TrimSpace(req.Port) != "" {
		result["port"] = true
	}
	if strings.TrimSpace(req.Username) != "" {
		result["username"] = true
	}
	if req.Pwd != "" {
		result["mysql-password"] = true
	}
	for key := range req.Parameters {
		result[key] = true
	}
	return result
}

func mysqlDataDirectoryInitialized(req input.InstallParams) (bool, error) {
	dataDir := installTaskParameterValue(req.Parameters, "data-dir", "dataDir", "DATA_DIR")
	if dataDir == "" {
		if strings.EqualFold(strings.TrimSpace(req.Key), "mariadb") {
			dataDir = "/data/mariadb"
		} else {
			dataDir = "/data/mysql"
		}
	}
	cleaned := filepath.Clean(dataDir)
	if !filepath.IsAbs(dataDir) || cleaned != dataDir {
		return false, &softwareService.InstallParameterError{
			Field:   "data-dir",
			Message: "必须是规范化的绝对路径",
		}
	}
	switch cleaned {
	case "/", "/usr", "/usr/local", "/etc", "/var", "/data", "/home", "/root":
		return false, &softwareService.InstallParameterError{
			Field:   "data-dir",
			Message: "目录范围过宽",
		}
	}
	info, err := os.Stat(filepath.Join(cleaned, "mysql"))
	if err == nil {
		return info.IsDir(), nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return false, errors.New("无法在安装前检查 MySQL 数据目录")
}

func installTaskParameterValue(parameters map[string]string, names ...string) string {
	for _, name := range names {
		target := compactTaskParameterName(name)
		for key, value := range parameters {
			if compactTaskParameterName(key) == target && strings.TrimSpace(value) != "" {
				return strings.TrimSpace(value)
			}
		}
	}
	return ""
}

func compactTaskParameterName(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	return strings.NewReplacer("-", "", "_", "", ".", "", " ", "").Replace(value)
}

func GetSoftwareTask(c *gin.Context) {
	manager, ok := taskManagerForRequest(c)
	if !ok {
		return
	}
	task, err := manager.Get(c.Param("id"))
	if err != nil {
		handleTaskLookupError(c, err)
		return
	}
	if !canAccessTask(c, task) {
		core.HandleError(c, core.NewError(core.ErrForbidden, "无权查看该软件任务"))
		return
	}
	core.HandleSuccess(c, task)
}

// GetSoftwareTaskSecret reveals an automatically generated installation
// password once, after the task has succeeded and the caller passes the same
// task access check as the task status endpoint. Explicit passwords are never
// stored here and therefore cannot be revealed by this endpoint.
func GetSoftwareTaskSecret(c *gin.Context) {
	manager, ok := taskManagerForRequest(c)
	if !ok {
		return
	}
	task, err := manager.Get(c.Param("id"))
	if err != nil {
		handleTaskLookupError(c, err)
		return
	}
	if !canAccessTask(c, task) {
		core.HandleError(c, core.NewError(core.ErrForbidden, "无权读取该软件任务凭据"))
		return
	}
	secret, err := manager.ConsumeTaskSecret(task.ID)
	if errors.Is(err, softwaretask.ErrTaskSecretConsumed) {
		core.HandleError(c, core.NewErrorWithDetail(core.ErrConflict, "任务凭据已消费", "TASK_SECRET_CONSUMED"))
		return
	}
	if errors.Is(err, softwaretask.ErrTaskSecretUnavailable) {
		core.HandleError(c, core.NewErrorWithDetail(core.ErrConflict, "任务凭据不可用", "TASK_SECRET_UNAVAILABLE"))
		return
	}
	if err != nil {
		handleTaskLookupError(c, err)
		return
	}
	core.HandleSuccess(c, gin.H{"password": secret})
}

func ListSoftwareTasks(c *gin.Context) {
	manager, ok := taskManagerForRequest(c)
	if !ok {
		return
	}
	userID, ok := middleware.AuthenticatedUserID(c)
	if !ok {
		core.HandleError(c, core.NewError(core.ErrUnauthorized, "无法识别当前用户"))
		return
	}
	access, _ := middleware.UserAccess(c)
	page, _ := strconv.Atoi(c.DefaultQuery("page", "1"))
	pageSize, _ := strconv.Atoi(c.DefaultQuery("pageSize", "20"))
	result, err := manager.List(softwaretask.ListOptions{
		RequestedBy: userID,
		IncludeAll:  canReadAllSoftwareTasks(access),
		ActiveOnly:  parseQueryBool(c.Query("active")),
		Component:   c.Query("component"),
		Status:      c.Query("status"),
		Page:        page,
		PageSize:    pageSize,
	})
	if err != nil {
		core.HandleError(c, core.WrapError(err, core.ErrInternalError, "读取软件任务失败"))
		return
	}
	core.HandleSuccess(c, result)
}

func GetSoftwareTaskStats(c *gin.Context) {
	manager, ok := taskManagerForRequest(c)
	if !ok {
		return
	}
	userID, ok := middleware.AuthenticatedUserID(c)
	if !ok {
		core.HandleError(c, core.NewError(core.ErrUnauthorized, "无法识别当前用户"))
		return
	}
	access, _ := middleware.UserAccess(c)
	days, err := strconv.Atoi(c.DefaultQuery("days", "30"))
	if err != nil || days < 1 || days > 3650 {
		core.HandleError(c, core.NewError(core.ErrBadRequest, "统计天数必须在 1 到 3650 之间"))
		return
	}
	result, err := manager.Stats(softwaretask.TaskStatsOptions{
		RequestedBy: userID,
		IncludeAll:  canReadAllSoftwareTasks(access),
		Days:        days,
	})
	if err != nil {
		core.HandleError(c, core.WrapError(err, core.ErrInternalError, "读取软件任务统计失败"))
		return
	}
	core.HandleSuccess(c, result)
}

func StreamSoftwareTaskEvents(c *gin.Context) {
	manager, ok := taskManagerForRequest(c)
	if !ok {
		return
	}
	task, err := manager.Get(c.Param("id"))
	if err != nil {
		handleTaskLookupError(c, err)
		return
	}
	if !canAccessTask(c, task) {
		core.HandleError(c, core.NewError(core.ErrForbidden, "无权查看该软件任务"))
		return
	}

	after := parseEventSequence(c.GetHeader("Last-Event-ID"))
	if queryAfter := parseEventSequence(c.Query("after")); queryAfter > after {
		after = queryAfter
	}
	c.Header("Content-Type", "text/event-stream")
	c.Header("Cache-Control", "no-cache, no-transform")
	c.Header("Connection", "keep-alive")
	c.Header("X-Accel-Buffering", "no")
	c.Status(http.StatusOK)
	_, _ = fmt.Fprint(c.Writer, "retry: 3000\n\n")
	c.Writer.Flush()

	notifications, unsubscribe := manager.Subscribe(task.ID)
	defer unsubscribe()
	heartbeat := time.NewTicker(15 * time.Second)
	defer heartbeat.Stop()

	for {
		events, err := manager.EventsAfter(task.ID, after, 200)
		if err != nil {
			return
		}
		for i := range events {
			event := events[i]
			failed := strings.EqualFold(event.Level, "error") || strings.EqualFold(event.Status, "failed")
			event.Message = i18n.LocalizeStatusText(c.GetString("locale"), event.Message, failed)
			data, marshalErr := json.Marshal(&event)
			if marshalErr != nil {
				continue
			}
			if _, err := fmt.Fprintf(
				c.Writer,
				"id: %d\nevent: %s\ndata: %s\n\n",
				event.Seq,
				event.Type,
				data,
			); err != nil {
				return
			}
			after = event.Seq
		}
		if len(events) > 0 {
			c.Writer.Flush()
		}
		task, err = manager.Get(task.ID)
		if err != nil {
			return
		}
		if models.IsSoftwareTaskTerminal(task.Status) && after >= task.EventSeq {
			return
		}

		select {
		case <-c.Request.Context().Done():
			return
		case <-notifications:
		case <-heartbeat.C:
			if _, err := fmt.Fprint(c.Writer, ": heartbeat\n\n"); err != nil {
				return
			}
			c.Writer.Flush()
		}
	}
}

func GetSoftwareTaskLog(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	manager, ok := taskManagerForRequest(c)
	if !ok {
		return
	}
	task, err := manager.Get(c.Param("id"))
	if err != nil {
		handleTaskLookupError(c, err)
		return
	}
	if !canAccessTask(c, task) {
		core.HandleError(c, core.NewError(core.ErrForbidden, "无权查看该软件任务"))
		return
	}
	cursor, err := strconv.ParseInt(c.DefaultQuery("cursor", "0"), 10, 64)
	if err != nil || cursor < 0 {
		core.HandleError(c, core.NewFieldError(core.ErrInvalidParameter, "cursor 必须是大于等于 0 的整数", "cursor"))
		return
	}
	limit, err := strconv.ParseInt(c.DefaultQuery("limit", "65536"), 10, 64)
	if err != nil || limit < 1 || limit > 65536 {
		core.HandleError(c, core.NewFieldError(core.ErrInvalidParameter, "limit 必须是 1 到 65536 之间的整数", "limit"))
		return
	}
	chunk, err := manager.ReadLog(task.ID, cursor, limit)
	if err != nil {
		core.HandleError(c, core.WrapError(err, core.ErrBadRequest, "读取任务日志失败"))
		return
	}
	core.HandleSuccess(c, chunk)
}

func DownloadSoftwareTaskLog(c *gin.Context) {
	manager, ok := taskManagerForRequest(c)
	if !ok {
		return
	}
	task, err := manager.Get(c.Param("id"))
	if err != nil {
		handleTaskLookupError(c, err)
		return
	}
	if !canAccessTask(c, task) {
		core.HandleError(c, core.NewError(core.ErrForbidden, "无权下载该任务日志"))
		return
	}
	file, info, downloadName, err := manager.OpenLog(task.ID)
	if errors.Is(err, os.ErrNotExist) {
		core.HandleError(c, core.NewError(core.ErrNotFound, "任务日志不存在或已按保留策略清理"))
		return
	}
	if err != nil {
		core.HandleError(c, core.WrapError(err, core.ErrInternalError, "打开任务日志失败"))
		return
	}
	defer file.Close()
	disposition := mime.FormatMediaType("attachment", map[string]string{"filename": downloadName})
	c.Header("Content-Disposition", disposition)
	c.Header("Content-Type", "text/plain; charset=utf-8")
	c.Header("X-Content-Type-Options", "nosniff")
	http.ServeContent(c.Writer, c.Request, downloadName, info.ModTime(), file)
}

func CancelSoftwareTask(c *gin.Context) {
	manager, ok := taskManagerForRequest(c)
	if !ok {
		return
	}
	task, err := manager.Get(c.Param("id"))
	if err != nil {
		handleTaskLookupError(c, err)
		return
	}
	if !canAccessTask(c, task) {
		core.HandleError(c, core.NewError(core.ErrForbidden, "无权取消该软件任务"))
		return
	}
	task, err = manager.Cancel(task.ID)
	if err != nil {
		core.HandleError(c, core.WrapError(err, core.ErrBadRequest, "取消软件任务失败"))
		return
	}
	core.HandleSuccess(c, task)
}

func taskManagerForRequest(c *gin.Context) (*softwaretask.Manager, bool) {
	manager, err := getTaskManager()
	if err != nil {
		core.HandleError(c, core.WrapError(err, core.ErrInternalError, "软件任务服务不可用"))
		return nil, false
	}
	return manager, true
}

func canAccessTask(c *gin.Context, task *models.SoftwareTask) bool {
	userID, ok := middleware.AuthenticatedUserID(c)
	if !ok {
		return false
	}
	access, _ := middleware.UserAccess(c)
	return canReadAllSoftwareTasks(access) || task.RequestedBy == userID
}

func canReadAllSoftwareTasks(access *accessservice.UserAccess) bool {
	return access != nil &&
		(access.IsSuperAdmin || access.HasPermission(accessservice.PermissionTaskReadAll))
}

func handleTaskLookupError(c *gin.Context, err error) {
	if softwaretask.IsNotFound(err) {
		core.HandleError(c, core.NewError(core.ErrNotFound, "软件任务不存在"))
		return
	}
	core.HandleError(c, core.WrapError(err, core.ErrInternalError, "读取软件任务失败"))
}

func parseEventSequence(value string) int64 {
	sequence, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
	if err != nil || sequence < 0 {
		return 0
	}
	return sequence
}

func parseQueryBool(value string) bool {
	result, _ := strconv.ParseBool(value)
	return result
}

func isManagedMySQLConnectionKey(key string) bool {
	key = strings.ToLower(strings.TrimSpace(key))
	return key == "db" || key == "mysql"
}

func isVerifiedStoppedMySQLProbe(probe softwareService.ComponentServiceProbe) bool {
	return probe.Component == "mysql" && probe.LoadState == "loaded" &&
		probe.ActiveState == "inactive" && probe.SubState == "dead"
}

func registerMissingStartedMySQLConnection(version string) error {
	var installed models.Software
	err := app.DB().Where("installed = ? AND version = ? AND (`key` IN ? OR component = ?)",
		true, version, []string{"mysql", "db"}, "mysql").
		Order("install_time DESC, id DESC").First(&installed).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	// Ordinary service controls resolve the verified installed package inside
	// the installer and do not carry a preview pin. Limit deferred registration
	// to a package-managed installation; imported external services stay intact.
	if installed.Origin == legacyoneinstack.Origin || strings.TrimSpace(installed.InstalledPackageVersion) == "" {
		return nil
	}
	params := &input.InstallParams{Key: "mysql", Version: version}
	if err := softwareService.RestoreInstalledParameters(params, nil); err != nil {
		return err
	}
	softwareService.NormalizeInstallParams(params)
	if params.Pwd == "" {
		return nil
	}
	port := strings.TrimSpace(params.Port)
	if port == "" {
		port = "3306"
	}
	var count int64
	if err := app.DB().Model(&models.Storage{}).
		Where("type = ? AND port = ? AND addr IN ?", "mysql", port, []string{"127.0.0.1", "localhost"}).
		Count(&count).Error; err != nil {
		return err
	}
	// Preserve all existing user or automatically managed connections. Only a
	// missing connection deferred by a stopped installation needs creation.
	if count != 0 {
		return nil
	}
	return storageService.EnsureManagedLocalMySQLConnection(port, softwareService.ManagedMySQLDatabaseUsername(params), params.Pwd)
}
