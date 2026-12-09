package storage

import (
	"context"
	"github.com/gin-gonic/gin"
	"oneinstack/core"
	"oneinstack/internal/services/storage"
)

func GetRedisKey(c *gin.Context) {
	var request storage.RedisKeyRequest
	if err := c.ShouldBindJSON(&request); err != nil {
		core.HandleError(c, core.WrapError(err, core.ErrBadRequest, "Redis 键参数格式错误"))
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), storageOperationTimeout)
	defer cancel()
	result, err := storage.ReadRedisKey(ctx, request)
	if err != nil {
		handleStorageOperationError(c, err, core.ErrBadRequest, "读取 Redis 键失败")
		return
	}
	core.HandleSuccess(c, result)
}
