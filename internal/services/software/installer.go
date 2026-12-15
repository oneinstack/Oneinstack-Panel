package software

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"gorm.io/gorm"

	"oneinstack/app"
	"oneinstack/internal/models"
	"oneinstack/internal/services/componentstate"
	"oneinstack/internal/services/legacyoneinstack"
	safeservice "oneinstack/internal/services/safe"
	"oneinstack/internal/services/script"
	"oneinstack/internal/services/scriptregistry"
	"oneinstack/router/input"
)

var bundledOnlySoftwareKeys = map[string]struct{}{
	"db":         {},
	"mariadb":    {},
	"redis":      {},
	"mongodb":    {},
	"webserver":  {},
	"caddy":      {},
	"apache":     {},
	"php":        {},
	"phpmyadmin": {},
	"firewalld":  {},
}

// Installer 软件安装器
type Installer struct {
	scriptManager *script.ScriptManager
}

type packageResolutionObserver interface {
	OnPackageResolved(version, source string)
}

type packageMetadataObserver interface {
	OnPackageMetadataResolved(pin scriptregistry.PackagePin)
}

func reportPackageResolution(observer script.ExecutionObserver, info *script.ScriptInfo) {
	if observer == nil || info == nil {
		return
	}
	if reporter, ok := observer.(packageResolutionObserver); ok {
		reporter.OnPackageResolved(info.PackageVersion, info.Source)
	}
	if reporter, ok := observer.(packageMetadataObserver); ok && info.PackagePin != nil {
		reporter.OnPackageMetadataResolved(*info.PackagePin)
	}
}

// NewInstaller 创建新的安装器
func NewInstaller() *Installer {
	return &Installer{
		scriptManager: script.NewScriptManager(),
	}
}

// Install 安装软件
func (installer *Installer) Install(params *input.InstallParams, async bool) (string, error) {
	return installer.install(context.Background(), params, async)
}

func (installer *Installer) install(ctx context.Context, params *input.InstallParams, async bool) (string, error) {
	if err := reconcileStalePhpMyAdminStateForInstall(params); err != nil {
		return "", err
	}
	NormalizeInstallParams(params)
	if err := resolveFirewalldInstallParams(ctx, params); err != nil {
		return "", err
	}
	if err := installer.ValidateInstallParams(ctx, params); err != nil {
		return "", err
	}
	actionName := "install"
	if app.DB() != nil {
		var installed int64
		app.DB().Model(&models.Software{}).
			Where("`key` = ? AND installed = ?", params.Key, true).
			Count(&installed)
		if params.Key == "php" {
			values := params.Parameters
			if values == nil {
				values = map[string]string{}
			}
			_, err := InstalledRuntime(app.DB(), params.Key, params.Version, values)
			if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
				return "", err
			}
			if errors.Is(err, gorm.ErrRecordNotFound) {
				installed = 0
			}
		}
		if installed > 0 {
			actionName = "upgrade"
		}
	}
	scriptInfo, err := installer.getInstallScript(ctx, params, actionName)
	if err != nil {
		return "", err
	}

	// 设置脚本参数
	installer.setScriptParams(scriptInfo, params)
	if err := preparePhpMyAdminWebRoute(ctx, scriptInfo); err != nil {
		return "", err
	}

	// 执行脚本
	return installer.scriptManager.ExecuteScript(scriptInfo, params, async)
}

// Compiling web-stack services on the same host shares disk and memory.
var webStackInstallSlot = make(chan struct{}, 1)

// InstallTask executes an installation synchronously under the durable task
// runner. Progress is emitted at action boundaries and through the component
// script's optional FD 3 JSON stream.
func (installer *Installer) InstallTask(
	ctx context.Context,
	params *input.InstallParams,
	logPath string,
	observer script.ExecutionObserver,
) (string, error) {
	if params != nil && (params.Key == "redis" || params.Key == "php" || params.Key == "db" || params.Key == "mysql") {
		select {
		case webStackInstallSlot <- struct{}{}:
			defer func() { <-webStackInstallSlot }()
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	if err := reconcileStalePhpMyAdminStateForInstall(params); err != nil {
		return "", err
	}
	NormalizeInstallParams(params)
	if err := resolveFirewalldInstallParams(ctx, params); err != nil {
		return "", err
	}
	if err := installer.ValidateInstallParams(ctx, params); err != nil {
		return "", err
	}
	actionName := "install"
	if app.DB() != nil {
		var installed int64
		if err := app.DB().Model(&models.Software{}).
			Where("`key` = ? AND installed = ?", params.Key, true).
			Count(&installed).Error; err != nil {
			return "", err
		}
		if params.Key == "php" {
			values := params.Parameters
			if values == nil {
				values = map[string]string{}
			}
			_, err := InstalledRuntime(app.DB(), params.Key, params.Version, values)
			if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
				return "", err
			}
			if errors.Is(err, gorm.ErrRecordNotFound) {
				installed = 0
			}
		}

		if installed > 0 {
			actionName = "upgrade"
		}
	}
	scriptInfo, err := installer.getInstallScript(ctx, params, actionName)
	if err != nil {
		return "", err
	}
	reportPackageResolution(observer, scriptInfo)
	installer.setScriptParams(scriptInfo, params)
	if params.WebSwitchStandby {
		if actionName != "install" || !SupportsWebSwitchStandby(params.ResolvedPackage) {
			return "", errors.New("WEB_SWITCH_PACKAGE_UNAVAILABLE: 目标组件缺少已确认的待机制品")
		}
		scriptInfo.Params["ONEINSTACK_WEB_SWITCH_STANDBY"] = "true"
	}
	if params.MigrateExistingNginx {
		scriptInfo.Params["ONEINSTACK_NGINX_MIGRATION"] = "true"
	}

	if source := params.TengineMigration; source != nil {
		scriptInfo.Params["ONEINSTACK_TENGINE_MIGRATION_SERVICE"] = source.Service
		scriptInfo.Params["ONEINSTACK_TENGINE_MIGRATION_UNIT_PATH"] = source.UnitPath
		scriptInfo.Params["ONEINSTACK_TENGINE_MIGRATION_PID"] = source.PID
		scriptInfo.Params["ONEINSTACK_TENGINE_MIGRATION_BINARY"] = source.Binary
		scriptInfo.Params["ONEINSTACK_TENGINE_MIGRATION_CONFIG"] = source.Config
		scriptInfo.Params["ONEINSTACK_TENGINE_MIGRATION_CONFIG_SHA256"] = source.ConfigSHA256
		scriptInfo.Params["ONEINSTACK_TENGINE_MIGRATION_FILE_CHECKS"] = source.FileChecks
		scriptInfo.Params["ONEINSTACK_TENGINE_MIGRATION_HTTP_STATUS"] = strconv.Itoa(source.HTTPStatus)
		scriptInfo.Params["ONEINSTACK_TENGINE_MIGRATION_ENABLED"] = strconv.FormatBool(source.Enabled)
	}

	if err := preparePhpMyAdminWebRoute(ctx, scriptInfo); err != nil {
		return "", err
	}
	return installer.scriptManager.ExecuteScriptTask(ctx, scriptInfo, params, logPath, observer)
}

// NormalizeInstallParams accepts both the legacy flat fields and the generic
// catalog parameter map, then applies deterministic common defaults. This
// keeps preview, task submission and direct installer callers on the same
// parameter semantics. Secret generation remains in the task submission path.
func NormalizeInstallParams(params *input.InstallParams) {
	if params == nil {
		return
	}
	params.Parameters = normalizeInstallParameterAliases(params.Parameters)
	params.Version = strings.TrimSpace(params.Version)
	params.Port = strings.TrimSpace(params.Port)
	params.Username = strings.TrimSpace(params.Username)
	if params.Version == "" {
		params.Version = installParameterValue(params.Parameters, "software-version", "version")
	}
	if params.Pwd == "" {
		params.Pwd = installParameterValue(
			params.Parameters,
			"pwd",
			"password",
			"mysql-password",
			"mysqlPassword",
			"redis-password",
			"redisPassword",
			"mongodb-admin-password",
			"mongodbAdminPassword",
			"MYSQL_PASSWORD",
		)
	}
	if params.Port == "" {
		portNames := []string{"port"}
		switch strings.ToLower(strings.TrimSpace(params.Key)) {
		case "db", "mysql", "mariadb", "percona":
			portNames = append(portNames, "mysql-port", "mysqlPort")
			if strings.EqualFold(strings.TrimSpace(params.Key), "mariadb") {
				portNames = append(portNames, "mariadb-port", "mariadbPort")
			}
		case "redis":
			portNames = append(portNames, "redis-port", "redisPort")
		case "mongodb":
			portNames = append(portNames, "mongodb-port", "mongodbPort")
		case "webserver", "nginx", "openresty", "tengine", "caddy":
			portNames = append(portNames, "nginx-port", "nginxPort", "openresty-port", "openrestyPort", "tengine-port", "tenginePort", "caddy-port", "caddyPort")
		case "apache":
			portNames = append(portNames, "apache-port", "apachePort")
		case "tomcat":
			portNames = append(portNames, "tomcat-port", "tomcatPort")
		}
		params.Port = installParameterValue(params.Parameters, portNames...)
	}
	if params.Username == "" {
		usernameNames := []string{"username", "run-user", "runUser"}
		if strings.EqualFold(strings.TrimSpace(params.Key), "redis") {
			usernameNames = append(usernameNames, "redis-username", "redisUsername")
		}
		if strings.EqualFold(strings.TrimSpace(params.Key), "mongodb") {
			usernameNames = []string{"mongodb-admin-username", "mongodbAdminUsername", "username"}
		}
		params.Username = installParameterValue(params.Parameters, usernameNames...)
	}
	if strings.EqualFold(strings.TrimSpace(params.Key), "caddy") {
		// Caddy always runs as the server-owned caddy:caddy identity. Keep the
		// legacy flat username field and generic run-user aliases from replacing it.
		params.Username = ""
	}
	if isDatabaseInstallKey(params.Key) {
		if params.Port == "" {
			params.Port = "3306"
		}
		if params.Username == "" {
			params.Username = "root"
		}
	}
	if strings.EqualFold(strings.TrimSpace(params.Key), "mongodb") {
		if params.Port == "" {
			params.Port = "27017"
		}
		if params.Username == "" {
			params.Username = "root"
		}
	}
}

// normalizeInstallParameterAliases keeps the generic parameter contract
// stable across legacy uppercase/underscore/camelCase callers. Only known
// lifecycle names are rewritten; undeclared component-specific parameters
// remain available for signed-manifest validation.
func normalizeInstallParameterAliases(parameters map[string]string) map[string]string {
	if len(parameters) == 0 {
		return parameters
	}
	result := make(map[string]string, len(parameters))
	normalize := func(canonicalKeys bool) {
		for key, value := range parameters {
			trimmedKey := strings.TrimSpace(key)
			canonical := canonicalInstallParameterName(trimmedKey)
			if canonical == "" {
				canonical = trimmedKey
			}
			if canonical == "" || strings.EqualFold(trimmedKey, canonical) != canonicalKeys {
				continue
			}
			if canonical == "data-policy" && compactInstallParameterName(trimmedKey) == "preservedata" {
				if strings.EqualFold(strings.TrimSpace(value), "true") {
					value = "preserve"
				} else if strings.EqualFold(strings.TrimSpace(value), "false") {
					value = "delete"
				}
			}
			result[canonical] = strings.TrimSpace(value)
		}
	}
	// A canonical request value must override any persisted legacy alias. This
	// keeps uninstall policy and deletion confirmation stable across components
	// whose older manifests used environment-style parameter names.
	normalize(false)
	normalize(true)
	return result
}

func canonicalInstallParameterName(value string) string {
	switch compactInstallParameterName(value) {
	case "version", "softwareversion":
		return "software-version"
	case "port", "nginxport", "nginxportnumber", "openrestyport", "openrestyportnumber", "tengineport", "tengineportnumber", "caddyport", "caddyportnumber", "apacheport", "apacheportnumber":
		return "port"
	case "installdir":
		return "install-dir"
	case "logdir":
		return "log-dir"
	case "socketpath", "socket":
		return "socket-path"
	case "runuser", "user":
		return "run-user"
	case "rungroup", "group":
		return "run-group"
	case "componentstatedir":
		return "component-state-dir"
	case "parallelruntime":
		return "parallel-runtime"
	case "phpmemorylimit":
		return "php-memory-limit"
	case "migrateexternalphp":
		return "migrate-external-php"
	case "migrateexternalconfirm", "migrateexternalphpconfirm":
		return "migrate-external-confirm"
	case "datapolicy", "uninstalldatapolicy":
		return "data-policy"
	case "deletedataconfirm", "confirmdatadeletion", "uninstallconfirmdatadeletion":
		return "delete-data-confirm"
	case "preservedata":
		return "data-policy"
	default:
		return ""
	}
}

func installParameterValue(parameters map[string]string, names ...string) string {
	for _, name := range names {
		target := compactInstallParameterName(name)
		for key, value := range parameters {
			if compactInstallParameterName(key) == target && strings.TrimSpace(value) != "" {
				return strings.TrimSpace(value)
			}
		}
	}
	return ""
}

func compactInstallParameterName(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	value = strings.NewReplacer("-", "", "_", "", ".", "", " ", "").Replace(value)
	return value
}

// Uninstall 卸载软件
func (installer *Installer) Uninstall(params *input.RemoveParams, async bool) (string, error) {
	if params != nil && params.Name == "php" && !async {
		componentstate.WebServerConfigMu.Lock()
		defer componentstate.WebServerConfigMu.Unlock()
	}
	scriptInfo, installParams, err := installer.getUninstallScript(context.Background(), params)
	if err != nil {
		return "", err
	}
	logName, err := installer.scriptManager.ExecuteScript(scriptInfo, installParams, async)
	if err != nil || async {
		return logName, err
	}
	if err := cleanupUninstalledBackend(installParams.Key); err != nil {
		return logName, fmt.Errorf("清理卸载后的防火墙保护记录失败: %w", err)
	}
	return logName, nil
}

// UninstallTask executes a component uninstall under the durable task runner.
// Component uninstall scripts preserve application data by default; a failed
// or canceled action therefore leaves the installed database flag unchanged.
func (installer *Installer) UninstallTask(
	ctx context.Context,
	params *input.RemoveParams,
	logPath string,
	observer script.ExecutionObserver,
) (string, error) {
	if params != nil && params.Name == "php" {
		componentstate.WebServerConfigMu.Lock()
		defer componentstate.WebServerConfigMu.Unlock()
	}
	scriptInfo, installParams, err := installer.getUninstallScript(ctx, params)
	if err != nil {
		return "", err
	}
	reportPackageResolution(observer, scriptInfo)
	if observer != nil && scriptInfo.Source == legacyoneinstack.Origin && scriptInfo.ActionName == "uninstall" {
		observer = legacyUninstallProgressObserver{ExecutionObserver: observer}
	}
	logName, err := installer.scriptManager.ExecuteScriptTask(
		ctx,
		scriptInfo,
		installParams,
		logPath,
		observer,
	)
	if err != nil {
		return logName, err
	}
	if err := cleanupUninstalledBackend(installParams.Key); err != nil {
		return logName, fmt.Errorf("清理卸载后的防火墙保护记录失败: %w", err)
	}
	return logName, nil
}

// ValidateUninstall resolves and validates the fixed uninstall package without
// changing host state. Destructive multi-component workflows use this to fail
// before removing the first component when any target cannot be safely
// uninstalled.
func (installer *Installer) ValidateUninstall(
	ctx context.Context,
	params *input.RemoveParams,
) error {
	if ctx == nil {
		ctx = context.Background()
	}
	_, _, err := installer.getUninstallScript(ctx, params)
	return err
}

// ResolveUninstallOwnership returns the effective, non-secret parameters and
// purge-owned paths from the same signed package that will execute uninstall.
// The caller can therefore support new components through manifest metadata
// without adding component names or default directories to Panel code.
func (installer *Installer) ResolveUninstallOwnership(
	ctx context.Context,
	params *input.RemoveParams,
) (map[string]string, []string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	scriptInfo, _, err := installer.getUninstallScript(ctx, params)
	if err != nil {
		return nil, nil, err
	}
	values := make(map[string]string)
	paths := make([]string, 0)
	for _, spec := range scriptInfo.ParameterSpecs {
		if spec.Secret || strings.EqualFold(strings.TrimSpace(spec.Type), "password") {
			continue
		}
		envName := strings.TrimSpace(spec.Env)
		if envName == "" {
			envName = strings.ToUpper(strings.NewReplacer("-", "_", ".", "_").Replace(strings.TrimSpace(spec.Name)))
		}
		value := strings.TrimSpace(scriptInfo.Params[envName])
		name := componentstate.NormalizeParameterName(spec.Name)
		if name == "" || value == "" || componentstate.IsSensitiveParameter(name) {
			continue
		}
		if scriptregistry.IsServerOwnedInstallParameterName(spec.Name) && !componentstate.IsStateRootParameter(spec.Name) {
			continue
		}
		if componentstate.IsStateRootParameter(name) {
			name = "component-state-dir"
		}
		values[name] = value
		if spec.Purge || componentstate.IsLegacyPurgeParameter(name) {
			paths = append(paths, value)
		}
	}
	return values, paths, nil
}

func cleanupUninstalledBackend(softwareKey string) error {
	if strings.ToLower(strings.TrimSpace(softwareKey)) != safeservice.BackendFirewalld {
		return nil
	}
	return safeservice.NewDefaultService().CleanupUninstalledBackend(safeservice.BackendFirewalld)
}

// ServiceActionTask executes a fixed service lifecycle action from the
// verified component package. It never changes the software installation row.
func (installer *Installer) ServiceActionTask(
	ctx context.Context,
	component string,
	version string,
	action string,
	logPath string,
	observer script.ExecutionObserver,
) (string, error) {
	return installer.ServiceActionTaskWithPackage(ctx, component, version, action, nil, logPath, observer)
}

// ServiceActionTaskWithPackage executes a service action using the immutable
// package selected during operation preview when pin is non-nil.
func (installer *Installer) ServiceActionTaskWithPackage(
	ctx context.Context,
	component string,
	version string,
	action string,
	pin *scriptregistry.PackagePin,
	logPath string,
	observer script.ExecutionObserver,
) (string, error) {
	if IsServiceAction(action) {
		if name, legacy, err := installer.legacyServiceAction(ctx, component, version, action, logPath, observer); legacy || err != nil {
			return name, err
		}
	}
	definition, err := ResolveServiceComponent(app.DB(), component)
	if err != nil {
		return "", err
	}
	action = strings.ToLower(strings.TrimSpace(action))
	if !IsServiceAction(action) {
		return "", fmt.Errorf("unsupported service action: %s", action)
	}
	registry, err := scriptregistry.New(app.ONE_CONFIG.ScriptCenter)
	if err != nil {
		return "", err
	}
	componentPackage, err := resolveLifecyclePackage(
		ctx, registry, definition.Component, strings.TrimSpace(version), action, pin,
	)
	if err != nil {
		return "", fmt.Errorf("resolve %s %s package: %w", definition.Component, action, err)
	}
	scriptInfo, err := scriptInfoFromPackage(componentPackage, action, strings.TrimSpace(version))
	if err != nil {
		return "", err
	}
	reportPackageResolution(observer, scriptInfo)
	params := installedServiceInstallParams(
		definition.SoftwareKey,
		definition.Component,
		strings.TrimSpace(version),
	)
	installer.setScriptParams(scriptInfo, params)
	preparedRuleID := int64(0)
	preparedRuleCreated := false
	keepPreparedRule := false
	if definition.Component == "firewalld" && (action == "start" || action == "restart") {
		if owners := ActiveRuntimeGroupOwners(ctx, "firewall", "firewalld"); len(owners) > 0 {
			return "", fmt.Errorf("FIREWALL_BACKEND_CONFLICT: %s is already active", owners[0].ServiceName)
		}
		safe := safeservice.NewDefaultService()
		if status, statusErr := safe.Status(ctx); statusErr == nil && status != nil && status.Enabled && status.Backend != safeservice.BackendFirewalld {
			return "", fmt.Errorf("FIREWALL_BACKEND_CONFLICT: %s is already the active firewall backend", status.Backend)
		}
		preparedRuleID, preparedRuleCreated, err = safe.PreparePanelPort(ctx, configuredPanelPort())
		if err != nil {
			return "", fmt.Errorf("PANEL_PORT_NOT_PROTECTED: %w", err)
		}
		defer func() {
			if preparedRuleCreated && !keepPreparedRule {
				_ = safe.RollbackPreparedPanelPort(context.Background(), preparedRuleID)
			}
		}()
	}
	logName, err := installer.scriptManager.ExecuteScriptTask(ctx, scriptInfo, params, logPath, observer)
	if err != nil {
		return logName, err
	}
	if definition.Component == "php" {
		definition.readinessVersion = params.Version
	}
	if err := verifyServiceActionReady(ctx, definition, action); err != nil {
		return logName, err
	}
	keepPreparedRule = true
	return logName, nil
}

// RefreshInstalledRuntimeVersion reads the component's status action after an
// installation and persists the actual runtime version separately from the
// Center component-package version.
func (installer *Installer) RefreshInstalledRuntimeVersion(ctx context.Context, component, version string) (string, error) {
	probe, err := installer.InspectServiceLocal(ctx, component, version)
	if err != nil {
		return "", err
	}
	runtimeVersion := strings.TrimSpace(probe.RuntimeVersion)
	if runtimeVersion == "" || app.DB() == nil {
		return runtimeVersion, nil
	}
	query := app.DB().WithContext(ctx).Model(&models.Software{}).Where("installed = ? AND (`key` = ? OR component = ?)", true, component, component)
	if component == "php" {
		query = query.Where("install_version = ? OR version = ?", version, version)
	}
	values := map[string]interface{}{"runtime_version": runtimeVersion}
	if probe.Ownership != "external" && serviceNamePattern.MatchString(strings.TrimSpace(probe.ServiceName)) {
		values["service_name"] = strings.TrimSpace(probe.ServiceName)
	}
	result := query.Updates(values)
	if result.Error != nil {
		return "", result.Error
	}
	if result.RowsAffected == 0 {
		return "", errors.New("installed software runtime version was not updated")
	}
	return runtimeVersion, nil
}

func configuredPanelPort() int {
	port, err := strconv.Atoi(strings.TrimSpace(app.ONE_CONFIG.System.Port))
	if err != nil || port < 1 || port > 65535 {
		return 8089
	}
	return port
}

// SwitchServiceActionTask stops the active owner of a runtime group, starts
// the requested component, and restores the previous owners when the target
// action fails. Legacy or unmanaged units are never stopped automatically.
func (installer *Installer) SwitchServiceActionTask(
	ctx context.Context,
	component string,
	version string,
	action string,
	logPath string,
	observer script.ExecutionObserver,
) (string, error) {
	return installer.SwitchServiceActionTaskWithPackage(ctx, component, version, action, nil, logPath, observer)
}

// SwitchServiceActionTaskWithPackage pins the target component action while
// previous runtime owners continue to use their own installed packages.
func (installer *Installer) SwitchServiceActionTaskWithPackage(
	ctx context.Context,
	component string,
	version string,
	action string,
	pin *scriptregistry.PackagePin,
	logPath string,
	observer script.ExecutionObserver,
) (string, error) {
	definition, err := ResolveServiceComponent(app.DB(), component)
	if err != nil {
		return "", err
	}
	if definition.RuntimeGroup == webServerRuntimeGroup {
		owners := ActiveRuntimeGroupOwners(ctx, definition.RuntimeGroup, definition.Component)
		if len(owners) > 0 {
			return "", fmt.Errorf("WEB_SERVER_CONFLICT: %s is already active; stop it explicitly before starting %s", owners[0].ServiceName, definition.Component)
		}
	}
	if definition.RuntimeGroup == "" || (action != "start" && action != "restart") {
		return installer.ServiceActionTaskWithPackage(ctx, component, version, action, pin, logPath, observer)
	}
	owners := ActiveRuntimeGroupOwners(ctx, definition.RuntimeGroup, definition.Component)
	if len(owners) == 0 {
		return installer.ServiceActionTaskWithPackage(ctx, component, version, action, pin, logPath, observer)
	}

	type stoppedOwner struct {
		component string
		version   string
	}
	stopped := make([]stoppedOwner, 0, len(owners))
	restore := func() error {
		var restoreErr error
		for index := len(stopped) - 1; index >= 0; index-- {
			owner := stopped[index]
			if _, err := installer.ServiceActionTask(ctx, owner.component, owner.version, "start", logPath, observer); err != nil && restoreErr == nil {
				restoreErr = err
			}
		}
		return restoreErr
	}
	for _, owner := range owners {
		if owner.Component == "legacy-web" {
			return "", fmt.Errorf("runtime group owner %s is unmanaged; migrate nginx.service before switching", owner.ServiceName)
		}
		var row models.Software
		if err := app.DB().Where("installed = ? AND component = ?", true, owner.Component).
			Order("install_time DESC, id DESC").First(&row).Error; err != nil {
			return "", fmt.Errorf("runtime group owner %s is not managed by Panel: %w", owner.ServiceName, err)
		}
		ownerVersion := strings.TrimSpace(row.InstallVersion)
		if ownerVersion == "" {
			ownerVersion = strings.TrimSpace(row.Version)
		}
		if ownerVersion == "" {
			return "", fmt.Errorf("runtime group owner %s has no installed version", owner.Component)
		}
		if _, err := installer.ServiceActionTask(ctx, owner.Component, ownerVersion, "stop", logPath, observer); err != nil {
			_ = restore()
			return "", fmt.Errorf("stop runtime group owner %s: %w", owner.Component, err)
		}
		stopped = append(stopped, stoppedOwner{component: owner.Component, version: ownerVersion})
	}
	if _, err := installer.ServiceActionTaskWithPackage(ctx, component, version, action, pin, logPath, observer); err != nil {
		restoreErr := restore()
		if restoreErr != nil {
			return "", fmt.Errorf("start %s failed: %w; restore previous runtime owner failed: %v", component, err, restoreErr)
		}
		return "", fmt.Errorf("start %s failed; previous runtime owner restored: %w", component, err)
	}
	return "", nil
}

func (installer *Installer) getUninstallScript(
	ctx context.Context,
	params *input.RemoveParams,
) (*script.ScriptInfo, *input.InstallParams, error) {
	if params == nil {
		return nil, nil, errors.New("uninstall parameters are required")
	}
	if info, installParams, handled, err := legacyUninstallScript(ctx, params); handled || err != nil {
		return info, installParams, err
	}
	if err := legacyoneinstack.ProtectMutationVersion(app.DB(), params.Name, params.Version); err != nil {
		return nil, nil, err
	}
	componentName, softwareKey, err := componentForRemove(params.Name)
	if err != nil {
		return nil, nil, err
	}
	if softwareKey == "php" {
		row, readErr := InstalledRuntime(app.DB(), softwareKey, params.Version, nil)
		if readErr != nil {
			return nil, nil, readErr
		}
		params.Version = strings.TrimSpace(row.InstallVersion)
		if params.Version == "" {
			params.Version = strings.TrimSpace(row.Version)
		}
	}
	registry, err := scriptregistry.New(app.ONE_CONFIG.ScriptCenter)
	if err != nil {
		return nil, nil, err
	}
	var componentPackage scriptregistry.Package
	if params.ResolvedPackage != nil {
		componentPackage, err = registry.ResolveFixed(componentName, params.Version, *params.ResolvedPackage)
		if err == nil {
			_, err = componentPackage.Action("uninstall")
		}
	} else {
		componentPackage, err = registry.ResolveInstalledUninstall(ctx, componentName, params.Version)
	}
	if err != nil {
		return nil, nil, fmt.Errorf("resolve %s uninstall package: %w", componentName, err)
	}
	scriptInfo, err := scriptInfoFromPackage(componentPackage, "uninstall", params.Version)
	if err != nil {
		return nil, nil, err
	}
	if err := requireMigratedRedisPackage(scriptInfo.Name, scriptInfo.PackageVersion); err != nil {
		return nil, nil, err
	}
	installParameters := persistedUninstallParameters(softwareKey, params)
	installParams := &input.InstallParams{
		Key:        softwareKey,
		Version:    params.Version,
		Parameters: installParameters,
	}
	if strings.TrimSpace(params.DataPolicy) != "" {
		if installParams.Parameters == nil {
			installParams.Parameters = make(map[string]string)
		}
		installParams.Parameters["data-policy"] = strings.TrimSpace(params.DataPolicy)
	}
	if params.ConfirmDataDeletion {
		if installParams.Parameters == nil {
			installParams.Parameters = make(map[string]string)
		}
		installParams.Parameters["delete-data-confirm"] = "true"
	}
	installer.setScriptParams(scriptInfo, installParams)
	if params.TaskID != "" {
		scriptInfo.Params["ONEINSTACK_TASK_ID"] = params.TaskID
	}
	return scriptInfo, installParams, nil
}

func persistedUninstallParameters(softwareKey string, params *input.RemoveParams) map[string]string {
	result := make(map[string]string)
	if app.DB() != nil {
		var row models.Software
		var readErr error
		if softwareKey == "php" {
			row, readErr = InstalledRuntime(app.DB(), softwareKey, params.Version, nil)
		} else {
			readErr = app.DB().Where("`key` = ? AND installed = ?", softwareKey, true).Order("install_time DESC, id DESC").First(&row).Error
		}
		if readErr == nil {
			if softwareKey == "php" {
				result["parallel-runtime"] = "false"
			}
			var persisted map[string]string
			if strings.TrimSpace(row.RuntimeParamsJSON) != "" &&
				json.Unmarshal([]byte(row.RuntimeParamsJSON), &persisted) == nil {
				for key, value := range persisted {
					result[key] = value
				}
			}
		}
	}
	provided := map[string]string{}
	if params != nil {
		provided = normalizeInstallParameterAliases(params.Parameters)
	}
	for key, value := range provided {
		// Runtime paths come from the Panel's installed-state record. Request
		// parameters may supply them only for historical rows without such a
		// record; policy and confirmation are always request-controlled.
		if key == "data-policy" || key == "delete-data-confirm" {
			result[key] = value
			continue
		}
		if _, exists := result[key]; !exists {
			result[key] = value
		}
	}
	return result
}

// getInstallScript 获取安装脚本
func (installer *Installer) getInstallScript(ctx context.Context, params *input.InstallParams, actionName string) (*script.ScriptInfo, error) {
	return installer.getInstallScriptWithMode(ctx, params, actionName, false)
}

func (installer *Installer) getInstallScriptForPreview(ctx context.Context, params *input.InstallParams, actionName string) (*script.ScriptInfo, error) {
	return installer.getInstallScriptWithMode(ctx, params, actionName, true)
}

func (installer *Installer) getInstallScriptWithMode(ctx context.Context, params *input.InstallParams, actionName string, preview bool) (*script.ScriptInfo, error) {
	if params != nil && (actionName == "install" || actionName == "upgrade") {
		if err := ValidateInstallationSecurity(params.Key, params.Version); err != nil {
			return nil, err
		}
	}
	if params == nil {
		return nil, &InstallParameterError{Field: "install", Message: "installation parameters are required"}
	}
	if err := ValidateManagedMySQLVersion(app.DB(), params.Key, params.Version); err != nil {
		return nil, err
	}
	var componentName string
	var legacyScriptName string
	var catalogManaged bool
	var catalogChannel string
	if app.DB() != nil {
		catalogKeys := []string{params.Key}
		if strings.EqualFold(strings.TrimSpace(params.Key), "mysql") {
			catalogKeys = append(catalogKeys, "db")
		}
		if strings.EqualFold(strings.TrimSpace(params.Key), "nginx") {
			catalogKeys = append(catalogKeys, "webserver")
		}
		var catalogRow models.Software
		if err := app.DB().
			Where("`key` IN ? AND version = ? AND component <> ''", catalogKeys, params.Version).
			First(&catalogRow).Error; err == nil {
			componentName = strings.ToLower(strings.TrimSpace(catalogRow.Component))
			catalogManaged = catalogRow.CatalogManaged
			catalogChannel = strings.ToLower(strings.TrimSpace(catalogRow.CatalogChannel))
		} else {
			var candidates []models.Software
			// Resolve a custom version through the published component version
			// line. The component package remains responsible for official-source
			// validation and artifact verification.
			if err := app.DB().
				Where("`key` IN ? AND catalog_managed = ? AND version_line <> '' AND component <> ''", catalogKeys, true).
				Order("catalog_visible DESC, version_order ASC, id ASC").
				Find(&candidates).Error; err == nil {
				for _, candidate := range candidates {
					if !scriptregistry.SupportsSoftwareVersion([]string{candidate.VersionLine}, params.Version) {
						continue
					}
					componentName = strings.ToLower(strings.TrimSpace(candidate.Component))
					catalogManaged = candidate.CatalogManaged
					catalogChannel = strings.ToLower(strings.TrimSpace(candidate.CatalogChannel))
					break
				}
			}
		}
	}

	switch strings.ToLower(strings.TrimSpace(params.Key)) {
	case "webserver", "nginx":
		if componentName == "" {
			componentName = "nginx"
		}
		legacyScriptName = "nginx"
	case "apache":
		if componentName == "" {
			componentName = "apache"
		}
	case "tengine":
		if componentName == "" {
			componentName = "tengine"
		}
	case "db", "mysql":
		if componentName == "" {
			componentName = "mysql"
		}
		switch params.Version {
		case "5.5":
			legacyScriptName = "mysql55"
		case "5.7":
			legacyScriptName = "mysql57"
		case "8.0":
			legacyScriptName = "mysql80"
		default:
			if componentName == "" {
				return nil, fmt.Errorf("unsupported MySQL version: %s", params.Version)
			}
		}
	case "redis":
		if componentName == "" {
			componentName = "redis"
		}
		legacyScriptName = "redis"
	case "php":
		if componentName == "" {
			componentName = "php"
		}
		legacyScriptName = "php"
	case "java":
		if componentName == "" {
			componentName = "java"
		}
		switch params.Version {
		case "11":
			legacyScriptName = "openjdk11"
		case "17":
			legacyScriptName = "openjdk17"
		case "18":
			legacyScriptName = "openjdk18"
		default:
			if componentName == "" {
				return nil, fmt.Errorf("unsupported Java version: %s", params.Version)
			}
		}
	case "openresty":
		if componentName == "" {
			componentName = "openresty"
		}
	case "caddy":
		if componentName == "" {
			componentName = "caddy"
		}
	case "phpmyadmin":
		if componentName == "" {
			componentName = "phpmyadmin"
		}
		legacyScriptName = "phpmyadmin"
	case "firewalld":
		if componentName == "" {
			componentName = "firewalld"
		}
	default:
		if componentName == "" {
			return nil, fmt.Errorf("unsupported software: %s", params.Key)
		}
	}

	registry, registryErr := scriptregistry.New(app.ONE_CONFIG.ScriptCenter)
	if registryErr == nil {
		installMode := strings.ToLower(strings.TrimSpace(params.InstallMode))
		if installMode == "" {
			installMode = "center"
		}
		if installMode != "center" && installMode != "offline" {
			return nil, fmt.Errorf("invalid software install mode: %s", installMode)
		}
		if installMode == "offline" {
			if params.ResolvedPackage == nil || !strings.EqualFold(strings.TrimSpace(params.ResolvedPackage.PackageSource), "offline") {
				return nil, errors.New("offline installation requires a validated local package")
			}
			if expected := "sha256:" + strings.TrimSpace(params.ResolvedPackage.PackageSHA256); strings.TrimSpace(params.OfflinePackageID) != expected {
				return nil, errors.New("offline package identity does not match the validated bundle")
			}
		}
		if installMode == "center" && params.ResolvedPackage != nil && strings.EqualFold(strings.TrimSpace(params.ResolvedPackage.PackageSource), "offline") {
			return nil, errors.New("offline package cannot be used by a Center installation")
		}
		if params.ResolvedPackage != nil {
			fixedPackage, fixedErr := registry.ResolveFixedContext(ctx, componentName, params.Version, *params.ResolvedPackage)
			if fixedErr != nil {
				return nil, fmt.Errorf("resolve fixed %s %s package: %w", componentName, actionName, fixedErr)
			}
			if installMode == "offline" && filepath.Clean(strings.TrimSpace(params.OfflinePackagePath)) != filepath.Clean(fixedPackage.Root) {
				return nil, errors.New("offline package path does not match the validated bundle")
			}
			if actionName == "upgrade" && fixedPackage.Manifest.Actions.Upgrade == "" {
				actionName = "install"
			}
			return scriptInfoFromPackage(fixedPackage, actionName, params.Version)
		}
		var componentPackage scriptregistry.Package
		var resolveErr error
		if preview && strings.EqualFold(componentName, "minio") {
			componentPackage, resolveErr = registry.ResolvePreviewChannel(ctx, componentName, params.Version, catalogChannel)
		} else {
			componentPackage, resolveErr = registry.ResolveChannel(ctx, componentName, params.Version, catalogChannel)
		}
		if resolveErr == nil {
			if actionName == "upgrade" && componentPackage.Manifest.Actions.Upgrade == "" {
				actionName = "install"
			}
			return scriptInfoFromPackage(componentPackage, actionName, params.Version)
		}
		registryErr = resolveErr

	}

	if strings.EqualFold(params.Key, "php") {
		return nil, fmt.Errorf("resolve exact PHP security release: %w", registryErr)
	}

	// A Center catalog entry is a promise that the matching signed component
	// package exists. Falling back to a legacy installer here can install a
	// different runtime version while the database records the requested
	// catalog version, leaving every subsequent lifecycle action unresolvable.
	if catalogManaged {
		return nil, fmt.Errorf(
			"resolve %s %s package: %w",
			componentName,
			actionName,
			registryErr,
		)
	}
	if _, bundledOnly := bundledOnlySoftwareKeys[strings.ToLower(strings.TrimSpace(params.Key))]; bundledOnly {
		return nil, fmt.Errorf(
			"resolve %s %s package: %v",
			componentName,
			actionName,
			registryErr,
		)
	}
	if legacyScriptName == "" {
		return nil, fmt.Errorf("resolve %s installer: %v", componentName, registryErr)
	}
	legacyScript, fileErr := installer.scriptManager.GetScript(script.ScriptTypeInstall, legacyScriptName)
	if fileErr == nil {
		legacyScript.Source = "legacy-file"
		return legacyScript, nil
	}
	if content, exists := bundledLegacyScript(legacyScriptName); exists {
		return &script.ScriptInfo{
			Name:       legacyScriptName,
			Type:       script.ScriptTypeInstall,
			Content:    content,
			Params:     make(map[string]string),
			Source:     "legacy-embedded",
			ActionName: "install",
		}, nil
	}
	return nil, fmt.Errorf("resolve %s installer: %v; legacy fallback: %w", componentName, registryErr, fileErr)
}

func scriptInfoFromPackage(componentPackage scriptregistry.Package, actionName string, requestedSoftwareVersion ...string) (*script.ScriptInfo, error) {
	actionPath, err := componentPackage.Action(actionName)
	if err != nil {
		return nil, err
	}
	manifest := componentPackage.Manifest
	result := &script.ScriptInfo{
		Name:           manifest.Component.ID,
		Type:           script.ScriptType(actionName),
		Path:           actionPath,
		WorkingDir:     componentPackage.Root,
		Source:         componentPackage.Source,
		PackageVersion: manifest.Component.Version,
		Params:         make(map[string]string),
		ActionName:     actionName,
		Timeouts: map[string]time.Duration{
			"precheck":      time.Duration(manifest.Timeouts.Precheck) * time.Second,
			"install":       time.Duration(manifest.Timeouts.Install) * time.Second,
			"configure":     time.Duration(manifest.Timeouts.Configure) * time.Second,
			"verify":        time.Duration(manifest.Timeouts.Verify) * time.Second,
			"upgrade":       time.Duration(manifest.Timeouts.Upgrade) * time.Second,
			"rollback":      time.Duration(manifest.Timeouts.Rollback) * time.Second,
			"uninstall":     time.Duration(manifest.Timeouts.Uninstall) * time.Second,
			"status":        time.Duration(manifest.Timeouts.Status) * time.Second,
			"start":         time.Duration(manifest.Timeouts.Start) * time.Second,
			"stop":          time.Duration(manifest.Timeouts.Stop) * time.Second,
			"restart":       time.Duration(manifest.Timeouts.Restart) * time.Second,
			"reload":        time.Duration(manifest.Timeouts.Reload) * time.Second,
			"configGet":     time.Duration(manifest.Timeouts.ConfigGet) * time.Second,
			"configApply":   time.Duration(manifest.Timeouts.ConfigApply) * time.Second,
			"credentialGet": time.Duration(manifest.Timeouts.CredentialGet) * time.Second,
		},
	}
	softwareVersion := ""
	if len(requestedSoftwareVersion) > 0 {
		softwareVersion = strings.TrimSpace(requestedSoftwareVersion[0])
	}
	if softwareVersion == "" && len(manifest.Component.SoftwareVersions) == 1 {
		softwareVersion = strings.TrimSpace(manifest.Component.SoftwareVersions[0])
	}
	if actionName == "install" || actionName == "upgrade" {
		if err := validateTomcatInstallationPackage(manifest.Component.ID, manifest.Component.Version); err != nil {
			return nil, err
		}
		if err := validateOpenRestyInstallationPackage(manifest.Component.ID, manifest.Component.Version); err != nil {
			return nil, err
		}
		if err := validateTengineInstallationPackage(manifest.Component.ID, manifest.Component.Version); err != nil {
			return nil, err
		}
		if err := validateCaddyInstallationPackage(manifest.Component.ID, manifest.Component.Version); err != nil {
			return nil, err
		}
		if !clamavPackageQualified(manifest) {
			return nil, &ClamAVSecurityUpdateError{Version: manifest.Component.Version}
		}
		if err := validateNginxInstallationPackage(manifest.Component.ID, manifest.Component.Version); err != nil {
			return nil, err
		}
		if err := validateMySQLInstallationPackage(manifest.Component.ID, manifest.Component.Version); err != nil {
			return nil, err
		}
		if err := ValidateInstallationSecurity(manifest.Component.ID, softwareVersion); err != nil {
			return nil, err
		}
		if err := validateMongoDBInstallationPackage(manifest.Component.ID, manifest.Component.Version); err != nil {
			return nil, err
		}
		if !dockerPackageHasSecuritySource(manifest, softwareVersion) {
			return nil, &DockerSecurityUpdateError{Component: manifest.Component.ID, Version: softwareVersion}
		}
	}
	if manifest.Component.ID == "php" && (actionName == "install" || actionName == "upgrade") {
		pinnedSource := false
		if manifest.Sources != nil {
			for _, source := range manifest.Sources.Releases {
				if source.SoftwareVersion == softwareVersion && source.BuildID != "" && source.SHA256 != "" {
					pinnedSource = true
					break
				}
			}
		}
		if !pinnedSource {
			return nil, errors.New("PACKAGE_RESOLVE_FAILED: PHP security upgrade requires a pinned exact-release source; legacy version-line packages are not accepted")
		}
	}
	if metadata := componentPackage.Metadata; metadata.SHA256 != "" && softwareVersion != "" {
		result.PackagePin = &scriptregistry.PackagePin{
			Component:            manifest.Component.ID,
			SoftwareVersion:      softwareVersion,
			Channel:              manifest.Component.Channel,
			ResolvedVersion:      manifest.Component.Version,
			PackageSource:        componentPackage.Source,
			PackageURL:           metadata.DownloadURL,
			PackageSHA256:        metadata.SHA256,
			Signature:            metadata.Signature,
			KeyID:                metadata.KeyID,
			PublisherFingerprint: metadata.PublisherFingerprint,
			TargetOS:             metadata.TargetOS,
			TargetOSVersion:      metadata.TargetOSVersion,
			TargetArch:           metadata.TargetArch,
			ReleaseRevision:      metadata.ReleaseRevision,
		}
	}
	// Keep the lifecycle action available to every component action, including
	// precheck. The same precheck script may run before install and upgrade.
	result.Params["ONEINSTACK_ACTION"] = actionName
	for _, parameter := range manifest.Parameters {
		envName := strings.TrimSpace(parameter.Env)
		if envName == "" {
			envName = strings.ToUpper(strings.NewReplacer("-", "_", ".", "_").Replace(parameter.Name))
		}
		result.ParameterSpecs = append(result.ParameterSpecs, script.ParameterSpec{
			Name:     parameter.Name,
			Env:      envName,
			Type:     parameter.Type,
			Required: parameter.Required,
			Secret:   parameter.Secret,
			Purge:    parameter.Purge,
			Default:  parameter.Default,
		})
		if parameter.Default != "" {
			result.Params[envName] = parameter.Default
		}
	}
	if actionName != "uninstall" && !IsServiceAction(actionName) &&
		actionName != "status" && actionName != "configGet" &&
		actionName != "configApply" {
		result.PrecheckPath = optionalActionPath(componentPackage.Root, manifest.Actions.Precheck)
		result.ConfigurePath = optionalActionPath(componentPackage.Root, manifest.Actions.Configure)
		result.VerifyPath = optionalActionPath(componentPackage.Root, manifest.Actions.Verify)
		result.RollbackPath = optionalActionPath(componentPackage.Root, manifest.Actions.Rollback)
	}
	return result, nil
}

type serviceInstallParams struct {
	key        string
	version    string
	parameters map[string]string
}

func (params *serviceInstallParams) input() *input.InstallParams {
	return &input.InstallParams{
		Key:        params.key,
		Version:    params.version,
		Parameters: cloneInstallParameterMap(params.parameters),
	}
}

func cloneInstallParameterMap(values map[string]string) map[string]string {
	if len(values) == 0 {
		return nil
	}
	result := make(map[string]string, len(values))
	for key, value := range values {
		result[key] = value
	}
	return result
}

func installedServiceInstallParams(key, component, version string) *input.InstallParams {
	params := (&serviceInstallParams{key: key, version: version}).input()
	if app.DB() == nil {
		return params
	}
	var row models.Software
	if key == "php" && version != "" {
		var err error
		row, err = InstalledRuntime(app.DB(), key, version, nil)
		if err != nil {
			params.Parameters = map[string]string{componentstate.PHPRuntimeErrorParameter: "PHP_RUNTIME_STATE_INVALID: cannot select the installed PHP runtime"}
			return params
		}
	} else {
		query := app.DB().Where("installed = ?", true)
		if strings.TrimSpace(key) != "" {
			query = query.Where("(`key` = ? OR component = ?)", key, component)
		}
		if err := query.Order("id DESC").First(&row).Error; err != nil {
			return params
		}
	}
	if strings.TrimSpace(params.Version) == "" {
		params.Version = strings.TrimSpace(row.InstallVersion)
		if params.Version == "" {
			params.Version = strings.TrimSpace(row.Version)
		}
	}
	params.Port = strings.TrimSpace(row.HttpPort)
	if strings.TrimSpace(row.RuntimeParamsJSON) == "" {
		return params
	}
	var runtime map[string]string
	if err := json.Unmarshal([]byte(row.RuntimeParamsJSON), &runtime); err != nil {
		if key == "php" {
			params.Parameters = map[string]string{componentstate.PHPRuntimeErrorParameter: "PHP_RUNTIME_STATE_INVALID: installed PHP runtime parameters are invalid"}
		}
		return params
	}
	params.Parameters = runtime
	if params.Port == "" {
		params.Port = installParameterValue(runtime, "port", "mysql-port", "mysqlPort", "mariadb-port", "mariadbPort", "redis-port", "redisPort", "mongodb-port", "mongodbPort")
	}
	if strings.EqualFold(strings.TrimSpace(component), "redis") {
		params.Username = installParameterValue(runtime, "username", "redis-username", "redisUsername")
	}
	if strings.EqualFold(strings.TrimSpace(component), "mongodb") {
		params.Username = installParameterValue(runtime, "username", "mongodb-admin-username", "mongodbAdminUsername")
	}
	return params
}

func optionalActionPath(root, relative string) string {
	if strings.TrimSpace(relative) == "" {
		return ""
	}
	return filepath.Join(root, filepath.FromSlash(relative))
}

func bundledLegacyScript(name string) (string, bool) {
	scripts := map[string]string{
		"mysql55":    mysql55,
		"mysql57":    mysql57,
		"mysql80":    mysql80,
		"redis":      redis,
		"nginx":      nginx,
		"php":        php,
		"phpmyadmin": phpmyadmin,
		"openjdk11":  openJDK11,
		"openjdk17":  openJDK17,
		"openjdk18":  openJDK18,
		"openresty":  openresty,
	}
	content, exists := scripts[name]
	return content, exists
}

func componentForRemove(value string) (component string, softwareKey string, err error) {
	normalized := strings.ToLower(strings.TrimSpace(value))
	if app.DB() != nil {
		var catalogRow models.Software
		result := app.DB().
			Where("(`key` = ? OR component = ?) AND component <> ''", normalized, normalized).
			Order("installed DESC, catalog_managed DESC, id DESC").
			First(&catalogRow)
		if result.Error == nil {
			return strings.ToLower(strings.TrimSpace(catalogRow.Component)), catalogRow.Key, nil
		}
	}
	switch normalized {
	case "nginx", "webserver":
		return "nginx", "webserver", nil
	case "openresty":
		return "openresty", "openresty", nil
	case "tengine":
		return "tengine", "tengine", nil
	case "caddy":
		return "caddy", "caddy", nil
	case "apache":
		return "apache", "apache", nil
	case "mysql", "db":
		return "mysql", "db", nil
	case "redis":
		return "redis", "redis", nil
	case "mongodb":
		return "mongodb", "mongodb", nil
	case "php":
		return "php", "php", nil
	case "firewalld":
		return "firewalld", "firewalld", nil
	case "docker":
		return "docker", "docker", nil
	case "docker-compose":
		return "docker-compose", "docker-compose", nil
	default:
		return "", "", fmt.Errorf("unsupported software for uninstall: %s", value)
	}
}

// setScriptParams 设置脚本参数
func (installer *Installer) setScriptParams(scriptInfo *script.ScriptInfo, params *input.InstallParams) {
	scriptInfo.Version = params.Version
	scriptVersion := strings.TrimSpace(scriptInfo.ScriptSoftwareVersion)
	if scriptVersion == "" {
		scriptVersion = params.Version
	}
	parameterEnvName := func(parameter script.ParameterSpec) string {
		if value := strings.TrimSpace(parameter.Env); value != "" {
			return value
		}
		return strings.ToUpper(strings.NewReplacer("-", "_", ".", "_").Replace(strings.TrimSpace(parameter.Name)))
	}
	primaryPortParameter := ""
	for _, parameter := range scriptInfo.ParameterSpecs {
		if strings.EqualFold(strings.TrimSpace(parameter.Type), "port") {
			primaryPortParameter = strings.NewReplacer("-", "_", ".", "_").Replace(strings.ToLower(strings.TrimSpace(parameter.Name)))
			break
		}
	}
	markExplicit := func(parameterName string) {
		if params.ExplicitParameters != nil {
			explicit := false
			for name, value := range params.ExplicitParameters {
				parameterNameCompact := compactInstallParameterName(parameterName)
				nameCompact := compactInstallParameterName(name)
				if value && (nameCompact == parameterNameCompact ||
					(nameCompact == "port" && strings.HasSuffix(parameterNameCompact, "port"))) {
					explicit = true
					break
				}
			}
			if !explicit {
				return
			}
		}
		name := strings.ToUpper(strings.NewReplacer("-", "_", ".", "_").Replace(strings.TrimSpace(parameterName)))
		if name != "" {
			scriptInfo.Params["ONEINSTACK_PARAMETER_"+name+"_EXPLICIT"] = "true"
		}
	}

	// 根据不同软件设置不同参数
	switch params.Key {
	case "db", "mysql":
		if params.Pwd != "" {
			scriptInfo.Params["MYSQL_PASSWORD"] = params.Pwd
			markExplicit("mysql-password")
		}
		if params.Port != "" {
			scriptInfo.Params["MYSQL_PORT"] = params.Port
			markExplicit("mysql-port")
		}
	case "redis":
		if params.Port != "" {
			scriptInfo.Params["REDIS_PORT"] = params.Port
		}
		if params.Username != "" {
			scriptInfo.Params["REDIS_USERNAME"] = params.Username
			markExplicit("REDIS_USERNAME")
		}
		if params.Pwd != "" {
			scriptInfo.Params["REDIS_PASSWORD"] = params.Pwd
			markExplicit("REDIS_PASSWORD")
		}
	case "mongodb":
		if params.Port != "" {
			scriptInfo.Params["MONGODB_PORT"] = params.Port
			markExplicit("mongodb-port")
		}
		if params.Username != "" {
			scriptInfo.Params["MONGODB_ADMIN_USERNAME"] = params.Username
			markExplicit("mongodb-admin-username")
		}
		if params.Pwd != "" {
			scriptInfo.Params["MONGODB_ADMIN_PASSWORD"] = params.Pwd
			markExplicit("mongodb-admin-password")
		}
	case "apache":
		if params.Port != "" {
			scriptInfo.Params["PORT"] = params.Port
			markExplicit("port")
		}
	case "php":
		scriptInfo.Params["PHP_VERSION"] = scriptVersion
	case "java":
		scriptInfo.Params["JAVA_VERSION"] = params.Version
	case "firewalld":
		scriptInfo.Params["PANEL_PORT"] = strconv.Itoa(configuredPanelPort())
	}

	// Center can publish new database components without adding a hard-coded
	// software key to Panel. Map the generic password field to the package's
	// declared secret password parameter so MariaDB, Percona, PostgreSQL, and
	// MongoDB packages use the same safe installation pipeline as MySQL.
	if params.Pwd != "" {
		for _, parameter := range scriptInfo.ParameterSpecs {
			if !parameter.Secret || parameter.Type != "password" {
				continue
			}
			name := strings.ToUpper(strings.NewReplacer("-", "_", ".", "_").Replace(strings.TrimSpace(parameter.Name)))
			if name != "PASSWORD" && !strings.HasSuffix(name, "_PASSWORD") {
				continue
			}
			envName := parameterEnvName(parameter)
			if _, exists := scriptInfo.Params[envName]; !exists {
				scriptInfo.Params[envName] = params.Pwd
			}
		}
	}
	if params.Port != "" {
		for _, parameter := range scriptInfo.ParameterSpecs {
			if strings.EqualFold(strings.TrimSpace(parameter.Type), "port") {
				scriptInfo.Params[parameterEnvName(parameter)] = params.Port
				markExplicit(parameter.Name)
				break
			}
		}
	}
	if params.Username != "" && !strings.EqualFold(strings.TrimSpace(params.Key), "mongodb") &&
		(!isManagedMySQLProtocolInstallKey(params.Key) || params.Username != "root") {
		for _, parameter := range scriptInfo.ParameterSpecs {
			name := strings.ToUpper(strings.NewReplacer("-", "_", ".", "_").Replace(strings.TrimSpace(parameter.Name)))
			if name == "RUN_USER" || name == "USERNAME" || name == "USER" {
				scriptInfo.Params[parameterEnvName(parameter)] = params.Username
				markExplicit(parameter.Name)
				break
			}
		}
	}
	// Component-specific install fields are accepted only when declared by the
	// resolved signed manifest. This supports new Center components without
	// hard-coding their parameter names while preventing arbitrary environment
	// variable injection.
	componentKey := strings.ToLower(strings.TrimSpace(params.Key))
	for _, parameter := range scriptInfo.ParameterSpecs {
		if serverOwnedInstallParameterForComponent(componentKey, parameter.Name) {
			continue
		}
		for key, value := range params.Parameters {
			if parameter.Type != "password" {
				value = strings.TrimSpace(value)
			}
			parameterKey := strings.NewReplacer("-", "_", ".", "_").Replace(strings.ToLower(key))
			manifestKey := strings.NewReplacer("-", "_", ".", "_").Replace(strings.ToLower(parameter.Name))
			parameterKeyCompact := strings.ReplaceAll(parameterKey, "_", "")
			manifestKeyCompact := strings.ReplaceAll(manifestKey, "_", "")
			aliasMatch := parameterKey == "port" && manifestKey == primaryPortParameter
			if (parameterKey == manifestKey || parameterKeyCompact == manifestKeyCompact || aliasMatch) && value != "" {
				// firewalld uses panel-port=0 as the form-level sentinel for
				// "use the Panel's configured listener". The manifest exposes
				// the resolved value as a real port, so do not overwrite the
				// derived configuredPanelPort() value with the invalid sentinel.
				if params.Key == "firewalld" && manifestKey == "panel_port" && value == "0" {
					continue
				}
				scriptInfo.Params[parameterEnvName(parameter)] = value
				markExplicit(parameter.Name)
				break
			}
		}
	}
	if componentKey == "php" {
		applyPHPInstanceParameters(scriptInfo, params)
	}

	if isManagedMySQLInstallKey(componentKey) {
		// Older signed MySQL packages default both recovery switches to true.
		// A missing form field must never authorize a root password change.
		for name, env := range map[string]string{
			"reset-existing-root-password":         "RESET_EXISTING_ROOT_PASSWORD",
			"reset-existing-root-password-confirm": "RESET_EXISTING_ROOT_PASSWORD_CONFIRM",
		} {
			if !explicitMySQLRootResetParameter(params.ExplicitParameters, name) ||
				installParameterValue(params.Parameters, name) == "" {
				scriptInfo.Params[env] = "false"
			}
		}
	}

	// 通用参数
	scriptInfo.Params["SOFTWARE_VERSION"] = scriptVersion
	installMode := strings.ToLower(strings.TrimSpace(params.InstallMode))
	if installMode == "" {
		installMode = "center"
	}
	if strings.EqualFold(strings.TrimSpace(params.Key), "fail2ban") {
		scriptInfo.Params["FAIL2BAN_INSTALL_MODE"] = installMode
		if installMode == "offline" {
			offlinePath := strings.TrimSpace(params.OfflinePackagePath)
			if offlinePath == "" {
				offlinePath = scriptInfo.WorkingDir
			}
			scriptInfo.Params["FAIL2BAN_OFFLINE_PACKAGE_PATH"] = offlinePath
		}
	}
	if _, closedLoop := closedLoopPackageComponent(componentKey); closedLoop ||
		declaresManagedPackageTransport(scriptInfo.ParameterSpecs) ||
		componentKey == "docker" || componentKey == "docker-compose" || componentKey == "phpmyadmin" || componentKey == "redis" {
		// Installation mode and offline root are server-owned values. They are
		// injected only after the signed package has been fixed by Panel.
		scriptInfo.Params["ONEINSTACK_INSTALL_MODE"] = installMode
		componentState := ""
		if scriptInfo.ActionName == "uninstall" {
			componentState = installParameterValue(
				params.Parameters,
				"component-state-dir",
				"ONEINSTACK_COMPONENT_STATE",
			)
		}
		if componentState == "" {
			componentState = strings.TrimSpace(os.Getenv("ONEINSTACK_COMPONENT_STATE"))
		}
		if componentState == "" {
			componentState = "/var/lib/oneinstack/components"
		}
		scriptInfo.Params["ONEINSTACK_COMPONENT_STATE"] = filepath.Clean(componentState)
		// Legacy manifests can declare this alias with a default. Keep it equal
		// to the trusted state root so it cannot shadow the server-owned value.
		if _, declared := scriptInfo.Params["COMPONENT_STATE_DIR"]; declared {
			scriptInfo.Params["COMPONENT_STATE_DIR"] = filepath.Clean(componentState)
		}
		if installMode == "offline" {
			offlinePath := strings.TrimSpace(params.OfflinePackagePath)
			if offlinePath == "" {
				offlinePath = scriptInfo.WorkingDir
			}
			scriptInfo.Params["ONEINSTACK_OFFLINE_PACKAGE_PATH"] = offlinePath
			scriptInfo.Params["ONEINSTACK_OFFLINE_BUNDLE_ID"] = strings.TrimSpace(params.OfflinePackageID)
			if params.ResolvedPackage != nil {
				scriptInfo.Params["ONEINSTACK_OFFLINE_BUNDLE_DIGEST"] = strings.TrimSpace(params.ResolvedPackage.PackageSHA256)
			}
		}
	}
	if strings.EqualFold(strings.TrimSpace(params.Key), "apache") || strings.EqualFold(strings.TrimSpace(params.Key), "tengine") || strings.EqualFold(strings.TrimSpace(params.Key), "openresty") || strings.EqualFold(strings.TrimSpace(params.Key), "caddy") {
		vhostRoot := strings.TrimSpace(app.ONE_CONFIG.System.WebVhostRoot)
		if vhostRoot == "" {
			vhostRoot = "/usr/local/one/vhost"
		}
		vhostRoot = filepath.Clean(vhostRoot)
		scriptInfo.Params["WEB_VHOST_ROOT"] = vhostRoot
		scriptInfo.Params["ONEINSTACK_PARAMETER_WEB_VHOST_ROOT_EXPLICIT"] = "true"
	}
	if scriptInfo.ActionName == "uninstall" {
		if dataPolicy := installParameterValue(params.Parameters, "data-policy"); dataPolicy != "" {
			scriptInfo.Params["UNINSTALL_DATA_POLICY"] = dataPolicy
			if isManagedMySQLInstallKey(componentKey) {
				scriptInfo.Params["DATA_POLICY"] = dataPolicy
			}
		}
		if confirmation := installParameterValue(params.Parameters, "delete-data-confirm"); confirmation != "" {
			scriptInfo.Params["UNINSTALL_CONFIRM_DATA_DELETION"] = confirmation
			if isManagedMySQLInstallKey(componentKey) {
				scriptInfo.Params["DELETE_DATA_CONFIRM"] = confirmation
			}
		}
	}
}

// ListAvailableScripts 列出可用的脚本
func (installer *Installer) ListAvailableScripts(scriptType script.ScriptType) ([]string, error) {
	return installer.scriptManager.ListScripts(scriptType)
}

// CleanupOldFiles 清理旧文件
func (installer *Installer) CleanupOldFiles() error {
	// 清理1小时前的临时文件
	return installer.scriptManager.CleanupTempFiles(1 * 60 * 60 * 1000000000) // 1 hour in nanoseconds
}
