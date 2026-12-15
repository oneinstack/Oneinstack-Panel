package panelupdate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"syscall"
	"time"

	"oneinstack/internal/services/script"

	"golang.org/x/sys/unix"
)

const (
	updateRemoteAttempts = 2
	updateRetryDelay     = 500 * time.Millisecond
)

type Manager struct {
	config  Config
	client  *http.Client
	runner  CommandRunner
	service ServiceController
	health  HealthChecker
	now     func() time.Time
}

type updateSnapshot struct {
	OperationID       string `json:"operationId"`
	BackupPath        string `json:"backupPath"`
	PreviousTarget    string `json:"previousTarget"`
	OldBundledPath    string `json:"oldBundledPath,omitempty"`
	BundledSwitchPlan bool   `json:"bundledSwitchPlanned"`
	BundledHadOld     bool   `json:"bundledHadPrevious"`
	BundledSwitched   bool   `json:"bundledSwitched"`
	TargetReleasePath string `json:"targetReleasePath,omitempty"`
	WasActive         bool   `json:"wasActive"`
	// ListeningPorts is the pre-switch listener baseline used to prove the
	// update did not take a site or service down.
	ListeningPorts []int `json:"listeningPorts,omitempty"`
	// A retry after runtime recovery fails must not restore snapshots over
	// data the old service has already started using again.
	RollbackFilesRestored bool              `json:"rollbackFilesRestored,omitempty"`
	Files                 map[string]string `json:"files"`
	ManagedFiles          []string          `json:"managedFiles"`
	CreatedAt             time.Time         `json:"createdAt"`
}

func NewManager(config Config) (*Manager, error) {
	if config.OS == "" {
		config.OS = runtime.GOOS
	}
	if config.Arch == "" {
		config.Arch = runtime.GOARCH
	}
	config.InstallDir = filepath.Clean(strings.TrimSpace(config.InstallDir))
	if err := validateConfig(config); err != nil {
		return nil, err
	}
	runner := OSCommandRunner{}
	return &Manager{
		config:  config,
		client:  secureHTTPClient(config.RequestTimeout),
		runner:  runner,
		service: SystemdController{Runner: runner, Unit: "one.service"},
		health:  HTTPHealthChecker{},
		now:     time.Now,
	}, nil
}

func validateConfig(config Config) error {
	if !filepath.IsAbs(config.InstallDir) || config.InstallDir == string(filepath.Separator) {
		return fmt.Errorf("update install directory must be a non-root absolute path")
	}
	if config.Channel != "stable" && config.Channel != "beta" && config.Channel != "development" {
		return fmt.Errorf("invalid update channel")
	}
	if config.MaxPackageBytes < 1<<20 || config.MaxExpandedBytes < config.MaxPackageBytes {
		return fmt.Errorf("invalid update size limits")
	}
	if config.BackupRetention < 1 {
		return fmt.Errorf("backup retention must be positive")
	}
	if config.Enabled && strings.TrimSpace(config.ManifestURL) == "" && strings.TrimSpace(config.ResolveURL) == "" {
		return fmt.Errorf("update manifest URL or Center resolve URL is required")
	}
	if strings.TrimSpace(config.ResolveURL) != "" && !instanceIDPattern.MatchString(config.InstanceID) {
		return fmt.Errorf("valid panel instance ID is required for Center-managed updates")
	}
	if strings.TrimSpace(config.KeyStatusURL) != "" &&
		(!filepath.IsAbs(config.TrustStatePath) || filepath.Clean(config.TrustStatePath) == string(filepath.Separator)) {
		return fmt.Errorf("update trust state path must be a non-root absolute path")
	}
	return nil
}

func (m *Manager) Check(ctx context.Context) (CheckResult, error) {
	result, _, _, err := m.checkUpdate(ctx)
	return result, err
}

func (m *Manager) checkUpdate(ctx context.Context) (CheckResult, Manifest, Artifact, error) {
	var (
		result   CheckResult
		manifest Manifest
		artifact Artifact
		err      error
	)
	for attempt := 1; attempt <= updateRemoteAttempts; attempt++ {
		result, manifest, artifact, err = CheckUpdate(ctx, m.client, m.config)
		if err == nil || !retryableRemoteUpdateError(ctx, err) || attempt == updateRemoteAttempts {
			break
		}
		if waitErr := waitForUpdateRetry(ctx); waitErr != nil {
			return result, Manifest{}, Artifact{}, waitErr
		}
	}
	if err != nil {
		err = classifyRemoteUpdateError(err)
	}
	return result, manifest, artifact, err
}

func (m *Manager) Apply(ctx context.Context) (finalStatus Status, finalErr error) {
	lock, err := m.acquireLock()
	if err != nil {
		return Status{}, err
	}
	defer releaseLock(lock)
	pending, hasPending, err := m.readPendingUpdate()
	if err != nil {
		return Status{}, err
	}
	if hasPending {
		defer func() { _ = m.clearPendingUpdate() }()
		if pending.Channel != "" {
			if (pending.Channel != "development" && pending.Channel != "stable") || len(pending.ExpectedSHA256) != 64 {
				return Status{}, ErrInvalidManifest
			}
			previousChannel := m.config.Channel
			m.config.Channel = pending.Channel
			defer func() { m.config.Channel = previousChannel }()
		}
	}
	if _, err := os.Stat(m.journalPath()); err == nil {
		return Status{}, ErrRecoveryNeeded
	} else if !errors.Is(err, os.ErrNotExist) {
		return Status{}, fmt.Errorf("inspect active update transaction: %w", err)
	}
	started := m.now().UTC()
	status := Status{
		State: StateChecking, CurrentVersion: m.config.CurrentVersion,
		StartedAt: &started, UpdatedAt: started,
	}
	if err := m.writeStatus(status); err != nil {
		return status, err
	}
	defer func() {
		finalStatus = status
	}()
	lease, err := m.acquireReplacementLease()
	if err != nil {
		return m.fail(&status, err)
	}
	defer lease.Close()

	result, manifest, artifact, err := m.checkUpdate(ctx)
	if err != nil {
		return m.fail(&status, err)
	}
	status.TargetVersion = manifest.Version
	if hasPending && pending.ExpectedSHA256 != "" && pending.ExpectedSHA256 != artifact.SHA256 {
		return m.fail(&status, fmt.Errorf("%w: pinned automation artifact changed", ErrTargetChanged))
	}
	if !result.UpdateAvailable {
		return m.fail(&status, ErrNoUpdate)
	}
	if hasPending && pending.ExpectedVersion != strings.TrimSpace(manifest.Version) {
		return m.fail(&status, fmt.Errorf(
			"%w: assigned release changed from %q to %q",
			ErrTargetChanged,
			pending.ExpectedVersion,
			manifest.Version,
		))
	}
	if err := m.transition(&status, StateDownloading, "正在下载并校验签名发布包"); err != nil {
		return status, err
	}

	operationID := m.now().UTC().Format("20060102T150405.000000000Z")
	stagingRoot := filepath.Join(m.updateRoot(), "staging", operationID)
	if err := os.MkdirAll(stagingRoot, 0700); err != nil {
		return m.fail(&status, err)
	}
	defer os.RemoveAll(stagingRoot)
	archivePath := filepath.Join(stagingRoot, artifact.FileName)
	if err := m.downloadArtifactWithRetry(ctx, artifact, archivePath); err != nil {
		return m.fail(&status, err)
	}
	payloadPath := filepath.Join(stagingRoot, "payload")
	if err := os.MkdirAll(payloadPath, 0700); err != nil {
		return m.fail(&status, err)
	}
	if _, err := extractRelease(archivePath, payloadPath, m.config.MaxExpandedBytes); err != nil {
		return m.fail(&status, fmt.Errorf("%w: %v", ErrVerificationFailed, err))
	}
	candidateBinary := filepath.Join(payloadPath, "one")
	if err := m.verifyCandidate(ctx, candidateBinary, manifest.Version); err != nil {
		return m.fail(&status, fmt.Errorf("%w: %v", ErrVerificationFailed, err))
	}

	wasActive := m.service.IsActive(ctx)
	// Capture the listener baseline before anything switches. Failure to read
	// it (no ss/netstat) is not fatal; an empty baseline simply skips the check.
	baselinePorts, baselineErr := listeningPorts(ctx, m.runner)
	if baselineErr != nil {
		baselinePorts = nil
	}
	snapshot, err := m.beginSnapshot(operationID, wasActive, baselinePorts)
	if err != nil {
		return m.fail(&status, fmt.Errorf("begin update snapshot: %w", err))
	}
	status.BackupPath = snapshot.BackupPath

	rollbackOnFailure := func(cause error) (Status, error) {
		status.RollbackAttempted = true
		status.ErrorCode = statusErrorCode(cause)
		rollbackErr := m.rollback(ctx, snapshot)
		finished := m.now().UTC()
		status.FinishedAt = &finished
		if rollbackErr != nil {
			status.State = StateRollbackFailed
			status.Message = fmt.Sprintf("更新失败且自动回滚失败：%v；回滚错误：%v", cause, rollbackErr)
			_ = m.writeStatus(status)
			return status, fmt.Errorf("%w; rollback failed: %v", cause, rollbackErr)
		}
		status.State = StateRolledBack
		status.RollbackSucceeded = true
		status.Message = "更新失败，已自动恢复旧版本：" + cause.Error()
		_ = m.writeStatus(status)
		_ = os.Remove(m.journalPath())
		return status, cause
	}

	if wasActive {
		if err := m.service.Stop(ctx); err != nil {
			return rollbackOnFailure(fmt.Errorf("%w: stop panel service: %v", ErrServiceFailed, err))
		}
	}
	populatedSnapshot, err := m.populateSnapshot(snapshot)
	if err != nil {
		return rollbackOnFailure(fmt.Errorf("create update snapshot: %w", err))
	}
	snapshot = populatedSnapshot

	if err := m.transition(&status, StatePreflight, "正在使用数据库副本执行迁移预检"); err != nil {
		return rollbackOnFailure(err)
	}
	if err := m.preflight(ctx, candidateBinary, snapshot); err != nil {
		return rollbackOnFailure(fmt.Errorf("%w: database migration preflight: %v", ErrPreflightFailed, err))
	}
	if err := m.transition(&status, StateSwitching, "正在原子切换面板版本"); err != nil {
		return rollbackOnFailure(err)
	}
	releasePath, err := m.releasePath(manifest.Version)
	if err != nil {
		return rollbackOnFailure(err)
	}
	snapshot.TargetReleasePath = releasePath
	if err := m.writeJournal(snapshot); err != nil {
		return rollbackOnFailure(err)
	}
	if err := m.promoteRelease(payloadPath, releasePath, operationID); err != nil {
		return rollbackOnFailure(err)
	}
	currentPath := filepath.Join(m.config.InstallDir, "current")
	releasesRoot := filepath.Join(m.config.InstallDir, "releases")
	previousTarget, err := m.ensureReleaseLayout(currentPath, releasesRoot, operationID)
	if err != nil {
		return rollbackOnFailure(err)
	}
	snapshot.PreviousTarget = previousTarget
	if err := m.writeJournal(snapshot); err != nil {
		return rollbackOnFailure(err)
	}
	target := filepath.Join("releases", filepath.Base(releasePath))
	if err := atomicSymlink(target, currentPath, operationID); err != nil {
		return rollbackOnFailure(err)
	}
	oldBundled, bundledHadOld, err := m.planBundledSwitch(operationID)
	if err != nil {
		return rollbackOnFailure(err)
	}
	snapshot.BundledSwitchPlan = true
	snapshot.BundledHadOld = bundledHadOld
	snapshot.OldBundledPath = oldBundled
	if err := m.writeJournal(snapshot); err != nil {
		return rollbackOnFailure(err)
	}
	if err := m.switchBundled(releasePath, operationID, bundledHadOld); err != nil {
		return rollbackOnFailure(err)
	}
	snapshot.BundledSwitched = true
	if err := m.writeJournal(snapshot); err != nil {
		return rollbackOnFailure(err)
	}

	if wasActive {
		if err := m.service.Start(ctx); err != nil {
			return rollbackOnFailure(fmt.Errorf("%w: start updated panel service: %v", ErrServiceFailed, err))
		}
		if err := m.transition(&status, StateHealthChecking, "正在等待新版本健康检查"); err != nil {
			return rollbackOnFailure(err)
		}
		if err := m.health.WaitReady(ctx, m.config.HealthURL, m.config.HealthTimeout); err != nil {
			return rollbackOnFailure(fmt.Errorf("%w: %v", ErrHealthCheckFailed, err))
		}
	}
	if err := m.verifyListeningPorts(ctx, snapshot.ListeningPorts); err != nil {
		return rollbackOnFailure(err)
	}

	finished := m.now().UTC()
	status.State = StateSucceeded
	status.Message = fmt.Sprintf("面板已从 %s 更新到 %s", m.config.CurrentVersion, manifest.Version)
	status.FinishedAt = &finished
	if err := m.writeStatus(status); err != nil {
		return rollbackOnFailure(fmt.Errorf("persist successful update status: %w", err))
	}
	if err := os.Remove(m.journalPath()); err != nil {
		return rollbackOnFailure(fmt.Errorf("commit update transaction: %w", err))
	}
	if bundledHadOld {
		_ = os.RemoveAll(oldBundled)
	}
	m.cleanupBackups()
	return status, nil
}

func (m *Manager) planBundledSwitch(operationID string) (string, bool, error) {
	parent := filepath.Join(m.config.InstallDir, "script-registry")
	active := filepath.Join(parent, "bundled")
	next := filepath.Join(parent, ".bundled.new-"+operationID)
	old := filepath.Join(parent, ".bundled.old-"+operationID)
	for _, path := range []string{next, old} {
		if _, err := os.Lstat(path); err == nil {
			return "", false, fmt.Errorf("temporary bundled script path already exists")
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", false, err
		}
	}
	if info, err := os.Lstat(active); err == nil {
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return "", false, fmt.Errorf("active bundled scripts are not a regular directory")
		}
		return old, true, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", false, err
	}
	return old, false, nil
}

func (m *Manager) switchBundled(releasePath, operationID string, oldExists bool) error {
	source := filepath.Join(releasePath, "script-registry", "bundled")
	parent := filepath.Join(m.config.InstallDir, "script-registry")
	active := filepath.Join(parent, "bundled")
	next := filepath.Join(parent, ".bundled.new-"+operationID)
	old := filepath.Join(parent, ".bundled.old-"+operationID)
	if err := os.MkdirAll(parent, 0750); err != nil {
		return err
	}
	if err := copyTree(source, next); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(next, ".update-operation"), []byte(operationID+"\n"), 0600); err != nil {
		return err
	}
	if oldExists {
		if err := os.Rename(active, old); err != nil {
			return err
		}
	}
	if err := os.Rename(next, active); err != nil {
		if oldExists {
			_ = os.Rename(old, active)
		}
		return err
	}
	return nil
}

func (m *Manager) rollbackBundled(snapshot updateSnapshot) error {
	if !snapshot.BundledSwitchPlan {
		return nil
	}
	parent := filepath.Join(m.config.InstallDir, "script-registry")
	active := filepath.Join(parent, "bundled")
	next := filepath.Join(parent, ".bundled.new-"+snapshot.OperationID)
	var failures []string
	if err := os.RemoveAll(next); err != nil {
		failures = append(failures, "remove pending bundled scripts: "+err.Error())
	}
	if snapshot.BundledHadOld {
		if _, err := os.Lstat(snapshot.OldBundledPath); err == nil {
			if err := os.RemoveAll(active); err != nil {
				failures = append(failures, "remove new bundled scripts: "+err.Error())
			} else if err := os.Rename(snapshot.OldBundledPath, active); err != nil {
				failures = append(failures, "restore bundled scripts: "+err.Error())
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			failures = append(failures, "inspect bundled backup: "+err.Error())
		} else if snapshot.BundledSwitched {
			info, activeErr := os.Lstat(active)
			marker, markerErr := os.ReadFile(filepath.Join(active, ".update-operation"))
			activeIsCurrent := markerErr == nil && strings.TrimSpace(string(marker)) == snapshot.OperationID
			if activeErr != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || activeIsCurrent {
				failures = append(failures, "bundled script backup is missing")
			}
		}
	} else {
		marker, err := os.ReadFile(filepath.Join(active, ".update-operation"))
		if err == nil && strings.TrimSpace(string(marker)) == snapshot.OperationID {
			if err := os.RemoveAll(active); err != nil {
				failures = append(failures, "remove new bundled scripts: "+err.Error())
			}
		} else if err != nil && !errors.Is(err, os.ErrNotExist) {
			failures = append(failures, "inspect bundled ownership marker: "+err.Error())
		}
	}
	if len(failures) > 0 {
		return fmt.Errorf("%s", strings.Join(failures, "; "))
	}
	return nil
}

func (m *Manager) RollbackLast(ctx context.Context) (Status, error) {
	lock, err := m.acquireLock()
	if err != nil {
		return Status{}, err
	}
	defer releaseLock(lock)
	lease, err := m.acquireReplacementLease()
	if err != nil {
		return Status{}, err
	}
	defer lease.Close()
	snapshot, err := m.readJournal()
	if err != nil {
		return Status{}, err
	}
	status, _ := m.Status()
	status.RollbackAttempted = true
	status.RollbackSucceeded = false
	if err := m.rollback(ctx, snapshot); err != nil {
		status.State = StateRollbackFailed
		status.Message = "手动回滚失败：" + err.Error()
		_ = m.writeStatus(status)
		return status, err
	}
	finished := m.now().UTC()
	status.State = StateRolledBack
	status.RollbackSucceeded = true
	status.FinishedAt = &finished
	status.Message = "已恢复更新前版本"
	if err := m.writeStatus(status); err != nil {
		return status, err
	}
	_ = os.Remove(m.journalPath())
	return status, nil
}

func (m *Manager) fail(status *Status, err error) (Status, error) {
	finished := m.now().UTC()
	status.State = StateFailed
	status.ErrorCode = statusErrorCode(err)
	status.Message = err.Error()
	status.FinishedAt = &finished
	_ = m.writeStatus(*status)
	return *status, err
}

func statusErrorCode(err error) string {
	switch {
	case errors.Is(err, ErrUpdateBusy):
		return StatusErrorOperationBusy
	case errors.Is(err, ErrNoUpdate):
		return StatusErrorNoUpdate
	case errors.Is(err, ErrIncompatible):
		return StatusErrorIncompatible
	case errors.Is(err, ErrTargetChanged):
		return StatusErrorTargetChanged
	case errors.Is(err, ErrRecoveryNeeded):
		return StatusErrorRecoveryNeeded
	case errors.Is(err, ErrCenterTimeout):
		return StatusErrorCenterTimeout
	case errors.Is(err, ErrCenterUnavailable):
		return StatusErrorCenterUnavailable
	case errors.Is(err, ErrDownloadFailed):
		return StatusErrorDownloadFailed
	case errors.Is(err, ErrVerificationFailed), errors.Is(err, ErrInvalidManifest):
		return StatusErrorVerificationFailed
	case errors.Is(err, ErrPreflightFailed):
		return StatusErrorPreflightFailed
	case errors.Is(err, ErrServiceFailed):
		return StatusErrorServiceFailed
	case errors.Is(err, ErrHealthCheckFailed):
		return StatusErrorHealthCheckFailed
	default:
		return ""
	}
}

func retryableRemoteUpdateError(ctx context.Context, err error) bool {
	if err == nil || ctx.Err() != nil || errors.Is(err, context.Canceled) {
		return false
	}
	var statusErr *remoteHTTPStatusError
	if errors.As(err, &statusErr) {
		return statusErr.statusCode == http.StatusRequestTimeout ||
			statusErr.statusCode == http.StatusTooManyRequests ||
			(statusErr.statusCode >= http.StatusInternalServerError && statusErr.statusCode < 600)
	}
	if errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) && (netErr.Timeout() || netErr.Temporary()) {
		return true
	}
	return errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, syscall.ENETUNREACH) ||
		errors.Is(err, syscall.EHOSTUNREACH)
}

func classifyRemoteUpdateError(err error) error {
	if err == nil || errors.Is(err, context.Canceled) {
		return err
	}
	var netErr net.Error
	if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout()) {
		return fmt.Errorf("%w: %v", ErrCenterTimeout, err)
	}
	if retryableRemoteUpdateError(context.Background(), err) {
		return fmt.Errorf("%w: %v", ErrCenterUnavailable, err)
	}
	return err
}

func waitForUpdateRetry(ctx context.Context) error {
	timer := time.NewTimer(updateRetryDelay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (m *Manager) downloadArtifactWithRetry(ctx context.Context, artifact Artifact, destination string) error {
	var err error
	for attempt := 1; attempt <= updateRemoteAttempts; attempt++ {
		err = m.downloadArtifact(ctx, artifact, destination)
		if err == nil {
			return nil
		}
		_ = os.Remove(destination)
		if errors.Is(err, ErrVerificationFailed) || !retryableRemoteUpdateError(ctx, err) || attempt == updateRemoteAttempts {
			break
		}
		if waitErr := waitForUpdateRetry(ctx); waitErr != nil {
			return waitErr
		}
	}
	if errors.Is(err, ErrVerificationFailed) {
		return err
	}
	return fmt.Errorf("%w: %v", ErrDownloadFailed, err)
}

func (m *Manager) downloadArtifact(ctx context.Context, artifact Artifact, destination string) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, artifact.URL, nil)
	if err != nil {
		return err
	}
	response, err := m.client.Do(request)
	if err != nil {
		return fmt.Errorf("download release artifact: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return &remoteHTTPStatusError{
			message: "download release artifact: HTTP status", statusCode: response.StatusCode,
		}
	}
	if response.ContentLength > artifact.Size || response.ContentLength > m.config.MaxPackageBytes {
		return fmt.Errorf("%w: release artifact Content-Length exceeds signed size", ErrVerificationFailed)
	}
	file, err := os.OpenFile(destination, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	hash := sha256.New()
	written, copyErr := io.Copy(io.MultiWriter(file, hash), io.LimitReader(response.Body, artifact.Size+1))
	syncErr := file.Sync()
	closeErr := file.Close()
	if copyErr != nil {
		return copyErr
	}
	if syncErr != nil {
		return syncErr
	}
	if closeErr != nil {
		return closeErr
	}
	if written != artifact.Size {
		return fmt.Errorf("%w: release artifact size mismatch: got %d, want %d", ErrVerificationFailed, written, artifact.Size)
	}
	if hex.EncodeToString(hash.Sum(nil)) != artifact.SHA256 {
		return fmt.Errorf("%w: release artifact SHA-256 mismatch", ErrVerificationFailed)
	}
	return nil
}

func (m *Manager) verifyCandidate(ctx context.Context, binary, expectedVersion string) error {
	output, err := m.runner.Run(ctx, Command{Name: binary, Args: []string{"version"}})
	if err != nil {
		return fmt.Errorf("execute candidate version check: %w", err)
	}
	for _, line := range strings.Split(string(output), "\n") {
		line = strings.TrimSpace(line)
		for _, prefix := range []string{"Version:", "版本:"} {
			if !strings.HasPrefix(line, prefix) {
				continue
			}
			version := strings.TrimSpace(strings.TrimPrefix(line, prefix))
			if canonicalVersion(version) != canonicalVersion(expectedVersion) {
				return fmt.Errorf("candidate reports version %q, expected %q", version, expectedVersion)
			}
			return nil
		}
	}
	return fmt.Errorf("candidate version output is missing Version field")
}

func (m *Manager) beginSnapshot(operationID string, wasActive bool, listeningPorts []int) (updateSnapshot, error) {
	backupPath := filepath.Join(m.updateRoot(), "backups", operationID)
	if err := os.MkdirAll(filepath.Dir(backupPath), 0700); err != nil {
		return updateSnapshot{}, err
	}
	if err := os.Mkdir(backupPath, 0700); err != nil {
		return updateSnapshot{}, err
	}
	snapshot := updateSnapshot{
		OperationID: operationID, BackupPath: backupPath, WasActive: wasActive,
		ListeningPorts: listeningPorts, Files: make(map[string]string), CreatedAt: m.now().UTC(),
	}
	if err := m.writeJournal(snapshot); err != nil {
		return updateSnapshot{}, err
	}
	return snapshot, nil
}

func (m *Manager) populateSnapshot(snapshot updateSnapshot) (updateSnapshot, error) {
	backupPath := snapshot.BackupPath
	for _, name := range []string{"config.yaml", "myadmin.db", "myadmin.db-wal", "myadmin.db-shm"} {
		live := filepath.Join(m.config.InstallDir, name)
		snapshot.ManagedFiles = append(snapshot.ManagedFiles, live)
		info, err := os.Stat(live)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return snapshot, err
		}
		backup := filepath.Join(backupPath, "files", name)
		if err := copyFile(live, backup, info.Mode().Perm()); err != nil {
			return snapshot, err
		}
		snapshot.Files[live] = backup
	}
	binary := filepath.Join(m.config.InstallDir, "one")
	if info, err := os.Stat(binary); err == nil && info.Mode().IsRegular() {
		backup := filepath.Join(backupPath, "files", "one")
		if err := copyFile(binary, backup, 0750); err != nil {
			return snapshot, err
		}
		snapshot.Files[binary] = backup
	} else if err != nil {
		return snapshot, err
	}
	if err := m.writeSnapshot(filepath.Join(backupPath, "snapshot.json"), snapshot); err != nil {
		return snapshot, err
	}
	if err := m.writeJournal(snapshot); err != nil {
		return snapshot, err
	}
	return snapshot, nil
}

func (m *Manager) createSnapshot(operationID string, wasActive bool) (updateSnapshot, error) {
	snapshot, err := m.beginSnapshot(operationID, wasActive, nil)
	if err != nil {
		return updateSnapshot{}, err
	}
	return m.populateSnapshot(snapshot)
}

func (m *Manager) preflight(ctx context.Context, candidate string, snapshot updateSnapshot) error {
	preflightRoot := filepath.Join(snapshot.BackupPath, "preflight")
	if err := os.MkdirAll(preflightRoot, 0700); err != nil {
		return err
	}
	for _, name := range []string{"config.yaml", "myadmin.db", "myadmin.db-wal", "myadmin.db-shm"} {
		live := filepath.Join(m.config.InstallDir, name)
		backup, ok := snapshot.Files[live]
		if !ok {
			continue
		}
		info, err := os.Stat(backup)
		if err != nil {
			return err
		}
		if err := copyFile(backup, filepath.Join(preflightRoot, name), info.Mode().Perm()); err != nil {
			return err
		}
	}
	identityPath := filepath.Clean(strings.TrimSpace(m.config.TranslationIdentityPath))
	if identityPath != "." && identityPath != "" {
		if !filepath.IsAbs(identityPath) || !pathWithin(m.config.InstallDir, identityPath) {
			return fmt.Errorf("translation identity path must stay within the Panel install directory")
		}
		info, err := os.Stat(identityPath)
		if errors.Is(err, os.ErrNotExist) {
			info = nil
		} else if err != nil {
			return err
		}
		if info != nil {
			relative, err := filepath.Rel(m.config.InstallDir, identityPath)
			if err != nil || relative == "." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
				return fmt.Errorf("resolve translation identity preflight path")
			}
			target := filepath.Join(preflightRoot, relative)
			if err := copyFile(identityPath, target, 0600); err != nil {
				return err
			}
		}
	}
	env := map[string]string{
		"ONEINSTACK_BASE_PATH":   preflightRoot,
		"ONEINSTACK_CONFIG_PATH": filepath.Join(preflightRoot, "config.yaml"),
	}
	if identityPath != "." && identityPath != "" {
		relative, err := filepath.Rel(m.config.InstallDir, identityPath)
		if err != nil || relative == "." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
			return fmt.Errorf("resolve translation identity environment path")
		}
		env["ONEINSTACK_TRANSLATION_IDENTITY_PATH"] = filepath.Join(preflightRoot, relative)
	}
	_, err := m.runner.Run(ctx, Command{
		Name: candidate, Args: []string{"update", "preflight"},
		Env: env,
	})
	return err
}

func (m *Manager) releasePath(version string) (string, error) {
	releasesRoot := filepath.Join(m.config.InstallDir, "releases")
	if err := os.MkdirAll(releasesRoot, 0750); err != nil {
		return "", err
	}
	releaseName := strings.TrimPrefix(canonicalVersion(version), "v")
	releasePath := filepath.Join(releasesRoot, releaseName)
	if releaseName == "" || releasePath == releasesRoot || !pathWithin(releasesRoot, releasePath) {
		return "", fmt.Errorf("unsafe release path")
	}
	return releasePath, nil
}

func (m *Manager) promoteRelease(payloadPath, releasePath, operationID string) error {
	if _, err := os.Stat(releasePath); err == nil {
		return fmt.Errorf("release directory already exists: %s", filepath.Base(releasePath))
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.WriteFile(
		filepath.Join(payloadPath, ".update-operation"),
		[]byte(operationID+"\n"),
		0600,
	); err != nil {
		return fmt.Errorf("write release ownership marker: %w", err)
	}
	if err := os.Rename(payloadPath, releasePath); err != nil {
		return fmt.Errorf("promote release directory: %w", err)
	}
	return nil
}

func (m *Manager) ensureReleaseLayout(currentPath, releasesRoot, operationID string) (string, error) {
	if info, err := os.Lstat(currentPath); err == nil {
		if info.Mode()&os.ModeSymlink == 0 {
			return "", fmt.Errorf("current release pointer is not a symbolic link")
		}
		target, err := os.Readlink(currentPath)
		if err != nil {
			return "", err
		}
		resolved := filepath.Join(m.config.InstallDir, target)
		if filepath.IsAbs(target) || !pathWithin(releasesRoot, resolved) {
			return "", fmt.Errorf("current release pointer escapes install directory")
		}
		if info, err := os.Stat(filepath.Join(resolved, "one")); err != nil || !info.Mode().IsRegular() {
			return "", fmt.Errorf("current release pointer does not contain a regular one binary")
		}
		return target, m.ensureBinarySymlink(operationID)
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}

	legacyName := "legacy-" + strings.TrimPrefix(canonicalVersion(m.config.CurrentVersion), "v") + "-" + operationID
	legacyPath := filepath.Join(releasesRoot, legacyName)
	if err := os.MkdirAll(legacyPath, 0750); err != nil {
		return "", err
	}
	binary := filepath.Join(m.config.InstallDir, "one")
	if err := copyFile(binary, filepath.Join(legacyPath, "one"), 0750); err != nil {
		return "", err
	}
	bundled := filepath.Join(m.config.InstallDir, "script-registry", "bundled")
	if info, err := os.Stat(bundled); err == nil && info.IsDir() {
		if err := copyTree(bundled, filepath.Join(legacyPath, "script-registry", "bundled")); err != nil {
			return "", err
		}
	}
	target := filepath.Join("releases", legacyName)
	if err := atomicSymlink(target, currentPath, operationID); err != nil {
		return "", err
	}
	if err := m.ensureBinarySymlink(operationID); err != nil {
		_ = os.Remove(currentPath)
		return "", err
	}
	return target, nil
}

func (m *Manager) ensureBinarySymlink(operationID string) error {
	binary := filepath.Join(m.config.InstallDir, "one")
	if info, err := os.Lstat(binary); err == nil && info.Mode()&os.ModeSymlink != 0 {
		target, readErr := os.Readlink(binary)
		if readErr == nil && target == filepath.Join("current", "one") {
			return nil
		}
	}
	return atomicSymlink(filepath.Join("current", "one"), binary, operationID)
}

func (m *Manager) rollback(ctx context.Context, snapshot updateSnapshot) error {
	if !snapshot.RollbackFilesRestored {
		if err := m.restoreUpdateSnapshot(ctx, snapshot); err != nil {
			return err
		}
		snapshot.RollbackFilesRestored = true
		if err := m.writeJournal(snapshot); err != nil {
			return fmt.Errorf("record restored update snapshot: %w", err)
		}
	}
	if snapshot.WasActive {
		if !m.service.IsActive(ctx) {
			if err := m.service.Start(ctx); err != nil {
				return fmt.Errorf("start old service: %w", err)
			}
		}
		if err := m.health.WaitReady(ctx, m.config.HealthURL, m.config.HealthTimeout); err != nil {
			return fmt.Errorf("old service health check: %w", err)
		}
	}
	if err := m.verifyListeningPorts(ctx, snapshot.ListeningPorts); err != nil {
		return fmt.Errorf("verify listeners after rollback: %w", err)
	}
	return nil
}

func (m *Manager) restoreUpdateSnapshot(ctx context.Context, snapshot updateSnapshot) error {
	var failures []string
	if m.service.IsActive(ctx) {
		if err := m.service.Stop(ctx); err != nil {
			return fmt.Errorf("stop service: %w", err)
		}
	}
	if snapshot.PreviousTarget != "" {
		if err := atomicSymlink(snapshot.PreviousTarget, filepath.Join(m.config.InstallDir, "current"), "rollback"); err != nil {
			failures = append(failures, "restore release pointer: "+err.Error())
		}
	}
	if err := m.rollbackBundled(snapshot); err != nil {
		failures = append(failures, err.Error())
	}
	if err := m.removeTargetRelease(snapshot.TargetReleasePath, snapshot.OperationID); err != nil {
		failures = append(failures, "remove failed release: "+err.Error())
	}
	for _, live := range snapshot.ManagedFiles {
		if err := os.Remove(live); err != nil && !errors.Is(err, os.ErrNotExist) {
			failures = append(failures, "remove migrated file: "+err.Error())
		}
		if backup, ok := snapshot.Files[live]; ok {
			info, err := os.Stat(backup)
			if err != nil {
				failures = append(failures, "stat backup: "+err.Error())
				continue
			}
			if err := copyFile(backup, live, info.Mode().Perm()); err != nil {
				failures = append(failures, "restore file: "+err.Error())
			}
		}
	}
	if len(failures) > 0 {
		return fmt.Errorf("%s", strings.Join(failures, "; "))
	}
	return nil
}

func (m *Manager) removeTargetRelease(target, operationID string) error {
	if target == "" {
		return nil
	}
	releasesRoot := filepath.Join(m.config.InstallDir, "releases")
	target = filepath.Clean(target)
	if target == filepath.Clean(releasesRoot) || !pathWithin(releasesRoot, target) {
		return fmt.Errorf("target release path escapes releases directory")
	}
	currentPath := filepath.Join(m.config.InstallDir, "current")
	if currentTarget, err := os.Readlink(currentPath); err == nil {
		resolved := filepath.Clean(filepath.Join(m.config.InstallDir, currentTarget))
		if resolved == target {
			return fmt.Errorf("refusing to remove the active release")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inspect current release pointer: %w", err)
	}
	marker, err := os.ReadFile(filepath.Join(target, ".update-operation"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect release ownership marker: %w", err)
	}
	if strings.TrimSpace(string(marker)) != operationID {
		return nil
	}
	if err := os.RemoveAll(target); err != nil {
		return err
	}
	return nil
}

func (m *Manager) updateRoot() string {
	return filepath.Join(m.config.InstallDir, "updates")
}

func (m *Manager) statusPath() string {
	return filepath.Join(m.updateRoot(), "status.json")
}

func (m *Manager) journalPath() string {
	return filepath.Join(m.updateRoot(), "active-transaction.json")
}

func (m *Manager) lockPath() string {
	return filepath.Join(m.updateRoot(), "update.lock")
}

func (m *Manager) acquireReplacementLease() (*os.File, error) {
	file, err := script.AcquirePanelReplacementLease(m.config.InstallDir)
	var provider interface{ ErrorCode() string }
	if errors.As(err, &provider) && provider.ErrorCode() == "PANEL_UPDATE_BUSY" {
		return nil, ErrUpdateBusy
	}
	return file, err
}

func (m *Manager) acquireLock() (*os.File, error) {
	if err := os.MkdirAll(m.updateRoot(), 0700); err != nil {
		return nil, err
	}
	file, err := os.OpenFile(m.lockPath(), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		file.Close()
		return nil, ErrUpdateBusy
	}
	return file, nil
}

func releaseLock(file *os.File) {
	if file == nil {
		return
	}
	_ = unix.Flock(int(file.Fd()), unix.LOCK_UN)
	_ = file.Close()
}

func atomicSymlink(target, path, suffix string) error {
	temp := path + ".new-" + suffix
	_ = os.Remove(temp)
	if err := os.Symlink(target, temp); err != nil {
		return err
	}
	if err := os.Rename(temp, path); err != nil {
		_ = os.Remove(temp)
		return err
	}
	return nil
}

func (m *Manager) writeJournal(snapshot updateSnapshot) error {
	if err := m.writeSnapshot(m.journalPath(), snapshot); err != nil {
		return err
	}
	return m.writeSnapshot(filepath.Join(snapshot.BackupPath, "snapshot.json"), snapshot)
}

func (m *Manager) writeSnapshot(path string, snapshot updateSnapshot) error {
	content, err := json.MarshalIndent(snapshot, "", "  ")
	if err != nil {
		return err
	}
	content = append(content, '\n')
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	temp, err := os.CreateTemp(filepath.Dir(path), ".snapshot-*")
	if err != nil {
		return err
	}
	tempPath := temp.Name()
	defer os.Remove(tempPath)
	if err := temp.Chmod(0600); err != nil {
		temp.Close()
		return err
	}
	if _, err := temp.Write(content); err != nil {
		temp.Close()
		return err
	}
	if err := temp.Sync(); err != nil {
		temp.Close()
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}
	return os.Rename(tempPath, path)
}

func (m *Manager) readJournal() (updateSnapshot, error) {
	content, err := os.ReadFile(m.journalPath())
	if err != nil {
		return updateSnapshot{}, fmt.Errorf("read active update transaction: %w", err)
	}
	var snapshot updateSnapshot
	if err := json.Unmarshal(content, &snapshot); err != nil {
		return updateSnapshot{}, err
	}
	backupRoot := filepath.Join(m.updateRoot(), "backups")
	if snapshot.BackupPath == filepath.Clean(backupRoot) || !pathWithin(backupRoot, snapshot.BackupPath) {
		return updateSnapshot{}, fmt.Errorf("update journal contains unsafe backup path")
	}
	if snapshot.OperationID == "" ||
		filepath.Base(snapshot.OperationID) != snapshot.OperationID ||
		filepath.Base(snapshot.BackupPath) != snapshot.OperationID {
		return updateSnapshot{}, fmt.Errorf("update journal contains invalid operation ID")
	}
	releasesRoot := filepath.Join(m.config.InstallDir, "releases")
	if snapshot.PreviousTarget != "" {
		resolved := filepath.Join(m.config.InstallDir, snapshot.PreviousTarget)
		if filepath.IsAbs(snapshot.PreviousTarget) || !pathWithin(releasesRoot, resolved) {
			return updateSnapshot{}, fmt.Errorf("update journal contains unsafe previous release pointer")
		}
	}
	if snapshot.TargetReleasePath != "" &&
		(snapshot.TargetReleasePath == filepath.Clean(releasesRoot) ||
			!pathWithin(releasesRoot, snapshot.TargetReleasePath)) {
		return updateSnapshot{}, fmt.Errorf("update journal contains unsafe target release path")
	}
	bundledParent := filepath.Join(m.config.InstallDir, "script-registry")
	if snapshot.OldBundledPath != "" &&
		(!pathWithin(bundledParent, snapshot.OldBundledPath) ||
			!strings.HasPrefix(filepath.Base(snapshot.OldBundledPath), ".bundled.old-")) {
		return updateSnapshot{}, fmt.Errorf("update journal contains unsafe bundled backup path")
	}
	allowedManaged := map[string]struct{}{
		filepath.Join(m.config.InstallDir, "config.yaml"):    {},
		filepath.Join(m.config.InstallDir, "myadmin.db"):     {},
		filepath.Join(m.config.InstallDir, "myadmin.db-wal"): {},
		filepath.Join(m.config.InstallDir, "myadmin.db-shm"): {},
	}
	for _, live := range snapshot.ManagedFiles {
		if _, ok := allowedManaged[live]; !ok {
			return updateSnapshot{}, fmt.Errorf("update journal contains unsafe managed file")
		}
	}
	for live, backup := range snapshot.Files {
		if _, ok := allowedManaged[live]; !ok && live != filepath.Join(m.config.InstallDir, "one") {
			return updateSnapshot{}, fmt.Errorf("update journal contains unsafe live file")
		}
		if !pathWithin(snapshot.BackupPath, backup) {
			return updateSnapshot{}, fmt.Errorf("update journal contains unsafe backup file")
		}
	}
	return snapshot, nil
}

func (m *Manager) cleanupBackups() {
	root := filepath.Join(m.updateRoot(), "backups")
	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	directories := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() {
			directories = append(directories, entry.Name())
		}
	}
	sort.Strings(directories)
	if len(directories) <= m.config.BackupRetention {
		return
	}
	for _, name := range directories[:len(directories)-m.config.BackupRetention] {
		path := filepath.Join(root, name)
		if pathWithin(root, path) {
			_ = os.RemoveAll(path)
		}
	}
}
