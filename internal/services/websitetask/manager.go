package websitetask

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"oneinstack/internal/models"
	approvalservice "oneinstack/internal/services/approval"
	auditservice "oneinstack/internal/services/audit"
	configsnapshot "oneinstack/internal/services/configsnapshot"
	"oneinstack/internal/services/databasetask"
	"oneinstack/internal/services/website"

	"github.com/google/uuid"
	"github.com/shirou/gopsutil/v4/disk"
	"gorm.io/gorm"
)

const (
	defaultQueueSize     = 32
	defaultWorkers       = 2
	queuedTaskTimeout    = 15 * time.Minute
	taskWatchdogInterval = 10 * time.Second
)

var defaultFactory struct {
	sync.RWMutex
	get func() (*Manager, error)
}

// ConfigureDefaultFactory shares the HTTP/CLI task manager with scheduled work.
func ConfigureDefaultFactory(get func() (*Manager, error)) {
	defaultFactory.Lock()
	defer defaultFactory.Unlock()
	defaultFactory.get = get
}

func Default() (*Manager, error) {
	defaultFactory.RLock()
	get := defaultFactory.get
	defaultFactory.RUnlock()
	if get == nil {
		return nil, errors.New("website task manager is unavailable")
	}
	return get()
}

type DatabaseOperator interface {
	Backup(
		context.Context,
		int64,
		string,
		io.Writer,
		databasetask.ProgressReporter,
	) error
	Restore(
		context.Context,
		int64,
		string,
		io.Writer,
		databasetask.ProgressReporter,
	) error
}

type Request struct {
	Operation        string
	WebsiteID        int64
	BackupID         string
	DatabaseID       int64
	AllowMissingRoot bool
	DeleteFiles      bool
	DeleteBackups    bool
	ConfirmName      string
	SettingsPayload  string
	ExpectedRevision string
}

type queuedTask struct {
	taskID  string
	request Request
}

type Manager struct {
	db               *gorm.DB
	backupRoot       string
	logRoot          string
	sites            *website.Service
	databases        DatabaseOperator
	limits           archiveLimits
	minimumFreeBytes int64
	queue            chan queuedTask
	stopCh           chan struct{}

	startOnce sync.Once
	startErr  error
	stopOnce  sync.Once
	submitMu  sync.Mutex
	backupMu  sync.Mutex
	cancelMu  sync.Mutex
	cancels   map[string]context.CancelFunc
	runWG     sync.WaitGroup
	stopping  atomic.Bool
}

func NewManager(
	db *gorm.DB,
	backupRoot, logRoot string,
	sites *website.Service,
	databases DatabaseOperator,
	maxBytes int64,
	maxFiles int,
	minimumFreeBytes int64,
) *Manager {
	return &Manager{
		db: db, backupRoot: filepath.Clean(backupRoot), logRoot: filepath.Clean(logRoot),
		sites: sites, databases: databases,
		limits:           archiveLimits{MaxBytes: maxBytes, MaxFiles: maxFiles},
		minimumFreeBytes: minimumFreeBytes,
		queue:            make(chan queuedTask, defaultQueueSize), stopCh: make(chan struct{}),
		cancels: make(map[string]context.CancelFunc),
	}
}

func (m *Manager) Start() error {
	m.startOnce.Do(func() {
		switch {
		case m.db == nil:
			m.startErr = errors.New("website task database is not initialized")
		case m.sites == nil:
			m.startErr = errors.New("website service is not configured")
		case m.databases == nil:
			m.startErr = errors.New("website database operator is not configured")
		case invalidRoot(m.backupRoot):
			m.startErr = errors.New("website backup directory is invalid")
		case invalidRoot(m.logRoot):
			m.startErr = errors.New("website task log directory is invalid")
		case m.limits.MaxBytes < 1<<20 || m.limits.MaxFiles < 1:
			m.startErr = errors.New("website backup limits are invalid")
		}
		if m.startErr != nil {
			return
		}
		if err := os.MkdirAll(m.backupRoot, 0750); err != nil {
			m.startErr = fmt.Errorf("create website backup directory: %w", err)
			return
		}
		if err := ensureRealDirectory(m.backupRoot); err != nil {
			m.startErr = fmt.Errorf("validate website backup directory: %w", err)
			return
		}
		if err := os.MkdirAll(m.logRoot, 0750); err != nil {
			m.startErr = fmt.Errorf("create website task log directory: %w", err)
			return
		}
		if err := ensureRealDirectory(m.logRoot); err != nil {
			m.startErr = fmt.Errorf("validate website task log directory: %w", err)
			return
		}
		if err := m.reconcileInterruptedTasks(); err != nil {
			m.startErr = err
			return
		}
		for i := 0; i < defaultWorkers; i++ {
			go m.worker()
		}
		go m.watchdog()
		if err := m.enqueuePersistedTasks(); err != nil {
			m.startErr = err
		}
	})
	return m.startErr
}

func invalidRoot(path string) bool {
	return path == "" || path == "." || path == string(filepath.Separator) || !filepath.IsAbs(path)
}

func (m *Manager) SubmitBackup(websiteID, databaseID, requestedBy int64) (*models.WebsiteTask, error) {
	return m.submit(Request{
		Operation: models.WebsiteTaskOperationBackup,
		WebsiteID: websiteID, DatabaseID: databaseID,
	}, requestedBy)
}

func (m *Manager) SubmitRestore(
	backupID, confirmName string,
	requestedBy int64,
) (*models.WebsiteTask, error) {
	return m.submit(Request{
		Operation: models.WebsiteTaskOperationRestore,
		BackupID:  strings.TrimSpace(backupID), ConfirmName: strings.TrimSpace(confirmName),
	}, requestedBy)
}

func (m *Manager) SubmitDelete(
	websiteID, databaseID int64,
	deleteFiles bool,
	confirmName string,
	requestedBy int64,
) (*models.WebsiteTask, error) {
	return m.SubmitDeleteWithOptions(Request{
		WebsiteID: websiteID, DatabaseID: databaseID,
		DeleteFiles: deleteFiles, ConfirmName: strings.TrimSpace(confirmName),
	}, requestedBy)
}

// SubmitDeleteWithOptions keeps the same task/approval pipeline for explicitly
// confirmed configuration-only cleanup of a missing website root.
func (m *Manager) SubmitDeleteWithOptions(request Request, requestedBy int64) (*models.WebsiteTask, error) {
	request.Operation = models.WebsiteTaskOperationDelete
	request.ConfirmName = strings.TrimSpace(request.ConfirmName)
	return m.submit(request, requestedBy)
}

func (m *Manager) SubmitSettingsUpdate(websiteID int64, settings website.WebsiteSettings, revision string, requestedBy int64) (*models.WebsiteTask, error) {
	if websiteID <= 0 || strings.TrimSpace(revision) == "" {
		return nil, errors.New("网站或配置版本无效")
	}
	payload, err := json.Marshal(settings)
	if err != nil {
		return nil, err
	}
	return m.submit(Request{
		Operation: models.WebsiteTaskOperationSettingsUpdate,
		WebsiteID: websiteID, SettingsPayload: string(payload), ExpectedRevision: revision,
	}, requestedBy)
}

func (m *Manager) submit(request Request, requestedBy int64) (*models.WebsiteTask, error) {
	if err := m.Start(); err != nil {
		return nil, err
	}
	if m.stopping.Load() {
		return nil, errors.New("website task manager is stopping")
	}
	if requestedBy <= 0 {
		return nil, errors.New("authenticated user is required")
	}
	if request.Operation == models.WebsiteTaskOperationRestore {
		m.backupMu.Lock()
		defer m.backupMu.Unlock()
	}
	var site *models.Website
	var sourceBackup *models.WebsiteBackup
	var err error
	switch request.Operation {
	case models.WebsiteTaskOperationBackup, models.WebsiteTaskOperationSettingsUpdate:
		site, err = m.sites.Get(request.WebsiteID)
	case models.WebsiteTaskOperationDelete:
		site, err = m.sites.Get(request.WebsiteID)
		if err == nil && request.ConfirmName != site.Name {
			err = errors.New("网站确认名称不匹配")
		}
		if err == nil && request.AllowMissingRoot && request.DeleteFiles {
			err = errors.New("根目录缺失确认仅允许删除网站配置，不能同时选择删除网站文件")
		}
		if err == nil {
			_, _, err = m.inspectDeleteRoot(site, request.AllowMissingRoot)
		}
		if err == nil && request.AllowMissingRoot {
			request.ExpectedRevision, err = m.sites.RuntimeRevision(site.ID)
		}
		if err == nil {
			err = m.sites.LegacyDeleteSnapshot(site, request.DeleteFiles)
		}
	case models.WebsiteTaskOperationRestore:
		if request.BackupID == "" {
			return nil, errors.New("website backup is required")
		}
		sourceBackup, err = m.GetBackup(request.BackupID)
		if err == nil && sourceBackup.RootMissing {
			return nil, errors.New("此快照记录了根目录缺失，不含网站文件；不能按整站备份恢复，请下载配置快照并先恢复网站文件")
		}
		if err == nil {
			request.BackupID = sourceBackup.ID
			request.WebsiteID = sourceBackup.WebsiteID
			request.DatabaseID = sourceBackup.DatabaseID
			if request.ConfirmName != sourceBackup.WebsiteName {
				err = errors.New("网站确认名称不匹配")
			}
		}
	default:
		return nil, errors.New("unsupported website task operation")
	}
	if err != nil {
		return nil, err
	}
	websiteName := ""
	if sourceBackup != nil {
		websiteName = sourceBackup.WebsiteName
	}
	if site != nil {
		websiteName = site.Name
	}
	databaseName, err := m.validateDatabase(request.DatabaseID)
	if err != nil {
		return nil, err
	}

	m.submitMu.Lock()
	defer m.submitMu.Unlock()
	var active int64
	if err := m.db.Model(&models.WebsiteTask{}).
		Where("website_id = ? AND status IN ?", request.WebsiteID, models.ActiveWebsiteTaskStatuses()).
		Count(&active).Error; err != nil {
		return nil, err
	}
	if active > 0 {
		return nil, fmt.Errorf("website %s already has an active task", websiteName)
	}
	if request.DatabaseID > 0 {
		if err := m.db.Model(&models.DatabaseTask{}).
			Where("library_id = ? AND status IN ?", request.DatabaseID, models.ActiveDatabaseTaskStatuses()).
			Count(&active).Error; err != nil {
			return nil, err
		}
		if active > 0 {
			return nil, fmt.Errorf("database %s already has an active task", databaseName)
		}
	}
	taskID := uuid.NewString()
	now := time.Now().UTC()
	task := &models.WebsiteTask{
		ID: taskID, Operation: request.Operation,
		WebsiteID: request.WebsiteID, WebsiteName: websiteName,
		DatabaseID: request.DatabaseID, DatabaseName: databaseName,
		SourceBackupID: request.BackupID, DeleteFiles: request.DeleteFiles, DeleteBackups: request.DeleteBackups, AllowMissingRoot: request.AllowMissingRoot,
		SettingsPayload: request.SettingsPayload, ExpectedRevision: request.ExpectedRevision,
		Status: models.WebsiteTaskStatusQueued, Progress: 0,
		Message: "网站任务已进入队列", RequestedBy: requestedBy,
		LogPath:   filepath.Join(m.logRoot, "task_"+taskID+".log"),
		CreatedAt: now, UpdatedAt: now,
	}
	if err := m.db.Create(task).Error; err != nil {
		return nil, err
	}
	select {
	case m.queue <- queuedTask{taskID: taskID, request: request}:
		return task, nil
	case <-m.stopCh:
		_ = m.finish(task.ID, models.WebsiteTaskStatusInterrupted, "MANAGER_STOPPED", "网站任务服务已停止")
		return nil, errors.New("website task manager is stopping")
	default:
		_ = m.finish(task.ID, models.WebsiteTaskStatusFailed, "QUEUE_FULL", "网站任务队列已满")
		return nil, errors.New("website task queue is full")
	}
}

func (m *Manager) validateDatabase(databaseID int64) (string, error) {
	if databaseID == 0 {
		return "", nil
	}
	if databaseID < 0 {
		return "", errors.New("database ID is invalid")
	}
	var library models.Library
	if err := m.db.First(&library, databaseID).Error; err != nil {
		return "", err
	}
	if library.Type != "mysql" {
		return "", errors.New("website backup currently supports one optional MySQL database")
	}
	return library.Name, nil
}

func (m *Manager) worker() {
	for {
		select {
		case <-m.stopCh:
			return
		case item := <-m.queue:
			if m.stopping.Load() {
				return
			}
			m.runWG.Add(1)
			m.run(item)
			m.runWG.Done()
		}
	}
}

func (m *Manager) run(item queuedTask) {
	var task models.WebsiteTask
	if err := m.db.First(&task, "id = ?", item.taskID).Error; err != nil {
		return
	}
	if models.IsWebsiteTaskTerminal(task.Status) || task.CancelRequested {
		return
	}
	if err := m.acquireLocks(&task); err != nil {
		_ = m.finish(task.ID, models.WebsiteTaskStatusFailed, "RESOURCE_BUSY", err.Error())
		return
	}
	locksReleased := false
	releaseLocks := func() {
		if locksReleased {
			return
		}
		m.releaseLocks(&task)
		locksReleased = true
	}
	finish := func(status, code, message string) {
		// A terminal task is observable by API clients immediately. Release its
		// operation locks first so a follow-up task cannot see "succeeded" while
		// the previous task still owns the website or database lock.
		releaseLocks()
		_ = m.finish(task.ID, status, code, message)
	}
	defer releaseLocks()

	ctx, cancel := context.WithCancel(context.Background())
	m.cancelMu.Lock()
	m.cancels[task.ID] = cancel
	m.cancelMu.Unlock()
	defer func() {
		cancel()
		m.cancelMu.Lock()
		delete(m.cancels, task.ID)
		m.cancelMu.Unlock()
	}()
	if m.stopping.Load() || m.cancelRequested(task.ID) {
		cancel()
	}
	logFile, err := openTaskLog(task.LogPath)
	if err != nil {
		finish(models.WebsiteTaskStatusFailed, "LOG_OPEN_FAILED", err.Error())
		return
	}
	defer logFile.Close()
	now := time.Now().UTC()
	_ = m.db.Model(&models.WebsiteTask{}).Where("id = ?", task.ID).Updates(map[string]any{
		"status": models.WebsiteTaskStatusRunning, "progress": 1,
		"message": "网站任务开始执行", "started_at": now, "heartbeat_at": now,
	}).Error
	appendWebsiteTaskAudit(&task, "started", "网站任务开始执行")
	_, _ = fmt.Fprintf(logFile, "[%s] %s task started for website %s\n",
		now.Format(time.RFC3339), task.Operation, task.WebsiteName)
	heartbeatDone := make(chan struct{})
	go m.heartbeat(task.ID, task.WebsiteID, task.DatabaseID, heartbeatDone)
	defer close(heartbeatDone)

	report := func(progress int, message string) { m.report(task.ID, progress, message) }
	switch task.Operation {
	case models.WebsiteTaskOperationBackup:
		var backup *models.WebsiteBackup
		backup, err = m.createAndRegisterBackup(
			ctx, &task, models.WebsiteBackupSourceManual, logFile, report,
		)
		if err == nil {
			_ = m.db.Model(&models.WebsiteTask{}).Where("id = ?", task.ID).
				Update("result_backup_id", backup.ID).Error
		}
	case models.WebsiteTaskOperationDelete:
		err = m.runDelete(ctx, &task, logFile, report)
	case models.WebsiteTaskOperationRestore:
		err = m.runRestore(ctx, &task, logFile, report)
	case models.WebsiteTaskOperationSettingsUpdate:
		err = m.runSettingsUpdate(ctx, &task, report)
	}
	if err != nil {
		status := models.WebsiteTaskStatusFailed
		code := "WEBSITE_OPERATION_FAILED"
		message := err.Error()
		if errors.Is(err, context.Canceled) || m.cancelRequested(task.ID) {
			if m.stopping.Load() {
				status = models.WebsiteTaskStatusInterrupted
				code = "PANEL_STOPPED"
				message = "Panel 停止，网站任务已中断"
			} else {
				status = models.WebsiteTaskStatusCanceled
				code = "TASK_CANCELED"
				message = "网站任务已取消"
			}
		}
		_, _ = fmt.Fprintf(logFile, "[%s] task failed: %s\n", time.Now().UTC().Format(time.RFC3339), message)
		finish(status, code, message)
		appendWebsiteTaskAudit(&task, string(status), message)
		return
	}
	_, _ = fmt.Fprintf(logFile, "[%s] task completed\n", time.Now().UTC().Format(time.RFC3339))
	finish(models.WebsiteTaskStatusSucceeded, "", "网站任务执行成功")
	appendWebsiteTaskAudit(&task, string(models.WebsiteTaskStatusSucceeded), "网站任务执行成功")
}

func appendWebsiteTaskAudit(task *models.WebsiteTask, status, message string) error {
	if task == nil {
		return nil
	}
	manager := auditservice.Default()
	if manager == nil {
		if task.AllowMissingRoot && status == "snapshot_verified" {
			return errors.New("根目录缺失删除需要可用的审计服务")
		}
		return nil
	}
	outcome := "success"
	statusCode := 202
	if status != "started" && status != "snapshot_verified" && status != string(models.WebsiteTaskStatusSucceeded) {
		outcome = "failure"
		statusCode = 500
	}
	if task.AllowMissingRoot {
		message = fmt.Sprintf("missingRootConfirmed=true backup=%s %s", task.ResultBackupID, message)
	}
	_, err := manager.Append(auditservice.EventInput{
		EventType: "website",
		Action:    "website.task." + task.Operation + "." + status,
		Method:    "WORKER",
		Route:     "/v1/website/tasks/" + task.ID,
		Path:      "/v1/website/tasks/" + task.ID,
		Status:    statusCode,
		Outcome:   outcome,
		Sensitive: true,
		UserID:    task.RequestedBy,
		Message:   fmt.Sprintf("website=%d task=%s status=%s %s", task.WebsiteID, task.ID, status, strings.TrimSpace(message)),
	})
	return err
}

func (m *Manager) runSettingsUpdate(ctx context.Context, task *models.WebsiteTask, report databasetask.ProgressReporter) error {
	var settings website.WebsiteSettings
	if task.SettingsPayload == "" || json.Unmarshal([]byte(task.SettingsPayload), &settings) != nil {
		return errors.New("网站设置任务参数无效")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	report(10, "正在检查网站配置版本和候选配置")
	currentRevision, err := m.sites.RuntimeRevision(task.WebsiteID)
	if err != nil {
		return err
	}
	if currentRevision != task.ExpectedRevision {
		return errors.New("网站配置在预览后发生变化，请重新预览并提交")
	}
	if _, err := m.sites.PreviewSettingsUpdate(task.WebsiteID, settings); err != nil {
		return fmt.Errorf("网站候选配置校验失败: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	before, err := m.sites.GetSettings(task.WebsiteID)
	if err != nil {
		return err
	}
	beforeJSON, err := json.Marshal(before)
	if err != nil {
		return err
	}
	snapshots := configsnapshot.New(m.db)
	snapshot, err := snapshots.Create(configsnapshot.CreateInput{
		ResourceType: "website", ResourceID: strconv.FormatInt(task.WebsiteID, 10),
		Operation: "settings.update", Before: before.Settings, After: settings,
		RequestedBy: task.RequestedBy, TaskID: task.ID,
		Artifact: beforeJSON, ArtifactName: "website-before.json",
	})
	if err != nil {
		return err
	}
	if err := m.db.Model(&models.WebsiteTask{}).Where("id = ?", task.ID).Update("snapshot_id", snapshot.ID).Error; err != nil {
		_ = snapshots.Mark(snapshot.ID, "failed", err.Error())
		return err
	}
	if err := ctx.Err(); err != nil {
		_ = snapshots.Mark(snapshot.ID, "failed", err.Error())
		return err
	}
	report(70, "正在发布网站设置")
	document, err := m.sites.UpdateSettings(ctx, task.WebsiteID, settings)
	if err != nil {
		_ = snapshots.Mark(snapshot.ID, "failed", err.Error())
		return err
	}
	if err := snapshots.MarkWithAfter(snapshot.ID, document.Settings, "succeeded", ""); err != nil {
		return fmt.Errorf("网站设置已发布，但快照状态更新失败: %w", err)
	}
	report(99, "网站设置已发布")
	return nil
}

func (m *Manager) runDelete(
	ctx context.Context,
	task *models.WebsiteTask,
	log io.Writer,
	report databasetask.ProgressReporter,
) error {
	site, err := m.sites.Get(task.WebsiteID)
	if err != nil {
		return err
	}
	if site.Name != task.WebsiteName {
		return errors.New("网站名称在确认后发生变化，请重新确认删除")
	}
	if task.AllowMissingRoot && task.DeleteFiles {
		return errors.New("根目录缺失确认仅允许删除网站配置")
	}
	rootPath, rootMissing, err := m.inspectDeleteRoot(site, task.AllowMissingRoot)
	if err != nil {
		return err
	}
	var revision string
	if rootMissing || site.Origin == models.SoftwareOriginOneinstackScript {
		revision, err = m.sites.RuntimeRevision(site.ID)
		if err != nil {
			return err
		}
		if rootMissing && (task.ExpectedRevision == "" || revision != task.ExpectedRevision) {
			return errors.New("网站配置在确认后发生变化，请重新确认根目录缺失删除")
		}
	}
	report(5, "正在创建删除前强制快照")
	backup, err := m.createAndRegisterBackup(
		ctx, task, models.WebsiteBackupSourcePreDelete, log,
		func(progress int, message string) {
			report(scaleProgress(progress, 5, 80), "删除前快照："+message)
		},
	)
	if err != nil {
		return fmt.Errorf("create mandatory pre-delete backup: %w", err)
	}
	// Pin the verified snapshot until configuration deletion completes. A
	// concurrent backup-delete request must not remove the only safety copy
	// between checksum verification and runtime publication.
	m.backupMu.Lock()
	defer m.backupMu.Unlock()
	if err := m.db.Model(&models.WebsiteTask{}).Where("id = ?", task.ID).
		Update("result_backup_id", backup.ID).Error; err != nil {
		return err
	}
	task.ResultBackupID = backup.ID
	if _, _, err := m.verifiedBackup(backup.ID); err != nil {
		return fmt.Errorf("verify mandatory pre-delete backup: %w", err)
	}
	if rootMissing {
		current, err := m.sites.Get(task.WebsiteID)
		if err != nil {
			return err
		}
		currentRoot, missing, err := m.inspectDeleteRoot(current, true)
		if err != nil {
			return err
		}
		if current.Name != task.WebsiteName || backup.WebsiteName != task.WebsiteName ||
			backup.WebsiteID != task.WebsiteID || !missing || currentRoot != rootPath || !backup.RootMissing {
			return errors.New("网站根目录状态在快照期间发生变化，请重新确认删除")
		}
		message := "已确认根目录缺失；配置快照已校验且不含网站文件，仅删除网站配置和证书状态"
		if _, err := fmt.Fprintf(log, "[%s] %s backup=%s\n", time.Now().UTC().Format(time.RFC3339), message, backup.ID); err != nil {
			return err
		}
		if err := appendWebsiteTaskAudit(task, "snapshot_verified", message); err != nil {
			return fmt.Errorf("保存根目录缺失删除审计失败，网站未删除: %w", err)
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	report(85, "快照已验证，正在删除网站配置")
	if rootMissing {
		err = m.sites.DeleteMissingRootFromSnapshot(ctx, task.WebsiteID, revision, rootPath)
	} else {
		err = m.sites.DeleteFromSnapshot(ctx, task.WebsiteID, task.DeleteFiles, revision)
	}
	if err != nil {
		return err
	}
	if task.DeleteBackups {
		var obsolete []models.WebsiteBackup
		if err := m.db.Where("website_id = ? AND id <> ?", task.WebsiteID, backup.ID).Find(&obsolete).Error; err != nil {
			return err
		}
		for _, old := range obsolete {
			if err := m.deleteBackupLocked(old.ID); err != nil {
				return fmt.Errorf("website deleted; old backup cleanup incomplete: %w", err)
			}
		}
	}
	report(99, "网站已安全删除，删除前快照已保留")
	return nil
}

func (m *Manager) runRestore(
	ctx context.Context,
	task *models.WebsiteTask,
	log io.Writer,
	report databasetask.ProgressReporter,
) (resultErr error) {
	source, sourcePath, err := m.verifiedBackup(task.SourceBackupID)
	if err != nil {
		return fmt.Errorf("verify website backup: %w", err)
	}
	if source.WebsiteID != task.WebsiteID || source.WebsiteName != task.WebsiteName {
		return errors.New("website backup metadata does not match task")
	}
	if err := ensureRealDirectory(m.sites.WebRoot); err != nil {
		return err
	}
	// Per-task roots have no shared empty parent that another task can remove
	// between its parent's creation and its own staging-directory creation.
	restoreRoot := filepath.Join(m.sites.WebRoot, ".oneinstack-restore-"+task.ID)
	if err := os.Mkdir(restoreRoot, 0700); err != nil {
		return fmt.Errorf("create website restore staging directory: %w", err)
	}
	defer func() {
		legacy := filepath.Join(m.sites.WebRoot, ".oneinstack-restore")
		if info, err := os.Lstat(legacy); err == nil && info.IsDir() && info.Mode()&os.ModeSymlink == 0 {
			_ = os.Remove(legacy)
		}
	}()
	cleanupStaging := true
	defer func() {
		if cleanupStaging {
			_ = os.RemoveAll(restoreRoot)
		}
	}()
	report(5, "正在校验并解压网站备份")
	extracted, err := extractArchive(ctx, sourcePath, restoreRoot, m.limits)
	if err != nil {
		return err
	}
	if extracted.Manifest.Website.ID != source.WebsiteID ||
		extracted.Manifest.Website.Name != source.WebsiteName {
		return errors.New("website archive manifest does not match backup metadata")
	}
	if extracted.Manifest.RootMissing || source.RootMissing {
		return errors.New("根目录缺失快照不含网站文件，不能按整站备份恢复")
	}
	if database := extracted.Manifest.Database; database != nil &&
		(database.ID != task.DatabaseID || database.Name != task.DatabaseName) {
		return errors.New("website database metadata does not match task")
	}
	if extracted.Manifest.Website.Origin == models.SoftwareOriginOneinstackScript {
		if source.Source != models.WebsiteBackupSourcePreDelete {
			return errors.New("接管站点仅支持用删除前快照恢复原站点配置")
		}
		site := extracted.Manifest.Website
		site.LegacyMetadata = extracted.Manifest.LegacyMetadata
		site.PreservedConfig = extracted.Manifest.PreservedConfig
		if err := m.sites.RestoreLegacyDeletion(ctx, &site, extracted.Manifest.NginxConfig); err != nil {
			return err
		}
		report(99, "接管站点原配置已恢复，网站文件和关联数据库保持原状")
		return nil
	}
	if err := m.sites.PrepareRestoreTree(ctx, &extracted.Manifest.Website, extracted.SiteRoot); err != nil {
		return fmt.Errorf("restore preflight failed; existing website files unchanged: %w", err)
	}
	var previous *models.Website
	var previousSettings *website.WebsiteSettings
	var previousConfig string
	configurationOnly := strings.EqualFold(extracted.Manifest.Website.Type, "proxy") &&
		strings.TrimSpace(extracted.Manifest.Website.RootDir) == ""
	useArchivedConfig := configurationOnly || m.sites.CanRestoreArchivedNginxConfiguration(
		&extracted.Manifest.Website, extracted.Manifest.NginxConfig,
	)
	previous, err = m.sites.Get(task.WebsiteID)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		previous = nil
	} else if err != nil {
		return err
	}
	if previous != nil {
		useArchivedConfig = configurationOnly || (previous.Enabled && useArchivedConfig)
		settingsDocument, settingsErr := m.sites.GetSettings(previous.ID)
		if settingsErr != nil {
			return fmt.Errorf("read current website settings: %w", settingsErr)
		}
		settingsCopy := settingsDocument.Settings
		previousSettings = &settingsCopy
		report(20, "正在创建恢复前安全快照")
		safety, err := m.createAndRegisterBackup(
			ctx, task, models.WebsiteBackupSourcePreRestore, log,
			func(progress int, message string) {
				report(scaleProgress(progress, 20, 48), "恢复前快照："+message)
			},
		)
		if err != nil {
			return fmt.Errorf("create pre-restore safety backup: %w", err)
		}
		if err := m.db.Model(&models.WebsiteTask{}).Where("id = ?", task.ID).
			Update("safety_backup_id", safety.ID).Error; err != nil {
			return err
		}
		if useArchivedConfig {
			path, err := m.sites.ConfigFile(previous)
			if err != nil {
				return err
			}
			config, err := readOptionalRegularFile(path, maxConfigBytes)
			if err != nil {
				return err
			}
			if configurationOnly && len(config) == 0 {
				return errors.New("当前站点没有有效配置，无法保留恢复前的配置")
			}
			previousConfig = string(config)
		}
	}
	report(50, "正在恢复网站文件")
	rollbackFiles, commitFiles, err := m.replaceWebsiteFiles(
		&extracted.Manifest.Website,
		extracted.SiteRoot,
		restoreRoot,
	)
	if err != nil {
		if _, statErr := os.Lstat(filepath.Join(restoreRoot, "previous")); statErr == nil {
			cleanupStaging = false
		}
		return err
	}
	rollbackNeeded := true
	configurationRestored := false
	defer func() {
		if rollbackNeeded {
			// Restore live files before the normal renderer checks runtime access.
			// Never delete the only old tree when a rollback cannot finish.
			if err := rollbackFiles(); err != nil {
				cleanupStaging = false
				resultErr = errors.Join(resultErr, fmt.Errorf("website file rollback failed; recovery files retained: %w", err))
				return
			}
			rollbackCtx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			if useArchivedConfig {
				if !configurationRestored {
					return
				}
				if previous == nil {
					resultErr = errors.Join(resultErr, m.sites.DeleteWithOptions(rollbackCtx, task.WebsiteID, false))
					return
				}
				if previousConfig != "" {
					resultErr = errors.Join(resultErr, m.sites.RestoreConfigurationSnapshot(rollbackCtx, previous, previousSettings, previousConfig))
					return
				}
			}
			if previous != nil {
				resultErr = errors.Join(resultErr, m.sites.RestoreSnapshot(rollbackCtx, previous))
				if previousSettings != nil {
					_, err := m.sites.UpdateSettings(
						rollbackCtx, previous.ID, *previousSettings,
					)
					resultErr = errors.Join(resultErr, err)
				}
			} else {
				if _, err := m.sites.Get(task.WebsiteID); err == nil {
					resultErr = errors.Join(resultErr, m.sites.DeleteWithOptions(rollbackCtx, task.WebsiteID, false))
				}
			}
		}
	}()
	if useArchivedConfig {
		report(68, "正在验证并发布备份中的站点配置")
		if err := m.sites.RestoreConfigurationSnapshot(ctx, &extracted.Manifest.Website, extracted.Manifest.WebsiteSettings, extracted.Manifest.NginxConfig); err != nil {
			return fmt.Errorf("restore archived website configuration: %w", err)
		}
		configurationRestored = true
	} else {
		report(68, "正在重新生成并发布 Nginx 配置")
		if err := m.sites.RestoreSnapshot(ctx, &extracted.Manifest.Website); err != nil {
			return err
		}
		if extracted.Manifest.WebsiteSettings != nil {
			if _, err := m.sites.UpdateSettings(
				ctx,
				extracted.Manifest.Website.ID,
				*extracted.Manifest.WebsiteSettings,
			); err != nil {
				return fmt.Errorf("restore website settings: %w", err)
			}
		}
	}
	if extracted.Manifest.Database != nil {
		if extracted.Manifest.Database.ID != task.DatabaseID ||
			extracted.Manifest.Database.Name != task.DatabaseName {
			return errors.New("website database metadata does not match task")
		}
		report(75, "正在恢复关联数据库")
		if err := m.databases.Restore(
			ctx, task.DatabaseID, extracted.DatabasePath, log,
			func(progress int, message string) {
				report(scaleProgress(progress, 75, 96), message)
			},
		); err != nil {
			return fmt.Errorf("restore website database: %w", err)
		}
	}
	rollbackNeeded = false
	if err := commitFiles(); err != nil {
		cleanupStaging = false
		return fmt.Errorf("website restored, but old file cleanup failed: %w", err)
	}
	if configurationOnly {
		report(99, "站点配置快照已恢复")
	} else if useArchivedConfig {
		report(99, "网站文件和配置快照已恢复")
	} else {
		report(99, "网站文件已恢复，站点配置已按当前引擎重新生成")
	}
	return nil
}

func (m *Manager) replaceWebsiteFiles(
	site *models.Website,
	stagedSiteRoot, operationRoot string,
) (func() error, func() error, error) {
	target, err := m.sites.ManagedRoot(site)
	if err != nil {
		return nil, nil, err
	}
	if target == "" {
		return func() error { return nil }, func() error { return nil }, nil
	}
	if err := os.MkdirAll(filepath.Dir(target), 0750); err != nil {
		return nil, nil, err
	}
	previous := filepath.Join(operationRoot, "previous")
	hadPrevious := false
	if info, statErr := os.Lstat(target); statErr == nil {
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return nil, nil, errors.New("existing website root is not a real directory")
		}
		if err := os.Rename(target, previous); err != nil {
			return nil, nil, err
		}
		hadPrevious = true
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return nil, nil, statErr
	}
	if err := os.Rename(stagedSiteRoot, target); err != nil {
		if hadPrevious {
			if rollbackErr := os.Rename(previous, target); rollbackErr != nil {
				return nil, nil, errors.Join(err, fmt.Errorf("restore original website directory failed: %w", rollbackErr))
			}
		}
		return nil, nil, err
	}
	rollback := func() error {
		var result error
		failed := target + ".failed-" + uuid.NewString()
		if err := os.Rename(target, failed); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if hadPrevious {
			if err := os.Rename(previous, target); err != nil {
				return errors.Join(err, os.Rename(failed, target))
			}
		}
		if err := os.RemoveAll(failed); err != nil {
			result = errors.Join(result, err)
		}
		return result
	}
	commit := func() error {
		if !hadPrevious {
			return nil
		}
		return os.RemoveAll(previous)
	}
	return rollback, commit, nil
}

func (m *Manager) createAndRegisterBackup(
	ctx context.Context,
	task *models.WebsiteTask,
	source string,
	log io.Writer,
	report databasetask.ProgressReporter,
) (*models.WebsiteBackup, error) {
	site, err := m.sites.Get(task.WebsiteID)
	if err != nil {
		return nil, err
	}
	if source == models.WebsiteBackupSourcePreDelete {
		if err := m.sites.LegacyDeleteSnapshot(site, task.DeleteFiles); err != nil {
			return nil, err
		}
	}
	rootPath, err := m.sites.ManagedRoot(site)
	if err != nil {
		return nil, err
	}
	rootMissing := false
	if source == models.WebsiteBackupSourcePreDelete {
		if task.AllowMissingRoot && task.DeleteFiles {
			return nil, errors.New("根目录缺失确认不允许删除文件")
		}
		rootPath, rootMissing, err = m.inspectDeleteRoot(site, task.AllowMissingRoot)
		if err != nil {
			return nil, err
		}
	}
	configPath, err := m.sites.ConfigFile(site)
	if err != nil {
		return nil, err
	}
	settingsDocument, err := m.sites.GetSettings(site.ID)
	if err != nil {
		return nil, fmt.Errorf("read website settings: %w", err)
	}
	settings := settingsDocument.Settings
	if err := m.checkDiskSpace(); err != nil {
		return nil, err
	}
	workParent := filepath.Join(m.backupRoot, ".work")
	if err := os.MkdirAll(workParent, 0700); err != nil {
		return nil, err
	}
	if err := ensureRealDirectory(workParent); err != nil {
		return nil, err
	}
	workRoot := filepath.Join(workParent, task.ID+"-"+uuid.NewString())
	if err := os.Mkdir(workRoot, 0700); err != nil {
		return nil, err
	}
	defer os.RemoveAll(workRoot)
	var dump *databaseDump
	if task.DatabaseID > 0 {
		dumpPath := filepath.Join(workRoot, "database.sql.gz")
		report(5, "正在导出关联数据库")
		if err := m.databases.Backup(
			ctx, task.DatabaseID, dumpPath, log,
			func(progress int, message string) {
				report(scaleProgress(progress, 5, 45), message)
			},
		); err != nil {
			return nil, fmt.Errorf("backup website database: %w", err)
		}
		dump = &databaseDump{ID: task.DatabaseID, Name: task.DatabaseName, Path: dumpPath}
	}
	backupID := uuid.NewString()
	artifact, err := m.artifactPath(task.WebsiteID, backupID)
	if err != nil {
		return nil, err
	}
	report(50, "正在打包网站文件与配置")
	manifest, size, checksum, err := buildArchiveWithRootState(
		ctx, site, &settings, rootPath, configPath, dump, artifact, m.limits, rootMissing,
	)
	if err != nil {
		return nil, err
	}
	if manifest.RootMissing {
		verified, err := extractArchive(ctx, artifact, filepath.Join(workRoot, "verify"), m.limits)
		if err != nil || !verified.Manifest.RootMissing || len(verified.Manifest.Files) != 0 {
			_ = os.Remove(artifact)
			return nil, errors.New("根目录缺失配置快照校验失败，网站未删除")
		}
	}
	backup := &models.WebsiteBackup{
		ContentScope: manifest.ContentScope,
		RootMissing:  manifest.RootMissing,
		ID:           backupID, WebsiteID: site.ID, WebsiteName: site.Name,
		DatabaseID: task.DatabaseID, DatabaseName: task.DatabaseName,
		Source:   source,
		FileName: site.Name + "_" + time.Now().UTC().Format("20060102_150405") + ".tar.gz",
		FilePath: artifact, SizeBytes: size, SHA256: checksum,
		CreatedBy: task.RequestedBy, CreatedAt: time.Now().UTC(),
	}
	if err := m.db.Create(backup).Error; err != nil {
		_ = os.Remove(artifact)
		return nil, err
	}
	if manifest.ContentScope == "configuration-only" {
		report(100, "网站配置快照已完成并通过完整性校验，不包含本地站点文件；所选数据库范围见备份详情")
	} else {
		report(100, "网站备份已完成并通过完整性校验")
	}
	return backup, nil
}

func (m *Manager) checkDiskSpace() error {
	usage, err := disk.Usage(m.backupRoot)
	if err != nil {
		return fmt.Errorf("read website backup disk capacity: %w", err)
	}
	minimum := m.minimumFreeBytes
	if minimum < 0 {
		minimum = 0
	}
	const headroom = uint64(1 << 20)
	required := uint64(minimum)
	if required > ^uint64(0)-headroom || usage.Free <= required+headroom {
		return fmt.Errorf(
			"insufficient disk space for website backup: available %d bytes, reserved %d bytes",
			usage.Free, minimum,
		)
	}
	return nil
}

func scaleProgress(value, start, end int) int {
	if value < 0 {
		value = 0
	}
	if value > 100 {
		value = 100
	}
	return start + (end-start)*value/100
}

func (m *Manager) report(taskID string, progress int, message string) {
	if progress < 1 {
		progress = 1
	}
	if progress > 99 {
		progress = 99
	}
	now := time.Now().UTC()
	_ = m.db.Model(&models.WebsiteTask{}).
		Where("id = ? AND status IN ?", taskID, models.ActiveWebsiteTaskStatuses()).
		Updates(map[string]any{
			"progress": progress, "message": strings.TrimSpace(message), "heartbeat_at": now,
		}).Error
}

func (m *Manager) finish(taskID, status, code, message string) error {
	now := time.Now().UTC()
	updates := map[string]any{
		"status": status, "progress": 100, "message": message,
		"error_code": code, "error_message": "", "finished_at": now, "heartbeat_at": now,
	}
	if status != models.WebsiteTaskStatusSucceeded {
		updates["error_message"] = message
	}
	if err := m.db.Model(&models.WebsiteTask{}).Where("id = ?", taskID).Updates(updates).Error; err != nil {
		return err
	}
	// The task is the source of truth for execution. Approval synchronization
	// is retried by the watchdog so a temporary approval-table/database error
	// cannot turn a successful task into an API failure.
	_ = m.syncApproval(taskID, status, code, message)
	return nil
}

func (m *Manager) syncApproval(taskID, taskStatus, code, message string) error {
	approvalStatus := models.ApprovalStatusCompleted
	switch taskStatus {
	case models.WebsiteTaskStatusCanceled:
		approvalStatus = models.ApprovalStatusCanceled
	case models.WebsiteTaskStatusFailed, models.WebsiteTaskStatusInterrupted:
		approvalStatus = models.ApprovalStatusFailed
	}
	result := map[string]any{
		"taskStatus": taskStatus,
		"message":    strings.TrimSpace(message),
	}
	if strings.TrimSpace(code) != "" {
		result["errorCode"] = strings.TrimSpace(code)
	}
	return approvalservice.NewService(m.db).UpdateBoundTaskResult(
		"website_task", taskID, approvalStatus, result,
	)
}

func (m *Manager) acquireLocks(task *models.WebsiteTask) error {
	now := time.Now().UTC()
	return m.db.Transaction(func(tx *gorm.DB) error {
		lock := &models.WebsiteOperationLock{
			WebsiteID: task.WebsiteID, TaskID: task.ID,
			AcquiredAt: now, HeartbeatAt: now,
		}
		if err := tx.Create(lock).Error; err != nil {
			return fmt.Errorf("website already has an operation lock: %w", err)
		}
		if task.DatabaseID > 0 {
			databaseLock := &models.DatabaseOperationLock{
				LibraryID: task.DatabaseID, TaskID: task.ID,
				AcquiredAt: now, HeartbeatAt: now,
			}
			if err := tx.Create(databaseLock).Error; err != nil {
				return fmt.Errorf("database already has an operation lock: %w", err)
			}
		}
		return nil
	})
}

func (m *Manager) releaseLocks(task *models.WebsiteTask) {
	_ = m.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("website_id = ? AND task_id = ?", task.WebsiteID, task.ID).
			Delete(&models.WebsiteOperationLock{}).Error; err != nil {
			return err
		}
		if task.DatabaseID > 0 {
			return tx.Where("library_id = ? AND task_id = ?", task.DatabaseID, task.ID).
				Delete(&models.DatabaseOperationLock{}).Error
		}
		return nil
	})
}

func (m *Manager) heartbeat(taskID string, websiteID, databaseID int64, done <-chan struct{}) {
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-done:
			return
		case now := <-ticker.C:
			now = now.UTC()
			_ = m.db.Model(&models.WebsiteTask{}).Where("id = ?", taskID).
				Update("heartbeat_at", now).Error
			_ = m.db.Model(&models.WebsiteOperationLock{}).
				Where("website_id = ? AND task_id = ?", websiteID, taskID).
				Update("heartbeat_at", now).Error
			if databaseID > 0 {
				_ = m.db.Model(&models.DatabaseOperationLock{}).
					Where("library_id = ? AND task_id = ?", databaseID, taskID).
					Update("heartbeat_at", now).Error
			}
		}
	}
}

func (m *Manager) reconcileInterruptedTasks() error {
	now := time.Now().UTC()
	return m.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&models.WebsiteTask{}).
			Where("status IN ?", []string{
				models.WebsiteTaskStatusRunning,
				models.WebsiteTaskStatusCanceling,
			}).
			Updates(map[string]any{
				"status": models.WebsiteTaskStatusInterrupted, "progress": 100,
				"message":       "Panel 重启，网站任务已中断",
				"error_code":    "PANEL_RESTARTED",
				"error_message": "Panel 重启，网站任务已中断",
				"finished_at":   now, "heartbeat_at": now,
			}).Error; err != nil {
			return err
		}
		if err := tx.Session(&gorm.Session{AllowGlobalUpdate: true}).
			Delete(&models.WebsiteOperationLock{}).Error; err != nil {
			return err
		}
		return tx.Where("task_id IN (?)",
			tx.Model(&models.WebsiteTask{}).Select("id")).
			Delete(&models.DatabaseOperationLock{}).Error
	})
}

func (m *Manager) enqueuePersistedTasks() error {
	var tasks []models.WebsiteTask
	if err := m.db.Where("status = ?", models.WebsiteTaskStatusQueued).
		Order("created_at ASC").Find(&tasks).Error; err != nil {
		return fmt.Errorf("load queued website tasks: %w", err)
	}
	for i := range tasks {
		select {
		case m.queue <- queuedTask{taskID: tasks[i].ID}:
		case <-m.stopCh:
			return nil
		}
	}
	return nil
}

func (m *Manager) watchdog() {
	ticker := time.NewTicker(taskWatchdogInterval)
	defer ticker.Stop()
	for {
		select {
		case <-m.stopCh:
			return
		case now := <-ticker.C:
			now = now.UTC()
			m.expireQueuedTasks(now)
			m.syncTerminalApprovals()
		}
	}
}

func (m *Manager) syncTerminalApprovals() {
	var approvals []models.ApprovalRequest
	if err := m.db.Where("bound_task_type = ? AND status = ?", "website_task", models.ApprovalStatusExecuting).
		Find(&approvals).Error; err != nil {
		return
	}
	for i := range approvals {
		var task models.WebsiteTask
		if err := m.db.First(&task, "id = ?", approvals[i].BoundTaskID).Error; err != nil || !models.IsWebsiteTaskTerminal(task.Status) {
			continue
		}
		message := task.Message
		if strings.TrimSpace(task.ErrorMessage) != "" {
			message = task.ErrorMessage
		}
		_ = m.syncApproval(task.ID, task.Status, task.ErrorCode, message)
	}
}

func (m *Manager) expireQueuedTasks(now time.Time) {
	var tasks []models.WebsiteTask
	if err := m.db.Where("status = ? AND created_at < ?",
		models.WebsiteTaskStatusQueued, now.Add(-queuedTaskTimeout)).
		Order("created_at ASC").Find(&tasks).Error; err != nil {
		return
	}
	for i := range tasks {
		if err := m.expireQueuedTask(tasks[i].ID, now, "QUEUE_TIMEOUT", "网站任务排队超时，未能交由 worker 执行"); err != nil {
			continue
		}
	}
}

func (m *Manager) expireQueuedTask(taskID string, now time.Time, code, message string) error {
	result := m.db.Model(&models.WebsiteTask{}).
		Where("id = ? AND status = ?", taskID, models.WebsiteTaskStatusQueued).
		Updates(map[string]any{
			"status": models.WebsiteTaskStatusFailed, "progress": 100,
			"message": message, "error_code": code, "error_message": message,
			"finished_at": now, "heartbeat_at": now,
		})
	if result.Error != nil || result.RowsAffected == 0 {
		return result.Error
	}
	_ = m.syncApproval(taskID, models.WebsiteTaskStatusFailed, code, message)
	return nil
}

func (m *Manager) artifactPath(websiteID int64, backupID string) (string, error) {
	if websiteID <= 0 {
		return "", errors.New("invalid website id")
	}
	if _, err := uuid.Parse(backupID); err != nil {
		return "", errors.New("invalid website backup id")
	}
	directory := filepath.Join(m.backupRoot, strconv.FormatInt(websiteID, 10))
	if err := os.MkdirAll(directory, 0750); err != nil {
		return "", err
	}
	if err := ensureRealDirectory(directory); err != nil {
		return "", err
	}
	return filepath.Join(directory, backupID+".tar.gz"), nil
}

func ensureRealDirectory(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("path must be a real directory")
	}
	return nil
}

func (m *Manager) safeBackupPath(backup *models.WebsiteBackup) (string, error) {
	expected, err := m.artifactPath(backup.WebsiteID, backup.ID)
	if err != nil {
		return "", err
	}
	absoluteExpected, err := filepath.Abs(expected)
	if err != nil {
		return "", err
	}
	absoluteStored, err := filepath.Abs(filepath.Clean(backup.FilePath))
	if err != nil {
		return "", err
	}
	if absoluteExpected != absoluteStored {
		return "", errors.New("website backup path does not match metadata")
	}
	return absoluteExpected, nil
}

func (m *Manager) verifiedBackup(backupID string) (*models.WebsiteBackup, string, error) {
	var backup models.WebsiteBackup
	if err := m.db.First(&backup, "id = ?", strings.TrimSpace(backupID)).Error; err != nil {
		return nil, "", err
	}
	path, err := m.safeBackupPath(&backup)
	if err != nil {
		return nil, "", err
	}
	size, checksum, err := verifyRegularFile(path)
	if err != nil {
		return nil, "", err
	}
	if size != backup.SizeBytes || !strings.EqualFold(checksum, backup.SHA256) {
		return nil, "", errors.New("website backup integrity check failed")
	}
	return &backup, path, nil
}

func openTaskLog(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
}

func (m *Manager) cancelRequested(taskID string) bool {
	var task models.WebsiteTask
	if err := m.db.Select("cancel_requested").First(&task, "id = ?", taskID).Error; err != nil {
		return false
	}
	return task.CancelRequested
}

func (m *Manager) Stop(ctx context.Context) error {
	if !m.stopping.CompareAndSwap(false, true) {
		return nil
	}
	m.stopOnce.Do(func() { close(m.stopCh) })
	m.cancelMu.Lock()
	for _, cancel := range m.cancels {
		cancel()
	}
	m.cancelMu.Unlock()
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

func (m *Manager) inspectDeleteRoot(site *models.Website, confirmedMissing bool) (string, bool, error) {
	root, err := m.sites.ManagedRoot(site)
	if err != nil {
		return "", false, err
	}
	if root == "" {
		if confirmedMissing {
			return "", false, errors.New("该网站无需网站根目录，请取消根目录缺失确认")
		}
		return "", false, nil
	}
	info, err := os.Lstat(root)
	if err == nil {
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return "", false, errors.New("网站根目录必须是真实目录")
		}
		if confirmedMissing {
			return "", false, errors.New("网站根目录已存在，请取消根目录缺失确认并创建完整快照")
		}
		return root, false, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return "", false, fmt.Errorf("检查网站根目录失败: %w", err)
	}
	if !confirmedMissing {
		return "", false, errors.New("网站根目录不存在；请检查路径和挂载，或明确确认根目录已丢失后创建不含网站文件的配置快照再删除")
	}
	if err := ensureRealDirectory(filepath.Dir(root)); err != nil {
		return "", false, errors.New("网站根目录的父目录不可用，请先检查路径和挂载，不能仅创建配置快照删除")
	}
	return root, true, nil
}
