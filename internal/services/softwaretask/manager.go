package softwaretask

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"oneinstack/internal/models"
	"oneinstack/internal/services/artifactcleanup"
	"oneinstack/internal/services/componentstate"
	"oneinstack/internal/services/legacyoneinstack"
	safeservice "oneinstack/internal/services/safe"
	"oneinstack/internal/services/script"
	"oneinstack/internal/services/scriptregistry"
	softwareService "oneinstack/internal/services/software"
	"oneinstack/utils"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

const (
	defaultQueueSize  = 128
	defaultWorkerSize = 2
)

type InstallRequest struct {
	// Only trusted orchestration supplies a digest; public request structs do not expose it.
	IdempotencyKey        string
	TaskID                string
	Operation             string
	Key                   string
	Version               string
	Port                  string
	Username              string
	DatabaseUsername      string
	Password              string
	GeneratedSecret       bool
	Parameters            map[string]string
	ExplicitParameters    map[string]bool
	Revision              string
	PreviousConfiguration map[string]string
	Configuration         map[string]string
	RestoreFromID         string
	SwitchRequested       bool
	Confirmation          string
	VersionLine           string
	ResolvedPackage       *scriptregistry.PackagePin
	// InstallMode and OfflinePackageID are populated only by trusted Panel
	// installation entry points. They are not part of the generic parameter
	// map and never enter the public task response.
	InstallMode        string
	OfflinePackageID   string
	OfflinePackagePath string
}

var (
	ErrTaskSecretConsumed    = errors.New("TASK_SECRET_CONSUMED")
	ErrTaskSecretUnavailable = errors.New("TASK_SECRET_UNAVAILABLE")
	errRuntimeGroupBusy      = errors.New("runtime group operation lock conflict")
)

type RuntimeDependencyBusyError struct {
	OwnerService string
	Reason       string
}

func (e *RuntimeDependencyBusyError) Error() string {
	if e.Reason != "" {
		return e.Reason
	}
	return fmt.Sprintf(
		"RUNTIME_DEPENDENCY_BUSY: PHP-FPM is required by active Web server %s; stopping it would make PHP sites return 502",
		strings.TrimSpace(e.OwnerService),
	)
}

type Executor func(
	ctx context.Context,
	request InstallRequest,
	logPath string,
	reporter *Reporter,
) error

// InstallValidator validates an installation request before it is persisted
// and queued. It is intentionally separate from Executor so validation errors
// are returned to the caller instead of becoming asynchronous task failures.
type InstallValidator func(context.Context, InstallRequest) error

type RecoveryInspection struct {
	Status  string
	Message string
}

type RecoveryInspector func(context.Context, *models.SoftwareTask) RecoveryInspection

type RuntimeGroupOwner struct {
	Component   string
	ServiceName string
}

// InstallExclusivityError identifies an installed component that blocks a
// mutually exclusive installation. Preview and task submission share the
// same database check; the task path must still recheck after preview.
type InstallExclusivityError struct {
	Component          string
	InstalledComponent string
	InstalledName      string
}

func (e *InstallExclusivityError) Error() string {
	conflict := strings.TrimSpace(e.InstalledName)
	if conflict == "" {
		conflict = e.InstalledComponent
	}
	return fmt.Sprintf("cannot install %s while %s is installed; uninstall the conflicting component first", e.Component, conflict)
}

type queuedTask struct {
	taskID  string
	request InstallRequest
}

type Manager struct {
	db        *gorm.DB
	logDir    string
	executor  Executor
	validator InstallValidator
	inspector RecoveryInspector
	queue     chan queuedTask

	startOnce sync.Once
	startErr  error
	submitMu  sync.Mutex
	cancelMu  sync.Mutex
	cancels   map[string]context.CancelFunc

	subscribeMu sync.Mutex
	subscribers map[string]map[chan struct{}]struct{}
	eventLocks  sync.Map
	lifecycleMu sync.Mutex
	runWG       sync.WaitGroup
	stopping    atomic.Bool
}

// SetRecoveryInspector configures a read-only component health probe used
// before interrupted tasks are finalized during Panel startup.
func (m *Manager) SetRecoveryInspector(inspector RecoveryInspector) {
	m.inspector = inspector
}

func NewManager(db *gorm.DB, logDir string, executor Executor) *Manager {
	return &Manager{
		db:          db,
		logDir:      filepath.Clean(logDir),
		executor:    executor,
		queue:       make(chan queuedTask, defaultQueueSize),
		cancels:     make(map[string]context.CancelFunc),
		subscribers: make(map[string]map[chan struct{}]struct{}),
	}
}

// SetInstallValidator configures the pre-queue installation validator.
func (m *Manager) SetInstallValidator(validator InstallValidator) {
	if m == nil {
		return
	}
	m.validator = validator
}

func (m *Manager) Start() error {
	m.startOnce.Do(func() {
		if m.db == nil {
			m.startErr = errors.New("software task database is not initialized")
			return
		}
		if m.executor == nil {
			m.startErr = errors.New("software task executor is not configured")
			return
		}
		if m.logDir == "." || m.logDir == string(filepath.Separator) {
			m.startErr = errors.New("software task log directory is invalid")
			return
		}
		if err := os.MkdirAll(m.logDir, 0750); err != nil {
			m.startErr = fmt.Errorf("create software task log directory: %w", err)
			return
		}
		// Keep the runtime lock usable for standalone managers as well as the
		// application-wide migration path. This also makes Panel restart
		// recovery safe when the manager is initialized before the main DB
		// migration completes.
		if err := m.db.AutoMigrate(&models.RuntimeGroupOperationLock{}); err != nil {
			m.startErr = fmt.Errorf("migrate runtime group task locks: %w", err)
			return
		}
		if err := m.reconcileInterruptedTasks(); err != nil {
			m.startErr = err
			return
		}
		for i := 0; i < defaultWorkerSize; i++ {
			go m.worker()
		}
	})
	return m.startErr
}

func (m *Manager) Submit(request InstallRequest, requestedBy int64) (*models.SoftwareTask, error) {
	request.Operation = "install"
	return m.submit(request, requestedBy)
}

func (m *Manager) SubmitNginxMigration(revision, version string, pin *scriptregistry.PackagePin, requestedBy int64) (*models.SoftwareTask, error) {
	if err := softwareService.ValidateNginxMigrationRevision(context.Background(), revision); err != nil {
		return nil, err
	}
	return m.submit(InstallRequest{Operation: "nginx_migrate", Key: "webserver", Version: version, Revision: revision, ResolvedPackage: pin, InstallMode: "center"}, requestedBy)
}

func (m *Manager) SubmitTengineMigration(revision, version string, pin *scriptregistry.PackagePin, requestedBy int64) (*models.SoftwareTask, error) {
	if err := softwareService.ValidateTengineMigrationPackage(version, pin); err != nil {
		return nil, err
	}
	return m.submit(InstallRequest{Operation: "tengine_migrate", Key: "tengine", Version: version, Revision: revision, ResolvedPackage: pin, InstallMode: "center"}, requestedBy)
}

func (m *Manager) SubmitWebServerSwitch(target, revision, version string, pin *scriptregistry.PackagePin, requestedBy int64) (*models.SoftwareTask, error) {
	key := target
	if target == "nginx" {
		key = "webserver"
	}
	if (target != "nginx" && target != "tengine") || len(revision) != 64 || strings.TrimSpace(version) == "" ||
		(pin != nil && (pin.Component != target || pin.SoftwareVersion != version || !softwareService.SupportsWebSwitchStandby(pin))) {
		return nil, errors.New("WEB_SWITCH_UNAVAILABLE: Web 切换需要已确认的目标和运行配置版本")
	}
	return m.submit(InstallRequest{Operation: "web_switch", Key: key, Version: version, Revision: revision, ResolvedPackage: pin, InstallMode: "center"}, requestedBy)
}

func (m *Manager) SubmitRedisMigration(revision, version string, pin *scriptregistry.PackagePin, requestedBy int64) (*models.SoftwareTask, error) {
	return m.submit(InstallRequest{Operation: "redis_migrate", Key: "redis", Version: version, Revision: revision, ResolvedPackage: pin}, requestedBy)
}

// RecordPreviewFailure persists a failure that happened while resolving an
// installation package during the synchronous preview step. It deliberately
// stores only the same safe fields used by the durable task reporter; no
// secrets, package URLs, or log paths are retained.
func (m *Manager) RecordPreviewFailure(
	request InstallRequest,
	requestedBy int64,
	failurePhase string,
	errorCode string,
	errorMessage string,
) (*models.SoftwareTask, error) {
	if m == nil || m.db == nil {
		return nil, errors.New("software task database is not initialized")
	}
	request.Key = strings.ToLower(strings.TrimSpace(request.Key))
	request.Version = strings.TrimSpace(request.Version)
	if request.Key == "" || request.Version == "" {
		return nil, errors.New("software key and version are required")
	}
	if requestedBy <= 0 {
		return nil, errors.New("authenticated user is required")
	}

	component := request.Key
	if resolved, err := m.componentForKey(request.Key); err == nil {
		if resolved = strings.ToLower(strings.TrimSpace(resolved)); resolved != "" {
			component = resolved
		}
	}
	failurePhase = sanitizeRecoveryValue(failurePhase, 32, "resolving")
	errorCode = strings.ToUpper(sanitizeRecoveryValue(errorCode, 64, "PACKAGE_RESOLVE_FAILED"))
	errorMessage = sanitizeErrorMessage(strings.TrimSpace(errorMessage))
	if errorMessage == "" {
		errorMessage = "无法解析当前主机适用的组件安装包"
	}

	now := time.Now()
	taskID := uuid.NewString()
	task := &models.SoftwareTask{
		ID:               taskID,
		Operation:        "install",
		Component:        component,
		SoftwareKey:      request.Key,
		RequestedVersion: request.Version,
		VersionLine:      request.VersionLine,
		InstallMode:      request.InstallMode,
		ParametersJSON:   safeTaskParametersJSON(request),
		Status:           models.SoftwareTaskStatusFailed,
		Phase:            models.SoftwareTaskStatusFailed,
		Progress:         0,
		Message:          errorMessage,
		ErrorCode:        errorCode,
		ErrorMessage:     errorMessage,
		FailurePhase:     failurePhase,
		RollbackStatus:   models.SoftwareTaskRollbackNotRequired,
		RequestedBy:      requestedBy,
		EventSeq:         1,
		StartedAt:        &now,
		FinishedAt:       &now,
		CreatedAt:        now,
		UpdatedAt:        now,
	}
	event := &models.SoftwareTaskEvent{
		TaskID:    task.ID,
		Seq:       1,
		Type:      "terminal",
		Level:     "error",
		Status:    models.SoftwareTaskStatusFailed,
		Phase:     models.SoftwareTaskStatusFailed,
		Progress:  0,
		Code:      errorCode,
		Message:   errorMessage,
		CreatedAt: now,
	}
	if err := m.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(task).Error; err != nil {
			return err
		}
		return tx.Create(event).Error
	}); err != nil {
		return nil, fmt.Errorf("record software preview failure: %w", err)
	}
	return task, nil
}

func (m *Manager) SubmitUninstall(name, version string, requestedBy int64) (*models.SoftwareTask, error) {
	return m.SubmitUninstallWithParameters(name, version, nil, requestedBy)
}

func (m *Manager) SubmitUninstallWithParameters(name, version string, parameters map[string]string, requestedBy int64) (*models.SoftwareTask, error) {
	return m.SubmitUninstallWithResolvedPackage(name, version, parameters, nil, requestedBy)
}

func (m *Manager) SubmitUninstallWithResolvedPackage(
	name string,
	version string,
	parameters map[string]string,
	pin *scriptregistry.PackagePin,
	requestedBy int64,
) (*models.SoftwareTask, error) {
	key, err := m.softwareKeyForUninstall(name)
	if err != nil {
		return nil, err
	}
	if key == "php" {
		if err := m.phpRuntimeDependency(context.Background(), version); err != nil {
			return nil, err
		}
	}
	return m.submit(InstallRequest{
		Operation:       "uninstall",
		Key:             key,
		Version:         version,
		Parameters:      parameters,
		ResolvedPackage: pin,
	}, requestedBy)
}

func (m *Manager) SubmitServiceAction(
	component string,
	action string,
	requestedBy int64,
) (*models.SoftwareTask, error) {
	return m.SubmitServiceActionWithConfirmation(component, action, false, "", requestedBy)
}

func (m *Manager) SubmitServiceActionWithSwitch(
	component string,
	action string,
	switchRequested bool,
	requestedBy int64,
) (*models.SoftwareTask, error) {
	return m.SubmitServiceActionWithConfirmation(component, action, switchRequested, "", requestedBy)
}

func (m *Manager) SubmitServiceActionWithConfirmation(
	component string,
	action string,
	switchRequested bool,
	confirmation string,
	requestedBy int64,
	versions ...string,
) (*models.SoftwareTask, error) {
	version := ""
	if len(versions) > 0 {
		version = strings.TrimSpace(versions[0])
	}
	return m.submitServiceAction(component, action, switchRequested, confirmation, nil, requestedBy, version)
}

func (m *Manager) SubmitServiceActionWithResolvedPackage(
	component string,
	action string,
	switchRequested bool,
	confirmation string,
	pin *scriptregistry.PackagePin,
	requestedBy int64,
	idempotencyKey ...string,
) (*models.SoftwareTask, error) {
	version := ""
	if pin != nil {
		version = pin.SoftwareVersion
	}
	return m.submitServiceAction(component, action, switchRequested, confirmation, pin, requestedBy, version, idempotencyKey...)
}

func (m *Manager) submitServiceAction(component, action string, switchRequested bool, confirmation string,
	pin *scriptregistry.PackagePin, requestedBy int64, version string, idempotencyKey ...string,
) (*models.SoftwareTask, error) {
	key, err := m.softwareKeyForService(component)
	if err != nil {
		return nil, err
	}
	action = strings.ToLower(strings.TrimSpace(action))
	if !isServiceOperation(action) {
		return nil, fmt.Errorf("unsupported service action: %s", action)
	}
	resolvedComponent, err := m.componentForKey(key)
	if err != nil {
		return nil, err
	}
	if resolvedComponent == "php" && action == "stop" {
		if err := m.phpRuntimeDependency(context.Background(), version); err != nil {
			return nil, err
		}
	}
	return m.submit(InstallRequest{
		IdempotencyKey:  firstIdempotencyKey(idempotencyKey),
		Operation:       action,
		Version:         version,
		Key:             key,
		SwitchRequested: switchRequested,
		Confirmation:    strings.TrimSpace(confirmation),
		ResolvedPackage: pin,
	}, requestedBy)
}

func (m *Manager) SubmitConfiguration(
	component string,
	revision string,
	previousValues map[string]string,
	values map[string]string,
	restoreFromID string,
	requestedBy int64,
) (*models.SoftwareTask, error) {
	return m.SubmitConfigurationWithConfirmation(component, revision, previousValues, values, restoreFromID, "", requestedBy)
}

func (m *Manager) SubmitConfigurationWithConfirmation(
	component string,
	revision string,
	previousValues map[string]string,
	values map[string]string,
	restoreFromID string,
	confirmation string,
	requestedBy int64,
	versions ...string,
) (*models.SoftwareTask, error) {
	key, err := m.softwareKeyForService(component)
	if err != nil {
		return nil, err
	}
	if strings.EqualFold(strings.TrimSpace(component), "firewalld") &&
		strings.TrimSpace(confirmation) != safeservice.DisableConfirmation {
		return nil, fmt.Errorf("FIREWALL_CONFIRMATION_REQUIRED: firewalld 配置变更需要输入确认文本 %s", safeservice.DisableConfirmation)
	}
	version := ""
	if len(versions) > 0 {
		version = strings.TrimSpace(versions[0])
	}
	return m.submit(InstallRequest{
		Operation:             "configure",
		Version:               version,
		Key:                   key,
		Confirmation:          strings.TrimSpace(confirmation),
		Revision:              strings.TrimSpace(revision),
		PreviousConfiguration: cloneConfigurationValues(previousValues),
		Configuration:         cloneConfigurationValues(values),
		RestoreFromID:         strings.TrimSpace(restoreFromID),
	}, requestedBy)
}

func (m *Manager) submit(request InstallRequest, requestedBy int64) (*models.SoftwareTask, error) {
	if err := m.Start(); err != nil {
		return nil, err
	}
	if m.stopping.Load() {
		return nil, errors.New("software task manager is stopping")
	}
	if task, err := m.findIdempotentTask(request, requestedBy); task != nil || err != nil {
		return task, err
	}
	request.Key = strings.TrimSpace(request.Key)
	request.Operation = strings.ToLower(strings.TrimSpace(request.Operation))
	if request.Operation == "" {
		request.Operation = "install"
	}
	migration := request.Operation == "redis_migrate" || request.Operation == "nginx_migrate" || request.Operation == "tengine_migrate" || request.Operation == "web_switch"
	request.Version = strings.TrimSpace(request.Version)
	request.Port = strings.TrimSpace(request.Port)
	request.Username = strings.TrimSpace(request.Username)
	request.DatabaseUsername = strings.TrimSpace(request.DatabaseUsername)
	request.Parameters = normalizeTaskInstallParameters(request.Parameters)
	if request.Operation == "install" || request.Operation == "upgrade" {
		if err := artifactcleanup.EnsureHighDemandSpace(request.Key); err != nil {
			return nil, err
		}
	}
	if request.Operation == "install" {
		request.InstallMode = strings.ToLower(strings.TrimSpace(request.InstallMode))
		if request.InstallMode == "" {
			request.InstallMode = "center"
		}
		if request.InstallMode != "center" && request.InstallMode != "offline" {
			return nil, errors.New("invalid software install mode")
		}
		request.OfflinePackageID = strings.TrimSpace(request.OfflinePackageID)
		request.OfflinePackagePath = strings.TrimSpace(request.OfflinePackagePath)
		if request.InstallMode == "offline" && request.OfflinePackageID == "" {
			return nil, errors.New("offline package identity is required")
		}
		if request.InstallMode == "offline" {
			if request.OfflinePackagePath == "" || !filepath.IsAbs(request.OfflinePackagePath) || filepath.Clean(request.OfflinePackagePath) != request.OfflinePackagePath {
				return nil, errors.New("offline package path is invalid")
			}
		}
		if request.InstallMode == "center" {
			request.OfflinePackageID = ""
		}
	}
	if request.Version == "" {
		request.Version = taskInstallParameterValue(request.Parameters, "software-version")
	}
	if request.Operation == "install" && strings.EqualFold(request.Key, "php") {
		resolved, resolveErr := softwareService.ResolvePHPVersionLine(m.db, request.Version)
		if resolveErr != nil {
			return nil, resolveErr
		}
		request.Version = resolved
		if request.Version == "" {
			return nil, errors.New("VERSION_UNSUPPORTED: PHP version line cannot be resolved")
		}
	}
	if request.Operation == "install" || request.Operation == "upgrade" {
		if err := softwareService.ValidateInstallationSecurity(request.Key, request.Version); err != nil {
			return nil, err
		}
	}
	if request.Operation != "install" && request.Operation != "uninstall" && request.Operation != "adopt" && !migration &&
		!isRuntimeOperation(request.Operation) {
		return nil, fmt.Errorf("unsupported software task operation: %s", request.Operation)
	}
	if request.Operation == "configure" {
		if err := validateConfigurationTaskPayload(request.Revision, request.Configuration); err != nil {
			return nil, err
		}
		if err := validateConfigurationTaskPayload(request.Revision, request.PreviousConfiguration); err != nil {
			return nil, fmt.Errorf("previous configuration is invalid: %w", err)
		}
		if !sameConfigurationKeys(request.PreviousConfiguration, request.Configuration) {
			return nil, errors.New("previous and target configuration fields must match")
		}
		if request.RestoreFromID != "" {
			if _, err := uuid.Parse(request.RestoreFromID); err != nil {
				return nil, errors.New("restore source ID is invalid")
			}
		}
	} else if (request.Revision != "" && !migration) ||
		len(request.PreviousConfiguration) != 0 ||
		len(request.Configuration) != 0 ||
		request.RestoreFromID != "" {
		return nil, errors.New("configuration payload is only valid for configure tasks")
	}
	if request.Operation == "uninstall" {
		if err := validateUninstallParameters(request.Parameters); err != nil {
			return nil, err
		}
	}
	if request.Key == "" {
		return nil, errors.New("software key and version are required")
	}
	if request.Operation == "adopt" && request.Key != legacyoneinstack.TaskComponent {
		return nil, errors.New("invalid adoption target")
	}
	if request.Operation == "nginx_migrate" && (request.Key != "webserver" || len(request.Revision) != 64 || request.ResolvedPackage == nil || request.ResolvedPackage.Component != "nginx") {
		return nil, errors.New("Nginx migration requires an inspected source and a pinned Nginx package")
	}
	if request.Operation == "tengine_migrate" {
		if request.Key != "tengine" || len(request.Revision) != 64 {
			return nil, errors.New("Tengine migration requires a confirmed source revision")
		}
		if err := softwareService.ValidateTengineMigrationPackage(request.Version, request.ResolvedPackage); err != nil {
			return nil, err
		}
	}
	if request.Operation == "redis_migrate" && (request.Key != "redis" || len(request.Revision) != 64 || request.ResolvedPackage == nil) {
		return nil, errors.New("Redis migration requires a confirmed revision and a pinned package")
	}
	if request.Operation != "adopt" && !migration && !isServiceOperation(request.Operation) {
		var protectionErr error
		if request.Operation == "install" {
			protectionErr = legacyoneinstack.ProtectInstallation(m.db, request.Key, request.Version, request.Parameters)
		} else if request.Operation == "uninstall" {
			plan, err := softwareService.PlanAdoptedUninstall(context.Background(), m.db, request.Key, request.Version, uninstallDataPolicy(request.Parameters))
			protectionErr = err
			if plan != nil && (request.Parameters["external-revision"] == "" || request.Parameters["external-revision"] != plan.Revision) {
				protectionErr = errors.New("CONFIG_REVISION_CONFLICT: 接管组件卸载需要重新预览并确认")
			}
		} else {
			protectionErr = legacyoneinstack.ProtectMutationVersion(m.db, request.Key, request.Version)
		}
		if protectionErr != nil {
			return nil, protectionErr
		}
	}
	if requestedBy <= 0 {
		return nil, errors.New("authenticated user is required")
	}
	component, err := m.componentForKey(request.Key)
	if err != nil {
		return nil, err
	}
	if request.VersionLine == "" {
		var catalogRow models.Software
		if result := m.db.Where("`key` = ? AND version = ?", request.Key, request.Version).Order("catalog_managed DESC, id DESC").First(&catalogRow); result.Error == nil {
			request.VersionLine = strings.TrimSpace(catalogRow.VersionLine)
		}
	}
	runtimeGroup := m.runtimeGroupForComponent(component)
	if request.SwitchRequested {
		if row, err := legacyoneinstack.Installed(m.db, request.Key); err != nil {
			return nil, err
		} else if row != nil {
			return nil, errors.New("SWITCH_UNSUPPORTED: 原有 OneinStack 服务不自动切换到其他组件")
		}
	}
	if request.SwitchRequested && runtimeGroup == "" {
		return nil, errors.New("SWITCH_UNSUPPORTED: component does not belong to a runtime group")
	}
	if request.SwitchRequested && request.Operation != "start" && request.Operation != "restart" {
		return nil, errors.New("SWITCH_UNSUPPORTED: switch is only valid for start or restart")
	}
	if isRuntimeOperation(request.Operation) && runtimeGroup != "" &&
		(request.Operation == "start" || request.Operation == "restart") && !request.SwitchRequested {
		owners := m.activeRuntimeGroupOwners(context.Background(), runtimeGroup, component)
		if len(owners) > 0 {
			return nil, fmt.Errorf("RUNTIME_GROUP_BUSY: %s is already active", owners[0].ServiceName)
		}
	}
	if request.Operation == "install" {
		if err := m.validateCatalogInstall(request.Key, request.Version); err != nil {
			return nil, err
		}
		if err := m.validateExclusiveWebServerInstall(component); err != nil {
			return nil, err
		}
		if err := m.validateExclusiveDatabaseInstall(component); err != nil {
			return nil, err
		}
		if m.validator != nil {
			if err := m.validator(context.Background(), request); err != nil {
				return nil, err
			}
		}
	}

	m.submitMu.Lock()
	defer m.submitMu.Unlock()
	if task, err := m.findIdempotentTask(request, requestedBy); task != nil || err != nil {
		return task, err
	}

	var active int64
	if err := m.db.Model(&models.SoftwareTask{}).
		Where("component = ? AND status IN ?", component, models.ActiveSoftwareTaskStatuses()).
		Count(&active).Error; err != nil {
		return nil, fmt.Errorf("check active software task: %w", err)
	}
	if active > 0 {
		return nil, fmt.Errorf("component %s already has an active task", component)
	}

	operation := request.Operation
	var installed models.Software
	var installedErr error
	if request.Key == "php" {
		values := request.Parameters
		if request.Operation != "install" && request.Operation != "upgrade" {
			values = nil
		} else if values == nil {
			values = map[string]string{}
		}
		installed, installedErr = softwareService.InstalledRuntime(m.db, request.Key, request.Version, values)
	} else {
		installedErr = m.db.Where("`key` = ? AND installed = ?", request.Key, true).First(&installed).Error
	}
	if installedErr != nil && !errors.Is(installedErr, gorm.ErrRecordNotFound) {
		return nil, fmt.Errorf("check installed software: %w", installedErr)
	}
	if request.Operation == "tengine_migrate" && (installedErr != nil || installed.Origin != legacyoneinstack.Origin || installed.InstallVersion != softwareService.TengineMigrationSourceVersion) {
		return nil, errors.New("Tengine is no longer an adopted 3.1.0 installation")
	}
	if request.Operation == "uninstall" || request.Operation == "redis_migrate" || isRuntimeOperation(request.Operation) {
		if errors.Is(installedErr, gorm.ErrRecordNotFound) {
			return nil, fmt.Errorf("software %s is not installed", component)
		}
		if request.Operation == "redis_migrate" && installed.Origin != legacyoneinstack.Origin {
			return nil, errors.New("Redis is no longer a script-adopted component")
		}
		installedVersion := strings.TrimSpace(installed.InstallVersion)
		if installedVersion == "" {
			installedVersion = strings.TrimSpace(installed.Version)
		}
		if request.Version == "" {
			request.Version = installedVersion
		}
		if isRuntimeOperation(request.Operation) && request.Version == "" {
			return nil, fmt.Errorf("installed %s version is missing", component)
		}
		if installedVersion != "" && request.Version != installedVersion {
			return nil, fmt.Errorf(
				"installed %s version is %s, not %s",
				component,
				installedVersion,
				request.Version,
			)
		}
	} else if request.Operation != "adopt" {
		if request.Version == "" {
			return nil, errors.New("software key and version are required")
		}
		if installedErr == nil {
			installedVersion := strings.TrimSpace(installed.InstallVersion)
			if installedVersion == "" {
				installedVersion = strings.TrimSpace(installed.Version)
			}
			if installedVersion != "" && softwareVersionIsOlder(request.Version, installedVersion) {
				return nil, fmt.Errorf(
					"software %s cannot be downgraded from %s to %s",
					component,
					installedVersion,
					request.Version,
				)
			}
			if !migration {
				operation = "upgrade"
			}
		}
	}

	safeParameterValues := map[string]any{
		"port":             request.Port,
		"username":         request.Username,
		"databaseUsername": request.DatabaseUsername,
		"switch":           request.SwitchRequested,
	}
	if parameters := safeReportedInstallParameters(request.Parameters); len(parameters) > 0 {
		safeParameterValues["installParameters"] = parameters
	}
	if request.Operation == "uninstall" {
		safeParameterValues["dataPolicy"] = uninstallDataPolicy(request.Parameters)
	}
	if request.Operation == "web_switch" {
		safeParameterValues["revision"] = request.Revision
	}
	if request.Operation == "configure" {
		safeParameterValues["revision"] = request.Revision
		safeParameterValues["configuration"] = request.Configuration
		if request.RestoreFromID != "" {
			safeParameterValues["restoreFromId"] = request.RestoreFromID
		}
	}
	safeParameters, err := json.Marshal(safeParameterValues)
	if err != nil {
		return nil, fmt.Errorf("encode software task parameters: %w", err)
	}
	secretCiphertext := ""
	if request.Operation == "install" && request.GeneratedSecret && request.Password != "" {
		secretCiphertext, err = utils.EncryptCredential(
			request.Password,
			utils.CredentialPurposeSoftwareTaskSecret,
		)
		if err != nil {
			return nil, fmt.Errorf("encrypt software task secret: %w", err)
		}
	}
	taskID := uuid.NewString()
	if request.IdempotencyKey != "" {
		taskID = uuid.NewSHA1(uuid.NameSpaceURL, []byte("oneinstack-retest:"+request.IdempotencyKey)).String()
	}
	now := time.Now()
	queuedMessage := "任务已进入" + operationLabel(operation) + "队列"
	task := &models.SoftwareTask{
		ID:                 taskID,
		Operation:          operation,
		Component:          component,
		SwitchRequested:    request.SwitchRequested,
		SoftwareKey:        request.Key,
		RequestedVersion:   request.Version,
		VersionLine:        request.VersionLine,
		Status:             models.SoftwareTaskStatusQueued,
		Phase:              models.SoftwareTaskStatusQueued,
		Progress:           0,
		Message:            queuedMessage,
		RollbackStatus:     models.SoftwareTaskRollbackNotRequired,
		RequestedBy:        requestedBy,
		EventSeq:           1,
		LogPath:            filepath.Join(m.logDir, "task_"+taskID+".log"),
		ParametersJSON:     string(safeParameters),
		InstallMode:        request.InstallMode,
		OfflinePackageID:   request.OfflinePackageID,
		OfflinePackagePath: request.OfflinePackagePath,
		SecretCiphertext:   secretCiphertext,
		CreatedAt:          now,
		UpdatedAt:          now,
	}
	applyPackagePinToTask(task, request.ResolvedPackage)
	if request.Operation == "adopt" {
		task.ReleaseRevision = request.Parameters["source-revision"]
	}
	event := &models.SoftwareTaskEvent{
		TaskID:    task.ID,
		Seq:       1,
		Type:      "snapshot",
		Level:     "info",
		Status:    task.Status,
		Phase:     task.Phase,
		Progress:  task.Progress,
		Code:      "task_queued",
		Message:   task.Message,
		CreatedAt: now,
	}
	var configurationHistory *models.SoftwareConfigurationHistory
	if request.Operation == "configure" {
		beforeJSON, marshalErr := json.Marshal(request.PreviousConfiguration)
		if marshalErr != nil {
			return nil, fmt.Errorf("encode previous component configuration: %w", marshalErr)
		}
		afterJSON, marshalErr := json.Marshal(request.Configuration)
		if marshalErr != nil {
			return nil, fmt.Errorf("encode target component configuration: %w", marshalErr)
		}
		configurationHistory = &models.SoftwareConfigurationHistory{
			ID:              uuid.NewString(),
			TaskID:          task.ID,
			Component:       component,
			SoftwareKey:     request.Key,
			SoftwareVersion: request.Version,
			BaseRevision:    request.Revision,
			BeforeJSON:      string(beforeJSON),
			AfterJSON:       string(afterJSON),
			Status:          models.SoftwareConfigurationStatusPending,
			RestoreFromID:   request.RestoreFromID,
			RequestedBy:     requestedBy,
			CreatedAt:       now,
			UpdatedAt:       now,
		}
		if component == "php" {
			parameters, err := componentstate.ParsePHPRuntimeParameters(installed.RuntimeParamsJSON)
			if err != nil {
				return nil, err
			}
			configurationHistory.RuntimeSlot = componentstate.PHPRuntimeSlot(request.Version, parameters)
			if configurationHistory.RuntimeSlot == "invalid" {
				return nil, errors.New("PHP_RUNTIME_STATE_INVALID: invalid PHP runtime identity")
			}
		}
	}
	if err := m.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(task).Error; err != nil {
			return err
		}
		if err := tx.Create(event).Error; err != nil {
			return err
		}
		if err := advanceCatalogPackageVersion(tx, request); err != nil {
			return err
		}
		if configurationHistory != nil {
			return tx.Create(configurationHistory).Error
		}
		return nil
	}); err != nil {
		return nil, fmt.Errorf("create software task: %w", err)
	}

	select {
	case m.queue <- queuedTask{taskID: taskID, request: request}:
		m.notify(taskID)
		return task, nil
	default:
		reporter := newReporter(m, taskID)
		_ = reporter.finish(
			models.SoftwareTaskStatusFailed,
			"QUEUE_FULL",
			"软件任务队列已满，请稍后重试",
		)
		return nil, errors.New("software task queue is full")
	}
}

// Keep a bounded snapshot of submitted, non-secret choices for failure diagnosis.
// Package defaults may be applied later, so this is not an effective-config dump.
func safeReportedInstallParameters(parameters map[string]string) map[string]string {
	result := make(map[string]string)
	totalBytes := 0
	keys := make([]string, 0, len(parameters))
	for key := range parameters {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		value := parameters[key]
		name := componentstate.NormalizeParameterName(key)
		compact := strings.ReplaceAll(name, "-", "")
		if name == "" || len(name) > 64 || componentstate.IsSensitiveParameter(name) ||
			strings.HasPrefix(compact, "oneinstack") || strings.Contains(compact, "offlinepackage") ||
			strings.Contains(compact, "bundle") ||
			strings.Contains(compact, "key") || strings.Contains(compact, "auth") ||
			strings.Contains(compact, "cookie") || strings.Contains(compact, "session") ||
			strings.Contains(compact, "signature") || strings.Contains(compact, "dsn") ||
			scriptregistry.IsServerOwnedInstallParameterName(name) || len(result) >= 64 {
			continue
		}
		value = strings.TrimSpace(value)
		if value == "" || len(value) > 512 || strings.ContainsAny(value, "\x00\r\n") ||
			strings.Contains(value, "://") || strings.Contains(value, "Bearer ") {
			continue
		}
		if totalBytes+len(name)+len(value) > 8192 {
			continue
		}
		result[name] = value
		totalBytes += len(name) + len(value)
	}
	return result
}

func safeTaskParametersJSON(request InstallRequest) string {
	values := map[string]any{
		"port": request.Port, "username": request.Username,
		"databaseUsername": request.DatabaseUsername, "switch": request.SwitchRequested,
	}
	if parameters := safeReportedInstallParameters(request.Parameters); len(parameters) > 0 {
		values["installParameters"] = parameters
	}
	data, _ := json.Marshal(values)
	return string(data)
}

// advanceCatalogPackageVersion keeps the software list aligned with the
// immutable package selected for an online task. Package publication does not
// change the signed catalog revision, so the periodic catalog snapshot may be
// behind the package resolver for a short time. Never let an older fixed task
// move the cached package version backwards, and never advertise an imported
// offline bundle as the latest Center package.
func advanceCatalogPackageVersion(tx *gorm.DB, request InstallRequest) error {
	if tx == nil || request.ResolvedPackage == nil || request.Operation != "install" {
		return nil
	}
	pin := request.ResolvedPackage
	source := strings.ToLower(strings.TrimSpace(pin.PackageSource))
	if source != "remote" && source != "cache" {
		return nil
	}
	resolvedVersion := strings.TrimSpace(pin.ResolvedVersion)
	if resolvedVersion == "" {
		return nil
	}
	var row models.Software
	result := tx.Where(
		"`key` = ? AND version = ? AND catalog_managed = ?",
		request.Key,
		request.Version,
		true,
	).First(&row)
	if errors.Is(result.Error, gorm.ErrRecordNotFound) {
		return nil
	}
	if result.Error != nil {
		return fmt.Errorf("read software catalog package version: %w", result.Error)
	}
	currentVersion := strings.TrimSpace(row.LatestPackageVersion)
	if currentVersion != "" && scriptregistry.ComparePackageVersions(resolvedVersion, currentVersion) < 0 {
		return nil
	}
	if currentVersion == resolvedVersion {
		return nil
	}
	if err := tx.Model(&models.Software{}).
		Where("id = ?", row.Id).
		Update("latest_package_version", resolvedVersion).Error; err != nil {
		return fmt.Errorf("update software catalog package version: %w", err)
	}
	return nil
}

func softwareVersionIsOlder(requested, installed string) bool {
	requested = strings.TrimSpace(strings.TrimPrefix(requested, "v"))
	installed = strings.TrimSpace(strings.TrimPrefix(installed, "v"))
	if strings.HasSuffix(requested, ".x") {
		prefix := strings.TrimSuffix(requested, ".x")
		prefixParts := strings.Split(prefix, ".")
		installedParts := strings.Split(installed, ".")
		if len(installedParts) >= len(prefixParts) && strings.Join(installedParts[:len(prefixParts)], ".") == prefix {
			return false
		}
	}
	return scriptregistry.ComparePackageVersions(requested, installed) < 0
}

func normalizeTaskInstallParameters(parameters map[string]string) map[string]string {
	if len(parameters) == 0 {
		return parameters
	}
	result := make(map[string]string, len(parameters))
	normalize := func(canonicalKeys bool) {
		for key, value := range parameters {
			trimmedKey := strings.TrimSpace(key)
			canonical := canonicalTaskInstallParameterName(trimmedKey)
			if canonical == "" {
				canonical = trimmedKey
			}
			if canonical == "" || strings.EqualFold(trimmedKey, canonical) != canonicalKeys {
				continue
			}
			value = strings.TrimSpace(value)
			if canonical == "data-policy" && compactTaskParameterName(trimmedKey) == "preservedata" {
				switch strings.ToLower(value) {
				case "true":
					value = "preserve"
				case "false":
					value = "delete"
				}
			}
			result[canonical] = value
		}
	}
	// Persisted component state may contain a legacy manifest alias while the
	// current request supplies the canonical key. Apply aliases first so the
	// explicit canonical request deterministically wins instead of depending on
	// Go's randomized map iteration order.
	normalize(false)
	normalize(true)
	return result
}

func applyPackagePinToTask(task *models.SoftwareTask, pin *scriptregistry.PackagePin) {
	if task == nil || pin == nil {
		return
	}
	task.ResolvedVersion = strings.TrimSpace(pin.ResolvedVersion)
	task.PackageSource = strings.TrimSpace(pin.PackageSource)
	task.PackageURL = strings.TrimSpace(pin.PackageURL)
	task.PackageSHA256 = strings.TrimSpace(pin.PackageSHA256)
	task.PublisherFingerprint = strings.TrimSpace(pin.PublisherFingerprint)
	task.TargetOS = strings.TrimSpace(pin.TargetOS)
	task.TargetOSVersion = strings.TrimSpace(pin.TargetOSVersion)
	task.TargetArch = strings.TrimSpace(pin.TargetArch)
	task.ReleaseRevision = strings.TrimSpace(pin.ReleaseRevision)
}

func taskInstallParameterValue(parameters map[string]string, name string) string {
	target := compactTaskParameterName(name)
	for key, value := range parameters {
		if compactTaskParameterName(key) == target && strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func compactTaskParameterName(value string) string {
	return strings.NewReplacer("-", "", "_", "", ".", "", " ", "").Replace(strings.ToLower(strings.TrimSpace(value)))
}

func canonicalTaskInstallParameterName(value string) string {
	switch compactTaskParameterName(value) {
	case "version", "softwareversion":
		return "software-version"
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
	case "phpmemorylimit":
		return "php-memory-limit"
	case "migrateexternalphp":
		return "migrate-external-php"
	case "migrateexternalconfirm", "migrateexternalphpconfirm":
		return "migrate-external-confirm"
	case "datapolicy", "uninstalldatapolicy", "preservedata":
		return "data-policy"
	case "deletedataconfirm", "confirmdatadeletion", "uninstallconfirmdatadeletion":
		return "delete-data-confirm"
	default:
		return ""
	}
}

// ConsumeTaskSecret returns an automatically generated installation secret at
// most once. The status check, decryption and consume marker are serialized in
// one transaction so concurrent readers cannot receive the same credential.
func (m *Manager) ConsumeTaskSecret(taskID string) (string, error) {
	if m == nil || m.db == nil {
		return "", ErrTaskSecretUnavailable
	}
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return "", gorm.ErrRecordNotFound
	}
	var password string
	err := m.db.Transaction(func(tx *gorm.DB) error {
		var task models.SoftwareTask
		if err := tx.Select("id", "status", "secret_ciphertext", "secret_consumed_at").
			First(&task, "id = ?", taskID).Error; err != nil {
			return err
		}
		if task.Status != models.SoftwareTaskStatusSucceeded || task.SecretCiphertext == "" {
			return ErrTaskSecretUnavailable
		}
		if task.SecretConsumedAt != nil {
			return ErrTaskSecretConsumed
		}
		value, err := utils.DecryptCredential(
			task.SecretCiphertext,
			utils.CredentialPurposeSoftwareTaskSecret,
		)
		if err != nil {
			return ErrTaskSecretUnavailable
		}
		result := tx.Model(&models.SoftwareTask{}).
			Where("id = ? AND status = ? AND secret_ciphertext <> '' AND secret_consumed_at IS NULL",
				taskID, models.SoftwareTaskStatusSucceeded).
			Updates(map[string]any{"secret_consumed_at": time.Now()})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return ErrTaskSecretConsumed
		}
		password = value
		return nil
	})
	return password, err
}

func (m *Manager) clearTaskSecret(taskID string) error {
	if m == nil || m.db == nil || strings.TrimSpace(taskID) == "" {
		return nil
	}
	return m.db.Model(&models.SoftwareTask{}).
		Where("id = ? AND status <> ?", taskID, models.SoftwareTaskStatusSucceeded).
		Updates(map[string]any{"secret_ciphertext": ""}).Error
}

func (m *Manager) worker() {
	for {
		if m.stopping.Load() {
			return
		}
		item := <-m.queue
		m.lifecycleMu.Lock()
		if m.stopping.Load() {
			m.lifecycleMu.Unlock()
			return
		}
		m.runWG.Add(1)
		m.lifecycleMu.Unlock()
		m.run(item)
		m.runWG.Done()
	}
}

func (m *Manager) run(item queuedTask) {
	var task models.SoftwareTask
	if err := m.db.First(&task, "id = ?", item.taskID).Error; err != nil {
		return
	}
	if models.IsSoftwareTaskTerminal(task.Status) {
		return
	}
	if task.CancelRequested {
		m.finishCanceledBeforeExecution(&task)
		return
	}
	// Keep Panel replacement out of the entire task, including ownership/state
	// persistence after script verification and the final task transaction.
	lease, err := script.AcquireComponentLifecycleLease()
	if err != nil {
		reporter := newReporter(m, task.ID)
		code := classifyExecutionErrorCode(err)
		message := safeErrorMessage(err)
		if code == "" {
			fmt.Printf("Acquire component lifecycle lease for software task %s failed: %v\n", task.ID, err)
			code = "TASK_LOCK_FAILED"
			message = "无法获取组件操作保护锁，尚未执行任何系统变更；请检查 Panel 运行目录权限和磁盘空间后重试"
		}
		_ = reporter.finish(models.SoftwareTaskStatusFailed, code, message)
		return
	}
	defer lease.Close()
	if task.Operation == "install" || task.Operation == "upgrade" {
		// ResolvedVersion identifies the component package, not the software release.
		component := task.Component
		if strings.TrimSpace(component) == "" {
			component = task.SoftwareKey
		}
		if err := softwareService.ValidateInstallationSecurity(component, task.RequestedVersion); err != nil {
			reporter := newReporter(m, task.ID)
			code := classifyExecutionErrorCode(err)
			_ = reporter.finish(models.SoftwareTaskStatusFailed, code, safeMessageForErrorCode(code))
			return
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	m.cancelMu.Lock()
	m.cancels[task.ID] = cancel
	m.cancelMu.Unlock()
	if m.stopping.Load() {
		cancel()
	}
	defer func() {
		cancel()
		m.cancelMu.Lock()
		delete(m.cancels, task.ID)
		m.cancelMu.Unlock()
	}()
	if m.isCancelRequested(task.ID) {
		m.finishCanceledBeforeExecution(&task)
		return
	}
	if err := m.acquireComponentLock(&task); err != nil {
		reporter := newReporter(m, task.ID)
		_ = reporter.finish(models.SoftwareTaskStatusFailed, "COMPONENT_BUSY", err.Error())
		return
	}
	defer m.releaseComponentLock(task.Component, task.ID)
	runtimeGroup := m.runtimeGroupForComponent(task.Component)
	if task.Operation == "adopt" && item.request.Parameters["web-runtime-revision"] != "" {
		runtimeGroup = "web-server"
	}
	if runtimeGroup != "" {
		if err := m.acquireRuntimeGroupLock(&task, runtimeGroup); err != nil {
			code := "RUNTIME_GROUP_LOCK_FAILED"
			if errors.Is(err, errRuntimeGroupBusy) {
				code = "RUNTIME_GROUP_BUSY"
			}
			// Keep database diagnostics in the Panel service log, not the API
			// or task events, which must not expose database internals.
			fmt.Printf("Acquire runtime group lock for software task %s failed: %v\n", task.ID, err)
			reporter := newReporter(m, task.ID)
			if finishErr := reporter.finish(models.SoftwareTaskStatusFailed, code, safeMessageForErrorCode(code)); finishErr != nil {
				fmt.Printf("Finalize software task %s after runtime group lock failure failed: %v\n", task.ID, finishErr)
			}
			return
		}
		defer m.releaseRuntimeGroupLock(runtimeGroup, task.ID)
		if (task.Operation == "start" || task.Operation == "restart") && !task.SwitchRequested {
			if owners := m.activeRuntimeGroupOwners(context.Background(), runtimeGroup, task.Component); len(owners) > 0 {
				reporter := newReporter(m, task.ID)
				_ = reporter.finish(models.SoftwareTaskStatusFailed, "RUNTIME_GROUP_BUSY", fmt.Sprintf("%s is already active", owners[0].ServiceName))
				return
			}
		}
	}

	if task.Component == "php" && (task.Operation == "stop" || task.Operation == "uninstall") {
		if err := m.phpRuntimeDependency(ctx, task.RequestedVersion); err != nil {
			_ = newReporter(m, task.ID).finish(models.SoftwareTaskStatusFailed, "RUNTIME_DEPENDENCY_BUSY", err.Error())
			return
		}
	}

	heartbeatDone := make(chan struct{})
	heartbeatStopped := make(chan struct{})
	go func() {
		defer close(heartbeatStopped)
		ticker := time.NewTicker(10 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				m.Touch(task.ID)
			case <-heartbeatDone:
				return
			}
		}
	}()
	var stopHeartbeatOnce sync.Once
	stopHeartbeat := func() {
		stopHeartbeatOnce.Do(func() {
			close(heartbeatDone)
			<-heartbeatStopped
		})
	}
	defer stopHeartbeat()

	reporter := newReporter(m, task.ID)
	resolvingMessage := "正在解析并校验" + operationLabel(task.Operation) + "脚本包"
	if err := reporter.setPhase("resolving", nil, resolvingMessage, "package_resolving"); err != nil {
		if finishErr := reporter.finish(models.SoftwareTaskStatusFailed, "TASK_STATE_UPDATE_FAILED", "无法保存任务启动状态，请重试"); finishErr != nil {
			fmt.Printf("Persist software task %s start failure: %v\n", task.ID, finishErr)
		}
		return
	}
	item.request.TaskID = task.ID
	err = m.executor(ctx, item.request, task.LogPath, reporter)
	// Stop and join the heartbeat writer before persisting the terminal event.
	// Otherwise its periodic UPDATE can contend with the final task transaction
	// and leave a successfully verified task indefinitely at 96%.
	stopHeartbeat()
	if err == nil {
		finalMessage := operationSuccessMessage(task.Operation)
		if task.Operation == "adopt" && item.request.Parameters["web-runtime-revision"] != "" {
			finalMessage = "网站运行时发现与归属修复完成"
			if item.request.Parameters["web-action"] == "log-rotation" {
				finalMessage = "网站日志轮转配置已验证并保存"
			}
		}
		if phaseErr := reporter.setPhase("finalizing", intPointer(0), "正在保存任务状态", "task_finalizing"); phaseErr != nil {
			fmt.Printf("Set software task %s finalizing phase failed: %v\n", task.ID, phaseErr)
		}
		if finishErr := reporter.finish(models.SoftwareTaskStatusSucceeded, "", finalMessage); finishErr != nil {
			fmt.Printf("Finalize software task %s failed after retries: %v\n", task.ID, finishErr)
		}
		return
	}
	if isStateRepairRequired(err) {
		_ = reporter.finishWithRecovery(
			models.SoftwareTaskStatusFailed,
			"STATE_REPAIR_REQUIRED",
			"主机上的组件已完成校验，但 Panel 状态保存失败；未执行普通失败回滚",
			"state_repair_required",
			"请先核对主机运行版本、进程和 socket，再重试 Panel 状态修复；不会重新迁移外部服务",
		)
		return
	}
	if classifyExecutionErrorCode(err) == "RECOVERY_REQUIRED" {
		_ = reporter.finishWithRecovery(models.SoftwareTaskStatusFailed, "RECOVERY_REQUIRED", safeMessageForErrorCode("RECOVERY_REQUIRED"), "recovery_required", "自动恢复未完整完成；请核对任务保留的回滚副本和实际服务状态后继续")
		return
	}
	if errors.Is(err, context.Canceled) || m.isCancelRequested(task.ID) {
		if m.stopping.Load() && !m.isCancelRequested(task.ID) {
			shutdownMessage := "Panel 正在关闭，" + operationLabel(task.Operation) +
				"任务已安全中断；下次启动将重新核验组件状态"
			_ = reporter.finish(
				models.SoftwareTaskStatusInterrupted,
				"PANEL_SHUTDOWN",
				shutdownMessage,
			)
			return
		}
		cancelMessage := operationLabel(task.Operation) + "任务已取消"
		_ = reporter.finish(models.SoftwareTaskStatusCanceled, "ACTION_CANCELED", cancelMessage)
		return
	}
	code := classifyExecutionError(err)
	message := safeErrorMessage(err)
	if task.Component == "php" && (task.Operation == "install" || task.Operation == "upgrade") {
		message += "；PHP 安全升级未完成，原版本可能仍受 GHSA-658j-r8rw-q6mx / CVE-2026-109618 / CVE-2026-109619 影响"
	}
	_ = reporter.finish(models.SoftwareTaskStatusFailed, code, message)
}

func isStateRepairRequired(err error) bool {
	return err != nil && strings.Contains(strings.ToUpper(err.Error()), "STATE_REPAIR_REQUIRED")
}

func (m *Manager) finishCanceledBeforeExecution(task *models.SoftwareTask) {
	if task == nil {
		return
	}
	operation := operationLabel(task.Operation)
	reporter := newReporter(m, task.ID)
	_ = reporter.finish(
		models.SoftwareTaskStatusCanceled,
		"ACTION_CANCELED",
		operation+"任务已取消",
	)
}

// Stop rejects new submissions, cancels running component processes through
// their contexts, and waits for task finalization. Queued tasks remain durable
// and are reconciled as interrupted by the next Panel process.
func (m *Manager) Stop(ctx context.Context) error {
	if m == nil {
		return nil
	}
	m.lifecycleMu.Lock()
	m.stopping.Store(true)
	m.lifecycleMu.Unlock()
	m.cancelMu.Lock()
	cancels := make([]context.CancelFunc, 0, len(m.cancels))
	for _, cancel := range m.cancels {
		cancels = append(cancels, cancel)
	}
	m.cancelMu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
	done := make(chan struct{})
	go func() {
		m.runWG.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (m *Manager) acquireComponentLock(task *models.SoftwareTask) error {
	now := time.Now()
	lock := &models.ComponentOperationLock{
		Component:   task.Component,
		TaskID:      task.ID,
		AcquiredAt:  now,
		HeartbeatAt: now,
	}
	if err := m.db.Create(lock).Error; err != nil {
		return fmt.Errorf("component %s already has an operation in progress", task.Component)
	}
	return nil
}

func (m *Manager) releaseComponentLock(component, taskID string) {
	_ = m.db.
		Where("component = ? AND task_id = ?", component, taskID).
		Delete(&models.ComponentOperationLock{}).Error
}

func (m *Manager) acquireRuntimeGroupLock(task *models.SoftwareTask, runtimeGroup string) error {
	now := time.Now()
	lock := &models.RuntimeGroupOperationLock{
		RuntimeGroup: runtimeGroup,
		TaskID:       task.ID,
		AcquiredAt:   now,
		HeartbeatAt:  now,
	}
	if err := m.db.Create(lock).Error; err != nil {
		// The application does not enable GORM's global TranslateError.
		// Translate only for classification and retain the original cause.
		translated := err
		if translator, ok := m.db.Dialector.(gorm.ErrorTranslator); ok {
			translated = translator.Translate(err)
		}
		if errors.Is(translated, gorm.ErrDuplicatedKey) {
			return fmt.Errorf("runtime group %s: %w: %w", runtimeGroup, errRuntimeGroupBusy, err)
		}
		return fmt.Errorf("acquire runtime group %s operation lock: %w", runtimeGroup, err)
	}
	return nil
}

func (m *Manager) releaseRuntimeGroupLock(runtimeGroup, taskID string) {
	_ = m.db.Where("runtime_group = ? AND task_id = ?", runtimeGroup, taskID).
		Delete(&models.RuntimeGroupOperationLock{}).Error
}

func (m *Manager) isCancelRequested(taskID string) bool {
	var task models.SoftwareTask
	if err := m.db.Select("cancel_requested").First(&task, "id = ?", taskID).Error; err != nil {
		return false
	}
	return task.CancelRequested
}

func (m *Manager) reconcileInterruptedTasks() error {
	var tasks []models.SoftwareTask
	if err := m.db.Where("status IN ?", models.ActiveSoftwareTaskStatuses()).Find(&tasks).Error; err != nil {
		return fmt.Errorf("list interrupted software tasks: %w", err)
	}
	inspections := make(map[string]RecoveryInspection, len(tasks))
	for i := range tasks {
		task := &tasks[i]
		inspection := RecoveryInspection{
			Status:  "unknown",
			Message: "未配置组件状态探测器",
		}
		if m.inspector != nil {
			timeout := 5 * time.Second
			if task.Operation == "web_switch" {
				timeout = 45 * time.Second
			}
			ctx, cancel := context.WithTimeout(context.Background(), timeout)
			inspection = m.inspector(ctx, task)
			cancel()
		}
		inspection.Status = sanitizeRecoveryValue(inspection.Status, 32, "unknown")
		inspection.Message = sanitizeRecoveryValue(inspection.Message, 500, "组件状态未知")
		inspections[task.ID] = inspection
	}

	return m.db.Transaction(func(tx *gorm.DB) error {
		now := time.Now()
		for i := range tasks {
			task := &tasks[i]
			inspection := inspections[task.ID]
			task.EventSeq++
			task.Status = models.SoftwareTaskStatusInterrupted
			task.Phase = models.SoftwareTaskStatusInterrupted
			task.RecoveryStatus = inspection.Status
			task.RecoveryMessage = inspection.Message
			task.Message = "Panel 重启导致任务中断；" + inspection.Message
			task.ErrorCode = "PANEL_RESTARTED"
			task.ErrorMessage = task.Message
			task.FinishedAt = &now
			task.HeartbeatAt = &now
			if err := tx.Save(task).Error; err != nil {
				return err
			}
			event := models.SoftwareTaskEvent{
				TaskID:    task.ID,
				Seq:       task.EventSeq,
				Type:      "terminal",
				Level:     "error",
				Status:    task.Status,
				Phase:     task.Phase,
				Progress:  task.Progress,
				Code:      task.ErrorCode,
				Message:   task.Message,
				CreatedAt: now,
			}
			if err := tx.Create(&event).Error; err != nil {
				return err
			}
			if task.Operation == "configure" {
				if err := tx.Model(&models.SoftwareConfigurationHistory{}).
					Where("task_id = ? AND status = ?", task.ID, models.SoftwareConfigurationStatusPending).
					Updates(map[string]any{
						"status":      models.SoftwareConfigurationStatusInterrupted,
						"finished_at": now,
						"updated_at":  now,
					}).Error; err != nil {
					return err
				}
			}
		}
		if err := tx.Session(&gorm.Session{AllowGlobalUpdate: true}).
			Delete(&models.ComponentOperationLock{}).Error; err != nil {
			return fmt.Errorf("clear stale component task locks: %w", err)
		}
		if err := tx.Session(&gorm.Session{AllowGlobalUpdate: true}).
			Delete(&models.RuntimeGroupOperationLock{}).Error; err != nil {
			return fmt.Errorf("clear stale runtime group task locks: %w", err)
		}
		return nil
	})
}

func sanitizeRecoveryValue(value string, limit int, fallback string) string {
	value = strings.TrimSpace(strings.Map(func(r rune) rune {
		if r < 0x20 && r != '\t' {
			return -1
		}
		return r
	}, value))
	if value == "" {
		return fallback
	}
	runes := []rune(value)
	if len(runes) > limit {
		return string(runes[:limit])
	}
	return value
}

func (m *Manager) componentForKey(key string) (string, error) {
	normalized := strings.ToLower(strings.TrimSpace(key))
	var catalogRow models.Software
	if err := m.db.
		Where("`key` = ? AND component <> ''", normalized).
		Order("installed DESC, catalog_managed DESC, catalog_visible DESC, id DESC").
		First(&catalogRow).Error; err == nil {
		return strings.ToLower(strings.TrimSpace(catalogRow.Component)), nil
	} else if !errors.Is(err, gorm.ErrRecordNotFound) {
		return "", fmt.Errorf("look up software component: %w", err)
	}
	switch normalized {
	case legacyoneinstack.TaskComponent:
		return legacyoneinstack.TaskComponent, nil
	case "webserver":
		return "nginx", nil
	case "db":
		return "mysql", nil
	case "redis", "php", "java", "openresty", "phpmyadmin", "firewalld":
		return strings.ToLower(strings.TrimSpace(key)), nil
	default:
		return "", fmt.Errorf("unsupported software: %s", key)
	}
}

func (m *Manager) softwareKeyForUninstall(value string) (string, error) {
	normalized := strings.ToLower(strings.TrimSpace(value))
	var catalogRow models.Software
	if err := m.db.
		Where("(`key` = ? OR component = ?) AND installed = ?", normalized, normalized, true).
		First(&catalogRow).Error; err == nil {
		return catalogRow.Key, nil
	} else if !errors.Is(err, gorm.ErrRecordNotFound) {
		return "", fmt.Errorf("look up installed software: %w", err)
	}
	switch normalized {
	case "nginx", "webserver":
		return "webserver", nil
	case "openresty", "tengine", "apache", "caddy":
		return normalized, nil
	case "mysql", "db":
		return "db", nil
	case "redis":
		return "redis", nil
	case "php":
		return "php", nil
	case "firewalld":
		return "firewalld", nil
	default:
		return "", fmt.Errorf("unsupported software for uninstall: %s", value)
	}
}

func (m *Manager) validateCatalogInstall(key, version string) error {
	if !m.db.Migrator().HasTable(&models.SoftwareCatalogState{}) {
		return nil
	}
	var state models.SoftwareCatalogState
	if err := m.db.First(&state, 1).Error; errors.Is(err, gorm.ErrRecordNotFound) {
		return nil
	} else if err != nil {
		return fmt.Errorf("read software catalog state: %w", err)
	}
	if strings.TrimSpace(state.Revision) == "" {
		return nil
	}
	if strings.EqualFold(strings.TrimSpace(key), "db") || strings.EqualFold(strings.TrimSpace(key), "mysql") {
		return softwareService.ValidateManagedMySQLVersion(m.db, key, version)
	}
	if strings.EqualFold(strings.TrimSpace(key), "firewalld") {
		// The signed host-repository probe supplies the exact runtime version.
		// Authorize its current Center component anchor here, rather than an old
		// hidden exact-version row. The install validator still rechecks the
		// requested version and fixed package against the host repository.
		var anchor models.Software
		result := m.db.Where("`key` = ? AND catalog_channel = ? AND catalog_managed = ? AND catalog_visible = ?",
			"firewalld", state.Channel, true, true).
			Order("recommended DESC, version_order ASC, id DESC").First(&anchor)
		if errors.Is(result.Error, gorm.ErrRecordNotFound) {
			return fmt.Errorf("software %s is not published by Center", key)
		}
		if result.Error != nil {
			return fmt.Errorf("read Center host-repository policy: %w", result.Error)
		}
		return nil
	}
	var catalogRow models.Software
	result := m.db.Where("`key` = ? AND version = ?", key, version).First(&catalogRow)
	if errors.Is(result.Error, gorm.ErrRecordNotFound) {
		var candidates []models.Software
		// A published version line authorizes the component to resolve the
		// requested official upstream version; an exact catalog row is optional.
		result = m.db.Where(
			"`key` = ? AND catalog_channel = ? AND version_line <> ''",
			key, state.Channel,
		).Order("catalog_visible DESC, version_order ASC, id ASC").Find(&candidates)
		if result.Error != nil {
			return fmt.Errorf("read Center custom-version policy: %w", result.Error)
		}
		if len(candidates) == 0 {
			return fmt.Errorf("software %s %s is not published by Center", key, version)
		}
		matched := false
		for _, candidate := range candidates {
			if !candidate.AllowCustomVersion {
				continue
			}
			if !scriptregistry.SupportsSoftwareVersion([]string{candidate.VersionLine}, version) {
				continue
			}
			catalogRow = candidate
			matched = true
			break
		}
		if !matched {
			versionLines := make([]string, 0, len(candidates))
			for _, candidate := range candidates {
				line := strings.TrimSpace(candidate.VersionLine)
				if line != "" {
					versionLines = append(versionLines, line)
				}
			}
			return fmt.Errorf("software %s version %s is outside the published version lines %s", key, version, strings.Join(versionLines, ", "))
		}
	} else if result.Error != nil {
		return fmt.Errorf("read Center software catalog entry: %w", result.Error)
	}
	if !catalogRow.CatalogManaged || !catalogRow.CatalogVisible {
		return fmt.Errorf("software %s %s has been removed from the Center catalog", key, version)
	}
	if !catalogRow.Installable {
		return fmt.Errorf("software %s %s installation is disabled by Center", key, version)
	}
	return nil
}

func validateUninstallParameters(parameters map[string]string) error {
	policy := uninstallDataPolicy(parameters)
	confirmed := uninstallDataDeletionConfirmed(parameters)
	switch policy {
	case "preserve":
		return nil
	case "delete":
		if !confirmed {
			return errors.New("deleting component data requires confirmDataDeletion=true")
		}
		return nil
	default:
		return errors.New("dataPolicy must be preserve or delete")
	}
}

func uninstallDataPolicy(parameters map[string]string) string {
	policy := "preserve"
	for key, value := range parameters {
		switch strings.ToLower(strings.ReplaceAll(strings.ReplaceAll(strings.TrimSpace(key), "-", "_"), ".", "_")) {
		case "uninstall_data_policy", "data_policy":
			policy = strings.ToLower(strings.TrimSpace(value))
		}
	}
	return policy
}

func uninstallDataDeletionConfirmed(parameters map[string]string) bool {
	for key, value := range parameters {
		switch strings.ToLower(strings.ReplaceAll(strings.ReplaceAll(strings.TrimSpace(key), "-", "_"), ".", "_")) {
		case "uninstall_confirm_data_deletion", "confirm_data_deletion", "delete_data_confirm":
			return strings.EqualFold(strings.TrimSpace(value), "true")
		}
	}
	return false
}

func (m *Manager) validateExclusiveDatabaseInstall(component string) error {
	component = strings.ToLower(strings.TrimSpace(component))
	group := []string{"mysql", "mariadb", "percona"}
	matched := false
	for _, candidate := range group {
		if component == candidate {
			matched = true
			break
		}
	}
	if !matched {
		return nil
	}

	var installed models.Software
	err := m.db.
		Where("installed = ? AND component IN ? AND component <> ?", true, group, component).
		Order("id DESC").
		First(&installed).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("check mutually exclusive database software: %w", err)
	}
	conflict := strings.TrimSpace(installed.Name)
	if conflict == "" {
		conflict = strings.TrimSpace(installed.Component)
	}
	return &InstallExclusivityError{Component: component, InstalledComponent: installed.Component, InstalledName: conflict}
}

// ValidateInstallExclusivity shares task submission's read-only conflict checks
// with previews, before resolving/downloading a package or creating a task.
func ValidateInstallExclusivity(db *gorm.DB, key string) error {
	switch strings.ToLower(strings.TrimSpace(key)) {
	case "webserver", "nginx", "tengine", "openresty", "caddy", "apache", "db", "mysql", "mariadb", "percona":
	default:
		return nil
	}
	if db == nil {
		return errors.New("software task database is not initialized")
	}
	m := &Manager{db: db}
	component, err := m.componentForKey(key)
	if err != nil {
		return err
	}
	if err := m.validateExclusiveWebServerInstall(component); err != nil {
		return err
	}
	return m.validateExclusiveDatabaseInstall(component)
}

func (m *Manager) validateExclusiveWebServerInstall(component string) error {
	component = strings.ToLower(strings.TrimSpace(component))
	group := []string{"nginx", "tengine", "openresty", "caddy", "apache"}
	matched := false
	for _, candidate := range group {
		if component == candidate {
			matched = true
			break
		}
	}
	if !matched {
		return nil
	}

	var installed models.Software
	err := m.db.
		Where("installed = ? AND component IN ? AND component <> ?", true, group, component).
		Order("id DESC").
		First(&installed).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("check mutually exclusive web-server software: %w", err)
	}
	return &InstallExclusivityError{
		Component:          component,
		InstalledComponent: strings.ToLower(strings.TrimSpace(installed.Component)),
		InstalledName:      installed.Name,
	}
}

// ValidateWebServerInstallExclusivity exposes the task submission rule to the
// read-only install preview without starting the task manager or resolving a package.
func ValidateWebServerInstallExclusivity(db *gorm.DB, key string) error {
	switch strings.ToLower(strings.TrimSpace(key)) {
	case "webserver", "nginx", "tengine", "openresty", "caddy", "apache":
	default:
		return nil
	}
	if db == nil {
		return errors.New("software task database is not initialized")
	}
	m := &Manager{db: db}
	component, err := m.componentForKey(key)
	if err != nil {
		return err
	}
	return m.validateExclusiveWebServerInstall(component)
}

func (m *Manager) runtimeGroupForComponent(component string) string {
	component = strings.ToLower(strings.TrimSpace(component))
	var row models.Software
	if m != nil && m.db != nil && m.db.Where("component = ?", component).
		Order("installed DESC, catalog_managed DESC, id DESC").First(&row).Error == nil {
		if group := strings.TrimSpace(row.RuntimeGroup); group != "" {
			return group
		}
	}
	if component == "nginx" || component == "openresty" || component == "tengine" || component == "caddy" || component == "apache" {
		return "web-server"
	}
	if component == "php" {
		return "php-runtime"
	}
	if component == "firewalld" {
		return "firewall"
	}
	return ""
}

func activeRuntimeGroupOwners(ctx context.Context, runtimeGroup, excludeComponent string) []RuntimeGroupOwner {
	var units []RuntimeGroupOwner
	switch strings.TrimSpace(runtimeGroup) {
	case "web-server":
		units = []RuntimeGroupOwner{
			{Component: "nginx", ServiceName: "oneinstack-nginx"},
			{Component: "openresty", ServiceName: "oneinstack-openresty"},
			{Component: "tengine", ServiceName: "oneinstack-tengine"},
			{Component: "caddy", ServiceName: "oneinstack-caddy"},
			{Component: "apache", ServiceName: "oneinstack-httpd"},
			{Component: "legacy-web", ServiceName: "nginx"},
			{Component: "legacy-web", ServiceName: "httpd"},
			{Component: "legacy-web", ServiceName: "apache2"},
			{Component: "legacy-web", ServiceName: "openresty"},
			{Component: "legacy-web", ServiceName: "tengine"},
			{Component: "legacy-web", ServiceName: "caddy"},
		}
	case "firewall":
		units = []RuntimeGroupOwner{
			{Component: "firewalld", ServiceName: "firewalld"},
			{Component: "ufw", ServiceName: "ufw"},
			{Component: "nftables", ServiceName: "nftables"},
			{Component: "iptables", ServiceName: "iptables"},
		}
	default:
		return nil
	}
	result := make([]RuntimeGroupOwner, 0, len(units))
	for _, owner := range units {
		if owner.Component == excludeComponent {
			continue
		}
		command := exec.CommandContext(ctx, "systemctl", "is-active", "--quiet", owner.ServiceName+".service")
		if err := command.Run(); err == nil {
			result = append(result, owner)
		}
	}
	return result
}

func (m *Manager) softwareKeyForService(value string) (string, error) {
	normalized := strings.ToLower(strings.TrimSpace(value))
	var row models.Software
	if m != nil && m.db != nil {
		if err := m.db.Where(
			"installed = ? AND (`key` = ? OR component = ?)",
			true, normalized, normalized,
		).Order("install_time DESC, id DESC").First(&row).Error; err == nil {
			key := strings.ToLower(strings.TrimSpace(row.Key))
			if key != "" {
				return key, nil
			}
		}
		if err := m.db.Where(
			"catalog_managed = ? AND (`key` = ? OR component = ?)",
			true, normalized, normalized,
		).Order("catalog_visible DESC, id DESC").First(&row).Error; err == nil {
			key := strings.ToLower(strings.TrimSpace(row.Key))
			if key != "" {
				return key, nil
			}
		}
	}
	switch normalized {
	case "nginx", "webserver":
		return "webserver", nil
	case "mysql", "db":
		return "db", nil
	case "redis":
		return "redis", nil
	case "php", "php-fpm":
		return "php", nil
	case "firewalld":
		return "firewalld", nil
	default:
		return "", fmt.Errorf("unsupported component service: %s", value)
	}
}

func isServiceOperation(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "start", "stop", "restart", "reload":
		return true
	default:
		return false
	}
}

func isRuntimeOperation(value string) bool {
	return isServiceOperation(value) ||
		strings.EqualFold(strings.TrimSpace(value), "configure")
}

func cloneConfigurationValues(values map[string]string) map[string]string {
	result := make(map[string]string, len(values))
	for key, value := range values {
		result[key] = value
	}
	return result
}

func sameConfigurationKeys(left, right map[string]string) bool {
	if len(left) != len(right) {
		return false
	}
	for key := range left {
		if _, exists := right[key]; !exists {
			return false
		}
	}
	return true
}

func validateConfigurationTaskPayload(revision string, values map[string]string) error {
	if len(revision) != 64 {
		return errors.New("configuration revision must be a SHA-256 digest")
	}
	for _, character := range revision {
		if (character < '0' || character > '9') &&
			(character < 'a' || character > 'f') {
			return errors.New("configuration revision must be a SHA-256 digest")
		}
	}
	if len(values) < 1 || len(values) > 32 {
		return errors.New("configuration must contain between 1 and 32 managed fields")
	}
	for key, value := range values {
		if len(key) < 1 || len(key) > 64 ||
			key[0] < 'a' || key[0] > 'z' {
			return fmt.Errorf("configuration field name %q is invalid", key)
		}
		for _, character := range key[1:] {
			if (character < 'a' || character > 'z') &&
				(character < 'A' || character > 'Z') &&
				(character < '0' || character > '9') {
				return fmt.Errorf("configuration field name %q is invalid", key)
			}
		}
		if len(value) > 128 || strings.ContainsAny(value, "\x00\r\n") {
			return fmt.Errorf("configuration field %s contains invalid data", key)
		}
	}
	return nil
}

func operationLabel(operation string) string {
	switch operation {
	case "web_switch":
		return "切换 Web 引擎"
	case "adopt":
		return "接管"
	case "nginx_migrate":
		return "迁移并升级 Nginx"
	case "tengine_migrate":
		return "迁移并升级 Tengine"
	case "redis_migrate":
		return "迁移 Redis"
	case "upgrade":
		return "升级"
	case "uninstall":
		return "卸载"
	case "start":
		return "启动"
	case "stop":
		return "停止"
	case "restart":
		return "重启"
	case "reload":
		return "重载"
	case "configure":
		return "配置"
	default:
		return "安装"
	}
}

func operationSuccessMessage(operation string) string {
	switch operation {
	case "web_switch":
		return "Web 引擎已切换，站点、HTTPS 证书与原监听已验证"
	case "adopt":
		return "OneinStack 环境同步完成，程序、配置和数据保持原位"
	case "nginx_migrate":
		return "Nginx 已迁移并升级，原配置和证书保留"
	case "tengine_migrate":
		return "Tengine 已迁移并升级，原站点、配置和证书保留"
	case "redis_migrate":
		return "Redis 已转为受管组件，配置和数据保留在原目录"
	case "uninstall":
		return "卸载完成，软件数据按组件策略保留"
	case "start":
		return "服务启动成功"
	case "stop":
		return "服务停止成功"
	case "restart":
		return "服务重启成功"
	case "reload":
		return "服务重载成功"
	case "configure":
		return "配置已安全发布并验证成功"
	case "upgrade":
		return "升级并验证成功"
	default:
		return "安装并验证成功"
	}
}

func classifyExecutionError(err error) string {
	if provider, ok := err.(interface{ ErrorCode() string }); ok {
		if code := strings.TrimSpace(provider.ErrorCode()); code != "" {
			return stableExecutionErrorCode(code)
		}
	}
	var wrapped interface{ ErrorCode() string }
	if errors.As(err, &wrapped) {
		if code := strings.TrimSpace(wrapped.ErrorCode()); code != "" {
			return stableExecutionErrorCode(code)
		}
	}
	message := strings.ToLower(err.Error())
	switch {
	case errors.Is(err, context.DeadlineExceeded), strings.Contains(message, "timeout"), strings.Contains(message, "exceeded timeout"):
		return "ACTION_TIMEOUT"
	case strings.Contains(message, "signal: terminated"), strings.Contains(message, "signal: killed"):
		return "SCRIPT_EXECUTION_FAILED"
	case strings.Contains(message, "configuration revision conflict"),
		strings.Contains(message, "changed since preview"),
		strings.Contains(message, "configapply action failed: exit status 75"):
		return "CONFIG_CONFLICT"
	case strings.Contains(message, "candidate configuration is invalid"),
		strings.Contains(message, "configuration output is invalid"),
		strings.Contains(message, "configapply action failed: exit status 65"):
		return "CONFIG_VALIDATE_FAILED"
	case strings.Contains(message, "configapply action"),
		strings.Contains(message, "configuration package"),
		strings.Contains(message, "managed configuration"):
		return "CONFIG_APPLY_FAILED"
	case strings.Contains(message, "checksum"), strings.Contains(message, "signature"), strings.Contains(message, "verify package"):
		return "PACKAGE_VERIFY_FAILED"
	case strings.Contains(message, "no compatible package"),
		strings.Contains(message, "no compatible bundled"),
		strings.Contains(message, "no compatible cached"),
		strings.Contains(message, "package does not provide the required actions"),
		strings.Contains(message, "read bundled component"),
		strings.Contains(message, "read cached component"):
		return "PACKAGE_UNAVAILABLE"
	case strings.Contains(message, "script center connectivity"),
		strings.Contains(message, "script center is not ready"),
		strings.Contains(message, "script center returned http"),
		strings.Contains(message, "download package"):
		return "CENTER_UNAVAILABLE"
	case strings.Contains(message, "resolve"):
		return "PACKAGE_UNAVAILABLE"
	case strings.Contains(message, "precheck"):
		return "PRECHECK_FAILED"
	case strings.Contains(message, "configure"):
		return "CONFIGURE_FAILED"
	case strings.Contains(message, "verify"):
		return "VERIFY_FAILED"
	case strings.Contains(message, "rollback"):
		return "ROLLBACK_FAILED"
	case strings.Contains(message, "uninstall"):
		return "UNINSTALL_FAILED"
	case strings.Contains(message, "start action"):
		return "SERVICE_START_FAILED"
	case strings.Contains(message, "stop action"):
		return "SERVICE_STOP_FAILED"
	case strings.Contains(message, "restart action"):
		return "SERVICE_RESTART_FAILED"
	case strings.Contains(message, "reload action"), strings.Contains(message, "has no reload action"):
		return "SERVICE_RELOAD_FAILED"
	default:
		return "INSTALL_FAILED"
	}
}

type errorWithUserMessage interface {
	UserMessage() string
}

func safeErrorMessage(err error) string {
	if err == nil {
		return ""
	}
	var userMessage errorWithUserMessage
	if errors.As(err, &userMessage) {
		if message := sanitizeErrorMessage(userMessage.UserMessage()); message != "" {
			return message
		}
	}
	if message := strings.ToLower(err.Error()); strings.Contains(message, "signal: terminated") || strings.Contains(message, "signal: killed") {
		return "组件脚本被系统信号终止，请查看任务阶段及日志，并核对主机是否重启、进程被手动终止或触发资源限制；终止信号本身不能确定根因"
	}
	if code := classifyExecutionErrorCode(err); code != "" {
		if message := safeMessageForErrorCode(code); message != "" {
			return message
		}
	}
	return sanitizeErrorMessage(err.Error())
}

func classifyExecutionErrorCode(err error) string {
	if err == nil {
		return ""
	}
	var provider interface{ ErrorCode() string }
	if errors.As(err, &provider) {
		return stableExecutionErrorCode(provider.ErrorCode())
	}
	return ""
}

func stableExecutionErrorCode(code string) string {
	switch strings.TrimSpace(code) {
	case "SERVICE_NOT_READY", "RUNTIME_PERMISSION_FAILED":
		return "SERVICE_START_FAILED"
	case "CONFIG_UNAVAILABLE", "INVALID_PARAMETER":
		return "CONFIG_APPLY_FAILED"
	case "DOWNLOAD_FAILED":
		return "PACKAGE_DOWNLOAD_FAILED"
	default:
		return strings.TrimSpace(code)
	}
}

func safeMessageForErrorCode(code string) string {
	switch strings.TrimSpace(code) {
	case "NGINX_TENGINE_DIRECTORY_CONFLICT":
		return "选择的 Nginx 安装目录已被 Tengine 使用，请选择独立目录。现有 Tengine 文件和服务未被修改。"
	case "WEB_SWITCH_PACKAGE_UNAVAILABLE":
		return "Center 暂无适配当前主机且支持待机安装的目标组件包"
	case "WEB_SWITCH_SERVICE_FAILED":
		return "Web 服务启停或开机策略变更失败，请查看原引擎的回滚状态"
	case "WEB_SWITCH_VERIFY_FAILED":
		return "原监听、站点响应或 HTTPS 证书未通过切换验证，请查看回滚状态"
	case "WEB_CONFIG_TARGET_CONFLICT":
		return "目标引擎存在不同配置或迁移源缺失，原配置已保留；请先核对迁移备份和同名配置"
	case "WEB_CONFIG_MANUAL_MIGRATION_REQUIRED":
		return "原配置包含无法自动转换的手写内容，请先按目标引擎完成显式配置迁移；原站点记录和配置已保留"
	case "LOG_ROTATION_UNSUPPORTED":
		return "日志轮转配置需要 Linux root 面板及已验证的 Nginx、OpenResty 或 Tengine 服务"
	case "LOG_ROTATION_UNAVAILABLE":
		return "日志轮转依赖未就绪，请安装系统 logrotate 包并检查 /etc/logrotate.conf 与 systemctl 后重试"
	case "LOG_ROTATION_UNVERIFIED_SERVICE":
		return "当前 Web 服务身份尚未确认，请先刷新发现并修复对应的服务单元"
	case "LOG_ROTATION_UNTRUSTED_PATH", "LOG_ROTATION_UNSAFE_LOG_ROOT":
		return "日志或轮转配置路径不符合安全要求，请检查路径、所有者、权限与符号链接；现有管理员配置未覆盖"
	case "LOG_ROTATION_CONFIG_CONFLICT":
		return "日志轮转目标文件由管理员维护，面板未覆盖；请先检查现有规则"
	case "LOG_ROTATION_CONFIG_CHANGED":
		return "校验期间日志轮转规则被其他操作修改，请检查当前规则后重试，面板未继续覆盖"
	case "LOG_ROTATION_CONFIG_INVALID":
		return "主机 logrotate 配置存在错误或重复规则，本次变更已回滚；请检查现有日志轮转规则后重试"
	case "RUNTIME_GROUP_BUSY":
		return "运行组操作锁已被占用，请等待相关任务结束后重试；若持续占用，请核对任务和锁记录，勿直接删除锁"
	case "RUNTIME_GROUP_LOCK_FAILED":
		return "无法获取运行组操作锁，组件操作尚未执行；请检查 Panel 服务日志、数据库写入权限和磁盘空间后重试"
	case "REDIS_SECURITY_UPDATE_REQUIRED":
		return "Redis 安全升级未完成，请选择已发布的 7.4.12+（7.4.x）或 8.12.x；现有 7.4 默认保持同分支，8.4 已停止维护，其数据不可降级至 7.4"
	case "NODEJS_SECURITY_UPDATE_REQUIRED":
		return "Node.js 安全升级未完成，请选择已发布的 Node.js 22.23.5+（22.x 分支），并先升级至受支持系统；Node.js 16 已停止安全维护，CentOS 7 不支持新装"
	case "APACHE_SECURITY_UPDATE_REQUIRED":
		return "Apache 安全升级未完成，请选择已发布的 Apache 2.4.71+ 组件包，并同步更新 nghttp2 和 APR-util 依赖"
	case "ADMINER_SECURITY_UPDATE_REQUIRED":
		return "Adminer 安全升级未完成，请选择已发布的 Adminer 6.3.1+，并使用 PHP 5.4+；旧版本存在 SQLite 文件写入及 HTML 属性注入风险"
	case "PHP_FPM_RELOAD_UNSUPPORTED":
		return "PHP-FPM 不支持平滑重载，请先修复托管服务的重载能力，再安装或配置 Adminer"
	case "PHP_FPM_RELOAD_FAILED":
		return "PHP-FPM 平滑重载失败，Adminer 正在恢复原文件和访问策略，请检查服务日志后重试"
	case "PHP_SECURITY_UPDATE_REQUIRED":
		return "PHP 安全升级未完成，当前版本可能仍受 GHSA-658j-r8rw-q6mx / CVE-2026-109618 / CVE-2026-109619 影响；请选择已发布的 PHP 8.2.36+、8.3.37+、8.4.28+ 或 8.5.13+，旧分支迁移需显式选择目标版本"
	case "PHP_SESSION_UPLOAD_PROGRESS_UNSAFE":
		return "PHP Session upload progress 存在冲突配置，请关闭额外 INI 或 FPM 池中的启用项后重试安全升级"
	case "PHP_EXTENSION_MIGRATION_REQUIRED":
		return "检测到需要迁移的 PHP 扩展，请先准备与目标 PHP ABI 兼容的扩展；原配置和服务未替换"
	case "CENTER_UNAVAILABLE":
		return "Center 当前不可用，Panel 未使用旧缓存或本地包替代"
	case "CENTER_TIMEOUT":
		return "Center 请求超时，请检查网络、Center 负载和请求超时配置"
	case "CENTER_AUTH_FAILED":
		return "Center 认证或信任校验失败，请检查 Panel 与 Center 的认证配置"
	case "CATALOG_STALE":
		return "Panel 软件目录已过期，请先刷新目录后重试"
	case "PACKAGE_UNPUBLISHED":
		return "Center 尚未发布适配当前主机的组件包"
	case "PACKAGE_RESOLVE_FAILED":
		return "无法解析当前主机适用的精确组件包"
	case "PACKAGE_CHECKSUM_MISMATCH":
		return "组件安装包 SHA-256 与 Center 元数据不一致"
	case "PACKAGE_SIGNATURE_INVALID":
		return "组件安装包签名或发布者指纹校验失败"
	case "PACKAGE_DOWNLOAD_FAILED":
		return "组件安装包下载失败，请检查 Panel 到 Center 的网络和 TLS"
	case "HOST_PLATFORM_UNSUPPORTED":
		return "当前主机发行版、版本、架构或 Panel 版本不受组件包支持"
	case "HOST_DEPENDENCY_UNAVAILABLE":
		return "主机缺少组件依赖，请修复系统软件源和包管理器"
	case "HOST_PACKAGE_VERSION_UNAVAILABLE":
		return "当前主机软件源没有请求的 firewalld 版本，请选择本机推荐版本"
	case "HOST_REPOSITORY_UNAVAILABLE":
		return "无法读取 firewalld 候选版本，请检查主机软件源并刷新包索引"
	case "HOST_VERSION_PROBE_UNAVAILABLE":
		return "无法探测主机 firewalld 版本，请更新组件包并刷新目录"
	case "PANEL_PORT_NOT_PROTECTED":
		return "Panel 端口未完成防护，未继续执行防火墙服务操作"
	case "FIREWALL_BACKEND_CONFLICT":
		return "检测到其他防火墙后端正在运行，未执行 firewalld 接管"
	case "EXTERNAL_MIGRATION_FAILED":
		return "UFW 切换失败，firewalld 未接管当前防火墙"
	case "EXTERNAL_MIGRATION_UNSUPPORTED":
		return "当前外部防火墙后端暂不支持自动切换到 firewalld"
	case "FIREWALL_CONFIRMATION_REQUIRED":
		return "停止或重启 firewalld 需要显式的高风险操作确认"
	case "DEPENDENCY_MISSING":
		return "主机缺少 PHP 安装依赖，请检查系统软件源和网络；Rocky 9 请确认 CRB 仓库已启用"
	case "BUILD_FAILED":
		return "PHP 源码编译失败，请查看任务日志中的最后一个编译器错误"
	case "VERSION_UNSUPPORTED":
		return "请求的 PHP 版本不受支持，请选择 Center 已发布版本线内的精确 patch 版本"
	case "PACKAGE_UNAVAILABLE":
		return "组件安装包当前不可用，请稍后重试或检查 Center 发布状态"
	case "PACKAGE_VERIFY_FAILED":
		return "组件安装包校验失败，已拒绝继续安装"
	case "PACKAGE_CONTENT_INVALID":
		return "组件安装包内容无效，已拒绝继续安装"
	case "EXTERNAL_MIGRATION_REQUIRED":
		return "检测到外部 PHP-FPM，需同时提供迁移开关和确认后才能接管"
	case "EXTERNAL_SERVICE_CONFLICT":
		return "检测到归属不明的 PHP-FPM 服务，未执行停止或覆盖"
	case "CONFIG_REVISION_CONFLICT":
		return "配置已发生变化，请刷新当前配置后重试"
	case "CONFIG_APPLY_FAILED":
		return "PHP-FPM 配置校验或发布失败，已恢复原配置"
	case "TENGINE_CONFIG_INCOMPATIBLE":
		return "Tengine 候选程序无法加载原配置，请查看任务日志核对配置和模块"
	case "TENGINE_MIGRATION_VERIFY_FAILED":
		return "Tengine 服务切换后未验证通过，请查看任务回滚结果"
	case "TENGINE_MIGRATION_UNSUPPORTED":
		return "当前 Tengine 实例或主机布局不满足安全迁移条件，请查看任务日志"
	case "SERVICE_START_FAILED":
		return "组件服务启动或就绪校验失败"
	case "SERVICE_STOP_FAILED":
		return "组件服务停止失败"
	case "SERVICE_RESTART_FAILED":
		return "组件服务重启或就绪校验失败"
	case "SERVICE_RELOAD_FAILED":
		return "组件服务重载失败，已恢复原配置"
	case "ROLLBACK_FAILED":
		return "自动回滚失败，已保留回滚快照，需要人工恢复"
	case "RECOVERY_REQUIRED":
		return "主机状态需要人工恢复，Panel 未继续覆盖现有资源"
	case "RUNTIME_VERSION_DRIFT":
		return "实际 PHP 运行版本与 Panel 记录不一致"
	case "STATE_REPAIR_REQUIRED":
		return "主机状态已完成，但 Panel 状态保存失败，需要执行状态修复"
	case "DATA_DELETE_CONFIRM_REQUIRED":
		return "删除 PHP 组件数据需要明确的二次确认"
	default:
		return "组件动作执行失败，请检查任务状态和组件健康检查结果"
	}
}

func sanitizeErrorMessage(message string) string {
	message = strings.Map(func(r rune) rune {
		if r < 0x20 && r != '\t' {
			return -1
		}
		return r
	}, message)
	if len(message) > 1000 {
		message = message[:1000]
	}
	return message
}

func intPointer(value int) *int {
	result := value
	return &result
}
