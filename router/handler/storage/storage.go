package storage

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"oneinstack/app"
	"oneinstack/core"
	"oneinstack/internal/models"
	softwareService "oneinstack/internal/services/software"
	"oneinstack/internal/services/storage"
	userservice "oneinstack/internal/services/user"
	"oneinstack/router/input"
	"oneinstack/router/middleware"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	mysqlDriver "github.com/go-sql-driver/mysql"
)

const ApprovalActionDatabaseCredentialReveal = "database.credential.reveal"
const ApprovalActionDatabaseConnectionDelete = "database.connection.delete"

const storageOperationTimeout = 10 * time.Second

type RevealCredentialApprovalPayload struct {
	LibraryID int64  `json:"libraryId"`
	Reason    string `json:"reason"`
}

type DeleteConnectionApprovalPayload struct {
	ConnectionID int64  `json:"connectionId"`
	Type         string `json:"type"`
	Addr         string `json:"addr"`
	Port         string `json:"port"`
}

func ADDStorage(c *gin.Context) {
	var req input.AddParam
	if err := c.ShouldBindJSON(&req); err != nil {
		appErr := core.WrapError(err, core.ErrBadRequest, "数据库连接请求参数格式不正确")
		core.HandleError(c, appErr)
		return
	}
	err := req.Validate()
	if err != nil {
		appErr := core.WrapError(err, core.ErrBadRequest, "数据库连接参数无效")
		core.HandleError(c, appErr)
		return
	}
	operationContext, cancel := context.WithTimeout(c.Request.Context(), storageOperationTimeout)
	defer cancel()
	err = storage.AddContext(operationContext, &req)
	if err != nil {
		handleStorageOperationError(c, err, core.ErrInternalError, "新增数据库连接失败")
		return
	}
	core.HandleSuccess(c, "成功")
}

func RebuildLocalConnection(c *gin.Context) {
	var request struct {
		Type                  string `json:"type" binding:"required,oneof=mysql redis"`
		ReadLocalClientConfig bool   `json:"readLocalClientConfig"`
	}
	if err := c.ShouldBindJSON(&request); err != nil {
		core.HandleError(c, core.NewFieldError(core.ErrBadRequest, "请选择 MySQL 或 Redis", "type"))
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), storageOperationTimeout)
	defer cancel()
	connection, err := storage.RebuildLocalConnection(ctx, request.Type, request.ReadLocalClientConfig)
	if err != nil {
		core.HandleError(c, core.NewErrorWithDetail(core.ErrResourceStateInvalid, "重建本机数据库连接失败", err.Error()))
		return
	}
	core.HandleSuccess(c, connection)
}

func ADDLib(c *gin.Context) {
	var req input.LibParam
	if err := c.ShouldBindJSON(&req); err != nil {
		appErr := core.WrapError(err, core.ErrBadRequest, "数据库实例请求参数格式不正确")
		core.HandleError(c, appErr)
		return
	}
	if err := req.Validate(); err != nil {
		message := "数据库参数无效"
		if req.ID <= 0 {
			message = "请选择有效的数据库连接；本机服务已运行时，请先添加并测试本机连接"
		}
		if req.ID <= 0 {
			core.HandleError(c, core.NewFieldError(core.ErrBadRequest, message, "id"))
		} else {
			core.HandleError(c, core.NewErrorWithDetail(core.ErrBadRequest, message, err.Error()))
		}
		return
	}
	credential, err := storage.AddLibs(&req)
	if err != nil {
		handleStorageOperationError(c, err, core.ErrInternalError, "新增数据库实例失败")
		return
	}
	// The caller may receive the newly created credential so it can be saved
	// during provisioning; reading an existing credential remains restricted.
	core.HandleSuccess(c, credential)
}

func GetStorage(c *gin.Context) {
	t := c.Query("type")
	data, err := storage.List(t)
	if err != nil {
		handleStorageOperationError(c, err, core.ErrInternalError, "查询数据库连接列表失败")
		return
	}
	core.HandleSuccess(c, data)
}

func UpdateStorage(c *gin.Context) {
	var req input.AddParam
	if err := c.ShouldBindJSON(&req); err != nil {
		appErr := core.WrapError(err, core.ErrBadRequest, "数据库连接请求参数格式不正确")
		core.HandleError(c, appErr)
		return
	}
	err := req.Validate()
	if err != nil {
		appErr := core.WrapError(err, core.ErrBadRequest, "数据库连接参数无效")
		core.HandleError(c, appErr)
		return
	}
	err = storage.Update(&req)
	if err != nil {
		handleStorageOperationError(c, err, core.ErrInternalError, "更新数据库连接失败")
		return
	}
	core.HandleSuccess(c, "成功")
}

func DelStorage(c *gin.Context) {
	var req input.IDParam
	if err := c.ShouldBindJSON(&req); err != nil {
		appErr := core.WrapError(err, core.ErrBadRequest, "数据库连接标识格式不正确")
		core.HandleError(c, appErr)
		return
	}
	var connection models.Storage
	if err := app.DB().First(&connection, req.ID).Error; err != nil {
		core.HandleError(c, core.WrapError(err, core.ErrBadRequest, "数据库连接不存在"))
		return
	}
	if shouldRequestDatabaseApproval(c) {
		resourceName := strings.TrimSpace(connection.Remark)
		if resourceName == "" {
			resourceName = connection.Addr + ":" + connection.Port
		}
		approval, createErr := createDatabaseApproval(
			c,
			ApprovalActionDatabaseConnectionDelete,
			resourceName,
			strconv.FormatInt(connection.ID, 10),
			DeleteConnectionApprovalPayload{
				ConnectionID: connection.ID,
				Type:         connection.Type,
				Addr:         connection.Addr,
				Port:         connection.Port,
			},
		)
		if createErr != nil {
			core.HandleError(c, core.WrapError(createErr, core.ErrBadRequest, "创建数据库连接删除审批失败"))
			return
		}
		c.JSON(http.StatusAccepted, core.SuccessResponseForContext(c, gin.H{
			"mode":       "approval_pending",
			"approvalId": approval.ID,
			"status":     approval.Status,
		}))
		return
	}
	err := storage.Del(&req)
	if err != nil {
		appErr := core.WrapError(err, core.ErrInternalError, "删除数据库连接失败")
		core.HandleError(c, appErr)
		return
	}
	core.HandleSuccess(c, nil)
}

func TestStorageConnection(c *gin.Context) {
	var req input.AddParam
	if err := c.ShouldBindJSON(&req); err != nil {
		core.HandleError(c, core.WrapError(err, core.ErrBadRequest, "数据库连接测试参数格式不正确"))
		return
	}
	if err := req.Validate(); err != nil {
		core.HandleError(c, core.WrapError(err, core.ErrBadRequest, "数据库连接参数无效"))
		return
	}
	operationContext, cancel := context.WithTimeout(c.Request.Context(), storageOperationTimeout)
	defer cancel()
	if err := storage.TestConnectionContext(operationContext, &req); err != nil {
		handleStorageOperationError(c, err, core.ErrBadRequest, "数据库连接测试失败")
		return
	}
	core.HandleSuccess(c, "连接成功")
}

func handleStorageOperationError(c *gin.Context, err error, code core.ErrorCode, message string) {
	var fieldError *core.AppError
	if errors.As(err, &fieldError) {
		core.HandleError(c, fieldError)
		return
	}
	var mysqlErr *mysqlDriver.MySQLError
	if errors.As(err, &mysqlErr) {
		if mysqlErr.Number == 1102 || mysqlErr.Number == 1059 ||
			(mysqlErr.Number == 13 && strings.Contains(strings.ToLower(mysqlErr.Message), "file name too long")) {
			core.HandleError(c, core.NewFieldError(core.ErrBadRequest, "数据库服务器拒绝该库名，请检查当前版本的名称字符限制和编码后的文件名长度", "name"))
			return
		}
		switch mysqlErr.Number {
		case 1007:
			err = storage.ErrDatabaseAlreadyExists
		case 1396:
			err = storage.ErrDatabaseUserAlreadyExists
		}
	}
	switch {
	case errors.Is(err, storage.ErrConnectionNotFound):
		core.HandleError(c, core.NewFieldError(core.ErrBadRequest, "数据库连接不存在，请刷新连接列表或添加并测试本机连接", "id"))
		return
	case errors.Is(err, storage.ErrDatabaseGrantNameTooLong):
		core.HandleError(c, core.NewFieldError(core.ErrBadRequest, "当前数据库服务器的安全授权规则要求转义后的库名不超过 64 字符，请缩短库名或减少下划线和百分号", "name"))
		return
	case errors.Is(err, storage.ErrDatabaseAlreadyExists):
		core.HandleError(c, core.NewFieldError(core.ErrConflict, "数据库名称已存在，请使用其他名称或同步已有数据库", "name"))
		return
	case errors.Is(err, storage.ErrDatabaseUserAlreadyExists):
		core.HandleError(c, core.NewFieldError(core.ErrConflict, "同名数据库账号已存在，请使用其他数据库名称", "name"))
		return
	case errors.Is(err, storage.ErrSystemDatabase):
		core.HandleError(c, core.NewFieldError(core.ErrBadRequest, "系统数据库名称保留，不能用于创建数据库", "name"))
		return
	}
	if errors.Is(err, storage.ErrConnectionAlreadyExists) {
		core.HandleError(c, core.NewErrorWithDetail(
			core.ErrConflict,
			"数据库连接已存在",
			"相同地址、端口和数据库类型的连接已存在，请刷新连接列表后直接使用或编辑现有连接。",
		))
		return
	}
	if storage.IsConnectionError(err) {
		core.HandleError(c, storageConnectionError(err))
		return
	}
	core.HandleError(c, core.WrapError(err, code, message))
}

func storageConnectionError(err error) *core.AppError {
	lower := strings.ToLower(err.Error())
	var networkErr net.Error

	var appErr *core.AppError
	switch {
	case errors.Is(err, context.DeadlineExceeded),
		(errors.As(err, &networkErr) && networkErr.Timeout()),
		strings.Contains(lower, "timed out"),
		strings.Contains(lower, "timeout"):
		appErr = core.NewErrorWithDetail(
			core.ErrTaskTimeout,
			"数据库连接超时",
			"目标数据库在 5 秒内未响应，请检查地址、端口、防火墙和数据库服务状态后重试。",
		)
		appErr.Field = "addr"
	case strings.Contains(lower, "connection refused"):
		appErr = core.NewErrorWithDetail(
			core.ErrServiceUnavailable,
			"数据库连接被拒绝",
			"目标数据库拒绝连接，请确认服务已启动、监听地址和端口配置正确。",
		)
		appErr.Field = "addr"
	case strings.Contains(lower, "no such host"),
		strings.Contains(lower, "server misbehaving"):
		appErr = core.NewErrorWithDetail(
			core.ErrBadRequest,
			"数据库地址解析失败",
			"无法解析目标数据库地址，请检查地址和 DNS 配置后重试。",
		)
		appErr.Field = "addr"
	case strings.Contains(lower, "network is unreachable"),
		strings.Contains(lower, "no route to host"):
		appErr = core.NewErrorWithDetail(
			core.ErrServiceUnavailable,
			"数据库网络不可达",
			"面板服务器当前无法访问目标数据库网络，请检查路由、安全组和防火墙配置。",
		)
		appErr.Field = "addr"
	case strings.Contains(lower, "access denied"),
		strings.Contains(lower, "authentication failed"),
		strings.Contains(lower, "invalid username"),
		strings.Contains(lower, "invalid password"),
		strings.Contains(lower, "wrongpass"),
		strings.Contains(lower, "noauth"),
		strings.Contains(lower, "invalid username-password pair"):
		appErr = core.NewErrorWithDetail(
			core.ErrBadRequest,
			"数据库认证失败",
			"目标数据库已响应，但用户名或密码未通过认证，请核对登录凭据。",
		)
	default:
		appErr = core.NewErrorWithDetail(
			core.ErrServiceUnavailable,
			"数据库连接失败",
			"无法连接到目标数据库，请检查地址、端口、登录凭据和网络访问策略后重试。",
		)
		appErr.Field = "addr"
	}
	return appErr
}

func DeleteLibrary(c *gin.Context) {
	var req input.DeleteLibraryParam
	if err := c.ShouldBindJSON(&req); err != nil {
		core.HandleError(c, core.WrapError(err, core.ErrBadRequest, "数据库实例删除参数格式不正确"))
		return
	}
	if err := storage.DeleteLibrary(&req); err != nil {
		handleStorageOperationError(c, err, core.ErrBadRequest, "删除数据库失败")
		return
	}
	core.HandleSuccess(c, nil)
}

func SyncStorage(c *gin.Context) {
	var req input.IDParam
	if err := c.ShouldBindJSON(&req); err != nil {
		appErr := core.WrapError(err, core.ErrBadRequest, "数据库同步参数格式不正确")
		core.HandleError(c, appErr)
		return
	}
	if req.ID <= 0 {
		core.HandleError(c, core.NewFieldError(core.ErrBadRequest, "请选择有效的数据库连接", "id"))
		return
	}
	err := storage.Sync(&req)
	if err != nil {
		handleStorageOperationError(c, err, core.ErrInternalError, "同步数据库信息失败")
		return
	}
	core.HandleSuccess(c, nil)
}
func GetLib(c *gin.Context) {
	var req input.QueryParam
	if err := c.ShouldBindJSON(&req); err != nil {
		appErr := core.WrapError(err, core.ErrBadRequest, "数据库查询参数格式不正确")
		core.HandleError(c, appErr)
		return
	}
	if req.Type != "" && req.Type != "mysql" && req.Type != "redis" {
		core.HandleError(c, core.NewFieldError(core.ErrBadRequest, "数据库类型仅支持 mysql 或 redis", "type"))
		return
	}
	data, err := storage.LibList(&req)
	if err != nil {
		handleStorageOperationError(c, err, core.ErrInternalError, "查询数据库实例列表失败")
		return
	}
	core.HandleSuccess(c, data)
}

func GetRedisKeys(c *gin.Context) {
	var req input.QueryParam
	if err := c.ShouldBindJSON(&req); err != nil {
		appErr := core.WrapError(err, core.ErrBadRequest, "Redis 查询参数格式不正确")
		core.HandleError(c, appErr)
		return
	}
	if req.ID <= 0 || req.RDB < 0 {
		core.HandleError(c, core.NewFieldError(core.ErrBadRequest, "请选择有效的 Redis 连接及逻辑数据库", "id"))
		return
	}
	data, err := storage.RedisKeyList(&req)
	if err != nil {
		var fieldError *core.AppError
		if errors.As(err, &fieldError) {
			core.HandleError(c, fieldError)
			return
		}
		handleStorageOperationError(c, err, core.ErrInternalError, "查询 Redis 键列表失败")
		return
	}
	core.HandleSuccess(c, data)
}

func Info(c *gin.Context) {
	info, err := storage.GetStorageEnvironmentInfo()
	if err != nil {
		core.HandleError(c, core.WrapError(err, core.ErrInternalError, "查询数据库环境状态失败"))
		return
	}
	core.HandleSuccess(c, map[string]interface{}{
		"mysql":       info.MySQL.Installed,
		"redis":       info.Redis.Installed,
		"mysqlStatus": info.MySQL,
		"redisStatus": info.Redis,
	})
}

func RevealLibraryCredential(c *gin.Context) {
	var req input.LibraryCredentialVerification
	if err := c.ShouldBindJSON(&req); err != nil {
		core.HandleError(c, core.WrapError(err, core.ErrBadRequest, "请输入当前面板密码"))
		return
	}
	if !verifyCurrentPassword(c, req.PanelPassword) {
		core.HandleError(c, core.NewError(core.ErrReauthenticationFailed, "当前面板密码错误"))
		return
	}
	id, err := parseLibraryID(c)
	if err != nil {
		core.HandleError(c, core.WrapError(err, core.ErrBadRequest, "数据库标识无效"))
		return
	}
	credential, err := storage.GetLibraryCredential(id)
	if err != nil {
		code, message := core.ErrInternalError, "读取数据库账号失败"
		switch {
		case errors.Is(err, storage.ErrLibraryNotFound):
			code, message = core.ErrNotFound, "数据库实例不存在"
		case errors.Is(err, storage.ErrLibraryCredentialUnavailable):
			code, message = core.ErrBadRequest, "该数据库没有可读取的托管 MySQL 账号"
		case errors.Is(err, storage.ErrLibraryCredentialCorrupt):
			code, message = core.ErrConfigReadFailed, "数据库账号凭据无法解密，可能已损坏或密钥已变更"
		}
		core.HandleError(c, core.WrapError(err, code, message))
		return
	}
	core.HandleSuccess(c, credential)
}

func UpdateLibraryCredential(c *gin.Context) {
	var req input.UpdateLibraryCredentialParam
	if err := c.ShouldBindJSON(&req); err != nil {
		core.HandleError(c, core.WrapError(err, core.ErrBadRequest, "数据库凭据更新参数格式不正确"))
		return
	}
	if !verifyCurrentPassword(c, req.PanelPassword) {
		core.HandleError(c, core.NewError(core.ErrReauthenticationFailed, "当前面板密码错误"))
		return
	}
	id, err := parseLibraryID(c)
	if err != nil {
		core.HandleError(c, core.WrapError(err, core.ErrBadRequest, "数据库标识无效"))
		return
	}
	if req.Password != "" {
		if err := input.ValidateDatabaseUserPassword(req.Password); err != nil {
			core.HandleError(c, core.NewFieldError(core.ErrBadRequest, "数据库密码必须为 12–128 字节，且不能包含空字符或首尾空白", "password"))
			return
		}
	}
	credential, err := storage.UpdateLibraryCredential(id, req.Password)
	if err != nil {
		handleStorageOperationError(c, err, core.ErrBadRequest, "修改数据库账号密码失败")
		return
	}
	// Return the newly rotated password to the operator who explicitly set it.
	// Reading an existing credential remains restricted to the reveal endpoint.
	core.HandleSuccess(c, credential)
}

func verifyCurrentPassword(c *gin.Context, password string) bool {
	usernameValue, exists := c.Get(middleware.ContextUsername)
	username, ok := usernameValue.(string)
	if !exists || !ok || username == "" || password == "" {
		return false
	}
	account, verified := userservice.CheckUserPassword(username, password)
	if !verified {
		return false
	}
	userID, ok := middleware.AuthenticatedUserID(c)
	return ok && account.ID == userID
}

func parseLibraryID(c *gin.Context) (int64, error) {
	return strconv.ParseInt(strings.TrimSpace(c.Param("id")), 10, 64)
}

func ExecuteRevealCredentialApproval(payload RevealCredentialApprovalPayload) (any, error) {
	return storage.GetLibraryCredential(payload.LibraryID)
}

func ExecuteDeleteConnectionApproval(payload DeleteConnectionApprovalPayload) error {
	return storage.Del(&input.IDParam{ID: payload.ConnectionID})
}

// PhpMyAdminEntry verifies the fixed local entry; clients never provide a URL
// or cause this read endpoint to create routes or reload a web server.
func PhpMyAdminEntry(c *gin.Context) {
	ctx, cancel := context.WithTimeout(c.Request.Context(), 5*time.Second)
	defer cancel()
	port, err := softwareService.PhpMyAdminHTTPPort(ctx)
	if err != nil {
		core.HandleError(c, core.NewErrorWithDetail(core.ErrServiceUnavailable, "phpMyAdmin 入口检查失败", "无法确定默认站点监听端口，请检查 Web 服务运行状态和组件配置。"))
		return
	}
	scheme := "http"
	if port == 443 {
		scheme = "https"
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, scheme+"://"+net.JoinHostPort("127.0.0.1", strconv.Itoa(port))+"/phpMyAdmin/index.php", nil)
	if err != nil {
		core.HandleError(c, core.NewError(core.ErrServiceUnavailable, "phpMyAdmin 入口检查失败"))
		return
	}
	client := &http.Client{Transport: &http.Transport{Proxy: nil}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	defer client.CloseIdleConnections()
	response, err := client.Do(request)
	ready := false
	if err == nil {
		defer response.Body.Close()
		body, readErr := io.ReadAll(io.LimitReader(response.Body, 1<<20))
		lower := strings.ToLower(string(body))
		ready = readErr == nil && response.StatusCode == http.StatusOK && strings.Contains(lower, "phpmyadmin") && !strings.Contains(lower, "<?php") && strings.Contains(strings.ToLower(response.Header.Get("Content-Type")), "text/html")
	}
	if !ready {
		core.HandleError(c, core.NewErrorWithDetail(core.ErrServiceUnavailable, "phpMyAdmin Web 入口不可用", "请在软件商店修复 phpMyAdmin，并检查默认站点、PHP-FPM 和 Web 服务配置；安装记录或目录存在不代表入口可访问。"))
		return
	}
	core.HandleSuccess(c, gin.H{"path": "/phpMyAdmin/index.php", "port": port, "scheme": scheme})
}
