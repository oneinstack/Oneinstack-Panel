package log

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"time"

	"oneinstack/internal/models"
)

// JournalResult is a bounded diagnostic snapshot, never a replacement for the
// database's history, counters or SSE cursor namespace.
type JournalResult struct {
	Items   []models.RuntimeLogEntry `json:"items"`
	Source  string                   `json:"source"`
	Limited bool                     `json:"limited"`
	Limit   int                      `json:"limit"`
}

func ReadPanelJournal(ctx context.Context, limit int) (*JournalResult, error) {
	if runtime.GOOS != "linux" {
		return nil, errors.New("系统日志诊断仅支持使用 systemd 的 Linux 主机")
	}
	if limit < 1 || limit > 1000 {
		return nil, errors.New("limit 必须为 1 到 1000 的整数")
	}
	binary, err := exec.LookPath("journalctl")
	if err != nil {
		return nil, errors.New("系统未提供 journalctl，无法读取面板系统日志")
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, binary, "--unit=one.service", "--no-pager", "--quiet", "--output=json", "--lines="+strconv.Itoa(limit))
	command.WaitDelay = time.Second
	output, diagnostic := &journalBuffer{limit: 4 << 20}, &journalBuffer{limit: 8 << 10}
	command.Stdout, command.Stderr = output, diagnostic
	if err := command.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, errors.New("读取面板系统日志超时，请检查 journald 服务状态")
		}
		return nil, errors.New("读取面板系统日志失败，请检查 journalctl 权限及 one.service 单元")
	}
	if output.truncated {
		return nil, errors.New("系统日志响应超过 4 MB，请减少 limit 后重试")
	}
	stderr := strings.ToLower(diagnostic.String())
	if strings.Contains(stderr, "permission") || strings.Contains(stderr, "not seeing messages") {
		return nil, errors.New("当前运行用户没有读取面板系统日志的权限")
	}
	return parsePanelJournal(output.Bytes(), limit)
}

func parsePanelJournal(data []byte, limit int) (*JournalResult, error) {
	result := &JournalResult{Items: []models.RuntimeLogEntry{}, Source: "journal:one.service", Limited: true, Limit: limit}
	scanner := bufio.NewScanner(bytes.NewReader(data))
	scanner.Buffer(make([]byte, 4096), 4<<20)
	for scanner.Scan() {
		var row map[string]json.RawMessage
		if json.Unmarshal(scanner.Bytes(), &row) != nil {
			return nil, errors.New("系统日志响应格式不正确，未使用不完整结果")
		}
		var message, timestamp, priority string
		if json.Unmarshal(row["MESSAGE"], &message) != nil {
			continue
		}
		_ = json.Unmarshal(row["__REALTIME_TIMESTAMP"], &timestamp)
		_ = json.Unmarshal(row["PRIORITY"], &priority)
		micros, err := strconv.ParseInt(timestamp, 10, 64)
		if err != nil || micros <= 0 {
			return nil, errors.New("系统日志时间戳无效，未使用不完整结果")
		}
		level := LevelInfo
		switch priority {
		case "0", "1", "2", "3":
			level = LevelError
		case "4":
			level = LevelWarning
		case "7":
			level = LevelDebug
		}
		result.Items = append(result.Items, models.RuntimeLogEntry{ID: uint64(len(result.Items) + 1), OccurredAt: time.UnixMicro(micros).UTC(), Level: level, Source: result.Source, Message: sanitizeMessage(message)})
		if len(result.Items) > limit {
			return nil, errors.New("系统日志条目超过请求上限")
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, errors.New("系统日志条目过大，无法安全读取")
	}
	return result, nil
}

type journalBuffer struct {
	bytes.Buffer
	limit     int
	truncated bool
}

func (buffer *journalBuffer) Write(data []byte) (int, error) {
	length := len(data)
	remaining := buffer.limit - buffer.Len()
	if length > remaining {
		buffer.truncated = true
		data = data[:remaining]
	}
	_, _ = buffer.Buffer.Write(data)
	return length, nil
}
