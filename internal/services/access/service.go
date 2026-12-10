package access

import (
	"errors"
	"sort"
	"strings"
	"time"

	"oneinstack/internal/crypto"
	"oneinstack/internal/models"
	"oneinstack/utils"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	PermissionDashboardRead  = "dashboard.read"
	PermissionRuntimeLogRead = "runtime_log.read"
	PermissionFileRead       = "file.read"
	PermissionFileWrite      = "file.write" // deprecated: use fine-grained file.* permissions
	PermissionFileCreate     = "file.create"
	PermissionFileEdit       = "file.edit"
	PermissionFileMove       = "file.move"
	PermissionFileDelete     = "file.delete"
	PermissionFileModify     = "file.modify"
	PermissionFileArchive    = "file.archive"
	PermissionFileShare      = "file.share"

	PermissionFileScopeRoot     = "file.scope.root"
	PermissionFileScopeWebsites = "file.scope.websites"
	PermissionFileScopeBackups  = "file.scope.backups"

	PermissionWebsiteRead               = "website.read"
	PermissionWebsiteWrite              = "website.write"
	PermissionWebsiteApproval           = "website.approval.request"
	PermissionCertificateRead           = "certificate.read"
	PermissionCertificateWrite          = "certificate.write"
	PermissionDatabaseRead              = "database.read"
	PermissionDatabaseWrite             = "database.write"
	PermissionDatabaseApproval          = "database.approval.request"
	PermissionSoftwareRead              = "software.read"
	PermissionSoftwareWrite             = "software.write"
	PermissionServiceRead               = "software.service.read"
	PermissionServiceWrite              = "software.service.write"
	PermissionSecurityRead              = "security.read"
	PermissionSecurityWrite             = "security.write"
	PermissionCronRead                  = "cron.read"
	PermissionCronWrite                 = "cron.write"
	PermissionMonitoringRead            = "monitoring.read"
	PermissionMonitoringWrite           = "monitoring.write"
	PermissionSystemRead                = "system.settings.read"
	PermissionSystemWrite               = "system.settings.write"
	PermissionProcessTerminate          = "system.process.terminate"
	PermissionConfigSnapshotRead        = "config.snapshot.read"
	PermissionConfigSnapshotWrite       = "config.snapshot.write"
	PermissionTerminalAccess            = "terminal.access"
	PermissionAuditRead                 = "audit.read"
	PermissionAuditExport               = "audit.export"
	PermissionAuditVerify               = "audit.verify"
	PermissionApprovalRead              = "approval.read"
	PermissionApprovalRequest           = "approval.request"
	PermissionApprovalReview            = "approval.review"
	PermissionApprovalExecute           = "approval.execute"
	PermissionTaskReadSelf              = "task.read.self"
	PermissionTaskReadAll               = "task.read.all"
	PermissionTaskCancelSelf            = "task.cancel.self"
	PermissionBastionRead               = "bastion.read"
	PermissionBastionWrite              = "bastion.write"
	PermissionBastionIdentityRead       = "bastion.identity.read"
	PermissionClusterRead               = "cluster.read"
	PermissionClusterWrite              = "cluster.write"
	PermissionContainerRead             = "container.read"
	PermissionContainerWrite            = "container.write"
	PermissionContainerDelete           = "container.delete"
	PermissionContainerTerminal         = "container.terminal"
	PermissionContainerLogsRead         = "container.logs.read"
	PermissionContainerImageWrite       = "container.image.write"
	PermissionContainerNetworkWrite     = "container.network.write"
	PermissionContainerVolumeWrite      = "container.volume.write"
	PermissionContainerComposeWrite     = "container.compose.write"
	PermissionContainerRegistryWrite    = "container.registry.write"
	PermissionContainerConfigWrite      = "container.config.write"
	PermissionContainerRuntimeInstall   = "container.runtime.install"
	PermissionContainerDangerousCleanup = "container.dangerous.cleanup"
	PermissionContainerForceAction      = "container.force_action"
)

const (
	RoleObserver          = "observer"
	RoleWebsiteAdmin      = "website_admin"
	RoleDatabaseAdmin     = "database_admin"
	RoleSystemOperator    = "system_operator"
	RoleSecurityAuditor   = "security_auditor"
	RoleOperationApprover = "operation_approver"
	RoleContainerOperator = "container_operator"
)

const (
	ServiceScopeWebServer = "web_service"
	ServiceScopeRuntime   = "runtime"
	ServiceScopeDatabase  = "database"
	ServiceScopeCache     = "cache"
)

type RoleSummary struct {
	Code        string   `json:"code"`
	Key         string   `json:"key"`
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Builtin     bool     `json:"builtin"`
	Permissions []string `json:"permissions,omitempty"`
}

type UserAccess struct {
	UserID        int64
	Username      string
	IsSuperAdmin  bool
	Roles         []RoleSummary
	Permissions   []string
	PermissionSet map[string]struct{}
	CanApprove    bool
	MenuTree      []MenuNode
}

type UserListItem struct {
	ID                   int64         `json:"id"`
	Username             string        `json:"username"`
	IsAdmin              bool          `json:"isAdmin"`
	IsSuperAdmin         bool          `json:"isSuperAdmin"`
	MustChangePassword   bool          `json:"mustChangePassword"`
	PasswordChangeReason *string       `json:"passwordChangeReason"`
	CreatedAt            time.Time     `json:"createdAt"`
	Roles                []RoleSummary `json:"roles"`
}

type UserListResult struct {
	Items                []UserListItem `json:"items"`
	Total                int64          `json:"total"`
	GrantedUsers         int64          `json:"grantedUsers"`
	PendingPasswordUsers int64          `json:"pendingPasswordUsers"`
	Page                 int            `json:"page"`
	PageSize             int            `json:"pageSize"`
}

type Service struct {
	db *gorm.DB
}

var (
	ErrUserNotFound           = errors.New("user not found")
	ErrDeleteUserNotConfirmed = errors.New("deleting a user requires explicit confirmation")
	ErrDeleteCurrentUser      = errors.New("cannot delete the current user")
	ErrDeleteLastSuperAdmin   = errors.New("cannot delete the last super administrator")
)

func NewService(db *gorm.DB) *Service {
	return &Service{db: db}
}

func builtinPermissions() []models.Permission {
	return []models.Permission{
		{Code: PermissionDashboardRead, Name: "面板概览查看", Module: "dashboard"},
		{Code: PermissionRuntimeLogRead, Name: "运行日志查看", Module: "log"},
		{Code: PermissionFileRead, Name: "文件读取", Module: "file"},
		{Code: PermissionFileWrite, Name: "文件修改（已弃用）", Module: "file"},
		{Code: PermissionFileCreate, Name: "文件创建/上传", Module: "file"},
		{Code: PermissionFileEdit, Name: "文件编辑", Module: "file"},
		{Code: PermissionFileMove, Name: "文件移动/重命名", Module: "file"},
		{Code: PermissionFileDelete, Name: "文件删除", Module: "file"},
		{Code: PermissionFileModify, Name: "文件属性修改", Module: "file"},
		{Code: PermissionFileArchive, Name: "文件归档", Module: "file"},
		{Code: PermissionFileShare, Name: "文件分享", Module: "file"},
		{Code: PermissionFileScopeRoot, Name: "文件完整根目录", Module: "file"},
		{Code: PermissionFileScopeWebsites, Name: "网站目录访问", Module: "file"},
		{Code: PermissionFileScopeBackups, Name: "备份目录访问", Module: "file"},
		{Code: PermissionWebsiteRead, Name: "网站读取", Module: "website"},
		{Code: PermissionWebsiteWrite, Name: "网站修改", Module: "website"},
		{Code: PermissionWebsiteApproval, Name: "网站审批申请", Module: "website"},
		{Code: PermissionCertificateRead, Name: "证书读取", Module: "certificate"},
		{Code: PermissionCertificateWrite, Name: "证书修改", Module: "certificate"},
		{Code: PermissionDatabaseRead, Name: "数据库读取", Module: "database"},
		{Code: PermissionDatabaseWrite, Name: "数据库修改", Module: "database"},
		{Code: PermissionDatabaseApproval, Name: "数据库审批申请", Module: "database"},
		{Code: PermissionSoftwareRead, Name: "软件读取", Module: "software"},
		{Code: PermissionSoftwareWrite, Name: "软件修改", Module: "software"},
		{Code: PermissionServiceRead, Name: "组件服务读取", Module: "software"},
		{Code: PermissionServiceWrite, Name: "组件服务修改", Module: "software"},
		{Code: PermissionSecurityRead, Name: "安全配置读取", Module: "security"},
		{Code: PermissionSecurityWrite, Name: "安全配置修改", Module: "security"},
		{Code: PermissionCronRead, Name: "计划任务读取", Module: "cron"},
		{Code: PermissionCronWrite, Name: "计划任务修改", Module: "cron"},
		{Code: PermissionMonitoringRead, Name: "监控读取", Module: "monitoring"},
		{Code: PermissionMonitoringWrite, Name: "监控修改", Module: "monitoring"},
		{Code: PermissionSystemRead, Name: "系统访问配置读取", Module: "system"},
		{Code: PermissionSystemWrite, Name: "系统访问配置修改", Module: "system"},
		{Code: PermissionProcessTerminate, Name: "结束进程与进程树", Module: "system"},
		{Code: PermissionConfigSnapshotRead, Name: "配置快照查看", Module: "configuration"},
		{Code: PermissionConfigSnapshotWrite, Name: "配置快照恢复与删除", Module: "configuration"},
		{Code: PermissionTerminalAccess, Name: "Web 终端访问", Module: "terminal"},
		{Code: PermissionAuditRead, Name: "审计查看", Module: "audit"},
		{Code: PermissionAuditExport, Name: "审计导出", Module: "audit"},
		{Code: PermissionAuditVerify, Name: "审计校验", Module: "audit"},
		{Code: PermissionApprovalRead, Name: "审批查看", Module: "approval"},
		{Code: PermissionApprovalRequest, Name: "审批申请", Module: "approval"},
		{Code: PermissionApprovalReview, Name: "审批审核", Module: "approval"},
		{Code: PermissionApprovalExecute, Name: "审批执行", Module: "approval"},
		{Code: PermissionTaskReadSelf, Name: "本人任务查看", Module: "task"},
		{Code: PermissionTaskReadAll, Name: "全部任务查看", Module: "task"},
		{Code: PermissionTaskCancelSelf, Name: "本人任务取消", Module: "task"},
		{Code: PermissionBastionRead, Name: "堡垒机读取", Module: "bastion"},
		{Code: PermissionBastionWrite, Name: "堡垒机管理", Module: "bastion"},
		{Code: PermissionBastionIdentityRead, Name: "堡垒机登录身份查看", Module: "bastion"},
		{Code: PermissionClusterRead, Name: "集群配置读取", Module: "cluster"},
		{Code: PermissionClusterWrite, Name: "集群配置管理", Module: "cluster"},
		{Code: PermissionContainerRead, Name: "容器资源读取", Module: "container"},
		{Code: PermissionContainerWrite, Name: "容器生命周期操作", Module: "container"},
		{Code: PermissionContainerDelete, Name: "容器资源删除", Module: "container"},
		{Code: PermissionContainerTerminal, Name: "容器终端访问", Module: "container"},
		{Code: PermissionContainerLogsRead, Name: "容器日志查看", Module: "container"},
		{Code: PermissionContainerImageWrite, Name: "镜像管理", Module: "container"},
		{Code: PermissionContainerNetworkWrite, Name: "容器网络管理", Module: "container"},
		{Code: PermissionContainerVolumeWrite, Name: "存储卷管理", Module: "container"},
		{Code: PermissionContainerComposeWrite, Name: "编排项目管理", Module: "container"},
		{Code: PermissionContainerRegistryWrite, Name: "镜像仓库管理", Module: "container"},
		{Code: PermissionContainerConfigWrite, Name: "Docker配置管理", Module: "container"},
		{Code: PermissionContainerRuntimeInstall, Name: "Docker运行时安装", Module: "container"},
		{Code: PermissionContainerDangerousCleanup, Name: "容器资源清理", Module: "container"},
		{Code: PermissionContainerForceAction, Name: "容器强制操作", Module: "container"},
	}
}

func builtinRoles() []struct {
	Role        models.Role
	Permissions []string
} {
	allPermissions := make([]string, 0, len(builtinPermissions()))
	for _, permission := range builtinPermissions() {
		allPermissions = append(allPermissions, permission.Code)
	}
	return []struct {
		Role        models.Role
		Permissions []string
	}{
		{
			Role: models.Role{
				Code:        RoleSuperAdmin,
				Name:        "超级管理员",
				Description: "拥有面板全部已登记权限",
				Builtin:     true,
			},
			Permissions: allPermissions,
		},
		{
			Role: models.Role{
				Code:        RoleObserver,
				Name:        "只读观察员",
				Description: "可查看概览和运行日志；不授予软件、网站或计划任务访问权限",
				Builtin:     true,
			},
			Permissions: []string{
				PermissionDashboardRead,
				PermissionRuntimeLogRead,
				PermissionBastionRead,
			},
		},
		{
			Role: models.Role{
				Code:        RoleWebsiteAdmin,
				Name:        "网站管理员",
				Description: "负责网站资源与相关任务",
				Builtin:     true,
			},
			Permissions: []string{
				PermissionDashboardRead,
				PermissionRuntimeLogRead,
				PermissionFileRead,
				PermissionFileCreate,
				PermissionFileEdit,
				PermissionFileMove,
				PermissionFileDelete,
				PermissionFileArchive,
				PermissionFileShare,
				PermissionFileScopeWebsites,
				PermissionFileScopeBackups,
				PermissionSoftwareRead,
				PermissionServiceRead,
				PermissionServiceWrite,
				PermissionWebsiteRead,
				PermissionWebsiteWrite,
				PermissionWebsiteApproval,
				PermissionCertificateRead,
				PermissionCertificateWrite,
				PermissionConfigSnapshotRead,
				PermissionConfigSnapshotWrite,
				PermissionApprovalRequest,
				PermissionTaskReadSelf,
				PermissionTaskCancelSelf,
			},
		},
		{
			Role: models.Role{
				Code:        RoleDatabaseAdmin,
				Name:        "数据库管理员",
				Description: "负责数据库资源与相关任务",
				Builtin:     true,
			},
			Permissions: []string{
				PermissionDashboardRead,
				PermissionRuntimeLogRead,
				PermissionSoftwareRead,
				PermissionServiceRead,
				PermissionServiceWrite,
				PermissionDatabaseRead,
				PermissionDatabaseWrite,
				PermissionDatabaseApproval,
				PermissionApprovalRequest,
				PermissionTaskReadSelf,
				PermissionTaskCancelSelf,
			},
		},
		{
			Role: models.Role{
				Code:        RoleSystemOperator,
				Name:        "系统运维",
				Description: "负责文件、软件、监控、计划任务、集群与系统访问配置",
				Builtin:     true,
			},
			Permissions: []string{
				PermissionDashboardRead,
				PermissionRuntimeLogRead,
				PermissionFileRead,
				PermissionFileCreate,
				PermissionFileEdit,
				PermissionFileMove,
				PermissionFileDelete,
				PermissionFileModify,
				PermissionFileArchive,
				PermissionFileShare,
				PermissionFileScopeRoot,
				PermissionSoftwareRead,
				PermissionSoftwareWrite,
				PermissionServiceRead,
				PermissionServiceWrite,
				PermissionSecurityRead,
				PermissionSecurityWrite,
				PermissionCronRead,
				PermissionCronWrite,
				PermissionMonitoringRead,
				PermissionMonitoringWrite,
				PermissionCertificateRead,
				PermissionCertificateWrite,
				PermissionSystemRead,
				PermissionSystemWrite,
				PermissionConfigSnapshotRead,
				PermissionConfigSnapshotWrite,
				PermissionTerminalAccess,
				PermissionTaskReadSelf,
				PermissionTaskReadAll,
				PermissionTaskCancelSelf,
				PermissionBastionRead,
				PermissionBastionWrite,
				PermissionBastionIdentityRead,
				PermissionClusterRead,
				PermissionClusterWrite,
			},
		},
		{
			Role: models.Role{
				Code:        RoleSecurityAuditor,
				Name:        "安全审计员",
				Description: "可查看登录审计、运行日志和审批记录",
				Builtin:     true,
			},
			Permissions: []string{
				PermissionDashboardRead,
				PermissionRuntimeLogRead,
				PermissionSecurityRead,
				PermissionMonitoringRead,
				PermissionAuditRead,
				PermissionAuditExport,
				PermissionAuditVerify,
				PermissionApprovalRead,
				PermissionBastionRead,
			},
		},
		{
			Role: models.Role{
				Code:        RoleOperationApprover,
				Name:        "操作审批员",
				Description: "负责审核并执行高风险操作",
				Builtin:     true,
			},
			Permissions: []string{
				PermissionApprovalRead,
				PermissionApprovalReview,
				PermissionApprovalExecute,
				PermissionTaskReadAll,
			},
		},
		{
			Role: models.Role{
				Code:        RoleContainerOperator,
				Name:        "容器运维",
				Description: "负责 Docker、容器和 Compose 资源管理",
				Builtin:     true,
			},
			Permissions: []string{
				PermissionDashboardRead,
				PermissionContainerRead,
				PermissionContainerWrite,
				PermissionContainerDelete,
				PermissionContainerLogsRead,
				PermissionContainerImageWrite,
				PermissionContainerNetworkWrite,
				PermissionContainerVolumeWrite,
				PermissionContainerComposeWrite,
				PermissionContainerRegistryWrite,
				PermissionContainerConfigWrite,
				PermissionTaskReadSelf,
				PermissionTaskCancelSelf,
			},
		},
	}
}

func SeedBuiltin(db *gorm.DB) error {
	if db == nil {
		return errors.New("database is not initialized")
	}
	service := NewService(db)
	return service.seedBuiltin()
}

func (service *Service) seedBuiltin() error {
	if service.db == nil {
		return errors.New("database is not initialized")
	}
	return service.db.Transaction(func(tx *gorm.DB) error {
		permissionIDByCode := make(map[string]uint64)
		for _, permission := range builtinPermissions() {
			record := permission
			if err := tx.Clauses(clause.OnConflict{
				Columns:   []clause.Column{{Name: "code"}},
				DoUpdates: clause.AssignmentColumns([]string{"name", "description", "module", "updated_at"}),
			}).Create(&record).Error; err != nil {
				return err
			}
			var stored models.Permission
			if err := tx.Where("code = ?", permission.Code).First(&stored).Error; err != nil {
				return err
			}
			permissionIDByCode[permission.Code] = stored.ID
		}
		for _, item := range builtinRoles() {
			role := item.Role
			if err := tx.Clauses(clause.OnConflict{
				Columns:   []clause.Column{{Name: "code"}},
				DoUpdates: clause.AssignmentColumns([]string{"name", "description", "builtin", "updated_at"}),
			}).Create(&role).Error; err != nil {
				return err
			}
			var storedRole models.Role
			if err := tx.Where("code = ?", item.Role.Code).First(&storedRole).Error; err != nil {
				return err
			}
			if err := tx.Where("role_id = ?", storedRole.ID).Delete(&models.RolePermission{}).Error; err != nil {
				return err
			}
			for _, code := range item.Permissions {
				link := models.RolePermission{
					RoleID:       storedRole.ID,
					PermissionID: permissionIDByCode[code],
					CreatedAt:    time.Now().UTC(),
				}
				if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&link).Error; err != nil {
					return err
				}
			}
		}
		if err := seedBuiltinMenus(tx, permissionIDByCode); err != nil {
			return err
		}
		if err := migrateLegacyAdministrators(tx); err != nil {
			return err
		}
		return nil
	})
}

func (service *Service) LoadUserAccess(userID int64) (*UserAccess, error) {
	access, err := service.LoadUserPermissions(userID)
	if err != nil {
		return nil, err
	}
	if err := service.LoadUserMenu(access); err != nil {
		return nil, err
	}
	return access, nil
}

func (service *Service) LoadUserPermissions(userID int64) (*UserAccess, error) {
	if service.db == nil {
		return nil, errors.New("database is not initialized")
	}
	var user models.User
	if err := service.db.Select("id", "username", "is_admin").First(&user, userID).Error; err != nil {
		return nil, err
	}
	rows, err := service.userRoleRows([]int64{userID})
	if err != nil {
		return nil, err
	}
	return buildUserPermissions(user, rows[userID]), nil
}

type userRoleRow struct {
	UserID          int64
	RoleCode        string
	RoleName        string
	RoleDescription string
	RoleBuiltin     bool
	PermissionCode  string
}

func (service *Service) userRoleRows(userIDs []int64) (map[int64][]userRoleRow, error) {
	byUser := make(map[int64][]userRoleRow, len(userIDs))
	if len(userIDs) == 0 {
		return byUser, nil
	}
	var rows []userRoleRow
	if err := service.db.Table("user_roles AS ur").
		Select("ur.user_id", "r.code AS role_code", "r.name AS role_name", "r.description AS role_description", "r.builtin AS role_builtin", "p.code AS permission_code").
		Joins("JOIN roles r ON r.id = ur.role_id").
		Joins("LEFT JOIN role_permissions rp ON rp.role_id = r.id").
		Joins("LEFT JOIN permissions p ON p.id = rp.permission_id").
		Where("ur.user_id IN ?", userIDs).
		Order("r.code ASC, p.code ASC").
		Scan(&rows).Error; err != nil {
		return nil, err
	}
	for _, item := range rows {
		byUser[item.UserID] = append(byUser[item.UserID], item)
	}
	return byUser, nil
}

func buildUserPermissions(user models.User, rows []userRoleRow) *UserAccess {
	access := &UserAccess{
		UserID:        user.ID,
		Username:      user.Username,
		PermissionSet: make(map[string]struct{}),
	}
	roleMap := make(map[string]*RoleSummary)
	for _, item := range rows {
		if item.RoleCode == "" {
			continue
		}
		summary, ok := roleMap[item.RoleCode]
		if !ok {
			summary = &RoleSummary{
				Code:        item.RoleCode,
				Key:         item.RoleCode,
				Name:        item.RoleName,
				Description: item.RoleDescription,
				Builtin:     item.RoleBuiltin,
			}
			roleMap[item.RoleCode] = summary
		}
		if item.PermissionCode != "" {
			summary.Permissions = append(summary.Permissions, item.PermissionCode)
			access.PermissionSet[item.PermissionCode] = struct{}{}
		}
		if item.RoleCode == RoleSuperAdmin {
			access.IsSuperAdmin = true
		}
	}
	// is_admin is retained as a compatibility projection for databases or
	// callers that have not gone through the startup migration yet. Once any
	// RBAC role is present, role membership remains the source of truth. This
	// fallback only covers a legacy administrator with no roles at all, so a
	// stale projection cannot elevate a user who has an explicit role.
	if user.IsAdmin && len(roleMap) == 0 {
		permissions := make([]string, 0, len(builtinPermissions()))
		for _, permission := range builtinPermissions() {
			access.PermissionSet[permission.Code] = struct{}{}
			permissions = append(permissions, permission.Code)
		}
		roleMap[RoleSuperAdmin] = &RoleSummary{
			Code:        RoleSuperAdmin,
			Key:         RoleSuperAdmin,
			Name:        "超级管理员",
			Description: "拥有面板全部已登记权限",
			Builtin:     true,
			Permissions: permissions,
		}
		access.IsSuperAdmin = true
	}
	roleCodes := make([]string, 0, len(roleMap))
	for code := range roleMap {
		roleCodes = append(roleCodes, code)
	}
	sort.Strings(roleCodes)
	for _, code := range roleCodes {
		sort.Strings(roleMap[code].Permissions)
		access.Roles = append(access.Roles, *roleMap[code])
	}
	access.Permissions = mapKeys(access.PermissionSet)
	access.CanApprove = access.HasPermission(PermissionApprovalReview) && access.HasPermission(PermissionApprovalExecute)
	return access
}

func (service *Service) LoadUserMenu(access *UserAccess) error {
	menus, err := service.loadMenuTree()
	if err != nil {
		return err
	}
	access.MenuTree = filterMenuTree(menus, access.PermissionSet, access.IsSuperAdmin)
	return nil
}

var legacyAliases = map[string][]string{
	PermissionFileWrite: {
		PermissionFileCreate,
		PermissionFileEdit,
		PermissionFileMove,
		PermissionFileDelete,
		PermissionFileModify,
		PermissionFileArchive,
		PermissionFileShare,
	},
}

func (access *UserAccess) HasPermission(code string) bool {
	if access == nil {
		return false
	}
	if access.IsSuperAdmin {
		return true
	}
	if _, ok := access.PermissionSet[code]; ok {
		return true
	}
	if aliases, ok := legacyAliases[code]; ok {
		for _, alias := range aliases {
			if _, exists := access.PermissionSet[alias]; exists {
				return true
			}
		}
	}
	return false
}

// CanControlServiceComponent applies the built-in role scope to service
// control. Broad software operators retain access to every supported service,
// while website and database administrators only control their own services.
func (access *UserAccess) CanControlServiceComponent(component string) bool {
	return access.CanControlServiceScopes(nil, component)
}

// CanControlServiceScopes applies role scope metadata from the software
// catalog. Empty scopes keep the legacy component mapping for bundled rows;
// catalog-managed applications without a declared scope are denied for
// scoped built-in roles by default.
func (access *UserAccess) CanControlServiceScopes(scopes []string, component string) bool {
	if access == nil {
		return false
	}
	if access.IsSuperAdmin || access.HasPermission(PermissionSoftwareWrite) {
		return true
	}

	component = strings.ToLower(strings.TrimSpace(component))
	if component == "webserver" || component == "openresty" ||
		component == "tengine" || component == "caddy" || component == "apache" {
		component = "nginx"
	}
	scopeSet := make(map[string]struct{}, len(scopes))
	for _, value := range scopes {
		scope := strings.ToLower(strings.TrimSpace(value))
		if scope != "" {
			scopeSet[scope] = struct{}{}
		}
	}
	scopedRole := false
	for _, role := range access.Roles {
		switch role.Code {
		case RoleWebsiteAdmin:
			scopedRole = true
			if _, exists := scopeSet[ServiceScopeWebServer]; exists {
				return true
			}
			if _, exists := scopeSet[ServiceScopeRuntime]; exists {
				return true
			}
		case RoleDatabaseAdmin:
			scopedRole = true
			if _, exists := scopeSet[ServiceScopeDatabase]; exists {
				return true
			}
			if _, exists := scopeSet[ServiceScopeCache]; exists {
				return true
			}
		}
	}
	if len(scopeSet) > 0 {
		return !scopedRole && access.HasPermission(PermissionServiceWrite)
	}

	// Preserve existing behavior for custom roles that explicitly receive the
	// generic service-control permission.
	return !scopedRole && access.HasPermission(PermissionServiceWrite)
}

func (service *Service) ListRoles() ([]RoleSummary, error) {
	if service.db == nil {
		return nil, errors.New("database is not initialized")
	}
	var roles []models.Role
	if err := service.db.Order("id ASC").Find(&roles).Error; err != nil {
		return nil, err
	}
	type row struct {
		RoleCode       string
		PermissionCode string
	}
	var rows []row
	if err := service.db.Table("roles AS r").
		Select("r.code AS role_code", "p.code AS permission_code").
		Joins("LEFT JOIN role_permissions rp ON rp.role_id = r.id").
		Joins("LEFT JOIN permissions p ON p.id = rp.permission_id").
		Scan(&rows).Error; err != nil {
		return nil, err
	}
	permissionsByRole := make(map[string][]string)
	for _, item := range rows {
		if item.RoleCode == "" || item.PermissionCode == "" {
			continue
		}
		permissionsByRole[item.RoleCode] = append(permissionsByRole[item.RoleCode], item.PermissionCode)
	}
	result := make([]RoleSummary, 0, len(roles))
	for _, role := range roles {
		perms := permissionsByRole[role.Code]
		sort.Strings(perms)
		result = append(result, RoleSummary{
			Code:        role.Code,
			Key:         role.Code,
			Name:        role.Name,
			Description: role.Description,
			Builtin:     role.Builtin,
			Permissions: perms,
		})
	}
	return result, nil
}

func (service *Service) ListUsers(page, pageSize int, keyword string) (*UserListResult, error) {
	if service.db == nil {
		return nil, errors.New("database is not initialized")
	}
	page, pageSize = normalizePage(page, pageSize)
	query := service.db.Model(&models.User{})
	if value := strings.TrimSpace(keyword); value != "" {
		query = query.Where("username LIKE ?", "%"+value+"%")
	}
	result := &UserListResult{Page: page, PageSize: pageSize}
	var counts struct {
		Total                int64
		GrantedUsers         int64
		PendingPasswordUsers int64
	}
	if err := query.Session(&gorm.Session{}).Select(`
		COUNT(*) AS total,
		COUNT(CASE WHEN is_admin OR EXISTS (
			SELECT 1 FROM user_roles JOIN roles ON roles.id = user_roles.role_id
			WHERE user_roles.user_id = users.id
		) THEN 1 END) AS granted_users,
		COUNT(CASE WHEN must_change_password THEN 1 END) AS pending_password_users
	`).Scan(&counts).Error; err != nil {
		return nil, err
	}
	result.Total = counts.Total
	result.GrantedUsers = counts.GrantedUsers
	result.PendingPasswordUsers = counts.PendingPasswordUsers
	var users []models.User
	if err := query.Select("id", "username", "is_admin", "must_change_password", "password_change_reason", "create_time").Order("id ASC").Offset((page - 1) * pageSize).Limit(pageSize).Find(&users).Error; err != nil {
		return nil, err
	}
	ids := make([]int64, 0, len(users))
	for _, user := range users {
		ids = append(ids, user.ID)
	}
	rows, err := service.userRoleRows(ids)
	if err != nil {
		return nil, err
	}
	items := make([]UserListItem, 0, len(users))
	for _, user := range users {
		access := buildUserPermissions(user, rows[user.ID])
		items = append(items, UserListItem{
			ID:                   user.ID,
			Username:             user.Username,
			IsAdmin:              access.IsSuperAdmin,
			IsSuperAdmin:         access.IsSuperAdmin,
			MustChangePassword:   user.MustChangePassword,
			PasswordChangeReason: passwordChangeReason(user),
			CreatedAt:            user.CreateTime,
			Roles:                access.Roles,
		})
	}
	result.Items = items
	return result, nil
}

func passwordChangeReason(user models.User) *string {
	if !user.MustChangePassword || user.PasswordChangeReason == "" {
		return nil
	}
	reason := user.PasswordChangeReason
	return &reason
}

func (service *Service) CreateUser(username, password string, isAdmin bool, roleCodes []string, mustChangePassword ...bool) (*models.User, []RoleSummary, error) {
	if service.db == nil {
		return nil, nil, errors.New("database is not initialized")
	}
	username = strings.TrimSpace(username)
	if username == "" {
		return nil, nil, errors.New("username is required")
	}
	if err := utils.ValidatePassword(password); err != nil {
		return nil, nil, err
	}
	hashed, err := crypto.HashPassword(password)
	if err != nil {
		return nil, nil, err
	}
	roleCodes, err = normalizeRoleCodes(roleCodes, isAdmin)
	if err != nil {
		return nil, nil, err
	}
	user := &models.User{
		Username:           username,
		Password:           hashed,
		IsAdmin:            false,
		FirstJoin:          false,
		MustChangePassword: true,
		SecurityVersion:    1,
	}
	// Existing callers retain the secure first-login default. Only an explicit
	// administrator choice can create an account without a password change.
	if len(mustChangePassword) > 0 && !mustChangePassword[0] {
		user.MustChangePassword = false
		user.FirstJoin = true
	}
	var roles []RoleSummary
	err = service.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(user).Error; err != nil {
			return err
		}
		if err := assignRoles(tx, user.ID, 0, roleCodes); err != nil {
			return err
		}
		roles, err = userRoleSummaries(tx, *user)
		return err
	})
	if err != nil {
		return nil, nil, err
	}
	return user, roles, nil
}

func (service *Service) DeleteUser(userID, currentUserID int64, confirmed bool) error {
	if service.db == nil {
		return errors.New("database is not initialized")
	}
	if !confirmed {
		return ErrDeleteUserNotConfirmed
	}
	if userID <= 0 {
		return ErrUserNotFound
	}
	if userID == currentUserID {
		return ErrDeleteCurrentUser
	}

	return service.db.Transaction(func(tx *gorm.DB) error {
		var user models.User
		if err := tx.First(&user, userID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrUserNotFound
			}
			return err
		}
		if user.ID == currentUserID {
			return ErrDeleteCurrentUser
		}
		isSuperAdmin, err := isSuperAdminUser(tx, user.ID)
		if err != nil {
			return err
		}
		if isSuperAdmin {
			adminCount, err := countSuperAdmins(tx)
			if err != nil {
				return err
			}
			if adminCount <= 1 {
				return ErrDeleteLastSuperAdmin
			}
		}

		if err := tx.Where("user_id = ?", user.ID).Delete(&models.UserRole{}).Error; err != nil {
			return err
		}
		if err := tx.Unscoped().Where("user_id = ?", user.ID).Delete(&models.UserSession{}).Error; err != nil {
			return err
		}
		if err := tx.Where("user_id = ?", user.ID).Delete(&models.UserMFA{}).Error; err != nil {
			return err
		}
		if err := tx.Where("user_id = ?", user.ID).Delete(&models.OperationPreview{}).Error; err != nil {
			return err
		}
		if err := tx.Where("user_id = ?", user.ID).Delete(&models.FileFavorite{}).Error; err != nil {
			return err
		}
		result := tx.Where("id = ?", user.ID).Delete(&models.User{})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return ErrUserNotFound
		}
		return nil
	})
}

func (service *Service) AssignRoles(userID, currentUserID int64, roleCodes []string) error {
	return service.assignUserRoles(userID, currentUserID, roleCodes, nil)
}

func (service *Service) AssignRolesWithResult(userID, currentUserID int64, roleCodes []string) ([]RoleSummary, error) {
	var roles []RoleSummary
	err := service.assignUserRoles(userID, currentUserID, roleCodes, &roles)
	return roles, err
}

func (service *Service) assignUserRoles(userID, currentUserID int64, roleCodes []string, roles *[]RoleSummary) error {
	if service.db == nil {
		return errors.New("database is not initialized")
	}
	return service.db.Transaction(func(tx *gorm.DB) error {
		var user models.User
		if err := tx.First(&user, userID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrUserNotFound
			}
			return err
		}
		if err := assignRoles(tx, userID, currentUserID, roleCodes); err != nil || roles == nil {
			return err
		}
		result, err := userRoleSummaries(tx, user)
		*roles = result
		return err
	})
}

func userRoleSummaries(tx *gorm.DB, user models.User) ([]RoleSummary, error) {
	rows, err := NewService(tx).userRoleRows([]int64{user.ID})
	if err != nil {
		return nil, err
	}
	roles := buildUserPermissions(models.User{ID: user.ID}, rows[user.ID]).Roles
	if roles == nil {
		roles = []RoleSummary{}
	}
	return roles, nil
}

func assignRoles(tx *gorm.DB, userID, currentUserID int64, roleCodes []string) error {
	normalized, err := normalizeRoleCodes(roleCodes, false)
	if err != nil {
		return err
	}
	desiredSuperAdmin := false
	for _, code := range normalized {
		if code == RoleSuperAdmin {
			desiredSuperAdmin = true
			break
		}
	}
	if currentUserID > 0 {
		currentIsSuperAdmin, err := isSuperAdminUser(tx, currentUserID)
		if err != nil {
			return err
		}
		if currentUserID == userID && currentIsSuperAdmin && !desiredSuperAdmin {
			return ErrCannotDemoteCurrentSuperAdmin
		}
		targetIsSuperAdmin, err := isSuperAdminUser(tx, userID)
		if err != nil {
			return err
		}
		if targetIsSuperAdmin && !desiredSuperAdmin {
			count, err := countSuperAdmins(tx)
			if err != nil {
				return err
			}
			if count <= 1 {
				return ErrDeleteLastSuperAdmin
			}
		}
	}
	if err := tx.Where("user_id = ?", userID).Delete(&models.UserRole{}).Error; err != nil {
		return err
	}
	var roles []models.Role
	if len(normalized) > 0 {
		if err := tx.Where("code IN ?", normalized).Find(&roles).Error; err != nil {
			return err
		}
		if len(roles) != len(normalized) {
			return ErrRoleNotFound
		}
	}
	for _, role := range roles {
		link := models.UserRole{
			UserID:     userID,
			RoleID:     role.ID,
			AssignedAt: time.Now().UTC(),
		}
		if err := tx.Create(&link).Error; err != nil {
			return err
		}
	}
	return tx.Model(&models.User{}).Where("id = ?", userID).Update("is_admin", desiredSuperAdmin).Error
}

func isSuperAdminUser(tx *gorm.DB, userID int64) (bool, error) {
	var count int64
	err := tx.Table("user_roles AS ur").
		Joins("JOIN roles r ON r.id = ur.role_id").
		Where("ur.user_id = ? AND r.code = ?", userID, RoleSuperAdmin).
		Count(&count).Error
	return count > 0, err
}

func countSuperAdmins(tx *gorm.DB) (int64, error) {
	var count int64
	err := tx.Table("user_roles AS ur").
		Joins("JOIN roles r ON r.id = ur.role_id").
		Where("r.code = ?", RoleSuperAdmin).
		Distinct("ur.user_id").Count(&count).Error
	return count, err
}

func (service *Service) ResetUserPassword(userID int64, password string) error {
	if service.db == nil {
		return errors.New("database is not initialized")
	}
	if err := utils.ValidatePassword(password); err != nil {
		return err
	}
	hashed, err := crypto.HashPassword(password)
	if err != nil {
		return err
	}
	return service.db.Transaction(func(tx *gorm.DB) error {
		var target models.User
		if err := tx.First(&target, userID).Error; err != nil {
			return err
		}
		if err := tx.Model(&models.User{}).Where("id = ?", userID).Updates(map[string]any{
			"password": hashed, "must_change_password": true,
			"password_change_reason": models.PasswordChangeReasonAdminReset,
			"security_version":       target.EffectiveSecurityVersion() + 1,
		}).Error; err != nil {
			return err
		}
		return tx.Model(&models.UserSession{}).Where("user_id = ? AND revoked_at IS NULL", userID).
			Updates(map[string]any{"revoked_at": time.Now().UTC(), "revocation_reason": "admin_password_reset"}).Error
	})
}

func normalizePage(page, pageSize int) (int, int) {
	if page <= 0 {
		page = 1
	}
	if pageSize <= 0 {
		pageSize = 20
	}
	if pageSize > 100 {
		pageSize = 100
	}
	return page, pageSize
}

func mapKeys(values map[string]struct{}) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
