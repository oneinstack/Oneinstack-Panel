package log

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"oneinstack/core"
	logservice "oneinstack/internal/services/log"

	"github.com/gin-gonic/gin"
)

// Read-only, fixed-unit diagnostics remain available when Panel's log DB fails.
func JournalRuntimeLogs(c *gin.Context) {
	for field := range c.Request.URL.Query() {
		if field != "limit" {
			core.HandleError(c, core.NewFieldError(core.ErrBadRequest, "系统日志快照仅支持 limit 参数", field))
			return
		}
	}
	limit := 200
	if raw := c.Query("limit"); raw != "" {
		var err error
		limit, err = strconv.Atoi(raw)
		if err != nil || limit < 1 || limit > 1000 {
			core.HandleError(c, core.NewFieldError(core.ErrBadRequest, "limit 必须为 1 到 1000 的整数", "limit"))
			return
		}
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 9*time.Second)
	defer cancel()
	result, err := logservice.ReadPanelJournal(ctx, limit)
	if err != nil {
		core.HandleErrorWithStatus(c, http.StatusServiceUnavailable, core.NewErrorWithDetail(core.ErrServiceUnavailable, "面板系统日志暂不可用", err.Error()))
		return
	}
	core.HandleSuccess(c, result)
}

func ListRuntimeLogs(c *gin.Context) {
	manager, ok := runtimeManager(c)
	if !ok {
		return
	}
	filter, err := runtimeFilter(c)
	if err != nil {
		writeBadRequest(c, err)
		return
	}
	result, err := manager.Query(filter)
	if err != nil {
		core.HandleErrorWithStatus(c, http.StatusServiceUnavailable, core.NewErrorWithDetail(core.ErrServiceUnavailable, "运行日志存储暂不可用", "可点击“查看系统日志”独立诊断；数据库日志未被删除，也未作为空结果返回。"))
		return
	}
	core.HandleSuccess(c, result)
}

func RuntimeLogStats(c *gin.Context) {
	manager, ok := runtimeManager(c)
	if !ok {
		return
	}
	result, err := manager.Stats()
	if err != nil {
		core.HandleErrorWithStatus(c, http.StatusServiceUnavailable, core.NewErrorWithDetail(core.ErrServiceUnavailable, "运行日志统计暂不可用", "日志数据库读取失败，缺失统计不会作为 0 返回；可通过系统日志独立诊断。"))
		return
	}
	core.HandleSuccess(c, result)
}

// StreamRuntimeLogs implements an authenticated SSE stream. Subscribing before
// the cursor backfill closes the query/subscribe race; duplicate entries are
// removed using the monotonically increasing persisted ID.
func StreamRuntimeLogs(c *gin.Context) {
	manager, ok := runtimeManager(c)
	if !ok {
		return
	}
	filter, err := runtimeFilter(c)
	if err != nil {
		writeBadRequest(c, err)
		return
	}
	if filter.BeforeID > 0 {
		writeBadRequest(c, errors.New("实时订阅不支持 beforeId"))
		return
	}
	if header := strings.TrimSpace(c.GetHeader("Last-Event-ID")); header != "" {
		lastEventID, parseErr := parseUint64(header, "Last-Event-ID")
		if parseErr != nil {
			writeBadRequest(c, parseErr)
			return
		}
		if lastEventID > filter.AfterID {
			filter.AfterID = lastEventID
		}
	}
	filter.Limit = 1000
	subscription, unsubscribe := manager.Subscribe(512)
	defer unsubscribe()

	firstPage, err := manager.Query(filter)
	if err != nil {
		core.HandleError(c, core.WrapError(err, core.ErrInternalError, "订阅运行日志失败"))
		return
	}

	c.Header("Content-Type", "text/event-stream")
	c.Header("Cache-Control", "no-cache, no-store")
	c.Header("Connection", "keep-alive")
	c.Header("X-Accel-Buffering", "no")
	c.Status(http.StatusOK)

	cursor := filter.AfterID
	for _, entry := range firstPage.Items {
		if entry.ID <= cursor {
			continue
		}
		if err := writeSSE(c, entry.ID, "log", entry); err != nil {
			return
		}
		cursor = entry.ID
	}
	if firstPage.HasMore {
		// Closing intentionally lets EventSource reconnect with Last-Event-ID,
		// bounding each catch-up response without losing persisted entries.
		return
	}
	c.Writer.Flush()

	heartbeat := time.NewTicker(15 * time.Second)
	defer heartbeat.Stop()
	for {
		select {
		case <-c.Request.Context().Done():
			return
		case entry, open := <-subscription:
			if !open {
				return
			}
			if entry.ID <= cursor || !logservice.Matches(entry, filter) {
				continue
			}
			if err := writeSSE(c, entry.ID, "log", entry); err != nil {
				return
			}
			cursor = entry.ID
			c.Writer.Flush()
		case <-heartbeat.C:
			if _, err := c.Writer.WriteString(": heartbeat\n\n"); err != nil {
				return
			}
			c.Writer.Flush()
		}
	}
}

func writeSSE(c *gin.Context, id uint64, event string, payload interface{}) error {
	encoded, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(c.Writer, "id: %d\nevent: %s\ndata: %s\n\n", id, event, encoded); err != nil {
		return err
	}
	return nil
}

func runtimeManager(c *gin.Context) (*logservice.Manager, bool) {
	manager := logservice.RuntimeDefault()
	if manager == nil {
		core.HandleErrorWithStatus(c, http.StatusServiceUnavailable,
			core.NewErrorWithDetail(core.ErrServiceUnavailable, "运行日志服务不可用，请稍后重试", "运行日志服务未初始化，无法查询、统计或订阅运行日志。"))
		return nil, false
	}
	return manager, true
}

func runtimeFilter(c *gin.Context) (logservice.QueryFilter, error) {
	afterID, err := optionalUint64(c.Query("afterId"), "afterId")
	if err != nil {
		return logservice.QueryFilter{}, err
	}
	beforeID, err := optionalUint64(c.Query("beforeId"), "beforeId")
	if err != nil {
		return logservice.QueryFilter{}, err
	}
	limit := 200
	limitField, value := "limit", strings.TrimSpace(c.Query("limit"))
	if legacy := strings.TrimSpace(c.Query("lines")); legacy != "" {
		if value != "" && value != legacy {
			return logservice.QueryFilter{}, core.NewFieldError(core.ErrBadRequest, "lines 与 limit 必须一致", "lines")
		}
		if value == "" {
			value, limitField = legacy, "lines"
		}
	}
	if value != "" {
		limit, err = strconv.Atoi(value)
		if err != nil || limit < 1 || limit > 1000 {
			return logservice.QueryFilter{}, core.NewFieldError(core.ErrBadRequest, "日志条数必须是 1 到 1000 的整数", limitField)
		}
	}
	startAt, err := optionalTime(c.Query("startAt"))
	if err != nil {
		return logservice.QueryFilter{}, err
	}
	endAt, err := optionalTime(c.Query("endAt"))
	if err != nil {
		return logservice.QueryFilter{}, err
	}
	filter := logservice.QueryFilter{
		AfterID: afterID, BeforeID: beforeID, Limit: limit,
		Level:   strings.ToLower(strings.TrimSpace(c.Query("level"))),
		Source:  strings.ToLower(strings.TrimSpace(c.Query("source"))),
		Query:   strings.TrimSpace(c.Query("q")),
		StartAt: startAt, EndAt: endAt,
	}
	if filter.Source == "one" {
		filter.Source = "panel"
	}
	if err := logservice.ValidateFilter(&filter); err != nil {
		if strings.Contains(err.Error(), "source") {
			return logservice.QueryFilter{}, core.NewFieldError(core.ErrBadRequest, "source 日志来源格式无效", "source")
		}
		return logservice.QueryFilter{}, err
	}
	return filter, nil
}

func optionalUint64(value, field string) (uint64, error) {
	if strings.TrimSpace(value) == "" {
		return 0, nil
	}
	return parseUint64(value, field)
}

func parseUint64(value, field string) (uint64, error) {
	parsed, err := strconv.ParseUint(strings.TrimSpace(value), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%s 必须是非负整数", field)
	}
	return parsed, nil
}

func optionalTime(value string) (time.Time, error) {
	if strings.TrimSpace(value) == "" {
		return time.Time{}, nil
	}
	parsed, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return time.Time{}, errors.New("时间必须使用 RFC3339 格式")
	}
	return parsed, nil
}

func writeBadRequest(c *gin.Context, err error) {
	var appErr *core.AppError
	if errors.As(err, &appErr) {
		core.HandleError(c, appErr)
		return
	}
	core.HandleError(c, core.NewErrorWithDetail(core.ErrBadRequest, "运行日志查询参数格式不正确", err.Error()))
}
