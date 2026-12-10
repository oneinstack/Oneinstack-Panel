package cron

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"oneinstack/app"
	"oneinstack/core"
	"oneinstack/internal/i18n"
	"oneinstack/internal/models"
	accessservice "oneinstack/internal/services/access"
	"oneinstack/internal/services/cron"
	systemservice "oneinstack/internal/services/system"
	"oneinstack/router/input"
	"oneinstack/router/middleware"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

const cronTaskTypeTemplate = "template"

var (
	cronService     *cron.CronService
	cronServiceErr  error
	cronServiceOnce sync.Once
)

// InitializeService starts the scheduler after the application database has
// been initialized. Keeping this out of package initialization makes imports
// safe for tests and read-only commands.
func InitializeService() error {
	cronServiceOnce.Do(func() {
		cronService, cronServiceErr = cron.NewCronServiceWithOptions(
			app.ONE_CONFIG.System.CronExecutionRetentionDays,
			app.ONE_CONFIG.System.CronExecutionCleanupSchedule,
		)
	})
	return cronServiceErr
}

func getCronService() (*cron.CronService, error) {
	if err := InitializeService(); err != nil {
		return nil, err
	}
	if cronService == nil {
		return nil, errors.New("cron service is unavailable")
	}
	return cronService, nil
}

func cronServiceOrUnavailable(c *gin.Context) (*cron.CronService, bool) {
	service, err := getCronService()
	if err != nil {
		core.HandleErrorWithStatus(c, http.StatusServiceUnavailable,
			core.NewErrorWithDetail(core.ErrTaskServiceUnavailable, "计划任务服务不可用，请稍后重试", "计划任务服务未初始化，无法执行当前操作；具体原因："+err.Error()))
		return nil, false
	}
	return service, true
}

func GetCronList(c *gin.Context) {
	var param input.CronParam
	if err := c.ShouldBindJSON(&param); err != nil {
		appErr := core.WrapError(err, core.ErrBadRequest, "计划任务查询参数格式不正确")
		core.HandleError(c, appErr)
		return
	}
	p, err := cron.GetCronList(c, &param)
	if err != nil {
		appErr := core.WrapError(err, core.ErrInternalError, "查询计划任务列表失败")
		core.HandleError(c, appErr)
		return
	}
	core.HandleSuccess(c, p)
}

func GetCronLogList(c *gin.Context) {
	var param input.CronParam
	if err := c.ShouldBindJSON(&param); err != nil {
		appErr := core.WrapError(err, core.ErrBadRequest, "计划任务日志查询参数格式不正确")
		core.HandleError(c, appErr)
		return
	}
	p, err := cron.GetCronLogList(c, &param)
	if err != nil {
		appErr := core.WrapError(err, core.ErrInternalError, "查询计划任务日志失败")
		core.HandleError(c, appErr)
		return
	}
	core.HandleSuccess(c, p)
}

func AddCron(c *gin.Context) {
	var param input.AddCronParam
	if err := c.ShouldBindJSON(&param); err != nil {
		if strings.HasPrefix(err.Error(), "schedule:") {
			core.HandleError(c, core.NewFieldError(core.ErrBadRequest, "schedule 必须为 Cron 表达式字符串或字符串数组", "schedule"))
			return
		}
		appErr := core.WrapError(err, core.ErrBadRequest, "创建计划任务参数格式不正确")
		core.HandleError(c, appErr)
		return
	}

	taskType := normalizeCronTaskType(param.TaskType, param.TemplateID)
	if strings.EqualFold(strings.TrimSpace(param.TemplateID), "database-backup") {
		access, ok := middleware.UserAccess(c)
		if !ok || !access.HasPermission(accessservice.PermissionDatabaseWrite) {
			core.HandleError(c, core.NewError(core.ErrForbidden, "无权创建数据库备份任务"))
			return
		}
	}
	if strings.EqualFold(strings.TrimSpace(param.TemplateID), "website-backup") {
		access, ok := middleware.UserAccess(c)
		if !ok || !access.HasPermission(accessservice.PermissionWebsiteWrite) {
			core.HandleError(c, core.NewError(core.ErrForbidden, "无权创建网站备份任务"))
			return
		}
	}
	if taskType == cron.TaskTypeShell && !param.ConfirmUnsafeShell {
		core.HandleError(c, core.NewError(
			core.ErrBadRequest,
			"自定义 Shell 以面板权限执行，必须显式确认风险",
		))
		return
	}
	if taskType == cronTaskTypeTemplate && strings.TrimSpace(param.TemplateID) == "" {
		core.HandleError(c, core.NewError(core.ErrBadRequest, "安全模板任务必须选择模板"))
		return
	}
	job := &models.CronJob{
		Command:           param.Command,
		TaskType:          taskType,
		RequestedBy:       cronRequestedBy(c),
		TemplateID:        param.TemplateID,
		TemplateParams:    param.TemplateParams,
		Schedule:          strings.Join(param.Schedule, ","),
		Description:       param.Description,
		Name:              param.Name,
		Enabled:           true,
		NotifyOnFailure:   param.NotifyOnFailure,
		TimeoutSeconds:    param.TimeoutSeconds,
		ConcurrencyPolicy: param.ConcurrencyPolicy,
		CreatedAt:         time.Now(),
		UpdatedAt:         time.Now(),
	}

	service, ok := cronServiceOrUnavailable(c)
	if !ok {
		return
	}
	if err := service.AddJob(job); err != nil {
		handleCronWriteError(c, err, cronAddErrorMessage(taskType))
		return
	}
	core.HandleSuccess(c, job)
}

func UpdateCron(c *gin.Context) {
	var param input.AddCronParam
	if err := c.ShouldBindBodyWithJSON(&param); err != nil {
		if strings.HasPrefix(err.Error(), "schedule:") {
			core.HandleError(c, core.NewFieldError(core.ErrBadRequest, "schedule 必须为 Cron 表达式字符串或字符串数组", "schedule"))
			return
		}
		appErr := core.WrapError(err, core.ErrBadRequest, "更新计划任务参数格式不正确")
		core.HandleError(c, appErr)
		return
	}
	if param.ID == 0 {
		core.HandleError(c, core.NewFieldError(core.ErrBadRequest, "请提供计划任务 id", "id"))
		return
	}
	var existing models.CronJob
	if err := app.DB().First(&existing, param.ID).Error; err != nil {
		core.HandleError(c, core.NewFieldError(core.ErrNotFound, "计划任务不存在", "id"))
		return
	}
	var supplied map[string]json.RawMessage
	if err := c.ShouldBindBodyWithJSON(&supplied); err != nil {
		core.HandleError(c, core.WrapError(err, core.ErrBadRequest, "计划任务必须为 JSON 对象"))
		return
	}
	allowed := map[string]bool{}
	for _, field := range []string{"id", "name", "command", "task_type", "taskType", "type", "template_id", "templateId", "template_params", "templateParams", "confirm_unsafe_shell", "confirmUnsafeShell", "schedule", "description", "enabled", "notify_on_failure", "notifyOnFailure", "timeout_seconds", "timeoutSeconds", "concurrency_policy", "concurrencyPolicy"} {
		allowed[field] = true
	}
	for field := range supplied {
		if !allowed[field] {
			core.HandleError(c, core.NewFieldError(core.ErrBadRequest, "不支持的计划任务字段："+field, field))
			return
		}
	}
	defaults, _ := json.Marshal(input.AddCronParam{ID: param.ID, Name: existing.Name, Command: existing.Command,
		TaskType: existing.TaskType, TemplateID: existing.TemplateID, TemplateParams: existing.TemplateParams,
		Schedule: strings.Split(existing.Schedule, ","), Description: existing.Description, Enabled: existing.Enabled,
		NotifyOnFailure: existing.NotifyOnFailure, TimeoutSeconds: existing.TimeoutSeconds, ConcurrencyPolicy: existing.ConcurrencyPolicy})
	var merged map[string]json.RawMessage
	_ = json.Unmarshal(defaults, &merged)
	for _, aliases := range [][]string{{"task_type", "taskType", "type"}, {"template_id", "templateId"}, {"template_params", "templateParams"}, {"notify_on_failure", "notifyOnFailure"}, {"timeout_seconds", "timeoutSeconds"}, {"concurrency_policy", "concurrencyPolicy"}} {
		for _, alias := range aliases {
			if _, ok := supplied[alias]; ok {
				delete(merged, aliases[0])
				break
			}
		}
	}
	for key, value := range supplied {
		merged[key] = value
	}
	encoded, _ := json.Marshal(merged)
	if err := json.Unmarshal(encoded, &param); err != nil {
		core.HandleError(c, core.WrapError(err, core.ErrBadRequest, "计划任务更新字段格式不正确"))
		return
	}
	taskType := normalizeCronTaskType(param.TaskType, param.TemplateID)
	if strings.EqualFold(strings.TrimSpace(param.TemplateID), "database-backup") {
		access, ok := middleware.UserAccess(c)
		if !ok || !access.HasPermission(accessservice.PermissionDatabaseWrite) {
			core.HandleError(c, core.NewError(core.ErrForbidden, "无权创建数据库备份任务"))
			return
		}
	}
	if strings.EqualFold(strings.TrimSpace(param.TemplateID), "website-backup") {
		access, ok := middleware.UserAccess(c)
		if !ok || !access.HasPermission(accessservice.PermissionWebsiteWrite) {
			core.HandleError(c, core.NewError(core.ErrForbidden, "无权创建网站备份任务"))
			return
		}
	}
	if taskType == cron.TaskTypeShell && !param.ConfirmUnsafeShell {
		core.HandleError(c, core.NewError(
			core.ErrBadRequest,
			"自定义 Shell 以面板权限执行，必须显式确认风险",
		))
		return
	}
	if taskType == cronTaskTypeTemplate && strings.TrimSpace(param.TemplateID) == "" {
		core.HandleError(c, core.NewError(core.ErrBadRequest, "安全模板任务必须选择模板"))
		return
	}
	updateData := &models.CronJob{
		Command:           param.Command,
		TaskType:          taskType,
		RequestedBy:       cronRequestedBy(c),
		TemplateID:        param.TemplateID,
		TemplateParams:    param.TemplateParams,
		Schedule:          strings.Join(param.Schedule, ","),
		Description:       param.Description,
		Name:              param.Name,
		Enabled:           param.Enabled,
		NotifyOnFailure:   param.NotifyOnFailure,
		TimeoutSeconds:    param.TimeoutSeconds,
		ConcurrencyPolicy: param.ConcurrencyPolicy,
		UpdatedAt:         time.Now(),
	}

	service, ok := cronServiceOrUnavailable(c)
	if !ok {
		return
	}
	if err := service.UpdateJob(uint(param.ID), updateData); err != nil {
		handleCronWriteError(c, err, cronUpdateErrorMessage(taskType))
		return
	}
	core.HandleSuccess(c, nil)
}

func normalizeCronTaskType(rawTaskType, templateID string) string {
	taskType := strings.ToLower(strings.TrimSpace(rawTaskType))
	switch taskType {
	case "", cron.TaskTypeShell:
		if strings.TrimSpace(templateID) != "" {
			return cron.TaskTypeTemplate
		}
		return cron.TaskTypeShell
	case cron.TaskTypeTemplate, "safe", "safe_template", "security_template":
		return cron.TaskTypeTemplate
	default:
		return taskType
	}
}

func cronAddErrorMessage(taskType string) string {
	if taskType == cronTaskTypeTemplate {
		return "创建安全模板任务失败"
	}
	return "创建计划任务失败"
}

func handleCronWriteError(c *gin.Context, err error, message string) {
	var fieldErr *cron.JobFieldError
	if errors.As(err, &fieldErr) {
		appErr := core.NewErrorWithDetail(core.ErrBadRequest, fieldErr.Reason, fieldErr.Reason)
		appErr.Field = fieldErr.Field
		core.HandleError(c, appErr)
		return
	}
	var scheduleErr *cron.ScheduleValidationError
	if errors.As(err, &scheduleErr) {
		appErr := core.NewErrorWithDetail(core.ErrBadRequest, "计划任务时间表达式无效", "schedule："+scheduleErr.Reason+"；支持五段，或在五段前加秒：分(0–59)、时(0–23)、日(1–31)、月(1–12)、星期(0–6)")
		appErr.Field = "schedule"
		core.HandleError(c, appErr)
		return
	}
	core.HandleError(c, core.WrapError(err, core.ErrBadRequest, message))
}

func cronUpdateErrorMessage(taskType string) string {
	if taskType == cronTaskTypeTemplate {
		return "更新安全模板任务失败"
	}
	return "更新计划任务失败"
}

func DeleteCron(c *gin.Context) {
	var param input.CronIDs
	if err := c.ShouldBindJSON(&param); err != nil {
		appErr := core.WrapError(err, core.ErrBadRequest, "删除计划任务参数格式不正确")
		core.HandleError(c, appErr)
		return
	}
	service, ok := cronServiceOrUnavailable(c)
	if !ok {
		return
	}
	if err := service.DeleteJobs(param.IDs); err != nil {
		core.HandleError(c, core.WrapError(err, core.ErrBadRequest, "删除计划任务失败"))
		return
	}
	core.HandleSuccess(c, nil)
}

func DisableCron(c *gin.Context) {
	var param input.CronIDs
	if err := c.ShouldBindJSON(&param); err != nil {
		appErr := core.WrapError(err, core.ErrBadRequest, "禁用计划任务参数格式不正确")
		core.HandleError(c, appErr)
		return
	}
	service, ok := cronServiceOrUnavailable(c)
	if !ok {
		return
	}
	if err := service.SetEnabled(param.IDs, false); err != nil {
		core.HandleError(c, core.WrapError(err, core.ErrBadRequest, "禁用计划任务失败"))
		return
	}
	core.HandleSuccess(c, nil)
}

func EnableCron(c *gin.Context) {
	var param input.CronIDs
	if err := c.ShouldBindJSON(&param); err != nil {
		appErr := core.WrapError(err, core.ErrBadRequest, "启用计划任务参数格式不正确")
		core.HandleError(c, appErr)
		return
	}
	if !authorizeDatabaseBackupSchedules(c, param.IDs) {
		return
	}
	service, ok := cronServiceOrUnavailable(c)
	if !ok {
		return
	}
	if err := service.SetEnabled(param.IDs, true); err != nil {
		core.HandleError(c, core.WrapError(err, core.ErrBadRequest, "启用计划任务失败"))
		return
	}
	core.HandleSuccess(c, nil)
}

func RunCron(c *gin.Context) {
	var param input.RunCronParam
	if err := c.ShouldBindJSON(&param); err != nil || param.ID == 0 {
		core.HandleError(c, core.NewError(core.ErrBadRequest, "请选择要执行的计划任务"))
		return
	}
	if !authorizeDatabaseBackupSchedules(c, []int{int(param.ID)}) {
		return
	}
	service, ok := cronServiceOrUnavailable(c)
	if !ok {
		return
	}
	execution, err := service.RunNow(param.ID)
	if err != nil {
		core.HandleError(c, core.WrapError(err, core.ErrBadRequest, "执行计划任务失败"))
		return
	}
	c.JSON(http.StatusAccepted, core.SuccessResponseForContext(c, execution))
}

func ListTemplates(c *gin.Context) {
	templates := cron.Templates()
	access, _ := middleware.UserAccess(c)
	filtered := templates[:0]
	for _, template := range templates {
		if template.ID == "database-backup" && (access == nil || !access.HasPermission(accessservice.PermissionDatabaseWrite)) {
			continue
		}
		if template.ID == "website-backup" && (access == nil || !access.HasPermission(accessservice.PermissionWebsiteWrite)) {
			continue
		}
		filtered = append(filtered, template)
	}
	templates = filtered
	locale := c.GetString("locale")
	for index := range templates {
		templates[index].Name = i18n.LocalizeBusinessText(locale, templates[index].Name)
		templates[index].Description = i18n.LocalizeBusinessText(locale, templates[index].Description)
		for parameterIndex := range templates[index].Parameters {
			parameter := &templates[index].Parameters[parameterIndex]
			parameter.Label = i18n.LocalizeBusinessText(locale, parameter.Label)
			parameter.Description = i18n.LocalizeBusinessText(locale, parameter.Description)
		}
	}
	core.HandleSuccess(c, templates)
}

func ListRunningExecutions(c *gin.Context) {
	service, ok := cronServiceOrUnavailable(c)
	if !ok {
		return
	}
	executions, err := service.RunningExecutions()
	if err != nil {
		core.HandleError(c, core.WrapError(err, core.ErrInternalError, "查询运行中任务失败"))
		return
	}
	core.HandleSuccess(c, executions)
}

func CancelExecution(c *gin.Context) {
	executionID, err := strconv.ParseUint(strings.TrimSpace(c.Param("id")), 10, 32)
	if err != nil || executionID == 0 {
		core.HandleError(c, core.NewError(core.ErrBadRequest, "执行记录 ID 必须是正整数"))
		return
	}
	service, ok := cronServiceOrUnavailable(c)
	if !ok {
		return
	}
	execution, err := service.CancelExecution(uint(executionID))
	if errors.Is(err, gorm.ErrRecordNotFound) {
		core.HandleErrorWithStatus(c, http.StatusNotFound,
			core.NewError(core.ErrNotFound, "执行记录不存在"))
		return
	}
	if errors.Is(err, cron.ErrExecutionNotRunning) {
		core.HandleErrorWithStatus(c, http.StatusConflict,
			core.NewErrorWithDetail(
				core.ErrConflict,
				"该执行已结束，无法取消",
				"请刷新执行记录，确认任务状态后再操作。",
			))
		return
	}
	if errors.Is(err, cron.ErrExecutionNotActive) {
		core.HandleErrorWithStatus(c, http.StatusConflict,
			core.NewErrorWithDetail(
				core.ErrConflict,
				"该执行当前无法取消",
				"当前 Panel 进程未持有该执行的活动上下文，请刷新执行记录；如果仍显示运行中，请检查 Panel 是否发生重启或采用多实例部署。",
			))
		return
	}
	if err != nil {
		core.HandleError(c,
			core.WrapError(err, core.ErrInternalError, "取消执行失败"))
		return
	}
	c.JSON(http.StatusAccepted, core.SuccessResponseForContext(c, execution))
}

func CleanupCronLogs(c *gin.Context) {
	service, ok := cronServiceOrUnavailable(c)
	if !ok {
		return
	}
	deleted, err := service.CleanupExpiredExecutions()
	if err != nil {
		core.HandleError(c, core.WrapError(err, core.ErrInternalError, "清理计划任务日志失败"))
		return
	}
	core.HandleSuccess(c, gin.H{"deleted": deleted})
}

func ExportCronLogs(c *gin.Context) {
	jobID, err := strconv.ParseUint(strings.TrimSpace(c.Param("id")), 10, 32)
	if err != nil || jobID == 0 {
		core.HandleError(c, core.NewError(core.ErrBadRequest, "计划任务 ID 必须是正整数"))
		return
	}
	param := input.CronParam{
		ID: int(jobID), Status: strings.TrimSpace(c.Query("status")),
		StartAt: strings.TrimSpace(c.Query("startAt")),
		EndAt:   strings.TrimSpace(c.Query("endAt")),
	}
	executions, err := cron.GetCronExecutionsForExport(&param)
	if err != nil {
		core.HandleError(c, core.WrapError(err, core.ErrBadRequest, "导出筛选参数无效"))
		return
	}
	c.Header("Content-Type", "text/csv; charset=utf-8")
	c.Header("Content-Disposition", fmt.Sprintf(
		`attachment; filename="cron-%d-executions.csv"`, jobID,
	))
	_, _ = c.Writer.Write([]byte{0xEF, 0xBB, 0xBF})
	writer := csv.NewWriter(c.Writer)
	_ = writer.Write([]string{
		"execution_id", "task_id", "status", "trigger", "start_time", "end_time",
		"duration_ms", "exit_code", "error_code", "output_truncated", "output",
	})
	for _, execution := range executions {
		_ = writer.Write([]string{
			strconv.FormatUint(uint64(execution.ID), 10),
			strconv.FormatUint(uint64(execution.CronJobID), 10),
			execution.Status, execution.Trigger,
			execution.StartTime.UTC().Format(time.RFC3339Nano),
			execution.EndTime.UTC().Format(time.RFC3339Nano),
			strconv.FormatInt(execution.DurationMs, 10),
			strconv.Itoa(execution.ExitCode), execution.ErrorCode,
			strconv.FormatBool(execution.OutputTruncated),
			csvSafe(execution.Output),
		})
	}
	writer.Flush()
}

func csvSafe(value string) string {
	trimmed := strings.TrimLeft(value, " \t\r\n")
	if trimmed != "" && strings.ContainsRune("=+-@", rune(trimmed[0])) {
		return "'" + value
	}
	return value
}

func StopService(ctx context.Context) error {
	if cronService == nil {
		return cronServiceErr
	}
	return cronService.Stop(ctx)
}

func cronRequestedBy(c *gin.Context) int64 {
	id, _ := middleware.AuthenticatedUserID(c)
	return id
}

func authorizeDatabaseBackupSchedules(c *gin.Context, ids []int) bool {
	access, _ := middleware.UserAccess(c)
	for _, requirement := range []struct{ template, permission, message string }{
		{"database-backup", accessservice.PermissionDatabaseWrite, "无权执行数据库备份任务"},
		{"website-backup", accessservice.PermissionWebsiteWrite, "无权执行网站备份任务"},
	} {
		if access != nil && access.HasPermission(requirement.permission) {
			continue
		}
		var count int64
		if err := app.DB().Model(&models.CronJob{}).Where("id IN ? AND template_id = ?", ids, requirement.template).Count(&count).Error; err != nil {
			core.HandleError(c, core.WrapError(err, core.ErrInternalError, "读取计划任务失败"))
			return false
		}
		if count > 0 {
			core.HandleError(c, core.NewError(core.ErrForbidden, requirement.message))
			return false
		}
	}
	return true
}

// SubmitProcessTermination uses the same initialized job execution service.
func SubmitProcessTermination(ctx context.Context, plan systemservice.ProcessTerminationPlan, userID int64) (*models.JobExecution, error) {
	service, err := getCronService()
	if err != nil {
		return nil, err
	}
	return service.SubmitProcessTermination(ctx, plan, userID)
}
