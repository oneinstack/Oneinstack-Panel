package databasetask

import (
	"context"
	"errors"
	"fmt"
	"github.com/google/uuid"
	"oneinstack/internal/models"
	"path/filepath"
	"time"
)

type RedisMutationOperator interface {
	MutateRedisKey(context.Context, string) error
}

// Redis mutations share the existing durable database queue and audit/owner
// controls. Library 0 is a reserved, serialized Redis mutation lock; it never
// aliases a relational database's positive library ID.
func (m *Manager) SubmitRedisMutation(connectionID int64, db int, operation, ciphertext string, actor int64) (*models.DatabaseTask, error) {
	if connectionID <= 0 || db < 0 || actor <= 0 || ciphertext == "" || (operation != "redis.set" && operation != "redis.delete") {
		return nil, errors.New("Redis 任务参数无效")
	}
	if err := m.Start(); err != nil {
		return nil, err
	}
	if m.stopping.Load() {
		return nil, errors.New("database task manager is stopping")
	}
	if _, ok := m.operator.(RedisMutationOperator); !ok {
		return nil, errors.New("Redis 键任务执行器不可用")
	}
	m.submitMu.Lock()
	defer m.submitMu.Unlock()
	var active int64
	if err := m.db.Model(&models.DatabaseTask{}).Where("library_id = ? AND status IN ?", 0, models.ActiveDatabaseTaskStatuses()).Count(&active).Error; err != nil {
		return nil, err
	}
	if active != 0 {
		return nil, errors.New("已有 Redis 键任务，请等待完成后重试")
	}
	now := time.Now().UTC()
	id := uuid.NewString()
	task := &models.DatabaseTask{ID: id, Operation: operation, ConnectionID: connectionID, RedisDB: db, MutationCiphertext: ciphertext,
		DatabaseName: fmt.Sprintf("Redis DB%d", db), Status: models.DatabaseTaskStatusQueued, Message: "Redis 键任务已进入队列", RequestedBy: actor,
		LogPath: filepath.Join(m.logRoot, "task_"+id+".log"), CreatedAt: now, UpdatedAt: now}
	if err := m.db.Create(task).Error; err != nil {
		return nil, err
	}
	select {
	case m.queue <- queuedTask{taskID: id}:
		return task, nil
	case <-m.stopCh:
		_ = m.finish(id, models.DatabaseTaskStatusInterrupted, "MANAGER_STOPPED", "任务服务已停止")
	default:
		_ = m.finish(id, models.DatabaseTaskStatusFailed, "QUEUE_FULL", "数据库任务队列已满")
	}
	return nil, errors.New("Redis 任务未入队，请重试")
}
