package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"oneinstack/app"
	"oneinstack/internal/models"
	"oneinstack/internal/services"
	"oneinstack/router/input"
	"oneinstack/router/output"
	"oneinstack/utils"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"gopkg.in/ini.v1"
	"gorm.io/gorm"
)

var (
	ErrDatabaseAlreadyExists        = errors.New("database already exists")
	ErrDatabaseGrantNameTooLong     = errors.New("database name is too long for a literal privilege grant")
	ErrDatabaseUserAlreadyExists    = errors.New("database user already exists")
	ErrSystemDatabase               = errors.New("system database is reserved")
	ErrConnectionNotFound           = errors.New("database connection not found")
	ErrLibraryNotFound              = errors.New("database library not found")
	ErrLibraryCredentialUnavailable = errors.New("database library has no managed MySQL account")
	ErrLibraryCredentialCorrupt     = errors.New("database library credential cannot be decrypted")
	ErrConnectionAlreadyExists      = errors.New("database connection already exists")
	ErrConnectionUnavailable        = errors.New("database connection unavailable")
	ErrConnectionTestFailed         = errors.New("database connection test failed")
)

// Bounded locks serialize metadata discovery with connection/library changes.
// Remote queries stay outside the SQLite transaction; readers keep the last
// complete snapshot until the replacement transaction commits.
var storageMutationLocks [32]sync.Mutex

func lockStorageMutation(id int64) func() {
	lock := &storageMutationLocks[uint64(id)%uint64(len(storageMutationLocks))]
	lock.Lock()
	return lock.Unlock
}

var managedLocalMySQLUsernamePattern = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)

const managedLocalRedisRemark = "本机 Redis（面板自动管理）"

// IsConnectionError identifies connection failures from both the explicit
// connection-test wrapper and storage operations that connect directly.
func IsConnectionError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrConnectionUnavailable) ||
		errors.Is(err, ErrConnectionTestFailed) ||
		errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	lower := strings.ToLower(err.Error())
	for _, fragment := range []string{
		"access denied",
		"authentication failed",
		"invalid username",
		"invalid password",
		"wrongpass",
		"noauth",
		"invalid username-password pair",
		"connection refused",
		"connection reset",
		"connection closed",
		"broken pipe",
		"lost connection",
		"server has gone away",
		"no such host",
		"network is unreachable",
		"no route to host",
		"i/o timeout",
		"timed out",
		"timeout",
	} {
		if strings.Contains(lower, fragment) {
			return true
		}
	}
	return false
}

func wrapConnectionError(err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%w: %w", ErrConnectionUnavailable, err)
}

func Add(param *input.AddParam) error {
	return AddContext(context.Background(), param)
}

// AddContext keeps remote connection creation bounded by the caller's
// request context. The HTTP handler supplies a deadline so a failed or
// unreachable database cannot leave the add dialog waiting indefinitely.
func AddContext(ctx context.Context, param *input.AddParam) error {
	if ctx == nil {
		ctx = context.Background()
	}
	normalizeConnectionParam(param)
	database := app.DB().WithContext(ctx)
	s := &models.Storage{}
	tx := database.Where("addr = ? and port = ? and type = ?", param.Addr, param.Port, param.Type).First(s)
	if tx.Error != nil && !errors.Is(tx.Error, gorm.ErrRecordNotFound) {
		return tx.Error
	}
	duplicate := fmt.Errorf("%w: %s:%s 已存在", ErrConnectionAlreadyExists, param.Addr, param.Port)
	if s.ID > 0 {
		if s.Type != "redis" {
			return duplicate
		}
		var inactive int64
		if err := inactiveManagedRedisConnections(database).Where("id = ?", s.ID).Count(&inactive).Error; err != nil {
			return err
		}
		if inactive == 0 {
			return duplicate
		}
	}
	m := &models.Storage{
		Addr:     param.Addr,
		Port:     param.Port,
		Root:     param.Root,
		Password: param.Password,
		Remark:   param.Remark,
		Type:     param.Type,
	}
	if err := testStorageConnectionContext(ctx, m); err != nil {
		return err
	}
	encrypted, err := utils.EncryptCredential(
		m.Password,
		utils.CredentialPurposeStoragePassword,
	)
	if err != nil {
		return err
	}
	m.Password = encrypted
	if s.ID == 0 {
		return database.Create(m).Error
	}
	// Replace an inactive registration only after the explicitly added connection works.
	return database.Transaction(func(tx *gorm.DB) error {
		removed := inactiveManagedRedisConnections(tx).Where("id = ? AND addr = ? AND port = ?", s.ID, s.Addr, s.Port).Delete(&models.Storage{})
		if removed.Error != nil {
			return removed.Error
		}
		if removed.RowsAffected == 0 {
			return duplicate
		}
		return tx.Create(m).Error
	})
}

func inactiveManagedRedisConnections(database *gorm.DB) *gorm.DB {
	installed := installedStorageSoftwareQuery(database.Session(&gorm.Session{NewDB: true}), []string{"redis"}).Select("1")
	// Match only the original and the rebuild-generated labels on loopback.
	// A stopped component is still registered as installed by the lifecycle task.
	return database.Model(&models.Storage{}).
		Where("type = ? AND addr IN ? AND remark IN ?", "redis", []string{"127.0.0.1", "localhost", "::1"},
			[]string{managedLocalRedisRemark, "本机 redis（面板自动管理）"}).
		Where("NOT EXISTS (?)", installed)
}

func visibleStorageConnections(database *gorm.DB) *gorm.DB {
	inactive := inactiveManagedRedisConnections(database.Session(&gorm.Session{NewDB: true})).Select("id")
	return database.Where("id NOT IN (?)", inactive)
}

func List(ty string) ([]output.StorageConnection, error) {
	list := []*models.Storage{}
	tx := app.DB()
	if ty != "" && ty != "all" {
		tx = tx.Where("type = ?", ty)
	}
	if ty == "redis" || ty == "all" || ty == "" {
		tx = visibleStorageConnections(tx)
	}
	tx = tx.Find(&list)
	if tx.Error != nil && !errors.Is(tx.Error, gorm.ErrRecordNotFound) {
		return nil, tx.Error
	}
	if ty == "mysql" && len(list) == 0 {
		restored, restoreErr := ensureRecordedLocalMySQLConnection()
		if restoreErr != nil {
			return nil, restoreErr
		}
		if restored != nil {
			list = append(list, restored)
		}
	}
	if ty == "redis" && len(list) == 0 {
		restored, restoreErr := ensureRecordedLocalRedisConnection()
		if restoreErr != nil {
			return nil, restoreErr
		}
		if restored != nil {
			list = append(list, restored)
		}
	}
	result := make([]output.StorageConnection, 0, len(list))
	for _, item := range list {
		result = append(result, storageConnectionOutput(item))
	}
	return result, nil
}

func LibList(param *input.QueryParam) (*services.PaginatedResult[output.DatabaseLibrary], error) {
	if param.Type == "" {
		param.Type = "mysql"
	}
	if param.Type == "redis" {
		return GetRedisLib(param)
	}
	if param.Type != "mysql" {
		return nil, fmt.Errorf("unsupported database type")
	}
	query := app.DB().Where("type = ?", param.Type)
	if param.ID > 0 {
		query = query.Where("p_id = ?", param.ID)
	}
	if name := strings.TrimSpace(param.Name); name != "" {
		query = query.Where("name LIKE ?", "%"+name+"%")
	}
	result, err := services.Paginate[models.Library](
		query,
		&models.Library{},
		&input.Page{
			Page:     param.Page.Page,
			PageSize: param.Page.PageSize,
		})
	if err != nil {
		return nil, err
	}
	return libraryPageOutput(result), nil
}

func GetRedisLib(param *input.QueryParam) (*services.PaginatedResult[output.DatabaseLibrary], error) {
	s, err := loadStorage(param.ID)
	if err != nil {
		return nil, err
	}
	if s.Type != "redis" {
		return nil, fmt.Errorf("connection %d is not a Redis connection", s.ID)
	}
	op := NewRedisOP(s)
	if err := op.Connect(); err != nil {
		return nil, err
	}
	defer op.Close()
	libs, err := op.GetLibs()
	if err != nil {
		return nil, err
	}
	data := make([]output.DatabaseLibrary, 0, len(libs))
	for i := range libs {
		data = append(data, libraryOutput(&libs[i]))
	}
	return &services.PaginatedResult[output.DatabaseLibrary]{
		Data:       data,
		Total:      len(libs),
		Page:       1,
		PageSize:   100,
		TotalPages: 1,
	}, nil
}

func AddLibs(param *input.LibParam) (*output.DatabaseCredential, error) {
	unlock := lockStorageMutation(param.ID)
	defer unlock()
	if param.ID <= 0 {
		return nil, ErrConnectionNotFound
	}
	if isSystemDatabase(param.Name) {
		return nil, ErrSystemDatabase
	}
	s, err := loadStorage(param.ID)
	if err != nil {
		return nil, err
	}
	if s.Type != "mysql" {
		return nil, fmt.Errorf("creating logical databases is supported only for MySQL connections")
	}
	if err := input.ValidateMySQLDatabaseName(param.Name); err != nil {
		return nil, err
	}
	param.Root = input.ManagedDatabaseUsername(param.Name)
	if strings.TrimSpace(param.Password) == "" {
		param.Password, err = utils.GenerateSecurePassword(24)
		if err != nil {
			return nil, err
		}
	}
	if err := input.ValidateDatabaseUserPassword(param.Password); err != nil {
		return nil, err
	}
	var existing int64
	if err := app.DB().Model(&models.Library{}).
		Where("p_id = ? AND name = ?", s.ID, param.Name).
		Count(&existing).Error; err != nil {
		return nil, err
	}
	if existing > 0 {
		return nil, fmt.Errorf("%w: recorded library", ErrDatabaseAlreadyExists)
	}
	op, err := newStorageOP(s, param.Name)
	if err != nil {
		return nil, err
	}
	lb := &models.Library{
		PID:        s.ID,
		Name:       param.Name,
		User:       param.Root,
		Password:   param.Password,
		Encoding:   param.Encoding,
		Capacity:   "",
		PAddr:      fmt.Sprintf("%s:%v", s.Addr, s.Port),
		Type:       s.Type,
		CreateTime: time.Now(),
	}
	if err := op.CreateLibrary(lb); err != nil {
		return nil, err
	}
	encrypted, err := utils.EncryptCredential(
		lb.Password,
		utils.CredentialPurposeLibraryPassword,
	)
	if err != nil {
		_ = op.DeleteLibrary(lb)
		return nil, err
	}
	lb.Password = encrypted
	if err := app.DB().Create(lb).Error; err != nil {
		lb.Password = param.Password
		rollbackErr := op.DeleteLibrary(lb)
		if rollbackErr != nil {
			return nil, fmt.Errorf("save database metadata: %v; remote rollback failed: %w", err, rollbackErr)
		}
		return nil, fmt.Errorf("save database metadata: %w", err)
	}
	return &output.DatabaseCredential{
		LibraryID: lb.ID,
		Database:  lb.Name,
		Username:  lb.User,
		Password:  param.Password,
	}, nil
}

func Del(param *input.IDParam) error {
	unlock := lockStorageMutation(param.ID)
	defer unlock()
	return app.DB().Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("p_id = ?", param.ID).Delete(&models.Library{}).Error; err != nil {
			return err
		}
		return tx.Delete(&models.Storage{}, param.ID).Error
	})
}

func Sync(param *input.IDParam) error {
	unlock := lockStorageMutation(param.ID)
	defer unlock()
	m, err := loadStorage(param.ID)
	if err != nil {
		return err
	}
	op, err := newStorageOP(m, "information_schema")
	if err != nil {
		return err
	}
	if err := op.Connect(); err != nil {
		return err
	}
	defer op.Close()
	return op.Sync()
}

func Update(param *input.AddParam) error {
	unlock := lockStorageMutation(param.ID)
	defer unlock()
	normalizeConnectionParam(param)
	s, err := loadStorage(param.ID)
	if err != nil {
		return err
	}
	s.Addr = param.Addr
	s.Port = param.Port
	s.Root = param.Root
	if param.Password != "" {
		s.Password = param.Password
	}
	s.Remark = param.Remark
	s.Type = param.Type
	if err := testStorageConnection(s); err != nil {
		return err
	}
	encrypted, err := utils.EncryptCredential(
		s.Password,
		utils.CredentialPurposeStoragePassword,
	)
	if err != nil {
		return err
	}
	return app.DB().Model(&models.Storage{}).
		Where("id = ?", s.ID).
		Updates(map[string]any{
			"addr":        s.Addr,
			"port":        s.Port,
			"root":        s.Root,
			"password":    encrypted,
			"remark":      s.Remark,
			"type":        s.Type,
			"update_time": time.Now(),
		}).Error
}

func RedisKeyList(param *input.QueryParam) (*PaginatedKeysInfo, error) {
	s, err := loadStorage(param.ID)
	if err != nil {
		return nil, err
	}
	if s.Type != "redis" {
		return nil, fmt.Errorf("connection %d is not a Redis connection", s.ID)
	}
	op := NewRedisOP(s)
	if err := op.Connect(); err != nil {
		return nil, err
	}
	defer op.Close()
	return op.GetPaginatedKeyInfo(context.Background(), param.RDB, "", param.Page.Page, param.PageSize)
}

type StorageEnvironmentStatus struct {
	Installed              bool   `json:"installed"`
	State                  string `json:"state"`
	ReasonCode             string `json:"reasonCode,omitempty"`
	Reason                 string `json:"reason,omitempty"`
	ConnectionCount        int    `json:"connectionCount"`
	LocalConnectionCount   int    `json:"localConnectionCount"`
	ManagedConnectionCount int    `json:"managedConnectionCount"`
	LibraryCount           int64  `json:"libraryCount"`
}

type StorageEnvironmentInfo struct {
	MySQL StorageEnvironmentStatus `json:"mysql"`
	Redis StorageEnvironmentStatus `json:"redis"`
}

// GetStorageEnvironmentInfo is the single database-page capability source.
// Installed means installed and recorded by the Panel software catalog;
// connection/library records are reported separately so an externally
// managed or stale database is not silently presented as a Panel-managed one.
func GetStorageEnvironmentInfo() (StorageEnvironmentInfo, error) {
	database := app.DB()
	if database == nil {
		return StorageEnvironmentInfo{}, errors.New("storage database is not initialized")
	}
	mysqlInstalled, err := installedStorageSoftware(database, models.DatabaseSoftwareKeys)
	if err != nil {
		return StorageEnvironmentInfo{}, err
	}
	redisInstalled, err := installedStorageSoftware(database, []string{"redis"})
	if err != nil {
		return StorageEnvironmentInfo{}, err
	}
	mysql, err := storageEnvironmentStatus(database, "mysql", mysqlInstalled)
	if err != nil {
		return StorageEnvironmentInfo{}, err
	}
	redis, err := storageEnvironmentStatus(database, "redis", redisInstalled)
	if err != nil {
		return StorageEnvironmentInfo{}, err
	}
	return StorageEnvironmentInfo{MySQL: mysql, Redis: redis}, nil
}

func CheckStorage() (bool, bool) {
	info, err := GetStorageEnvironmentInfo()
	if err != nil {
		return false, false
	}
	return info.MySQL.Installed, info.Redis.Installed
}

func installedStorageSoftware(database *gorm.DB, keys []string) (bool, error) {
	var installed int64
	err := installedStorageSoftwareQuery(database, keys).Count(&installed).Error
	return installed > 0, err
}

func installedStorageSoftwareQuery(database *gorm.DB, keys []string) *gorm.DB {
	return database.Model(&models.Software{}).
		Where("installed = ?", true).
		Where("LOWER(`key`) IN ? OR LOWER(`component`) IN ?", keys, keys)
}

func storageEnvironmentStatus(
	database *gorm.DB,
	typeName string,
	installed bool,
) (StorageEnvironmentStatus, error) {
	status := StorageEnvironmentStatus{
		Installed: installed,
		State:     "unavailable",
	}
	var connections []models.Storage
	query := database.Where("type = ?", typeName)
	if typeName == "redis" {
		query = visibleStorageConnections(query)
	}
	if err := query.Find(&connections).Error; err != nil {
		return StorageEnvironmentStatus{}, err
	}
	status.ConnectionCount = len(connections)
	for _, connection := range connections {
		addr := strings.ToLower(strings.TrimSpace(connection.Addr))
		if addr == "127.0.0.1" || addr == "localhost" || addr == "::1" {
			status.LocalConnectionCount++
		}
		if strings.Contains(connection.Remark, "面板自动管理") {
			status.ManagedConnectionCount++
		}
	}
	if err := database.Model(&models.Library{}).
		Where("type = ?", typeName).
		Count(&status.LibraryCount).Error; err != nil {
		return StorageEnvironmentStatus{}, err
	}

	switch {
	case installed && status.ConnectionCount > 0:
		status.State = "managed"
	case installed:
		status.State = "managed_unconnected"
		status.ReasonCode = typeName + "_connection_missing"
		status.Reason = "组件已纳入面板管理，但尚未记录可用数据库连接"
	case status.ConnectionCount > 0 || status.LibraryCount > 0:
		status.State = "unmanaged"
		status.ReasonCode = "database_exists_unmanaged"
		status.Reason = "检测到已有数据库或连接记录，但该数据库服务未纳入面板软件管理"
	default:
		status.ReasonCode = typeName + "_not_installed"
		status.Reason = "未检测到受面板管理的数据库服务或可用连接"
	}
	return status, nil
}

func DeleteLibrary(param *input.DeleteLibraryParam) error {
	var library models.Library
	if err := app.DB().First(&library, param.ID).Error; err != nil {
		return err
	}
	unlock := lockStorageMutation(library.PID)
	defer unlock()
	if err := app.DB().First(&library, param.ID).Error; err != nil {
		return err
	}
	if param.ConfirmName != library.Name {
		return fmt.Errorf("database confirmation name does not match")
	}
	if isSystemDatabase(library.Name) {
		return fmt.Errorf("system database %s cannot be deleted", library.Name)
	}
	connection, err := loadStorage(library.PID)
	if err != nil {
		return err
	}
	if connection.Type != "mysql" {
		return fmt.Errorf("deleting Redis logical databases is not supported")
	}
	op, err := newStorageOP(connection, "")
	if err != nil {
		return err
	}
	if err := op.DeleteLibrary(&library); err != nil {
		return err
	}
	if err := app.DB().Delete(&models.Library{}, library.ID).Error; err != nil {
		return err
	}
	// Empty bookkeeping directories can be removed after DROP succeeds. Never
	// remove retained backups or recurse into this directory on database deletion.
	root := strings.TrimSpace(os.Getenv("ONEINSTACK_DATABASE_BACKUP_DIR"))
	if root == "" {
		root = filepath.Join(app.GetBasePath(), "backups", "database")
	}
	directory := filepath.Join(root, strconv.FormatInt(library.ID, 10))
	if info, err := os.Lstat(directory); err == nil && info.IsDir() {
		if err := os.Remove(directory); err != nil && !errors.Is(err, os.ErrNotExist) {
			log.Printf("database %d removed; backup directory retained: %v", library.ID, err)
		}
	}
	return nil
}

func TestConnection(param *input.AddParam) error {
	return TestConnectionContext(context.Background(), param)
}

func TestConnectionContext(ctx context.Context, param *input.AddParam) error {
	if ctx == nil {
		ctx = context.Background()
	}
	normalizeConnectionParam(param)
	candidate := &models.Storage{
		Addr: param.Addr, Port: param.Port, Root: param.Root,
		Password: param.Password, Remark: param.Remark, Type: param.Type,
	}
	if param.ID > 0 && candidate.Password == "" {
		existing, err := loadStorage(param.ID)
		if err != nil {
			return err
		}
		candidate.Password = existing.Password
	}
	return testStorageConnectionContext(ctx, candidate)
}

// ProbeManagedLocalConnection checks an existing Panel-managed local database
// without returning its decrypted credential to callers.
func ProbeManagedLocalConnection(ctx context.Context, id int64) error {
	connection, err := loadStorage(id)
	if err != nil {
		return err
	}
	addr := strings.ToLower(strings.TrimSpace(connection.Addr))
	if addr != "127.0.0.1" && addr != "localhost" && addr != "::1" {
		return errors.New("database connection is not local")
	}
	return testStorageConnectionContext(ctx, connection)
}

// EnsureManagedLocalMySQLConnection records the SQL login credential generated
// for a fresh Panel-managed MySQL installation. Existing local connections are
// preserved so upgrades never overwrite an administrator's credential.
func EnsureManagedLocalMySQLConnection(port, username, password string) error {
	port = strings.TrimSpace(port)
	if port == "" {
		port = "3306"
	}
	username = strings.TrimSpace(username)
	if username == "" {
		username = "root"
	}
	portNumber, err := strconv.Atoi(port)
	if portNumber < 1 || portNumber > 65535 {
		return fmt.Errorf("managed local MySQL port must be between 1 and 65535")
	}
	if !managedLocalMySQLUsernamePattern.MatchString(username) {
		return fmt.Errorf("managed local MySQL username is invalid")
	}
	if strings.TrimSpace(password) == "" {
		return fmt.Errorf("managed local MySQL credential is empty")
	}
	var existing models.Storage
	result := app.DB().
		Where("type = ? AND port = ? AND addr IN ?", "mysql", port, []string{"127.0.0.1", "localhost"}).
		First(&existing)
	if result.Error == nil {
		// A user-maintained connection must not be overwritten or allowed to
		// make a successful component installation fail. Only rotate the
		// credential for the connection created by Panel itself.
		if !strings.Contains(existing.Remark, "面板自动管理") {
			return nil
		}
		candidate := &models.Storage{
			Addr:     "127.0.0.1",
			Port:     port,
			Root:     username,
			Password: password,
			Type:     "mysql",
			Remark:   existing.Remark,
		}
		if err := testStorageConnection(candidate); err != nil {
			return fmt.Errorf("verify managed local MySQL connection: %w", err)
		}
		encrypted, err := utils.EncryptCredential(
			password,
			utils.CredentialPurposeStoragePassword,
		)
		if err != nil {
			return err
		}
		updated := app.DB().Model(&models.Storage{}).
			Where("id = ?", existing.ID).
			Updates(map[string]interface{}{
				"addr":        candidate.Addr,
				"port":        candidate.Port,
				"root":        candidate.Root,
				"password":    encrypted,
				"remark":      "本机 MySQL（面板自动管理）",
				"type":        candidate.Type,
				"update_time": time.Now(),
			})
		if updated.Error != nil {
			return fmt.Errorf("update managed local MySQL connection: %w", updated.Error)
		}
		if updated.RowsAffected == 0 {
			return errors.New("managed local MySQL connection was not updated")
		}
		return nil
	}
	if !errors.Is(result.Error, gorm.ErrRecordNotFound) {
		return result.Error
	}
	candidate := &models.Storage{
		Addr:     "127.0.0.1",
		Port:     port,
		Root:     username,
		Password: password,
		Remark:   "本机 MySQL（面板自动管理）",
		Type:     "mysql",
	}
	if err := testStorageConnection(candidate); err != nil {
		return fmt.Errorf("verify managed local MySQL connection: %w", err)
	}
	encrypted, err := utils.EncryptCredential(
		password,
		utils.CredentialPurposeStoragePassword,
	)
	if err != nil {
		return err
	}
	candidate.Password = encrypted
	return app.DB().Create(candidate).Error
}

// MoveManagedLocalMySQLConnection keeps the Panel-managed local connection in
// sync after a successful MySQL listener-port change. User-created
// connections are never rewritten.
func MoveManagedLocalMySQLConnection(previousPort, port string) error {
	previousPort = strings.TrimSpace(previousPort)
	port = strings.TrimSpace(port)
	if previousPort == "" || port == "" || previousPort == port {
		return nil
	}
	var managed models.Storage
	result := app.DB().
		Where("type = ? AND port = ? AND addr IN ?", "mysql", previousPort, []string{"127.0.0.1", "localhost"}).
		First(&managed)
	if errors.Is(result.Error, gorm.ErrRecordNotFound) {
		return nil
	}
	if result.Error != nil {
		return result.Error
	}
	if !strings.Contains(managed.Remark, "面板自动管理") {
		return nil
	}
	var target models.Storage
	targetResult := app.DB().
		Where("type = ? AND port = ? AND addr IN ?", "mysql", port, []string{"127.0.0.1", "localhost"}).
		First(&target)
	if targetResult.Error == nil && target.ID != managed.ID {
		return fmt.Errorf("local MySQL connection already exists on port %s", port)
	}
	if targetResult.Error != nil && !errors.Is(targetResult.Error, gorm.ErrRecordNotFound) {
		return targetResult.Error
	}
	updated := app.DB().Model(&models.Storage{}).
		Where("id = ? AND port = ?", managed.ID, previousPort).
		Updates(map[string]interface{}{"port": port, "update_time": time.Now()})
	if updated.Error != nil {
		return updated.Error
	}
	if updated.RowsAffected == 0 {
		return errors.New("managed local MySQL connection was not moved")
	}
	return nil
}

// ManagedLocalMySQLCredential returns the existing encrypted-at-rest SQL
// credential for a Panel-managed local MySQL instance. Install retries and
// binary repairs must reuse this credential: generating a new password while
// retaining an existing data directory would record a password MySQL never
// applied and make the database appear unreachable after a successful repair.
func ManagedLocalMySQLCredential(port string) (username, password string, found bool, err error) {
	port = strings.TrimSpace(port)
	if port == "" {
		port = "3306"
	}
	var existing models.Storage
	result := app.DB().
		Where("type = ? AND port = ? AND addr IN ? AND remark LIKE ?", "mysql", port, []string{"127.0.0.1", "localhost"}, "%面板自动管理%").
		Order("id ASC").
		First(&existing)
	if errors.Is(result.Error, gorm.ErrRecordNotFound) {
		return "", "", false, nil
	}
	if result.Error != nil {
		return "", "", false, result.Error
	}
	connection, err := loadStorage(existing.ID)
	if err != nil {
		return "", "", false, fmt.Errorf("load managed local MySQL credential: %w", err)
	}
	username = strings.TrimSpace(connection.Root)
	if username == "" {
		username = "root"
	}
	password = connection.Password
	if !managedLocalMySQLUsernamePattern.MatchString(username) || strings.TrimSpace(password) == "" {
		return "", "", false, fmt.Errorf("managed local MySQL credential is incomplete")
	}
	return username, password, true, nil
}

// EnsureManagedLocalRedisConnection records a local Redis instance installed
// by Panel. Redis commonly runs without a password on loopback-only installs,
// so an empty password is valid and is still verified before saving.
func EnsureManagedLocalRedisConnection(port, username, password string) error {
	port = strings.TrimSpace(port)
	if port == "" {
		port = "6379"
	}
	username = strings.TrimSpace(username)
	if username == "" {
		username = "default"
	}
	var existing models.Storage
	result := app.DB().
		Where("type = ? AND port = ? AND addr IN ?", "redis", port, []string{"127.0.0.1", "localhost"}).
		First(&existing)
	if result.Error == nil {
		// User-maintained Redis connections must not be overwritten. The
		// Panel-managed record, however, follows the credentials that were just
		// applied by the component install or upgrade task.
		if !strings.Contains(existing.Remark, "面板自动管理") {
			return nil
		}
		candidate := &models.Storage{
			Addr:     "127.0.0.1",
			Port:     port,
			Root:     username,
			Password: password,
			Type:     "redis",
		}
		if err := testStorageConnection(candidate); err != nil {
			return fmt.Errorf("verify managed local Redis connection: %w", err)
		}
		encrypted, err := utils.EncryptCredential(
			password,
			utils.CredentialPurposeStoragePassword,
		)
		if err != nil {
			return err
		}
		updated := app.DB().Model(&models.Storage{}).
			Where("id = ?", existing.ID).
			Updates(map[string]interface{}{
				"addr":        candidate.Addr,
				"port":        candidate.Port,
				"root":        candidate.Root,
				"password":    encrypted,
				"remark":      managedLocalRedisRemark,
				"type":        candidate.Type,
				"update_time": time.Now(),
			})
		if updated.Error != nil {
			return fmt.Errorf("update managed local Redis connection: %w", updated.Error)
		}
		if updated.RowsAffected == 0 {
			return errors.New("managed local Redis connection was not updated")
		}
		return nil
	}
	if !errors.Is(result.Error, gorm.ErrRecordNotFound) {
		return result.Error
	}
	// A managed Redis port change should move the existing Panel-managed
	// connection instead of leaving a stale record on the previous port.
	var managedExisting models.Storage
	managedResult := app.DB().
		Where("type = ? AND addr IN ? AND remark LIKE ?", "redis", []string{"127.0.0.1", "localhost"}, "%面板自动管理%").
		Order("id DESC").First(&managedExisting)
	if managedResult.Error == nil {
		candidate := &models.Storage{
			Addr:     "127.0.0.1",
			Port:     port,
			Root:     username,
			Password: password,
			Type:     "redis",
		}
		if err := testStorageConnection(candidate); err != nil {
			return fmt.Errorf("verify managed local Redis connection: %w", err)
		}
		encrypted, err := utils.EncryptCredential(
			password,
			utils.CredentialPurposeStoragePassword,
		)
		if err != nil {
			return err
		}
		updated := app.DB().Model(&models.Storage{}).
			Where("id = ?", managedExisting.ID).
			Updates(map[string]interface{}{
				"addr":        candidate.Addr,
				"port":        candidate.Port,
				"root":        candidate.Root,
				"password":    encrypted,
				"remark":      managedLocalRedisRemark,
				"type":        candidate.Type,
				"update_time": time.Now(),
			})
		if updated.Error != nil {
			return fmt.Errorf("update managed local Redis connection: %w", updated.Error)
		}
		if updated.RowsAffected == 0 {
			return errors.New("managed local Redis connection was not updated")
		}
		return nil
	}
	if !errors.Is(managedResult.Error, gorm.ErrRecordNotFound) {
		return managedResult.Error
	}
	candidate := &models.Storage{
		Addr:     "127.0.0.1",
		Port:     port,
		Root:     username,
		Password: password,
		Remark:   managedLocalRedisRemark,
		Type:     "redis",
	}
	if err := testStorageConnection(candidate); err != nil {
		return fmt.Errorf("verify managed local Redis connection: %w", err)
	}
	encrypted, err := utils.EncryptCredential(
		password,
		utils.CredentialPurposeStoragePassword,
	)
	if err != nil {
		return err
	}
	candidate.Password = encrypted
	return app.DB().Create(candidate).Error
}

func GetLibraryCredential(id int64) (*output.DatabaseCredential, error) {
	var library models.Library
	if id <= 0 {
		return nil, fmt.Errorf("database is required")
	}
	if err := app.DB().First(&library, id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, fmt.Errorf("%w: id=%d", ErrLibraryNotFound, id)
		}
		return nil, fmt.Errorf("load database library id=%d: %w", id, err)
	}
	unlock := lockStorageMutation(library.PID)
	defer unlock()
	if err := app.DB().First(&library, id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, fmt.Errorf("%w: id=%d", ErrLibraryNotFound, id)
		}
		return nil, err
	}
	if library.Type != "mysql" || strings.TrimSpace(library.User) == "" {
		return nil, fmt.Errorf("%w: id=%d", ErrLibraryCredentialUnavailable, id)
	}
	password, err := utils.DecryptCredential(
		library.Password,
		utils.CredentialPurposeLibraryPassword,
	)
	if err != nil {
		return nil, fmt.Errorf("%w: decrypt database user credential: %v", ErrLibraryCredentialCorrupt, err)
	}
	return &output.DatabaseCredential{
		LibraryID: library.ID,
		Database:  library.Name,
		Username:  library.User,
		Password:  password,
	}, nil
}

func UpdateLibraryCredential(id int64, password string) (*output.DatabaseCredential, error) {
	var err error
	password = strings.TrimSpace(password)
	if password == "" {
		password, err = utils.GenerateSecurePassword(24)
		if err != nil {
			return nil, err
		}
	}
	if err := input.ValidateDatabaseUserPassword(password); err != nil {
		return nil, err
	}
	var library models.Library
	if id <= 0 {
		return nil, fmt.Errorf("database is required")
	}
	if err := app.DB().First(&library, id).Error; err != nil {
		return nil, err
	}
	unlock := lockStorageMutation(library.PID)
	defer unlock()
	if err := app.DB().First(&library, id).Error; err != nil {
		return nil, err
	}
	if library.Type != "mysql" || strings.TrimSpace(library.User) == "" {
		return nil, fmt.Errorf("database does not have a managed MySQL account")
	}
	oldPassword, err := utils.DecryptCredential(
		library.Password,
		utils.CredentialPurposeLibraryPassword,
	)
	if err != nil {
		return nil, fmt.Errorf("decrypt current database user credential: %w", err)
	}
	connection, err := loadStorage(library.PID)
	if err != nil {
		return nil, err
	}
	op, err := newStorageOP(connection, "")
	if err != nil {
		return nil, err
	}
	if err := op.UpdateLibraryPassword(&library, password); err != nil {
		if oldPassword != "" {
			_ = op.UpdateLibraryPassword(&library, oldPassword)
		}
		return nil, err
	}
	encrypted, err := utils.EncryptCredential(
		password,
		utils.CredentialPurposeLibraryPassword,
	)
	if err != nil {
		if oldPassword != "" {
			_ = op.UpdateLibraryPassword(&library, oldPassword)
		}
		return nil, err
	}
	if err := app.DB().Model(&models.Library{}).
		Where("id = ?", library.ID).
		Update("password", encrypted).Error; err != nil {
		if oldPassword != "" {
			_ = op.UpdateLibraryPassword(&library, oldPassword)
		}
		return nil, fmt.Errorf("save database user credential: %w", err)
	}
	return &output.DatabaseCredential{
		LibraryID: library.ID,
		Database:  library.Name,
		Username:  library.User,
		Password:  password,
	}, nil
}

func testStorageConnection(storage *models.Storage) error {
	return testStorageConnectionContext(context.Background(), storage)
}

func testStorageConnectionContext(ctx context.Context, storage *models.Storage) error {
	if ctx == nil {
		ctx = context.Background()
	}
	lib := ""
	if storage.Type == "mysql" {
		lib = "information_schema"
	}
	op, err := newStorageOP(storage, lib)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrConnectionTestFailed, err)
	}
	var connectErr error
	if contextual, ok := op.(interface {
		ConnectContext(context.Context) error
	}); ok {
		connectErr = contextual.ConnectContext(ctx)
	} else {
		connectErr = op.Connect()
	}
	if connectErr != nil {
		return fmt.Errorf("%w: %w", ErrConnectionTestFailed, connectErr)
	}
	return op.Close()
}

func loadStorage(id int64) (*models.Storage, error) {
	if id <= 0 {
		return nil, ErrConnectionNotFound
	}
	var storage models.Storage
	if err := visibleStorageConnections(app.DB()).First(&storage, id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrConnectionNotFound
		}
		return nil, err
	}
	if storage.Password != "" {
		password, err := utils.DecryptCredential(
			storage.Password,
			utils.CredentialPurposeStoragePassword,
		)
		if err != nil {
			return nil, fmt.Errorf("decrypt database connection credential: %w", err)
		}
		storage.Password = password
	}
	return &storage, nil
}

func normalizeConnectionParam(param *input.AddParam) {
	param.Addr = strings.TrimSpace(param.Addr)
	param.Port = strings.TrimSpace(param.Port)
	param.Root = strings.TrimSpace(param.Root)
	param.Remark = strings.TrimSpace(param.Remark)
	param.Type = strings.ToLower(strings.TrimSpace(param.Type))
}

func storageConnectionOutput(item *models.Storage) output.StorageConnection {
	return output.StorageConnection{
		ID: item.ID, Addr: item.Addr, Port: item.Port, Username: item.Root, Root: item.Root,
		Remark: item.Remark, Type: item.Type,
		PasswordConfigured: item.Password != "",
		Managed:            strings.Contains(item.Remark, "面板自动管理"),
		CreateTime:         item.CreateTime, UpdateTime: item.UpdateTime,
	}
}

// RebuildLocalConnection is an explicit metadata repair. Existing connections
// and server credentials are never changed. Local client credentials may only
// be read after the super-admin has explicitly opted into that source.
func RebuildLocalConnection(ctx context.Context, storageType string, readLocalClientConfig bool) (output.StorageConnection, error) {
	if storageType != "mysql" && storageType != "redis" {
		return output.StorageConnection{}, errors.New("只支持重建本机 MySQL 或 Redis 连接")
	}
	unlock := lockStorageMutation(0)
	defer unlock()
	keys := models.DatabaseSoftwareKeys
	if storageType == "redis" {
		keys = []string{"redis"}
	}
	var installed models.Software
	if err := app.DB().WithContext(ctx).Where("installed = ? AND (`key` IN ? OR component IN ?)", true, keys, keys).
		Order("install_time DESC").First(&installed).Error; err != nil {
		return output.StorageConnection{}, errors.New("未找到已接管或受管的本机数据库，请先安装或接管实例")
	}
	port := strings.TrimSpace(installed.HttpPort)
	var parameters map[string]string
	_ = json.Unmarshal([]byte(installed.RuntimeParamsJSON), &parameters)
	if port == "" {
		port = firstNonEmpty(parameters["port"], parameters[storageType+"-port"])
	}
	if port == "" {
		port = map[string]string{"mysql": "3306", "redis": "6379"}[storageType]
	}
	var existing models.Storage
	err := app.DB().WithContext(ctx).Where("type = ? AND port = ? AND addr IN ?", storageType, port, []string{"127.0.0.1", "localhost", "::1"}).First(&existing).Error
	if err == nil {
		connection, loadErr := loadStorage(existing.ID)
		if loadErr != nil {
			return output.StorageConnection{}, errors.New("已有本机连接凭据无法读取，请编辑该连接；未覆盖原记录")
		}
		if err := testStorageConnectionContext(ctx, connection); err != nil {
			return output.StorageConnection{}, errors.New("已有本机连接未通过实际连接验证，请检查服务、端口和凭据并编辑该连接；未覆盖原记录")
		}
		return storageConnectionOutput(&existing), nil
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return output.StorageConnection{}, err
	}
	username := map[string]string{"mysql": "root", "redis": "default"}[storageType]
	password := firstNonEmpty(installed.RootPwd, installedSoftwareCredential(installed.CredentialCiphertext, storageType+"-password"))
	if storageType == "mysql" && password == "" && readLocalClientConfig {
		user, pass, clientPort := localMySQLClientCredential()
		if pass != "" {
			username, password = user, pass
			if installed.HttpPort == "" && parameters["port"] == "" && parameters["mysql-port"] == "" && clientPort != "" {
				port = clientPort
			}
		}
	}
	request := &input.AddParam{Addr: "127.0.0.1", Port: port, Root: username, Password: password, Type: storageType, Remark: "本机 " + storageType + "（面板自动管理）"}
	if err := AddContext(ctx, request); err != nil {
		if errors.Is(err, ErrConnectionAlreadyExists) {
			// A concurrent ordinary connection creation takes precedence.
		} else if password == "" {
			return output.StorageConnection{}, errors.New("未找到可验证的本机数据库凭据，请添加本机连接并填写现有密码；原数据库密码未修改")
		} else {
			return output.StorageConnection{}, errors.New("本机数据库连接验证失败，请检查服务、端口及现有凭据后重试；原数据库密码未修改")
		}
	}
	if err := app.DB().WithContext(ctx).Where("type = ? AND port = ? AND addr = ?", storageType, port, "127.0.0.1").First(&existing).Error; err != nil {
		return output.StorageConnection{}, err
	}
	return storageConnectionOutput(&existing), nil
}

func localMySQLClientCredential() (string, string, string) {
	const path = "/root/.my.cnf"
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > 64<<10 || info.Mode().Perm()&0077 != 0 {
		return "", "", ""
	}
	owner, ok := info.Sys().(*syscall.Stat_t)
	if !ok || owner.Uid != 0 {
		return "", "", ""
	}
	config, err := ini.Load(path)
	if err != nil {
		return "", "", ""
	}
	section := config.Section("client")
	if section.Key("password").String() == "" {
		return "", "", ""
	}
	return section.Key("user").MustString("root"), section.Key("password").String(), section.Key("port").String()
}

func ensureRecordedLocalMySQLConnection() (*models.Storage, error) {
	var installed models.Software
	if err := app.DB().
		Where("`key` IN ? AND installed = ?", models.DatabaseSoftwareKeys, true).
		Order("install_time DESC").
		First(&installed).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}
	if installed.Origin == models.SoftwareOriginOneinstackScript {
		return nil, nil
	}
	password := strings.TrimSpace(installed.RootPwd)
	if password == "" {
		password = installedSoftwareCredential(installed.CredentialCiphertext, "mysql-password")
	}
	if password == "" {
		return nil, nil
	}
	if err := EnsureManagedLocalMySQLConnection("3306", "root", password); err != nil {
		return nil, nil
	}
	var restored models.Storage
	if err := app.DB().
		Where("type = ? AND port = ? AND addr = ?", "mysql", "3306", "127.0.0.1").
		First(&restored).Error; err != nil {
		return nil, err
	}
	return &restored, nil
}

func ensureRecordedLocalRedisConnection() (*models.Storage, error) {
	var installed models.Software
	if err := app.DB().
		Where("`key` = ? AND installed = ?", "redis", true).
		Order("install_time DESC").
		First(&installed).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}
	if installed.Origin == models.SoftwareOriginOneinstackScript {
		return nil, nil
	}
	port := strings.TrimSpace(installed.HttpPort)
	if port == "" {
		port = "6379"
	}
	if err := EnsureManagedLocalRedisConnection(
		port,
		"default",
		firstNonEmpty(strings.TrimSpace(installed.RootPwd), installedSoftwareCredential(installed.CredentialCiphertext, "redis-password")),
	); err != nil {
		// A manually changed password or ACL must not make remote connections
		// disappear from the list. Administrators can add the local instance as
		// a regular connection with the current credential.
		return nil, nil
	}
	var restored models.Storage
	if err := app.DB().
		Where("type = ? AND port = ? AND addr = ?", "redis", port, "127.0.0.1").
		First(&restored).Error; err != nil {
		return nil, err
	}
	return &restored, nil
}

func installedSoftwareCredential(ciphertext, key string) string {
	if strings.TrimSpace(ciphertext) == "" {
		return ""
	}
	plaintext, err := utils.DecryptCredential(ciphertext, utils.CredentialPurposeSoftwareInstall)
	if err != nil {
		return ""
	}
	var values map[string]string
	if json.Unmarshal([]byte(plaintext), &values) != nil {
		return ""
	}
	target := strings.NewReplacer("-", "", "_", "", ".", "").Replace(strings.ToLower(strings.TrimSpace(key)))
	for name, value := range values {
		candidate := strings.NewReplacer("-", "", "_", "", ".", "").Replace(strings.ToLower(strings.TrimSpace(name)))
		if candidate == target {
			return value
		}
	}
	return ""
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

func libraryOutput(item *models.Library) output.DatabaseLibrary {
	return output.DatabaseLibrary{
		ID: item.ID, PID: item.PID, Name: item.Name, User: item.User,
		PasswordConfigured: item.Password != "", Encoding: item.Encoding,
		Capacity: item.Capacity, CapacitySource: item.CapacitySource, PAddr: item.PAddr, Type: item.Type,
		CreateTime: item.CreateTime,
	}
}

func libraryPageOutput(
	page *services.PaginatedResult[models.Library],
) *services.PaginatedResult[output.DatabaseLibrary] {
	data := make([]output.DatabaseLibrary, 0, len(page.Data))
	for i := range page.Data {
		data = append(data, libraryOutput(&page.Data[i]))
	}
	return &services.PaginatedResult[output.DatabaseLibrary]{
		Data: data, Total: page.Total, Page: page.Page,
		PageSize: page.PageSize, TotalPages: page.TotalPages,
	}
}

func isSystemDatabase(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "information_schema", "mysql", "performance_schema", "sys":
		return true
	default:
		return false
	}
}
