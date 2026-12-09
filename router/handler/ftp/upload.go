package ftp

import (
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"strconv"
	"strings"
	"syscall"

	"github.com/gin-gonic/gin"
	"oneinstack/app"
	"oneinstack/core"
	"oneinstack/internal/services/filemanager"
	"oneinstack/router/middleware"
)

func isUploadOffsetError(err error) bool {
	var offsetError *filemanager.UploadOffsetError
	return errors.As(err, &offsetError)
}

func chunkUploadLimit() int64 {
	limit := app.ONE_CONFIG.System.FileChunkUploadMaxBytes
	if limit <= 0 {
		return 1 << 30
	}
	return limit
}

// UploadChunk initializes, resumes or writes a bounded multipart chunk. The
// server-generated uploadId belongs to the authenticated user and exact target.
func UploadChunk(c *gin.Context) {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, filemanager.UploadChunkBytes+(64<<10))
	if err := c.Request.ParseMultipartForm(filemanager.UploadChunkBytes); err != nil {
		handleBadRequest(c, err, "分片请求无效；每片上限 8 MB，字段为 path、name、size、offset、uploadId 和 file")
		return
	}
	defer c.Request.MultipartForm.RemoveAll()
	userID, _ := middleware.AuthenticatedUserID(c)
	size, sizeErr := strconv.ParseInt(c.PostForm("size"), 10, 64)
	offset, offsetErr := strconv.ParseInt(c.PostForm("offset"), 10, 64)
	if sizeErr != nil || offsetErr != nil {
		core.HandleError(c, core.NewError(core.ErrBadRequest, "size 和 offset 必须是字节数整数"))
		return
	}
	overwrite := false
	if value := c.PostForm("overwrite"); value != "" {
		var err error
		overwrite, err = strconv.ParseBool(value)
		if err != nil {
			core.HandleError(c, core.NewFieldError(core.ErrBadRequest, "overwrite 必须为布尔值", "overwrite"))
			return
		}
	}
	request := filemanager.UploadRequest{ID: c.PostForm("uploadId"), Path: c.PostForm("path"), Name: c.PostForm("name"), Size: size, Offset: offset, UserID: userID, Overwrite: overwrite}
	manager, ok := managerForRequest(c)
	if !ok {
		return
	}
	defer manager.Close()
	startFileOperation(c, "file.upload.chunk", request.Path+"/"+request.Name)
	header, err := c.FormFile("file")
	if errors.Is(err, http.ErrMissingFile) {
		result, err := manager.UploadChunk(request, strings.NewReader(""), 0, chunkUploadLimit(), currentFileSettings().capacityPolicy)
		if err != nil {
			if request.ID == "" && (errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) || errors.Is(err, syscall.ELOOP)) {
				core.HandleError(c, core.NewFieldError(core.ErrBadRequest, "上传父目录不存在、不是目录或包含符号链接，请重新选择真实目录", "path"))
				return
			}
			handleFileError(c, err, fmt.Sprintf("无法初始化或续传：父目录必须存在，完整文件上限 %d MB", chunkUploadLimit()>>20))
			return
		}
		core.HandleSuccess(c, result)
		return
	}
	if err != nil {
		handleBadRequest(c, err, "请通过 file 字段上传分片")
		return
	}
	source, err := header.Open()
	if err != nil {
		handleFileError(c, err, "读取分片失败")
		return
	}
	defer source.Close()
	result, err := manager.UploadChunk(request, source, header.Size, chunkUploadLimit(), currentFileSettings().capacityPolicy)
	if err != nil {
		handleFileError(c, err, "保存分片失败：请检查剩余空间、上传大小和目标文件是否已存在")
		return
	}
	core.HandleSuccess(c, result)
	if result.Complete {
		finishFileOperation(c, "success", "分片上传完成")
	}
}

func CancelUpload(c *gin.Context) {
	var request filemanager.UploadRequest
	if err := c.ShouldBindJSON(&request); err != nil {
		handleBadRequest(c, err, "需要 uploadId、path、name")
		return
	}
	request.UserID, _ = middleware.AuthenticatedUserID(c)
	manager, ok := managerForRequest(c)
	if !ok {
		return
	}
	defer manager.Close()
	if err := manager.CancelUpload(request); err != nil {
		handleFileError(c, err, "清理上传会话失败")
		return
	}
	core.HandleSuccess(c, "已清理上传临时文件")
}
