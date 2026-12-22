package script

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"

	"oneinstack/app"
	"oneinstack/internal/models"
	"oneinstack/internal/services/componentstate"
	"oneinstack/internal/services/scriptregistry"
	"oneinstack/router/input"
	"oneinstack/utils"

	"gorm.io/gorm"
)

// ScriptManager 脚本管理器
type ScriptManager struct {
	tempDir string
	logDir  string
}

// NewScriptManager 创建新的脚本管理器
func NewScriptManager() *ScriptManager {
	return &ScriptManager{
		tempDir: "/tmp/oneinstack-scripts",
		logDir:  "/data/wwwlogs/install",
	}
}

// ScriptType 脚本类型
type ScriptType string

const (
	ScriptTypeInstall   ScriptType = "install"
	ScriptTypeUninstall ScriptType = "uninstall"
	ScriptTypeConfig    ScriptType = "config"
)

// ScriptInfo 脚本信息
type ScriptInfo struct {
	Name           string            // 脚本名称，如 nginx, mysql55
	Type           ScriptType        // 脚本类型
	Content        string            // 旧版内置脚本内容
	Path           string            // 已验证组件包中的主动作路径
	PrecheckPath   string            // 安装前检查
	ConfigurePath  string            // 安装后配置
	VerifyPath     string            // 安装结果验证
	RollbackPath   string            // 失败回滚
	WorkingDir     string            // 组件包根目录
	Source         string            // remote/cache/bundled/legacy
	Params         map[string]string // 仅通过环境变量传给组件动作
	ParameterSpecs []ParameterSpec   // 清单声明的参数约束
	ActionName     string            // install/upgrade/uninstall
	Timeouts       map[string]time.Duration
	Version        string // 软件版本
	// ScriptSoftwareVersion is the version representation expected by the
	// component action. It is used only for legacy packages that declare a
	// minor line such as 8.3 while the Panel records the resolved patch version.
	ScriptSoftwareVersion string
	PackageVersion        string // 组件脚本包版本
	PackagePin            *scriptregistry.PackagePin
}

type ParameterSpec struct {
	Name     string
	Env      string
	Type     string
	Required bool
	Secret   bool
	Purge    bool
	Default  string
}

type ExecutionObserver interface {
	OnActionStart(action string)
	OnActionProgress(action string, percent int, code, message string)
	OnActionComplete(action string)
	OnRollbackStart()
	OnRollbackComplete(err error)
}

var componentExecutionLocks sync.Map
var progressCodePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]{0,95}$`)
var sensitiveLogAssignmentPattern = regexp.MustCompile(`(?i)(password|passwd|secret|token|cookie|authorization|private[_-]?key)([[:space:]]*[:=][[:space:]]*)([^[:space:]]+)`)

const processCancelGracePeriod = 2 * time.Second

// ActionTerminatedError distinguishes an unexpected process signal from an
// ordinary script failure. Context cancellation and deadlines are handled first.
type ActionTerminatedError struct{ Cause error }

func (e *ActionTerminatedError) Error() string     { return e.Cause.Error() }
func (e *ActionTerminatedError) Unwrap() error     { return e.Cause }
func (e *ActionTerminatedError) ErrorCode() string { return "ACTION_TERMINATED" }
func (e *ActionTerminatedError) UserMessage() string {
	return "组件脚本被信号终止，尚未确认操作成功；请查看任务日志并核对 Panel 重启、任务取消或外部进程终止情况后重试"
}

type panelUpdateBusyError struct{}

func (*panelUpdateBusyError) Error() string     { return "panel update is in progress" }
func (*panelUpdateBusyError) ErrorCode() string { return "PANEL_UPDATE_BUSY" }
func (*panelUpdateBusyError) UserMessage() string {
	return "Panel 正在更新，组件操作尚未执行；请等待面板更新完成后重试"
}

// AcquireComponentLifecycleLease holds a shared operations lease across every
// phase, including verification, state persistence and rollback. Updaters and
// direct deployment tools take its exclusive counterpart before checking tasks.
func AcquireComponentLifecycleLease() (*os.File, error) {
	return acquireLifecycleLease(app.GetBasePath(), syscall.LOCK_SH)
}

// AcquirePanelReplacementLease is separate from the updater transaction lock:
// a busy component must not prevent pending-update cleanup or recovery checks.
func AcquirePanelReplacementLease(installDir string) (*os.File, error) {
	return acquireLifecycleLease(installDir, syscall.LOCK_EX)
}

func acquireLifecycleLease(installDir string, mode int) (*os.File, error) {
	directory := filepath.Join(installDir, "updates")
	if err := os.MkdirAll(directory, 0700); err != nil {
		return nil, fmt.Errorf("create component lifecycle lock directory: %w", err)
	}
	file, err := os.OpenFile(filepath.Join(directory, "operations.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, fmt.Errorf("open component lifecycle lock: %w", err)
	}
	if err := syscall.Flock(int(file.Fd()), mode|syscall.LOCK_NB); err != nil {
		_ = file.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, &panelUpdateBusyError{}
		}
		return nil, fmt.Errorf("acquire component lifecycle lock: %w", err)
	}
	return file, nil
}

// GetScript 获取脚本内容
func (sm *ScriptManager) GetScript(scriptType ScriptType, name string) (*ScriptInfo, error) {
	scriptPath := fmt.Sprintf("scripts/%s/%s.sh", scriptType, name)

	content, err := os.ReadFile(scriptPath)
	if err != nil {
		return nil, fmt.Errorf("script not found: %s", scriptPath)
	}

	return &ScriptInfo{
		Name:    name,
		Type:    scriptType,
		Content: string(content),
		Params:  make(map[string]string),
	}, nil
}

// ListScripts 列出所有脚本
func (sm *ScriptManager) ListScripts(scriptType ScriptType) ([]string, error) {
	dirPath := fmt.Sprintf("scripts/%s", scriptType)

	entries, err := os.ReadDir(dirPath)
	if err != nil {
		return nil, err
	}

	var scripts []string
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".sh") {
			name := strings.TrimSuffix(entry.Name(), ".sh")
			scripts = append(scripts, name)
		}
	}

	return scripts, nil
}

// ExecuteScript 执行脚本
func (sm *ScriptManager) ExecuteScript(scriptInfo *ScriptInfo, params *input.InstallParams, async bool) (string, error) {
	if err := validateParameters(scriptInfo); err != nil {
		return "", err
	}
	release, acquired := acquireComponentExecution(scriptInfo.Name)
	if !acquired {
		return "", fmt.Errorf("component %s already has an operation in progress", scriptInfo.Name)
	}
	releaseNeeded := true
	defer func() {
		if releaseNeeded {
			release()
		}
	}()

	// 确保目录存在
	if err := sm.ensureDirectories(); err != nil {
		return "", err
	}

	scriptPath := scriptInfo.Path
	temporaryScript := false
	if scriptPath == "" {
		// 兼容旧版内置脚本；新组件包不再做字符串模板替换。
		processedContent := sm.processScriptParams(scriptInfo.Content, scriptInfo.Params)
		createdPath, err := sm.createTempScript(scriptInfo.Name, processedContent)
		if err != nil {
			return "", err
		}
		scriptPath = createdPath
		temporaryScript = true
	}

	// 创建日志文件
	logFileName := fmt.Sprintf("%s_%s_%s.log",
		scriptInfo.Type,
		scriptInfo.Name,
		time.Now().Format("2006-01-02_15-04-05"))
	logPath := filepath.Join(sm.logDir, logFileName)

	if async {
		// 异步执行
		releaseNeeded = false
		go sm.executeScriptAsync(scriptInfo, scriptPath, temporaryScript, logPath, params, release)
		return logFileName, nil
	} else {
		// 同步执行
		return sm.executeScriptSync(scriptInfo, scriptPath, temporaryScript, logPath, params)
	}
}

// ensureDirectories 确保必要目录存在
func (sm *ScriptManager) ensureDirectories() error {
	dirs := []string{sm.tempDir, sm.logDir}
	for _, dir := range dirs {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return fmt.Errorf("failed to create directory %s: %v", dir, err)
		}
	}
	return nil
}

// processScriptParams 处理脚本参数替换
func (sm *ScriptManager) processScriptParams(content string, params map[string]string) string {
	processedContent := content
	for key, value := range params {
		placeholder := fmt.Sprintf("{{%s}}", key)
		processedContent = strings.ReplaceAll(processedContent, placeholder, value)
	}
	return processedContent
}

// createTempScript 创建临时脚本文件
func (sm *ScriptManager) createTempScript(name, content string) (string, error) {
	scriptPath := filepath.Join(sm.tempDir, fmt.Sprintf("%s_%d.sh", name, time.Now().UnixNano()))

	file, err := os.OpenFile(scriptPath, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0700)
	if err != nil {
		return "", fmt.Errorf("failed to create script file: %v", err)
	}
	defer file.Close()

	if _, err := file.WriteString(content); err != nil {
		return "", fmt.Errorf("failed to write script content: %v", err)
	}

	return scriptPath, nil
}

// executeScriptSync 同步执行脚本
func (sm *ScriptManager) executeScriptSync(scriptInfo *ScriptInfo, scriptPath string, temporaryScript bool, logPath string, params *input.InstallParams) (string, error) {
	// 创建日志文件
	logFile, err := os.Create(logPath)
	if err != nil {
		return "", fmt.Errorf("failed to create log file: %v", err)
	}
	defer logFile.Close()

	if temporaryScript {
		defer os.Remove(scriptPath)
	}
	if err := sm.runInstallActions(scriptInfo, scriptPath, logFile); err != nil {
		return filepath.Base(logPath), err
	}
	if strings.EqualFold(scriptInfo.ActionName, "uninstall") || scriptInfo.Type == ScriptTypeUninstall {
		if err := removeManagedOwnership(scriptInfo); err != nil {
			return filepath.Base(logPath), fmt.Errorf("STATE_REPAIR_REQUIRED: remove component ownership state: %w", err)
		}
	} else if err := persistManagedOwnership(scriptInfo, params, runtimeParametersFromScriptInfo(scriptInfo)); err != nil {
		return filepath.Base(logPath), fmt.Errorf("STATE_REPAIR_REQUIRED: persist component ownership state: %w", err)
	}

	return filepath.Base(logPath), nil
}

// ExecuteScriptTask runs a component synchronously under a caller-owned
// context and publishes structured action progress. It is the production task
// path; ExecuteScript remains available for one release as a compatibility
// wrapper for older callers.
func (sm *ScriptManager) ExecuteScriptTask(
	ctx context.Context,
	scriptInfo *ScriptInfo,
	params *input.InstallParams,
	logPath string,
	observer ExecutionObserver,
) (string, error) {
	if err := validateParameters(scriptInfo); err != nil {
		return "", err
	}
	release, acquired := acquireComponentExecution(scriptInfo.Name)
	if !acquired {
		return "", fmt.Errorf("component %s already has an operation in progress", scriptInfo.Name)
	}
	defer release()

	if err := sm.ensureDirectories(); err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(logPath), 0750); err != nil {
		return "", fmt.Errorf("create task log directory: %w", err)
	}

	scriptPath := scriptInfo.Path
	temporaryScript := false
	if scriptPath == "" {
		processedContent := sm.processScriptParams(scriptInfo.Content, scriptInfo.Params)
		createdPath, err := sm.createTempScript(scriptInfo.Name, processedContent)
		if err != nil {
			return "", err
		}
		scriptPath = createdPath
		temporaryScript = true
	}
	if temporaryScript {
		defer os.Remove(scriptPath)
	}

	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
	if err != nil {
		return "", fmt.Errorf("create task log file: %w", err)
	}
	redactedLog := newRedactingWriter(logFile, secretParameterValues(scriptInfo))
	defer func() {
		_ = redactedLog.Flush()
		_ = logFile.Close()
	}()

	logName := filepath.Base(logPath)
	runtimeInfo := *scriptInfo
	runtimeInfo.Params = make(map[string]string, len(scriptInfo.Params)+3)
	for key, value := range scriptInfo.Params {
		runtimeInfo.Params[key] = value
	}
	runtimeInfo.Params["ONEINSTACK_TASK_ID"] = taskIDFromLogPath(logPath)
	runtimeInfo.Params["ONEINSTACK_COMPONENT"] = scriptInfo.Name
	runtimeInfo.Params["ONEINSTACK_SOFTWARE_VERSION"] = scriptInfo.Version
	scriptInfo = &runtimeInfo
	updatesInstallState := !isServiceControlAction(scriptInfo.ActionName)
	if updatesInstallState {
		sm.updateSoftwareStatus(params, models.Soft_Status_Ing, logName)
	}
	if err := sm.runInstallActionsContext(ctx, scriptInfo, scriptPath, redactedLog, observer); err != nil {
		if updatesInstallState {
			sm.updateSoftwareStatus(params, models.Soft_Status_Err, logName)
		}
		return logName, err
	}
	if !updatesInstallState {
		return logName, nil
	}
	if strings.EqualFold(scriptInfo.ActionName, "uninstall") ||
		scriptInfo.Type == ScriptTypeUninstall {
		sm.updateSoftwareStatus(params, models.Soft_Status_Default, logName)
		if err := removeManagedOwnership(scriptInfo); err != nil {
			return logName, fmt.Errorf("STATE_REPAIR_REQUIRED: remove component ownership state: %w", err)
		}
		if err := sm.updateSoftwareInstallInfo(params, false, "", "", ""); err != nil {
			return logName, fmt.Errorf("STATE_REPAIR_REQUIRED: persist software uninstall state: %w", err)
		}
		return logName, nil
	}
	credentialCiphertext, err := installCredentialCiphertext(scriptInfo)
	if err != nil {
		sm.updateSoftwareStatus(params, models.Soft_Status_Err, logName)
		return logName, fmt.Errorf("STATE_REPAIR_REQUIRED: protect software install credentials: %w", err)
	}
	sm.updateSoftwareStatus(params, models.Soft_Status_Suc, logName)
	runtimeParameters := runtimeParametersFromScriptInfo(scriptInfo)
	if err := sm.updateSoftwareInstallInfoWithRuntimeParameters(
		params,
		true,
		params.Version,
		runtimeParameters,
		credentialCiphertext,
		scriptInfo.PackageVersion,
		effectiveSoftwarePort(params, scriptInfo),
	); err != nil {
		return logName, fmt.Errorf("STATE_REPAIR_REQUIRED: persist software install state: %w", err)
	}
	if err := persistManagedOwnership(scriptInfo, params, runtimeParameters); err != nil {
		return logName, fmt.Errorf("STATE_REPAIR_REQUIRED: persist component ownership state: %w", err)
	}
	return logName, nil
}

// ExecuteProbe runs a signed, fixed read-only action without changing software
// installation state. Probe output is bounded before it reaches the API layer.
func (sm *ScriptManager) ExecuteProbe(
	ctx context.Context,
	scriptInfo *ScriptInfo,
	maxBytes int,
) ([]byte, error) {
	if scriptInfo == nil {
		return nil, errors.New("component probe action is missing")
	}
	actionName := strings.TrimSpace(scriptInfo.ActionName)
	if !strings.EqualFold(actionName, "status") &&
		!strings.EqualFold(actionName, "configGet") &&
		!strings.EqualFold(actionName, "credentialGet") {
		return nil, errors.New("only component status, configuration read, and credential read actions may run as probes")
	}
	if err := validateParameters(scriptInfo); err != nil {
		return nil, err
	}
	if strings.TrimSpace(scriptInfo.Path) == "" {
		return nil, errors.New("component probe action path is missing")
	}
	if maxBytes < 1 || maxBytes > 1024*1024 {
		return nil, errors.New("probe output limit must be between 1 byte and 1 MiB")
	}
	var output bytes.Buffer
	bounded := &boundedWriter{target: &output, remaining: maxBytes}
	diagnostic := &actionDiagnosticBuffer{limit: actionDiagnosticLimit}
	diagnosticWriter := newRedactingWriter(diagnostic, secretParameterValues(scriptInfo))
	if err := sm.runActionContext(
		ctx,
		actionName,
		scriptInfo.Path,
		scriptInfo.WorkingDir,
		scriptInfo.Params,
		scriptInfo.timeout(actionName),
		bounded,
		nil,
		lifecycleLogContext{output: bounded, stderr: diagnosticWriter},
	); err != nil {
		_ = diagnosticWriter.Flush()
		if code := extractScriptErrorCode(diagnostic.String()); code != "" {
			return nil, &probeFailure{code: code, cause: err}
		}
		return nil, fmt.Errorf("%s action failed: %w", actionName, err)
	}
	return output.Bytes(), nil
}

type boundedWriter struct {
	target    io.Writer
	remaining int
}

func (w *boundedWriter) Write(data []byte) (int, error) {
	if len(data) > w.remaining {
		return 0, errors.New("component probe output exceeded limit")
	}
	w.remaining -= len(data)
	return w.target.Write(data)
}

// executeScriptAsync 异步执行脚本
func (sm *ScriptManager) executeScriptAsync(scriptInfo *ScriptInfo, scriptPath string, temporaryScript bool, logPath string, params *input.InstallParams, release func()) {
	defer func() {
		release()
		if r := recover(); r != nil {
			fmt.Printf("Script execution panic: %v\n", r)
		}
		if temporaryScript {
			os.Remove(scriptPath)
		}
	}()

	// 创建日志文件
	logFile, err := os.Create(logPath)
	if err != nil {
		fmt.Printf("Failed to create log file: %v\n", err)
		return
	}
	defer logFile.Close()

	// 更新软件状态为安装中
	sm.updateSoftwareStatus(params, models.Soft_Status_Ing, filepath.Base(logPath))

	var status int
	var installed bool
	var installVersion string

	if err := sm.runInstallActions(scriptInfo, scriptPath, logFile); err != nil {
		fmt.Printf("Script execution failed: %v\n", err)
		status = models.Soft_Status_Default
		installed = false
		installVersion = ""
	} else if strings.EqualFold(scriptInfo.ActionName, "uninstall") || scriptInfo.Type == ScriptTypeUninstall {
		status = models.Soft_Status_Default
		installed = false
		installVersion = ""
		if err := removeManagedOwnership(scriptInfo); err != nil {
			fmt.Printf("Remove component ownership state failed: %v\n", err)
		}
	} else {
		fmt.Println("Script execution successful")
		status = models.Soft_Status_Suc
		installed = true
		installVersion = params.Version
	}

	// 更新最终状态
	sm.updateSoftwareStatus(params, status, filepath.Base(logPath))
	runtimeParameters := runtimeParametersFromScriptInfo(scriptInfo)
	credentialCiphertext := ""
	if installed {
		var credentialErr error
		credentialCiphertext, credentialErr = installCredentialCiphertext(scriptInfo)
		if credentialErr != nil {
			fmt.Printf("Protect software install credentials failed: %v\n", credentialErr)
			return
		}
	}
	if err := sm.updateSoftwareInstallInfoWithRuntimeParameters(
		params,
		installed,
		installVersion,
		runtimeParameters,
		credentialCiphertext,
		scriptInfo.PackageVersion,
		effectiveSoftwarePort(params, scriptInfo),
	); err != nil {
		fmt.Printf("Update software install state failed: %v\n", err)
	} else if installed {
		if err := persistManagedOwnership(scriptInfo, params, runtimeParameters); err != nil {
			fmt.Printf("Persist component ownership state failed: %v\n", err)
		}
	}
}

func (sm *ScriptManager) runInstallActions(scriptInfo *ScriptInfo, installPath string, output *os.File) error {
	return sm.runInstallActionsContext(context.Background(), scriptInfo, installPath, output, nil)
}

const actionDiagnosticLimit = 16 * 1024

type actionFailure struct {
	action     string
	cause      error
	diagnostic string
	errorCode  string
}

// probeFailure carries only a stable component error code. Probe stderr is
// intentionally kept out of the API because package-manager diagnostics may
// contain repository URLs or other host details.
type probeFailure struct {
	code  string
	cause error
}

func (e *probeFailure) Error() string {
	if e == nil || e.code == "" {
		return "component probe failed"
	}
	return e.code
}

func (e *probeFailure) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

func (e *probeFailure) ErrorCode() string {
	if e == nil {
		return ""
	}
	return e.code
}

func (e *actionFailure) Error() string {
	return fmt.Sprintf("%s action failed: %v", e.action, e.cause)
}

func (e *actionFailure) Unwrap() error {
	return e.cause
}

// UserMessage exposes the useful script diagnostic without replacing the
// wrapped error used for classification and cancellation checks.
func (e *actionFailure) UserMessage() string {
	var terminated *ActionTerminatedError
	if errors.As(e.cause, &terminated) {
		return terminated.UserMessage()
	}
	return e.diagnostic
}

func (e *actionFailure) ErrorCode() string {
	if e == nil {
		return ""
	}
	if e.errorCode != "" {
		return e.errorCode
	}
	var provider interface{ ErrorCode() string }
	if errors.As(e.cause, &provider) {
		return provider.ErrorCode()
	}
	return ""
}

type actionDiagnosticBuffer struct {
	data  []byte
	limit int
}

func (b *actionDiagnosticBuffer) Write(data []byte) (int, error) {
	if b.limit <= 0 {
		b.limit = actionDiagnosticLimit
	}
	if len(data) >= b.limit {
		b.data = append(b.data[:0], data[len(data)-b.limit:]...)
		return len(data), nil
	}
	b.data = append(b.data, data...)
	if len(b.data) > b.limit {
		b.data = b.data[len(b.data)-b.limit:]
	}
	return len(data), nil
}

func (b *actionDiagnosticBuffer) String() string {
	return string(b.data)
}

func summarizeActionDiagnostic(value string) string {
	var diagnostic string
	for _, line := range strings.Split(value, "\n") {
		line = strings.TrimSpace(sanitizeLifecycleValue(line, 1024))
		if line == "" {
			continue
		}
		lower := strings.ToLower(line)
		var candidate string
		switch {
		case strings.HasPrefix(lower, "error:"):
			candidate = strings.TrimSpace(line[len("error:"):])
		case strings.HasPrefix(lower, "[error]"):
			candidate = strings.TrimSpace(line[len("[error]"):])
		}
		if candidate == "" || isGenericActionFailureDiagnostic(candidate) {
			continue
		}
		diagnostic = candidate
	}
	return sanitizeLifecycleValue(diagnostic, 512)
}

func isGenericActionFailureDiagnostic(value string) bool {
	lower := strings.ToLower(strings.TrimSpace(value))
	return strings.Contains(lower, "action failed") &&
		(strings.Contains(lower, "exit status") || strings.HasSuffix(lower, "failed"))
}

func (sm *ScriptManager) runInstallActionsContext(
	ctx context.Context,
	scriptInfo *ScriptInfo,
	installPath string,
	output io.Writer,
	observer ExecutionObserver,
) error {
	lease, err := AcquireComponentLifecycleLease()
	if err != nil {
		return err
	}
	defer lease.Close()
	mainAction := scriptInfo.ActionName
	if mainAction == "" {
		mainAction = string(scriptInfo.Type)
	}
	if scriptInfo.Params == nil {
		scriptInfo.Params = make(map[string]string)
	}
	// Expose the resolved lifecycle action to component scripts. The same
	// precheck action runs before both install and upgrade, so scripts need the
	// main action to distinguish an existing managed service from an external
	// service that requires migration confirmation.
	scriptInfo.Params["ONEINSTACK_ACTION"] = mainAction
	actions := []struct {
		name string
		path string
	}{{name: mainAction, path: installPath}}
	if !isServiceControlAction(mainAction) {
		actions = append([]struct {
			name string
			path string
		}{{name: "precheck", path: scriptInfo.PrecheckPath}}, actions...)
	}
	if mainAction != "uninstall" && !isServiceControlAction(mainAction) {
		actions = append(actions,
			struct {
				name string
				path string
			}{name: "configure", path: scriptInfo.ConfigurePath},
			struct {
				name string
				path string
			}{name: "verify", path: scriptInfo.VerifyPath},
		)
	}
	for index, action := range actions {
		if action.path == "" {
			continue
		}
		step := fmt.Sprintf("%02d.%s", index+1, action.name)
		startedAt := time.Now()
		writeLifecycleLog(output, lifecycleLogEntry{
			Timestamp:       startedAt.UTC().Format(time.RFC3339Nano),
			Component:       scriptInfo.Name,
			SoftwareVersion: scriptInfo.Version,
			TaskID:          scriptInfo.Params["ONEINSTACK_TASK_ID"],
			Action:          mainAction,
			Phase:           action.name,
			Step:            step,
			Result:          "started",
			ResourceType:    "component",
			Resource:        scriptInfo.Name,
			Message:         action.name + " action started",
		})
		if observer != nil {
			observer.OnActionStart(action.name)
		}
		if _, err := fmt.Fprintf(output, "\n===== %s =====\n", action.name); err != nil {
			return fmt.Errorf("write action log: %w", err)
		}
		diagnostic := &actionDiagnosticBuffer{limit: actionDiagnosticLimit}
		diagnosticWriter := newRedactingWriter(diagnostic, secretParameterValues(scriptInfo))
		if err := sm.runActionContext(
			ctx,
			action.name,
			action.path,
			scriptInfo.WorkingDir,
			scriptInfo.Params,
			scriptInfo.timeout(action.name),
			io.MultiWriter(output, diagnosticWriter),
			observer,
			lifecycleLogContext{
				component:       scriptInfo.Name,
				softwareVersion: scriptInfo.Version,
				taskID:          scriptInfo.Params["ONEINSTACK_TASK_ID"],
				mainAction:      mainAction,
				phase:           action.name,
				step:            step,
				output:          output,
			},
		); err != nil {
			_ = diagnosticWriter.Flush()
			diagnosticText := diagnostic.String()
			failure := &actionFailure{
				action:     action.name,
				cause:      err,
				diagnostic: summarizeActionDiagnostic(diagnosticText),
				errorCode:  extractScriptErrorCode(diagnosticText),
			}
			writeLifecycleLog(output, lifecycleLogEntry{
				Timestamp:       time.Now().UTC().Format(time.RFC3339Nano),
				Component:       scriptInfo.Name,
				SoftwareVersion: scriptInfo.Version,
				TaskID:          scriptInfo.Params["ONEINSTACK_TASK_ID"],
				Action:          mainAction,
				Phase:           action.name,
				Step:            step,
				Result:          "failed",
				DurationMS:      time.Since(startedAt).Milliseconds(),
				ResourceType:    "component",
				Resource:        scriptInfo.Name,
				ErrorCode:       lifecycleErrorCode(action.name, err),
				ErrorSummary:    sanitizeLifecycleValue(err.Error(), 512),
				Message:         action.name + " action failed",
			})
			_, _ = fmt.Fprintf(output, "ERROR: %s action failed: %v\n", action.name, err)
			if scriptInfo.RollbackPath != "" && action.name != "precheck" &&
				!isServiceControlAction(mainAction) {
				_, _ = fmt.Fprintln(output, "\n===== rollback =====")
				rollbackStartedAt := time.Now()
				writeLifecycleLog(output, lifecycleLogEntry{
					Timestamp:       rollbackStartedAt.UTC().Format(time.RFC3339Nano),
					Component:       scriptInfo.Name,
					SoftwareVersion: scriptInfo.Version,
					TaskID:          scriptInfo.Params["ONEINSTACK_TASK_ID"],
					Action:          mainAction,
					Phase:           "rollback",
					Step:            "rollback",
					Result:          "started",
					ResourceType:    "component",
					Resource:        scriptInfo.Name,
					Message:         "rollback action started",
				})
				if observer != nil {
					observer.OnRollbackStart()
				}
				rollbackErr := sm.runActionContext(
					context.Background(),
					"rollback",
					scriptInfo.RollbackPath,
					scriptInfo.WorkingDir,
					scriptInfo.Params,
					scriptInfo.timeout("rollback"),
					output,
					nil,
					lifecycleLogContext{
						component:       scriptInfo.Name,
						softwareVersion: scriptInfo.Version,
						taskID:          scriptInfo.Params["ONEINSTACK_TASK_ID"],
						mainAction:      mainAction,
						phase:           "rollback",
						step:            "rollback",
						output:          output,
					},
				)
				if observer != nil {
					observer.OnRollbackComplete(rollbackErr)
				}
				if rollbackErr != nil {
					writeLifecycleLog(output, lifecycleLogEntry{
						Timestamp:       time.Now().UTC().Format(time.RFC3339Nano),
						Component:       scriptInfo.Name,
						SoftwareVersion: scriptInfo.Version,
						TaskID:          scriptInfo.Params["ONEINSTACK_TASK_ID"],
						Action:          mainAction,
						Phase:           "rollback",
						Step:            "rollback",
						Result:          "failed",
						DurationMS:      time.Since(rollbackStartedAt).Milliseconds(),
						ResourceType:    "component",
						Resource:        scriptInfo.Name,
						ErrorCode:       lifecycleErrorCode("rollback", rollbackErr),
						ErrorSummary:    sanitizeLifecycleValue(rollbackErr.Error(), 512),
						Message:         "rollback action failed; manual recovery is required",
					})
					return fmt.Errorf("%w; rollback failed: %v", failure, rollbackErr)
				}
				writeLifecycleLog(output, lifecycleLogEntry{
					Timestamp:       time.Now().UTC().Format(time.RFC3339Nano),
					Component:       scriptInfo.Name,
					SoftwareVersion: scriptInfo.Version,
					TaskID:          scriptInfo.Params["ONEINSTACK_TASK_ID"],
					Action:          mainAction,
					Phase:           "rollback",
					Step:            "rollback",
					Result:          "succeeded",
					DurationMS:      time.Since(rollbackStartedAt).Milliseconds(),
					ResourceType:    "component",
					Resource:        scriptInfo.Name,
					Message:         "rollback action completed",
				})
			}
			return failure
		}
		if observer != nil {
			observer.OnActionComplete(action.name)
		}
		writeLifecycleLog(output, lifecycleLogEntry{
			Timestamp:       time.Now().UTC().Format(time.RFC3339Nano),
			Component:       scriptInfo.Name,
			SoftwareVersion: scriptInfo.Version,
			TaskID:          scriptInfo.Params["ONEINSTACK_TASK_ID"],
			Action:          mainAction,
			Phase:           action.name,
			Step:            step,
			Result:          "succeeded",
			DurationMS:      time.Since(startedAt).Milliseconds(),
			ResourceType:    "component",
			Resource:        scriptInfo.Name,
			Message:         action.name + " action completed",
		})
	}
	return nil
}

func isServiceControlAction(action string) bool {
	switch strings.ToLower(strings.TrimSpace(action)) {
	case "status", "start", "stop", "restart", "reload", "configget", "configapply":
		return true
	default:
		return false
	}
}

func (sm *ScriptManager) runAction(actionPath, workingDir string, params map[string]string, timeout time.Duration, output *os.File) error {
	return sm.runActionContext(
		context.Background(),
		"",
		actionPath,
		workingDir,
		params,
		timeout,
		output,
		nil,
		lifecycleLogContext{output: output},
	)
}

type lifecycleLogContext struct {
	component       string
	softwareVersion string
	taskID          string
	mainAction      string
	phase           string
	step            string
	output          io.Writer
	stderr          io.Writer
}

func (sm *ScriptManager) runActionContext(
	parent context.Context,
	actionName string,
	actionPath string,
	workingDir string,
	params map[string]string,
	timeout time.Duration,
	output io.Writer,
	observer ExecutionObserver,
	logContext lifecycleLogContext,
) error {
	info, err := os.Lstat(actionPath)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("action path is not a regular file")
	}
	if timeout <= 0 {
		timeout = 30 * time.Minute
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "bash", actionPath)
	cmd.Dir = workingDir
	cmd.Stdout = output
	cmd.Stderr = output
	if logContext.stderr != nil {
		cmd.Stderr = logContext.stderr
	}
	// Replace task-provided variables instead of appending duplicate names.
	// On Unix, duplicate environment keys have implementation-dependent lookup
	// behavior; a stale MYSQL_PASSWORD from the Panel process could otherwise
	// override the password for the current installation task.
	overrides := make(map[string]string, len(params))
	for key, value := range params {
		overrides[key] = value
	}
	cmd.Env = make([]string, 0, len(os.Environ())+len(params)+1)
	for _, entry := range os.Environ() {
		key, _, hasValue := strings.Cut(entry, "=")
		if hasValue {
			if _, overridden := overrides[key]; overridden {
				continue
			}
		}
		cmd.Env = append(cmd.Env, entry)
	}
	for key, value := range params {
		cmd.Env = append(cmd.Env, key+"="+value)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return os.ErrProcessDone
		}
		processGroupID := cmd.Process.Pid
		err := syscall.Kill(-processGroupID, syscall.SIGTERM)
		go func() {
			timer := time.NewTimer(processCancelGracePeriod)
			defer timer.Stop()
			<-timer.C
			if ctx.Err() != nil {
				_ = syscall.Kill(-processGroupID, syscall.SIGKILL)
			}
		}()
		return err
	}
	cmd.WaitDelay = processCancelGracePeriod
	progressReader, progressWriter, err := os.Pipe()
	if err != nil {
		return fmt.Errorf("create script progress pipe: %w", err)
	}
	defer progressReader.Close()
	cmd.ExtraFiles = []*os.File{progressWriter}
	cmd.Env = append(cmd.Env, "ONEINSTACK_PROGRESS_FD=3")

	progressDone := make(chan struct{})
	stopProgressClose := context.AfterFunc(ctx, func() {
		_ = progressReader.Close()
	})
	defer stopProgressClose()
	go func() {
		defer close(progressDone)
		consumeProgressEvents(progressReader, actionName, observer, logContext)
	}()

	if err := cmd.Start(); err != nil {
		_ = progressWriter.Close()
		<-progressDone
		return err
	}
	_ = progressWriter.Close()
	runErr := cmd.Wait()
	if ctx.Err() != nil {
		// A descendant process may keep the inherited progress FD open after
		// the action process has been terminated. Do not let that stale FD
		// prevent the canceled task from reaching its terminal state.
		_ = progressReader.Close()
	}
	<-progressDone
	// A canceled parent must never be reported as a successful action just
	// because the shell happened to exit cleanly after receiving SIGTERM.
	// This is especially important for service actions: systemctl may finish
	// its client process while the service job is still being interrupted.
	if parent.Err() != nil {
		return parent.Err()
	}
	if ctx.Err() != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return fmt.Errorf("action exceeded timeout %s", timeout)
		}
		return ctx.Err()
	}
	if runErr != nil {
		var exitErr *exec.ExitError
		if errors.As(runErr, &exitErr) {
			if status, ok := exitErr.Sys().(syscall.WaitStatus); ok && status.Signaled() {
				// Correlate unexpected signals with the host journal without logging arguments or environment.
				if logContext.output != nil {
					_, _ = fmt.Fprintf(logContext.output,
						"ACTION_TERMINATED time=%s pid=%d signal=%d timeout=%s parent_canceled=false action_timeout=false\n",
						time.Now().UTC().Format(time.RFC3339Nano), cmd.Process.Pid, status.Signal(), timeout)
				}
				return &ActionTerminatedError{Cause: runErr}
			}
		}
		return runErr
	}
	return nil
}

type structuredProgress struct {
	Type    string `json:"type"`
	Percent int    `json:"percent"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

type lifecycleLogEntry struct {
	Timestamp       string `json:"timestamp"`
	Component       string `json:"component"`
	SoftwareVersion string `json:"softwareVersion"`
	TaskID          string `json:"taskId"`
	Action          string `json:"action"`
	Phase           string `json:"phase"`
	Step            string `json:"step"`
	Result          string `json:"result"`
	DurationMS      int64  `json:"durationMs"`
	ResourceType    string `json:"resourceType"`
	Resource        string `json:"resource"`
	ErrorCode       string `json:"errorCode"`
	ErrorSummary    string `json:"errorSummary"`
	Message         string `json:"message"`
}

func consumeProgressEvents(
	reader io.Reader,
	actionName string,
	observer ExecutionObserver,
	logContext lifecycleLogContext,
) {
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 1024), 64*1024)
	for scanner.Scan() {
		var event structuredProgress
		if err := json.Unmarshal(scanner.Bytes(), &event); err != nil {
			continue
		}
		if event.Type != "progress" || event.Percent < 0 || event.Percent > 100 ||
			!progressCodePattern.MatchString(event.Code) {
			continue
		}
		event.Message = sanitizeProgressMessage(event.Message)
		if event.Message == "" {
			continue
		}
		if logContext.output != nil {
			writeLifecycleLog(logContext.output, lifecycleLogEntry{
				Timestamp:       time.Now().UTC().Format(time.RFC3339Nano),
				Component:       logContext.component,
				SoftwareVersion: logContext.softwareVersion,
				TaskID:          logContext.taskID,
				Action:          logContext.mainAction,
				Phase:           logContext.phase,
				Step:            event.Code,
				Result:          "progress",
				ResourceType:    "component",
				Resource:        logContext.component,
				Message:         event.Message,
			})
		}
		if observer != nil {
			observer.OnActionProgress(actionName, event.Percent, event.Code, event.Message)
		}
	}
}

func writeLifecycleLog(output io.Writer, entry lifecycleLogEntry) {
	if output == nil {
		return
	}
	encoded, err := json.Marshal(entry)
	if err != nil {
		return
	}
	_, _ = output.Write(append(encoded, '\n'))
}

func taskIDFromLogPath(logPath string) string {
	name := strings.TrimSuffix(filepath.Base(logPath), filepath.Ext(logPath))
	return strings.TrimPrefix(name, "task_")
}

func lifecycleErrorCode(action string, err error) string {
	var provider interface{ ErrorCode() string }
	if errors.As(err, &provider) && provider.ErrorCode() != "" {
		return provider.ErrorCode()
	}
	action = strings.ToUpper(strings.TrimSpace(action))
	if action == "" {
		action = "ACTION"
	}
	suffix := "FAILED"
	if errors.Is(err, context.Canceled) {
		suffix = "CANCELED"
	} else if errors.Is(err, context.DeadlineExceeded) || strings.Contains(err.Error(), "exceeded timeout") {
		suffix = "TIMEOUT"
	}
	return action + "_" + suffix
}

var scriptErrorCodePattern = regexp.MustCompile(`(?m)^ERROR_CODE=([A-Z][A-Z0-9_]{1,63})$`)

func extractScriptErrorCode(value string) string {
	match := scriptErrorCodePattern.FindStringSubmatch(value)
	if len(match) != 2 {
		return ""
	}
	return match[1]
}

func sanitizeLifecycleValue(value string, limit int) string {
	value = strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, value))
	if len(value) > limit {
		value = value[:limit]
	}
	return value
}

func sanitizeProgressMessage(message string) string {
	message = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, strings.TrimSpace(message))
	if len(message) > 256 {
		message = message[:256]
	}
	return message
}

func secretParameterValues(scriptInfo *ScriptInfo) []string {
	secretNames := make(map[string]struct{})
	for _, spec := range scriptInfo.ParameterSpecs {
		if spec.Secret || spec.Type == "password" {
			secretNames[parameterEnvironmentName(spec)] = struct{}{}
		}
	}
	var values []string
	for key, value := range scriptInfo.Params {
		upperKey := strings.ToUpper(key)
		_, declaredSecret := secretNames[key]
		if !declaredSecret &&
			!strings.Contains(upperKey, "PASSWORD") &&
			!strings.Contains(upperKey, "SECRET") &&
			!strings.Contains(upperKey, "TOKEN") &&
			!strings.HasSuffix(upperKey, "_PWD") {
			continue
		}
		if value != "" {
			values = append(values, value)
		}
	}
	return values
}

func parameterEnvironmentName(spec ParameterSpec) string {
	if value := strings.TrimSpace(spec.Env); value != "" {
		return value
	}
	return strings.ToUpper(strings.NewReplacer("-", "_", ".", "_").Replace(strings.TrimSpace(spec.Name)))
}

type redactingWriter struct {
	mu        sync.Mutex
	target    io.Writer
	secrets   []string
	maxSecret int
	pending   string
}

func newRedactingWriter(target io.Writer, secrets []string) *redactingWriter {
	writer := &redactingWriter{target: target}
	seen := make(map[string]struct{})
	for _, secret := range secrets {
		if secret == "" {
			continue
		}
		if _, exists := seen[secret]; exists {
			continue
		}
		seen[secret] = struct{}{}
		writer.secrets = append(writer.secrets, secret)
		if len(secret) > writer.maxSecret {
			writer.maxSecret = len(secret)
		}
	}
	return writer
}

func (w *redactingWriter) Write(data []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	originalLength := len(data)
	if len(w.secrets) == 0 {
		w.pending += string(data)
		for {
			lineEnd := strings.IndexByte(w.pending, '\n')
			if lineEnd < 0 {
				return originalLength, nil
			}
			if _, err := io.WriteString(w.target, redactExactValues(w.pending[:lineEnd+1], nil)); err != nil {
				return 0, err
			}
			w.pending = w.pending[lineEnd+1:]
		}
	}
	w.pending += string(data)
	retain := w.maxSecret - 1
	if retain < 255 {
		retain = 255
	}
	flushAt := len(w.pending) - retain
	if flushAt <= 0 {
		return originalLength, nil
	}
	for _, secret := range w.secrets {
		searchFrom := flushAt - len(secret) + 1
		if searchFrom < 0 {
			searchFrom = 0
		}
		for index := searchFrom; index < flushAt; index++ {
			available := min(len(secret), len(w.pending)-index)
			if index+len(secret) > flushAt &&
				w.pending[index:index+available] == secret[:available] {
				flushAt = index
				break
			}
		}
	}
	if flushAt <= 0 {
		return originalLength, nil
	}
	chunk := redactExactValues(w.pending[:flushAt], w.secrets)
	if _, err := io.WriteString(w.target, chunk); err != nil {
		return 0, err
	}
	w.pending = w.pending[flushAt:]
	return originalLength, nil
}

func (w *redactingWriter) Flush() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.pending == "" {
		return nil
	}
	_, err := io.WriteString(w.target, redactExactValues(w.pending, w.secrets))
	w.pending = ""
	return err
}

func redactExactValues(value string, secrets []string) string {
	for _, secret := range secrets {
		value = strings.ReplaceAll(value, secret, "[REDACTED]")
	}
	return sensitiveLogAssignmentPattern.ReplaceAllString(value, `${1}${2}[REDACTED]`)
}

func (scriptInfo *ScriptInfo) timeout(action string) time.Duration {
	if timeout := scriptInfo.Timeouts[action]; timeout > 0 {
		return timeout
	}
	return 30 * time.Minute
}

func acquireComponentExecution(component string) (func(), bool) {
	value, _ := componentExecutionLocks.LoadOrStore(component, make(chan struct{}, 1))
	lock := value.(chan struct{})
	select {
	case lock <- struct{}{}:
		return func() { <-lock }, true
	default:
		return func() {}, false
	}
}

func validateParameters(scriptInfo *ScriptInfo) error {
	if scriptInfo.Params == nil {
		scriptInfo.Params = make(map[string]string)
	}
	if scriptInfo.Name == "php" {
		if scriptInfo.Params["ONEINSTACK_PHP_RUNTIME_ERROR"] != "" {
			return errors.New(scriptInfo.Params["ONEINSTACK_PHP_RUNTIME_ERROR"])
		}
		if scriptInfo.Params["ONEINSTACK_PHP_PARALLEL_REQUIRED"] == "true" {
			declared := false
			for _, spec := range scriptInfo.ParameterSpecs {
				if spec.Name == "parallel-runtime" && parameterEnvironmentName(spec) == "PARALLEL_RUNTIME" && spec.Type == "boolean" {
					declared = true
					break
				}
			}
			if !declared || scriptInfo.Params["PARALLEL_RUNTIME"] != "true" {
				return errors.New("PHP_PARALLEL_RUNTIME_UNSUPPORTED: this component package cannot maintain a parallel PHP runtime; use a compatible package")
			}
		}
	}
	for _, spec := range scriptInfo.ParameterSpecs {
		switch strings.ToUpper(strings.NewReplacer("-", "_", ".", "_").Replace(spec.Name)) {
		case "PATH", "LD_PRELOAD", "LD_LIBRARY_PATH", "BASH_ENV", "ENV", "SHELLOPTS", "IFS", "CDPATH":
			return fmt.Errorf("component parameter %s is reserved", spec.Name)
		}
		envName := parameterEnvironmentName(spec)
		readOnlyStatus := strings.EqualFold(scriptInfo.ActionName, "status")
		nonInstallingAction := readOnlyStatus || strings.EqualFold(scriptInfo.ActionName, "uninstall") ||
			strings.EqualFold(scriptInfo.ActionName, "configGet") || strings.EqualFold(scriptInfo.ActionName, "configApply") ||
			strings.EqualFold(scriptInfo.ActionName, "credentialGet") ||
			isServiceControlAction(scriptInfo.ActionName)
		value := scriptInfo.Params[envName]
		if value == "" && spec.Default != "" &&
			!(readOnlyStatus && spec.Type == "port" && spec.Default == "0") {
			value = spec.Default
			scriptInfo.Params[envName] = value
		}
		// Required parameters describe the inputs needed to create or configure a
		// component. They must not prevent an uninstall or a read-only status
		// probe: secret installation inputs are intentionally not retained, and
		// neither action needs them to inspect an existing component.
		if spec.Required && value == "" && !nonInstallingAction {
			return fmt.Errorf("component parameter %s is required", spec.Name)
		}
		if value == "" {
			continue
		}
		if strings.ContainsRune(value, 0) || len(value) > 4096 {
			return fmt.Errorf("component parameter %s contains invalid data", spec.Name)
		}
		switch spec.Type {
		case "integer":
			if _, err := strconv.ParseInt(value, 10, 64); err != nil {
				return fmt.Errorf("component parameter %s must be an integer", spec.Name)
			}
		case "port":
			// Read-only status probes may use 0 as a manifest sentinel for
			// "port not supplied". The probe must not be blocked by an
			// installation-only port parameter that it does not consume.
			if readOnlyStatus && !spec.Required && value == "0" {
				continue
			}
			port, err := strconv.Atoi(value)
			if err != nil || port < 1 || port > 65535 {
				return fmt.Errorf("component parameter %s must be a valid port", spec.Name)
			}
		case "boolean":
			if value != "true" && value != "false" {
				return fmt.Errorf("component parameter %s must be true or false", spec.Name)
			}
		case "path":
			cleaned := filepath.Clean(value)
			if !filepath.IsAbs(value) || cleaned != value || cleaned == string(os.PathSeparator) {
				return fmt.Errorf("component parameter %s must be a normalized absolute path", spec.Name)
			}
		case "string", "password":
		default:
			return fmt.Errorf("component parameter %s has unsupported type %s", spec.Name, spec.Type)
		}
	}
	return nil
}

// ValidateParameters exposes the component manifest validation for callers
// that need to reject invalid installation requests before task creation.
func ValidateParameters(scriptInfo *ScriptInfo) error {
	return validateParameters(scriptInfo)
}

// updateSoftwareStatus 更新软件状态
func (sm *ScriptManager) updateSoftwareStatus(params *input.InstallParams, status int, logFileName string) {
	if params == nil || app.DB() == nil {
		return
	}
	stateRow, err := findSoftwareStateRow(app.DB(), params)
	if err != nil {
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			fmt.Printf("Find software state row failed: %v\n", err)
		}
		return
	}
	app.DB().Model(&models.Software{}).
		Where("id = ?", stateRow.Id).
		Updates(map[string]interface{}{
			"status": status,
			"log":    logFileName,
		})
}

func effectiveSoftwarePort(params *input.InstallParams, scriptInfo *ScriptInfo) string {
	if params != nil {
		if port := strings.TrimSpace(params.Port); port != "" {
			return port
		}
	}
	if scriptInfo != nil {
		for _, spec := range scriptInfo.ParameterSpecs {
			if !strings.EqualFold(strings.TrimSpace(spec.Type), "port") {
				continue
			}
			if port := strings.TrimSpace(scriptInfo.Params[parameterEnvironmentName(spec)]); port != "" {
				return port
			}
		}
	}
	key := ""
	if params != nil {
		key = params.Key
	}
	component := ""
	if scriptInfo != nil {
		component = scriptInfo.Name
	}
	return models.DefaultSoftwarePort(key, component)
}

// updateSoftwareInstallInfo 更新软件安装信息
func (sm *ScriptManager) updateSoftwareInstallInfo(
	params *input.InstallParams,
	installed bool,
	version string,
	packageVersions ...string,
) error {
	return sm.updateSoftwareInstallInfoWithRuntimeParameters(params, installed, version, nil, "", packageVersions...)
}

func (sm *ScriptManager) updateSoftwareInstallInfoWithRuntimeParameters(
	params *input.InstallParams,
	installed bool,
	version string,
	runtimeParameters map[string]string,
	credentialCiphertext string,
	packageVersions ...string,
) error {
	if params == nil || app.DB() == nil {
		return errors.New("software install state database is unavailable")
	}
	packageVersion := ""
	port := ""
	if len(packageVersions) > 0 {
		packageVersion = strings.TrimSpace(packageVersions[0])
	}
	if len(packageVersions) > 1 {
		port = strings.TrimSpace(packageVersions[1])
	}
	if installed {
		return app.DB().Transaction(func(tx *gorm.DB) error {
			stateRow, err := findSoftwareStateRow(tx, params)
			if err != nil {
				return fmt.Errorf("find software state row: %w", err)
			}
			clearQuery := tx.Model(&models.Software{}).Where("`key` = ? AND id <> ?", params.Key, stateRow.Id)
			if params.Key == "php" {
				var installedRows []models.Software
				if err := tx.Where("`key` = ? AND installed = ?", "php", true).Find(&installedRows).Error; err != nil {
					return err
				}
				ids := []int{}
				slot := componentstate.PHPRuntimeSlot(version, params.Parameters)
				for _, row := range installedRows {
					values, err := componentstate.ParsePHPRuntimeParameters(row.RuntimeParamsJSON)
					if err != nil {
						return err
					}
					rowVersion := strings.TrimSpace(row.InstallVersion)
					if rowVersion == "" {
						rowVersion = row.Version
					}
					if componentstate.PHPRuntimeSlot(rowVersion, values) == slot {
						ids = append(ids, row.Id)
					}
				}
				clearQuery = clearQuery.Where("id IN ?", ids)
			}
			if err := clearQuery.Updates(map[string]interface{}{
				"installed":                    false,
				"install_version":              "",
				"installed_package_version":    "",
				"credential_params_ciphertext": "",
				"is_update":                    false,
			}).Error; err != nil {
				return err
			}
			updates := map[string]interface{}{
				"installed":                    true,
				"install_version":              version,
				"installed_package_version":    packageVersion,
				"http_port":                    strings.TrimSpace(port),
				"runtime_params":               persistedRuntimeParameters(params, port, runtimeParameters),
				"credential_params_ciphertext": credentialCiphertext,
				"is_update":                    false,
				"install_time":                 time.Now(),
			}
			if params.TengineMigration != nil && params.Key == "tengine" {
				updates["origin"] = ""
				updates["legacy_metadata"] = ""
			}
			result := tx.Model(&models.Software{}).Where("id = ?", stateRow.Id).Updates(updates)
			if result.Error != nil {
				return result.Error
			}
			if result.RowsAffected == 0 {
				return errors.New("software state row was not updated")
			}
			return nil
		})
	}
	removeQuery := app.DB().Model(&models.Software{}).Where("`key` = ? AND installed = ?", params.Key, true)
	if params.Key == "php" {
		removeQuery = removeQuery.Where("install_version = ? OR version = ?", params.Version, params.Version)
	}
	return removeQuery.Updates(map[string]interface{}{
		"installed":                    false,
		"install_version":              "",
		"installed_package_version":    "",
		"http_port":                    "",
		"runtime_params":               "",
		"credential_params_ciphertext": "",
		"is_update":                    false,
		"status":                       models.Soft_Status_Default,
	}).Error
}

func installCredentialCiphertext(info *ScriptInfo) (string, error) {
	if info == nil {
		return "", nil
	}
	credentials := make(map[string]string)
	for _, spec := range info.ParameterSpecs {
		if !spec.Secret && !strings.EqualFold(strings.TrimSpace(spec.Type), "password") {
			continue
		}
		envName := strings.TrimSpace(spec.Env)
		if envName == "" {
			envName = strings.ToUpper(strings.NewReplacer("-", "_", ".", "_").Replace(strings.TrimSpace(spec.Name)))
		}
		value := info.Params[envName]
		name := componentstate.NormalizeParameterName(spec.Name)
		if name != "" && value != "" {
			credentials[name] = value
		}
	}
	if len(credentials) == 0 {
		return "", nil
	}
	encoded, err := json.Marshal(credentials)
	if err != nil {
		return "", fmt.Errorf("encode software install credentials: %w", err)
	}
	ciphertext, err := utils.EncryptCredential(string(encoded), utils.CredentialPurposeSoftwareInstall)
	if err != nil {
		return "", fmt.Errorf("encrypt software install credentials: %w", err)
	}
	return ciphertext, nil
}

func persistedRuntimeParameters(params *input.InstallParams, port string, effective ...map[string]string) string {
	if params == nil {
		return ""
	}
	values := make(map[string]string)
	for key, value := range params.Parameters {
		if !persistableRuntimeParameter(key, value) {
			continue
		}
		values[componentstate.NormalizeParameterName(key)] = strings.TrimSpace(value)
	}
	for _, parameters := range effective {
		for key, value := range parameters {
			if !persistableRuntimeParameter(key, value) {
				continue
			}
			values[componentstate.NormalizeParameterName(key)] = strings.TrimSpace(value)
		}
	}
	if strings.TrimSpace(port) != "" {
		values["port"] = strings.TrimSpace(port)
	}
	if len(values) == 0 {
		return ""
	}
	encoded, err := json.Marshal(values)
	if err != nil {
		return ""
	}
	return string(encoded)
}

func persistableRuntimeParameter(key, value string) bool {
	normalized := componentstate.NormalizeParameterName(key)
	if normalized == "" || strings.TrimSpace(value) == "" || componentstate.IsSensitiveParameter(normalized) {
		return false
	}
	return !scriptregistry.IsServerOwnedInstallParameterName(key) || componentstate.IsStateRootParameter(key)
}

func persistManagedOwnership(info *ScriptInfo, params *input.InstallParams, runtimeParameters map[string]string) error {
	if info == nil || params == nil || strings.EqualFold(info.ActionName, "uninstall") || isServiceControlAction(info.ActionName) {
		return nil
	}
	parameters := make(map[string]string, len(runtimeParameters))
	for key, value := range runtimeParameters {
		if !persistableRuntimeParameter(key, value) {
			continue
		}
		parameters[componentstate.NormalizeParameterName(key)] = strings.TrimSpace(value)
	}
	stateRoot := "/var/lib/oneinstack/components"
	for key, value := range parameters {
		if componentstate.IsStateRootParameter(key) && strings.TrimSpace(value) != "" {
			stateRoot = strings.TrimSpace(value)
			break
		}
	}
	purgePaths := make([]string, 0)
	for _, spec := range info.ParameterSpecs {
		if spec.Secret || strings.EqualFold(strings.TrimSpace(spec.Type), "password") ||
			(!spec.Purge && !componentstate.IsLegacyPurgeParameter(spec.Name)) {
			continue
		}
		name := componentstate.NormalizeParameterName(spec.Name)
		value := strings.TrimSpace(parameters[name])
		if value != "" {
			purgePaths = append(purgePaths, value)
		}
	}
	state := &componentstate.Ownership{
		SchemaVersion:   componentstate.OwnershipSchemaVersion,
		Component:       strings.ToLower(strings.TrimSpace(info.Name)),
		SoftwareVersion: strings.TrimSpace(params.Version),
		PackageVersion:  strings.TrimSpace(info.PackageVersion),
		Parameters:      parameters,
		PurgePaths:      purgePaths,
	}
	return componentstate.Write(filepath.Join(filepath.Clean(stateRoot), state.Component), state)
}

func removeManagedOwnership(info *ScriptInfo) error {
	if info == nil || info.Source == models.SoftwareOriginOneinstackScript {
		return nil
	}
	stateRoot := "/var/lib/oneinstack/components"
	for _, spec := range info.ParameterSpecs {
		if !componentstate.IsStateRootParameter(spec.Name) {
			continue
		}
		envName := strings.TrimSpace(spec.Env)
		if envName == "" {
			envName = strings.ToUpper(strings.NewReplacer("-", "_", ".", "_").Replace(strings.TrimSpace(spec.Name)))
		}
		if value := strings.TrimSpace(info.Params[envName]); value != "" {
			stateRoot = value
		}
		break
	}
	component := strings.ToLower(strings.TrimSpace(info.Name))
	if component == "" {
		return errors.New("component name is unavailable")
	}
	return componentstate.Remove(filepath.Join(filepath.Clean(stateRoot), component))
}

// runtimeParametersFromScriptInfo captures the values after manifest defaults
// have been applied. This keeps the database record faithful to the actual
// shell environment instead of recording only caller-supplied parameters.
func runtimeParametersFromScriptInfo(info *ScriptInfo) map[string]string {
	if info == nil {
		return nil
	}
	result := make(map[string]string)
	for _, spec := range info.ParameterSpecs {
		if spec.Secret || strings.EqualFold(strings.TrimSpace(spec.Type), "password") {
			continue
		}
		envName := strings.TrimSpace(spec.Env)
		if envName == "" {
			envName = strings.ToUpper(strings.NewReplacer("-", "_", ".", "_").Replace(strings.TrimSpace(spec.Name)))
		}
		if value := strings.TrimSpace(info.Params[envName]); value != "" {
			result[spec.Name] = value
		}
	}
	return result
}

func isSecretInstallParameter(key string) bool {
	name := compactInstallParameterName(key)
	return name == "password" || strings.HasSuffix(name, "password") || name == "pwd"
}

func compactInstallParameterName(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	return strings.NewReplacer("-", "", "_", "", ".", "", " ", "").Replace(value)
}

func canonicalRuntimeParameterName(key string) (string, bool) {
	switch compactInstallParameterName(key) {
	case "port", "mysqlport":
		return "mysql-port", true
	case "mariadbport":
		return "mariadb-port", true
	case "mariadbbindaddress":
		return "mariadb-bind-address", true
	case "caddyport":
		return "caddy-port", true
	case "redisport":
		return "redis-port", true
	case "mongodbport":
		return "mongodb-port", true
	case "mongodbbindip":
		return "mongodb-bind-ip", true
	case "mongodbadminusername":
		return "mongodb-admin-username", true
	case "redisbind":
		return "redis-bind", true
	case "redisusername":
		return "redis-username", true
	case "mysqlbindaddress":
		return "mysql-bind-address", true
	case "mysqlusername", "databaseusername":
		return "mysql-username", true
	case "installdir":
		return "install-dir", true
	case "datadir":
		return "data-dir", true
	case "logdir":
		return "log-dir", true
	case "webroot":
		return "web-root", true
	case "webvhostroot":
		return "web-vhost-root", true
	case "phpfmpsocket":
		return "php-fpm-socket", true
	case "runuser":
		return "run-user", true
	case "rungroup":
		return "run-group", true
	case "componentstatedir":
		return "component-state-dir", true
	case "socketpath", "socket":
		return "socket-path", true
	case "phpmemorylimit":
		return "php-memory-limit", true
	default:
		return "", false
	}
}

// findSoftwareStateRow resolves the catalog row that owns the durable
// installation state. Custom versions are recorded in the matching catalog
// version-line row, while exact catalog versions keep their existing row.
func findSoftwareStateRow(db *gorm.DB, params *input.InstallParams) (models.Software, error) {
	if db == nil || params == nil {
		return models.Software{}, gorm.ErrRecordNotFound
	}

	var stateRow models.Software
	if params.Key == "php" && strings.TrimSpace(params.Version) != "" {
		// Catalog refreshes may add an exact-release row after an older version
		// line row recorded this installed release. Maintain the installed row
		// rather than writing task/uninstall state into the new catalog row.
		err := db.Where("`key` = ? AND installed = ? AND (install_version = ? OR (install_version = '' AND version = ?))",
			"php", true, params.Version, params.Version).Order("install_time DESC, id DESC").First(&stateRow).Error
		if err == nil {
			return stateRow, nil
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return models.Software{}, err
		}
	}
	result := db.
		Where("`key` = ? AND version = ?", params.Key, params.Version).
		First(&stateRow)
	if result.Error == nil {
		return stateRow, nil
	}
	if !errors.Is(result.Error, gorm.ErrRecordNotFound) {
		return models.Software{}, result.Error
	}

	var candidates []models.Software
	// The published version line owns custom-version state persistence. Do not
	// require the legacy allow_custom_version flag here; older synced catalogs
	// may have the line but not that derived flag.
	if err := db.
		Where("`key` = ? AND catalog_managed = ? AND version_line <> ''", params.Key, true).
		Order("catalog_visible DESC, version_order ASC, id ASC").
		Find(&candidates).Error; err != nil {
		return models.Software{}, err
	}
	for _, candidate := range candidates {
		if scriptregistry.SupportsSoftwareVersion([]string{candidate.VersionLine}, params.Version) {
			return candidate, nil
		}
	}
	return models.Software{}, gorm.ErrRecordNotFound
}

// CleanupTempFiles 清理临时文件
func (sm *ScriptManager) CleanupTempFiles(olderThan time.Duration) error {
	entries, err := os.ReadDir(sm.tempDir)
	if err != nil {
		return err
	}

	cutoff := time.Now().Add(-olderThan)

	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil {
			continue
		}

		if info.ModTime().Before(cutoff) {
			filePath := filepath.Join(sm.tempDir, entry.Name())
			os.Remove(filePath)
		}
	}

	return nil
}

// GetScriptTemplate 获取脚本模板
func (sm *ScriptManager) GetScriptTemplate(scriptType ScriptType) (string, error) {
	templatePath := fmt.Sprintf("scripts/templates/%s.template", scriptType)

	content, err := os.ReadFile(templatePath)
	if err != nil {
		return "", fmt.Errorf("template not found: %s", templatePath)
	}

	return string(content), nil
}
