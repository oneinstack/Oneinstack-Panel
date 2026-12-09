package storage

import (
	"context"
	"errors"
	"mime"
	"net/http"
	"strconv"
	"strings"

	"oneinstack/app"
	"oneinstack/core"
	"oneinstack/internal/models"
	accessservice "oneinstack/internal/services/access"
	approvalservice "oneinstack/internal/services/approval"
	"oneinstack/internal/services/databasetask"
	storageService "oneinstack/internal/services/storage"
	"oneinstack/router/input"
	"oneinstack/router/middleware"

	"github.com/gin-gonic/gin"
)

const ApprovalActionDatabaseRestore = "database.restore"

type RestoreApprovalPayload struct {
	TargetRevision string `json:"targetRevision,omitempty"`
	CrossDatabase  bool   `json:"crossDatabase"`
	LibraryID      int64  `json:"libraryId"`
	BackupID       string `json:"backupId"`
	ConfirmName    string `json:"confirmName"`
}

func getDatabaseTaskManager() (*databasetask.Manager, error) {
	return storageService.DatabaseTaskManager()
}

// DefaultDatabaseTaskManager initializes recovery at process startup.
func DefaultDatabaseTaskManager() (*databasetask.Manager, error) {
	return getDatabaseTaskManager()
}

func CreateDatabaseBackup(c *gin.Context) {
	var req input.DatabaseBackupParam
	if err := c.ShouldBindJSON(&req); err != nil || req.LibraryID <= 0 {
		core.HandleError(c, core.NewError(core.ErrBadRequest, "请选择要备份的数据库"))
		return
	}
	manager, ok := databaseManagerForRequest(c)
	if !ok {
		return
	}
	userID, _ := middleware.AuthenticatedUserID(c)
	task, err := manager.SubmitBackup(req.LibraryID, userID)
	if err != nil {
		handleDatabaseTaskError(c, err, "创建数据库备份任务失败")
		return
	}
	c.JSON(http.StatusAccepted, core.SuccessResponseForContext(c, task))
}

func RestoreDatabaseBackup(c *gin.Context) {
	var req input.DatabaseRestoreParam
	if err := c.ShouldBindJSON(&req); err != nil ||
		req.LibraryID <= 0 ||
		strings.TrimSpace(req.BackupID) == "" {
		core.HandleError(c, core.NewErrorWithDetail(core.ErrBadRequest, "恢复参数不完整", "必填字段：libraryId（数据库 ID）、backupId（备份资源 ID）、confirmName（数据库名称）；任务 ID 不能代替 backupId"))
		return
	}
	var library models.Library
	if err := app.DB().First(&library, req.LibraryID).Error; err != nil {
		handleDatabaseTaskError(c, err, "数据库不存在")
		return
	}
	if req.ConfirmName != library.Name {
		core.HandleError(c, core.NewError(core.ErrBadRequest, "数据库确认名称不匹配"))
		return
	}
	manager, ok := databaseManagerForRequest(c)
	if !ok {
		return
	}
	userID, _ := middleware.AuthenticatedUserID(c)
	backup, err := manager.GetBackup(req.BackupID)
	if err != nil {
		handleDatabaseTaskError(c, err, "数据库备份不存在")
		return
	}
	crossAccess, _ := middleware.UserAccess(c)
	crossDatabase := backup.LibraryID != library.ID || backup.DatabaseName != library.Name
	if crossDatabase && !req.CrossDatabase {
		core.HandleError(c, core.NewFieldError(core.ErrBadRequest, "跨库恢复需要显式 crossDatabase=true，并确认目标数据库名称", "crossDatabase"))
		return
	}
	if crossDatabase && backup.CreatedBy != userID && (crossAccess == nil || !canReadAllDatabaseTasks(crossAccess)) {
		core.HandleError(c, core.NewError(core.ErrForbidden, "不能使用其他用户的备份进行跨库恢复"))
		return
	}
	crossRevision := ""
	if crossDatabase {
		crossRevision, err = databasetask.DatabaseTargetRevision(app.DB(), &library)
		if err != nil {
			handleDatabaseTaskError(c, err, "读取跨库恢复目标失败")
			return
		}
		ctx, cancel := context.WithTimeout(c.Request.Context(), storageOperationTimeout)
		err = storageService.NewMySQLDatabaseOperator().ValidateCrossRestore(ctx, library.ID, library.Name, crossRevision)
		cancel()
		if err != nil {
			core.HandleError(c, core.NewFieldError(core.ErrBadRequest, "跨库恢复预检失败："+err.Error(), "libraryId"))
			return
		}
	}
	if shouldRequestDatabaseApproval(c) {
		validationContext, cancel := context.WithTimeout(c.Request.Context(), storageOperationTimeout)
		validationErr := storageService.TestLibraryConnectionContext(validationContext, req.LibraryID)
		cancel()
		if validationErr != nil {
			handleDatabaseTaskError(c, validationErr, "创建数据库恢复任务失败")
			return
		}
		approval, err := createDatabaseApproval(
			c,
			ApprovalActionDatabaseRestore,
			library.Name,
			strconv.FormatInt(req.LibraryID, 10),
			RestoreApprovalPayload{
				CrossDatabase: req.CrossDatabase, TargetRevision: crossRevision,
				LibraryID:   req.LibraryID,
				BackupID:    req.BackupID,
				ConfirmName: req.ConfirmName,
			},
		)
		if err != nil {
			core.HandleError(c, core.WrapError(err, core.ErrBadRequest, "创建数据库恢复审批失败"))
			return
		}
		c.JSON(http.StatusAccepted, core.SuccessResponseForContext(c, gin.H{
			"mode":       "approval_pending",
			"approvalId": approval.ID,
			"status":     approval.Status,
		}))
		return
	}
	task, err := manager.SubmitRestoreWithOptions(req.LibraryID, req.BackupID, req.CrossDatabase, userID, crossRevision)
	if err != nil {
		handleDatabaseTaskError(c, err, "创建数据库恢复任务失败")
		return
	}
	c.JSON(http.StatusAccepted, core.SuccessResponseForContext(c, task))
}

func ListDatabaseTasks(c *gin.Context) {
	options := databasetask.ListOptions{
		LibraryID: 0, Operation: c.Query("operation"), Status: c.Query("status"),
		Page: positiveQueryInt(c, "page", 1), PageSize: positiveQueryInt(c, "pageSize", 20),
	}
	options.LibraryID, _ = strconv.ParseInt(c.Query("libraryId"), 10, 64)
	if c.Request.Method == http.MethodPost && c.Request.ContentLength != 0 {
		var request struct {
			LibraryID *int64  `json:"libraryId"`
			Operation *string `json:"operation"`
			Status    *string `json:"status"`
			Page      *int    `json:"page"`
			PageSize  *int    `json:"pageSize"`
		}
		if err := c.ShouldBindJSON(&request); err != nil {
			core.HandleError(c, core.NewError(core.ErrBadRequest, "数据库任务查询参数必须为 JSON 对象"))
			return
		}
		if request.LibraryID != nil {
			options.LibraryID = *request.LibraryID
		}
		if request.Operation != nil {
			options.Operation = *request.Operation
		}
		if request.Status != nil {
			options.Status = *request.Status
		}
		if request.Page != nil {
			options.Page = *request.Page
		}
		if request.PageSize != nil {
			options.PageSize = *request.PageSize
		}
	}
	if options.LibraryID < 0 || options.Page < 1 || options.PageSize < 1 {
		core.HandleError(c, core.NewError(core.ErrBadRequest, "libraryId 不能为负数，page 与 pageSize 必须为正整数"))
		return
	}
	manager, ok := databaseManagerForRequest(c)
	if !ok {
		return
	}
	userID, _ := middleware.AuthenticatedUserID(c)
	access, _ := middleware.UserAccess(c)
	options.RequestedBy, options.IncludeAll = userID, canReadAllDatabaseTasks(access)
	result, err := manager.ListTasks(options)
	if err != nil {
		handleDatabaseTaskError(c, err, "读取数据库任务失败")
		return
	}
	core.HandleSuccess(c, result)
}

func GetDatabaseTask(c *gin.Context) {
	manager, ok := databaseManagerForRequest(c)
	if !ok {
		return
	}
	task, err := manager.GetTask(c.Param("id"))
	if err != nil {
		handleDatabaseTaskError(c, err, "读取数据库任务失败")
		return
	}
	if !canAccessDatabaseTask(c, task.RequestedBy) {
		core.HandleError(c, core.NewError(core.ErrForbidden, "无权查看该数据库任务"))
		return
	}
	core.HandleSuccess(c, task)
}

func CancelDatabaseTask(c *gin.Context) {
	manager, ok := databaseManagerForRequest(c)
	if !ok {
		return
	}
	task, err := manager.GetTask(c.Param("id"))
	if err != nil {
		handleDatabaseTaskError(c, err, "读取数据库任务失败")
		return
	}
	if !canAccessDatabaseTask(c, task.RequestedBy) {
		core.HandleError(c, core.NewError(core.ErrForbidden, "无权取消该数据库任务"))
		return
	}
	task, err = manager.Cancel(c.Param("id"))
	if err != nil {
		handleDatabaseTaskError(c, err, "取消数据库任务失败")
		return
	}
	core.HandleSuccess(c, task)
}

func GetDatabaseTaskLog(c *gin.Context) {
	manager, ok := databaseManagerForRequest(c)
	if !ok {
		return
	}
	task, taskErr := manager.GetTask(c.Param("id"))
	if taskErr != nil {
		handleDatabaseTaskError(c, taskErr, "读取数据库任务失败")
		return
	}
	if !canAccessDatabaseTask(c, task.RequestedBy) {
		core.HandleError(c, core.NewError(core.ErrForbidden, "无权查看该数据库任务日志"))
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
	chunk, err := manager.ReadLog(c.Param("id"), cursor, limit)
	if err != nil {
		handleDatabaseTaskError(c, err, "读取数据库任务日志失败")
		return
	}
	core.HandleSuccess(c, chunk)
}

func ListDatabaseBackups(c *gin.Context) {
	manager, ok := databaseManagerForRequest(c)
	if !ok {
		return
	}
	libraryID, _ := strconv.ParseInt(c.Query("libraryId"), 10, 64)
	userID, _ := middleware.AuthenticatedUserID(c)
	access, _ := middleware.UserAccess(c)
	result, err := manager.ListBackups(
		libraryID,
		userID,
		canReadAllDatabaseTasks(access),
		positiveQueryInt(c, "page", 1),
		positiveQueryInt(c, "pageSize", 20),
	)
	if err != nil {
		handleDatabaseTaskError(c, err, "读取数据库备份失败")
		return
	}
	core.HandleSuccess(c, result)
}

func DownloadDatabaseBackup(c *gin.Context) {
	manager, ok := databaseManagerForRequest(c)
	if !ok {
		return
	}
	file, info, backup, err := manager.OpenBackup(c.Param("id"))
	if err != nil {
		handleDatabaseTaskError(c, err, "打开数据库备份失败")
		return
	}
	defer file.Close()
	disposition := mime.FormatMediaType("attachment", map[string]string{"filename": backup.FileName})
	c.Header("Content-Disposition", disposition)
	c.Header("Content-Type", "application/gzip")
	c.Header("X-Content-Type-Options", "nosniff")
	c.Header("X-Checksum-SHA256", backup.SHA256)
	http.ServeContent(c.Writer, c.Request, backup.FileName, info.ModTime(), file)
}

func DeleteDatabaseBackup(c *gin.Context) {
	var req input.DeleteDatabaseBackupParam
	if err := c.ShouldBindJSON(&req); err != nil {
		core.HandleError(c, core.NewError(core.ErrBadRequest, "请输入数据库名称确认删除"))
		return
	}
	manager, ok := databaseManagerForRequest(c)
	if !ok {
		return
	}
	backup, err := manager.GetBackup(c.Param("id"))
	if err != nil {
		handleDatabaseTaskError(c, err, "数据库备份不存在")
		return
	}
	if req.ConfirmName != backup.DatabaseName {
		core.HandleError(c, core.NewError(core.ErrBadRequest, "数据库确认名称不匹配"))
		return
	}
	if err := manager.DeleteBackup(backup.ID); err != nil {
		handleDatabaseTaskError(c, err, "删除数据库备份失败")
		return
	}
	core.HandleSuccess(c, nil)
}

func databaseManagerForRequest(c *gin.Context) (*databasetask.Manager, bool) {
	manager, err := getDatabaseTaskManager()
	if err != nil {
		core.HandleError(c, core.WrapError(err, core.ErrInternalError, "数据库任务服务不可用"))
		return nil, false
	}
	return manager, true
}

func handleDatabaseTaskError(c *gin.Context, err error, message string) {
	if storageService.IsConnectionError(err) {
		core.HandleError(c, storageConnectionError(err))
		return
	}
	if databasetask.IsNotFound(err) {
		core.HandleError(c, core.WrapError(err, core.ErrNotFound, message))
		return
	}
	core.HandleError(c, core.WrapError(err, core.ErrBadRequest, message))
}

func positiveQueryInt(c *gin.Context, key string, fallback int) int {
	value, err := strconv.Atoi(c.DefaultQuery(key, strconv.Itoa(fallback)))
	if err != nil || value <= 0 {
		return fallback
	}
	return value
}

func shouldRequestDatabaseApproval(c *gin.Context) bool {
	access, ok := middleware.UserAccess(c)
	return ok && !access.IsSuperAdmin
}

func createDatabaseApproval(c *gin.Context, action, resourceName, resourceID string, payload interface{}) (*models.ApprovalRequest, error) {
	userID, _ := middleware.AuthenticatedUserID(c)
	access, _ := middleware.UserAccess(c)
	username := ""
	if access != nil {
		username = access.Username
	}
	return approvalservice.NewService(app.DB()).Create(approvalservice.CreateInput{
		Module:          "database",
		Action:          action,
		ResourceID:      resourceID,
		ResourceName:    resourceName,
		RiskLevel:       "high",
		Reason:          action,
		Payload:         payload,
		RequestedBy:     userID,
		RequestedByName: username,
	})
}

func canAccessDatabaseTask(c *gin.Context, requestedBy int64) bool {
	userID, ok := middleware.AuthenticatedUserID(c)
	if !ok {
		return false
	}
	access, _ := middleware.UserAccess(c)
	return canReadAllDatabaseTasks(access) || userID == requestedBy
}

func canReadAllDatabaseTasks(access *accessservice.UserAccess) bool {
	return access != nil &&
		(access.IsSuperAdmin || access.HasPermission(accessservice.PermissionTaskReadAll))
}

func ExecuteRestoreApproval(payload RestoreApprovalPayload, requestedBy int64) (*models.DatabaseTask, error) {
	manager, err := getDatabaseTaskManager()
	if err != nil {
		return nil, err
	}
	var library models.Library
	if err := app.DB().First(&library, payload.LibraryID).Error; err != nil {
		return nil, err
	}
	if library.Name != payload.ConfirmName {
		return nil, errors.New("数据库确认名称已变化，请重新提交审批")
	}
	return manager.SubmitRestoreWithOptions(payload.LibraryID, payload.BackupID, payload.CrossDatabase, requestedBy, payload.TargetRevision)
}

// Keep context imported in this package's public startup surface so callers
// can shut the manager down without reaching into implementation details.
func StopDatabaseTaskManager(ctx context.Context) error {
	return storageService.StopDatabaseTaskManager(ctx)
}
