package panelbackup

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	BackupSchemaVersion = 1
	EncryptionSchema    = 1

	StatusIdle          = "idle"
	StatusValidating    = "validating"
	StatusStopping      = "stopping"
	StatusRestoring     = "restoring"
	StatusHealthCheck   = "health_checking"
	StatusSucceeded     = "succeeded"
	StatusFailed        = "failed"
	StatusRolledBack    = "rolled_back"
	StatusRollbackError = "rollback_failed"
)

var (
	ErrNotFound          = errors.New("panel backup not found")
	ErrInvalidBackup     = errors.New("invalid panel backup")
	ErrInvalidPassphrase = errors.New("invalid panel backup passphrase")
	ErrRestoreBusy       = errors.New("panel restore is already running")
	ErrRecoveryNeeded    = errors.New("an interrupted panel restore must be recovered")
	ErrWebServerMismatch = errors.New("panel backup Web Server mismatch")
)

// WebServerMismatchError prevents a database snapshot from being restored
// onto a different Web Server runtime. The Panel backup does not contain the
// Web Server binary, systemd unit, or its managed configuration tree, so
// silently restoring only the Panel records would leave the installation in
// a mixed state.
type WebServerMismatchError struct {
	BackupComponent  string
	CurrentComponent string
}

func (e *WebServerMismatchError) Error() string {
	if e == nil {
		return ErrWebServerMismatch.Error()
	}
	backup := webServerDisplayName(e.BackupComponent)
	current := webServerDisplayName(e.CurrentComponent)
	return fmt.Sprintf(
		"PANEL_BACKUP_WEB_SERVER_MISMATCH: 备份中的 Web Server 为 %s，当前运行 Web Server 为 %s，请切换到 %s 后再恢复",
		backup, current, backup,
	)
}

func (e *WebServerMismatchError) Unwrap() error {
	return ErrWebServerMismatch
}

func webServerDisplayName(component string) string {
	switch strings.ToLower(strings.TrimSpace(component)) {
	case "nginx":
		return "Nginx"
	case "openresty":
		return "OpenResty"
	case "tengine":
		return "Tengine"
	case "apache":
		return "Apache HTTP Server"
	case "caddy":
		return "Caddy"
	case "unavailable":
		return "未检测到唯一可用 Web Server"
	default:
		return "未知 Web Server"
	}
}

// RestoreFailureMessage returns a safe status message for restore failures.
// It deliberately does not expose filesystem, SQL, or command details.
func RestoreFailureMessage(err error) string {
	if errors.Is(err, ErrWebServerMismatch) {
		return "备份与当前 Web Server 不兼容，未修改现有配置和数据"
	}
	if ValidationStageOf(err) != "unknown" {
		return ValidationFailureMessage(err)
	}
	return "Panel 恢复执行失败"
}

// ValidationStage identifies the safe, high-level stage at which a backup
// failed validation. It is intentionally free of paths, SQL, and secrets.
type ValidationStage string

const (
	ValidationStageIntegrity ValidationStage = "integrity"
	ValidationStageDecrypt   ValidationStage = "decrypt"
	ValidationStageManifest  ValidationStage = "manifest"
	ValidationStageConfig    ValidationStage = "config"
	ValidationStageDatabase  ValidationStage = "database"
)

type validationStageError struct {
	stage ValidationStage
	err   error
}

func (e *validationStageError) Error() string { return string(e.stage) + ": " + e.err.Error() }
func (e *validationStageError) Unwrap() error { return e.err }

func withValidationStage(stage ValidationStage, err error) error {
	if err == nil {
		return nil
	}
	return &validationStageError{stage: stage, err: err}
}

// ValidationStageOf returns a coarse validation stage for safe diagnostics.
func ValidationStageOf(err error) ValidationStage {
	var stageErr *validationStageError
	if errors.As(err, &stageErr) {
		return stageErr.stage
	}
	return "unknown"
}

// BackupFormatError describes only public file-format facts, never host paths.
type BackupFormatError struct{ Kind string }

func (e *BackupFormatError) Error() string { return "invalid panel backup format: " + e.Kind }
func (e *BackupFormatError) Unwrap() error { return ErrInvalidBackup }

// ValidationFailureMessage is safe to persist in restore status and logs.
// It deliberately omits the wrapped error because it may contain paths or
// implementation details from the host.
func ValidationFailureMessage(err error) string {
	var format *BackupFormatError
	if errors.As(err, &format) {
		switch format.Kind {
		case "short":
			return "备份文件为空或过短，无法读取 OneinStack 备份头"
		case "magic":
			return "文件不是 OneinStack 加密备份，请上传面板导出的 .onebak 文件"
		case "header":
			return "备份头已损坏或版本不受支持，请重新导出备份"
		case "payload":
			return "备份数据不完整或已损坏，请重新上传完整备份"
		case "limit":
			return "备份文件超过允许的大小限制"
		}
	}
	switch ValidationStageOf(err) {
	case ValidationStageIntegrity:
		return "备份文件完整性校验失败"
	case ValidationStageDecrypt:
		return "备份解密校验失败"
	case ValidationStageManifest:
		return "备份清单校验失败"
	case ValidationStageConfig:
		return "备份配置校验失败"
	case ValidationStageDatabase:
		return "备份数据库校验失败"
	default:
		return "备份恢复预检失败"
	}
}

type Config struct {
	BasePath        string
	ConfigPath      string
	DatabasePath    string
	CertificatePath string
	BackupRoot      string
	MaxBackupBytes  int64
	MaxFiles        int
	// WebServerDetector is evaluated immediately before restore. It is kept
	// as a callback so the backup package does not make the website service a
	// required dependency for standalone archive operations and tests.
	WebServerDetector func() (string, error)
}

type CreateOptions struct {
	Passphrase          string
	IncludeCertificates bool
}

type BackupInfo struct {
	ID                   string    `json:"id"`
	FileName             string    `json:"fileName"`
	CreatedAt            time.Time `json:"createdAt"`
	PanelVersion         string    `json:"panelVersion"`
	Size                 int64     `json:"size"`
	SHA256               string    `json:"sha256"`
	FileCount            int       `json:"fileCount"`
	IncludesCertificates bool      `json:"includesCertificates"`
	Imported             bool      `json:"imported"`
}

type ManifestFile struct {
	Path   string `json:"path"`
	Kind   string `json:"kind"`
	Size   int64  `json:"size"`
	Mode   uint32 `json:"mode"`
	SHA256 string `json:"sha256"`
}

type Manifest struct {
	SchemaVersion        int            `json:"schemaVersion"`
	CreatedAt            time.Time      `json:"createdAt"`
	PanelVersion         string         `json:"panelVersion"`
	WebServerComponent   *string        `json:"webServerComponent,omitempty"`
	IncludesCertificates bool           `json:"includesCertificates"`
	Files                []ManifestFile `json:"files"`
}

type PreflightResult struct {
	Backup               BackupInfo `json:"backup"`
	SchemaVersion        int        `json:"schemaVersion"`
	PanelVersion         string     `json:"panelVersion"`
	FileCount            int        `json:"fileCount"`
	IncludesCertificates bool       `json:"includesCertificates"`
	ConfigValid          bool       `json:"configValid"`
	DatabaseValid        bool       `json:"databaseValid"`
}

type RestoreRequest struct {
	BackupID   string `json:"backupId"`
	Passphrase string `json:"passphrase"`
}

type RestoreStatus struct {
	State             string     `json:"state"`
	BackupID          string     `json:"backupId,omitempty"`
	Message           string     `json:"message,omitempty"`
	RollbackAttempted bool       `json:"rollbackAttempted"`
	RollbackSucceeded bool       `json:"rollbackSucceeded"`
	StartedAt         *time.Time `json:"startedAt,omitempty"`
	UpdatedAt         time.Time  `json:"updatedAt"`
	FinishedAt        *time.Time `json:"finishedAt,omitempty"`
}
