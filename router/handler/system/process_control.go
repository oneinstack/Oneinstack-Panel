package system

import (
	"github.com/gin-gonic/gin"
	"net/http"
	"oneinstack/app"
	"oneinstack/core"
	"oneinstack/internal/models"
	"oneinstack/router/middleware"
	"strconv"
)

func GetProcessTask(c *gin.Context) {
	id, err := strconv.ParseUint(c.Param("id"), 10, 32)
	if err != nil || id == 0 {
		core.HandleError(c, core.NewFieldError(core.ErrBadRequest, "任务 id 无效", "id"))
		return
	}
	var task models.JobExecution
	if err := app.DB().Where("id = ? AND operation = ?", id, "process.terminate").First(&task).Error; err != nil {
		core.HandleError(c, core.NewError(core.ErrNotFound, "进程任务不存在"))
		return
	}
	userID, _ := middleware.AuthenticatedUserID(c)
	access, _ := middleware.UserAccess(c)
	if task.RequestedBy != userID && (access == nil || !access.IsSuperAdmin) {
		core.HandleErrorWithStatus(c, http.StatusForbidden, core.NewError(core.ErrForbidden, "不能读取其他用户的进程任务"))
		return
	}
	core.HandleSuccess(c, task)
}
