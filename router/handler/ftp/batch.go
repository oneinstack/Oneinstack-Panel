package ftp

import (
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"oneinstack/core"
	"oneinstack/router/middleware"
)

func deleteFileBatch(c *gin.Context, paths []string, permanent bool, confirmations []string) {
	if len(paths) > 100 || (permanent && len(confirmations) != len(paths)) {
		core.HandleError(c, core.NewFieldError(core.ErrBadRequest, "paths 最多 100 项；彻底删除须提交顺序一致的 confirmPaths", "paths"))
		return
	}
	manager, ok := managerForRequest(c)
	if !ok {
		return
	}
	defer manager.Close()
	// Reject duplicates/ancestor overlaps and unsafe roots before deleting anything.
	canonical := make([]string, 0, len(paths))
	for index, item := range paths {
		if err := manager.ValidateRemoval(item); err != nil {
			handleFileError(c, err, "批量删除包含越权或受保护路径，尚未执行删除")
			return
		}
		relative, err := manager.Relative(item)
		if err != nil {
			handleFileError(c, err, "批量删除包含越权或受保护路径，尚未执行删除")
			return
		}
		normalized := manager.VirtualPath(relative)
		if relative == "." || (permanent && confirmations[index] != item) {
			core.HandleError(c, core.NewFieldError(core.ErrBadRequest, "不能删除根目录；彻底删除的 confirmPaths 必须逐项匹配", "paths"))
			return
		}
		for _, previous := range canonical {
			if normalized == previous || strings.HasPrefix(normalized, previous+"/") || strings.HasPrefix(previous, normalized+"/") {
				core.HandleError(c, core.NewFieldError(core.ErrBadRequest, "paths 不能重复或互相包含，请仅选择最上层目录", "paths"))
				return
			}
		}
		if _, _, err := manager.Stat(item); err != nil {
			handleFileError(c, err, "批量删除包含不存在或不可访问的路径，尚未执行删除")
			return
		}
		canonical = append(canonical, normalized)
	}
	username, _ := c.Get(middleware.ContextUsername)
	results := make([]gin.H, 0, len(paths))
	failures := 0
	for _, item := range canonical {
		operation := "file.trash"
		if permanent {
			operation = "file.delete"
		}
		c.Set(fileOperationDoneKey, false)
		startFileOperation(c, operation, item)
		var err error
		if permanent {
			err = manager.RemoveAll(item)
		} else {
			_, err = manager.MoveToTrash(item, valueString(username))
		}
		if err != nil {
			failures++
			results = append(results, gin.H{"path": item, "success": false, "category": fileErrorCategory(err), "message": "操作失败，请检查文件是否变化、权限及剩余空间"})
			finishFileOperation(c, "failure", "批量删除失败（"+fileErrorCategory(err)+"）")
		} else {
			results = append(results, gin.H{"path": item, "success": true})
			finishFileOperation(c, "success", "批量删除完成")
		}
	}
	status := http.StatusOK
	if failures > 0 {
		status = http.StatusMultiStatus
	}
	c.JSON(status, core.SuccessResponseForContext(c, gin.H{"results": results, "failed": failures, "succeeded": len(paths) - failures, "permanent": permanent}))
}
