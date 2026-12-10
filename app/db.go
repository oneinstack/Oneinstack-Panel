package app

import (
	"context"
	cryptorand "crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"oneinstack/internal/crypto"
	"oneinstack/internal/models"
	accessservice "oneinstack/internal/services/access"
	"oneinstack/utils"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
	sqlitelib "modernc.org/sqlite/lib"
)

var bundledCatalogVersions = map[string][]string{
	"db":        {"8.0.45"},
	"redis":     {"7.4.8"},
	"webserver": {"1.28.2"},
	"php":       {"8.1", "8.2", "8.3"},
	"firewalld": {"0.3.0", "1.3.0", "2.1.1"},
}

var ErrInitialAdminExists = errors.New("administrator user already exists")
var ErrDatabaseCorrupt = errors.New("面板数据库损坏，请从经过验证的备份恢复")

func IsDatabaseCorrupt(err error) bool {
	if errors.Is(err, ErrDatabaseCorrupt) {
		return true
	}
	var sqliteError interface{ Code() int }
	if !errors.As(err, &sqliteError) {
		return false
	}
	switch sqliteError.Code() & 0xff {
	case sqlitelib.SQLITE_CORRUPT, sqlitelib.SQLITE_NOTADB:
		return true
	default:
		return false
	}
}

const bootstrapCredentialsFileName = ".bootstrap-credentials"

// BootstrapCredentials is intentionally short-lived. The file containing it
// is created with mode 0600 and is removed by one default after the first
// non-peek read.
type BootstrapCredentials struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

func ensureOneDir() error {
	dirPath := GetBasePath()
	if err := os.MkdirAll(dirPath, 0755); err != nil {
		return fmt.Errorf("create data directory %s: %w", dirPath, err)
	}
	return nil
}

// Initialize performs the filesystem and database setup required by commands
// that use application state. Package imports intentionally have no side effects,
// so tests and read-only tooling can load the application without writing to
// /usr/local.
func Initialize() error {
	if err := ensureOneDir(); err != nil {
		return err
	}
	if _, err := LoadConfig(); err != nil {
		return err
	}
	return InitDB(filepath.Join(GetBasePath(), "myadmin.db"))
}

func InitDB(dbPath string) error {
	dbInitMu.Lock()
	defer dbInitMu.Unlock()

	gc := &gorm.Config{}
	gc.Logger = logger.Default.LogMode(logger.Error)
	if ENV == "debug" /*|| runtime.GOOS == "darwin" */ {
		gc.Logger = logger.Default.LogMode(logger.Info)
	}

	separator := "?"
	if strings.Contains(dbPath, "?") {
		separator = "&"
	}
	dsn := dbPath + separator +
		"_pragma=busy_timeout(10000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)"
	d, err := gorm.Open(sqlite.Open(dsn), gc)
	if err != nil {
		if IsDatabaseCorrupt(err) {
			return fmt.Errorf("%w: %w", ErrDatabaseMigration, ErrDatabaseCorrupt)
		}
		return err
	}
	sqlDB, err := d.DB()
	if err != nil {
		return fmt.Errorf("open database pool: %w", err)
	}
	// SQLite has one writer. Keep a small pool for concurrent reads while the
	// busy timeout serializes short task, audit, and session writes.
	sqlDB.SetMaxOpenConns(8)
	sqlDB.SetMaxIdleConns(4)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	var integrity string
	checkErr := sqlDB.QueryRowContext(ctx, "PRAGMA quick_check(1)").Scan(&integrity)
	cancel()
	switch {
	case IsDatabaseCorrupt(checkErr) || (checkErr == nil && integrity != "ok"):
		_ = sqlDB.Close()
		return fmt.Errorf("%w: %w", ErrDatabaseMigration, ErrDatabaseCorrupt)
	case checkErr != nil:
		log.Printf("database startup quick_check did not complete: %v", checkErr)
	}
	setDB(d)
	// 检查是否存在用户，如果不存在提示创建管理员
	err = createTables()
	if err != nil {
		if IsDatabaseCorrupt(err) {
			return fmt.Errorf("%w: %w", ErrDatabaseMigration, ErrDatabaseCorrupt)
		}
		if errors.Is(err, ErrDatabaseMigration) {
			return fmt.Errorf("migrate database: %w", err)
		}
		return fmt.Errorf("%w: migrate database: %v", ErrDatabaseMigration, err)
	}

	return nil
}

func createTables() error {
	err := db.AutoMigrate(&models.System{})
	if err != nil {
		return err
	}
	err = db.AutoMigrate(&models.User{})
	if err != nil {
		return err
	}
	err = db.AutoMigrate(
		&models.Role{},
		&models.Permission{},
		&models.RolePermission{},
		&models.UserRole{},
		&models.Menu{},
		&models.MenuPermission{},
	)
	if err != nil {
		return err
	}
	err = db.AutoMigrate(&models.UserSession{}, &models.UserMFA{})
	if err != nil {
		return err
	}
	err = db.AutoMigrate(&models.Storage{})
	if err != nil {
		return err
	}
	err = db.AutoMigrate(&models.ContainerRegistry{})
	if err != nil {
		return err
	}
	if err := initContainerRegistry(); err != nil {
		return err
	}
	err = db.AutoMigrate(&models.ContainerComposeTemplate{})
	if err != nil {
		return err
	}
	err = db.AutoMigrate(&models.ContainerTask{}, &models.ContainerTaskEvent{})
	if err != nil {
		return err
	}
	if err := migrateContainerTasks(); err != nil {
		return err
	}
	err = db.AutoMigrate(&models.Library{})
	if err != nil {
		return err
	}
	err = db.AutoMigrate(
		&models.DatabaseTask{},
		&models.DatabaseBackup{},
		&models.DatabaseOperationLock{},
	)
	if err != nil {
		return err
	}
	if err := migrateStoredCredentials(); err != nil {
		return err
	}
	err = db.AutoMigrate(&models.Software{}, &models.SoftwareCatalogState{})
	if err != nil {
		return err
	}
	if err := migrateSoftwareInstallCredentials(); err != nil {
		return err
	}
	err = db.AutoMigrate(
		&models.SoftwareTask{},
		&models.SoftwareTaskEvent{},
		&models.ComponentOperationLock{},
		&models.RuntimeGroupOperationLock{},
		&models.SoftwareConfigurationHistory{},
	)
	if err != nil {
		return err
	}
	err = db.AutoMigrate(
		&models.Website{},
		&models.WebsiteSetting{},
		&models.WebsiteTrafficDaily{},
		&models.WebsiteTrafficCursor{},
	)
	if err != nil {
		return err
	}
	if err := db.Model(&models.Website{}).
		Where("engine = '' OR engine IS NULL").
		Update("engine", "nginx").Error; err != nil {
		return err
	}
	err = db.AutoMigrate(
		&models.WebsiteTask{},
		&models.WebsiteBackup{},
		&models.WebsiteOperationLock{},
	)
	if err != nil {
		return err
	}
	err = db.AutoMigrate(
		&models.Certificate{},
		&models.ManagedCertificate{},
		&models.CertificateBinding{},
		&models.DNSAccount{},
		&models.CertificateTask{},
		&models.CertificateOperationLock{},
	)
	if err != nil {
		return err
	}
	if err := migrateManagedCertificates(); err != nil {
		return err
	}
	if err := migrateCertificateBindingSchema(); err != nil {
		return err
	}
	err = db.AutoMigrate(&models.Remark{})
	if err != nil {
		return err
	}
	err = db.AutoMigrate(&models.Dictionary{})
	if err != nil {
		return err
	}
	err = db.AutoMigrate(
		&models.IptablesRule{},
		&models.FirewallPortForward{},
		&models.FirewallAutoBlockConfig{},
		&models.Fail2banPolicy{},
		&models.Fail2banBan{},
		&models.SecurityIncident{},
		&models.Fail2banTask{},
		&models.Fail2banTaskEvent{},
		&models.Fail2banState{},
	)
	if err != nil {
		return err
	}
	if err = db.Model(&models.IptablesRule{}).
		Where("rule_type IS NULL OR rule_type = ''").
		Update("rule_type", "port").Error; err != nil {
		return err
	}
	err = db.AutoMigrate(&models.CronJob{})
	if err != nil {
		return err
	}
	err = db.AutoMigrate(&models.JobExecution{})
	if err != nil {
		return err
	}
	err = initSoftware()
	if err != nil {
		return err
	}
	err = initDic()
	if err != nil {
		return err
	}
	err = initRemark()
	if err != nil {
		return err
	}
	err = InitSystem()
	if err != nil {
		return err
	}
	// 登录日志
	err = db.AutoMigrate(&models.SystemLog{})
	if err != nil {
		return err
	}
	err = db.AutoMigrate(&models.AuditEvent{}, &models.AuditCheckpoint{}, &models.AuditChainState{})
	if err != nil {
		return err
	}
	err = db.AutoMigrate(&models.OperationPreview{})
	if err != nil {
		return err
	}
	if err := db.AutoMigrate(&models.ArtifactCleanupTask{}); err != nil {
		return err
	}
	err = db.AutoMigrate(&models.ConfigurationSnapshot{})
	if err != nil {
		return err
	}
	if err := db.AutoMigrate(&models.ApprovalRequest{}); err != nil {
		return err
	}
	err = db.AutoMigrate(
		&models.MetricSample{},
		&models.MonitorRule{},
		&models.MonitorAlertState{},
		&models.MonitorAlertEvent{},
		&models.ComponentHealthState{},
		&models.NotificationChannel{},
		&models.NotificationDelivery{},
	)
	if err != nil {
		return err
	}
	if err := db.AutoMigrate(&models.RuntimeLogEntry{}); err != nil {
		return err
	}
	if err := db.AutoMigrate(&models.FileShare{}); err != nil {
		return err
	}
	if err := db.AutoMigrate(&models.TranslationCache{}); err != nil {
		return err
	}
	if err := db.AutoMigrate(&models.FileFavorite{}); err != nil {
		return err
	}
	if err := migrateFileArchiveTasks(); err != nil {
		return err
	}
	if err := db.AutoMigrate(&models.BastionServer{}, &models.BastionMetricSample{}); err != nil {
		return err
	}
	if err := db.AutoMigrate(
		&models.ClusterNode{},
		&models.ClusterNodeMetric{},
		&models.ClusterHealthResource{},
		&models.ClusterPolicy{},
		&models.ClusterTask{},
		&models.ClusterTaskEvent{},
		&models.ClusterBatchOperation{},
		&models.ClusterBatchPreview{},
	); err != nil {
		return err
	}
	if err := migrateClusterSchema(); err != nil {
		return err
	}
	if err := initFailureOutbox(db); err != nil {
		return err
	}
	if err := accessservice.SeedBuiltin(db); err != nil {
		return err
	}
	return nil
}

func migrateManagedCertificates() error {
	var legacy []models.Certificate
	if err := db.Where("managed_id IS NULL OR managed_id = ''").Find(&legacy).Error; err != nil {
		return fmt.Errorf("list legacy certificates: %w", err)
	}
	for _, certificate := range legacy {
		managed := models.ManagedCertificate{
			ID: certificate.ID, Provider: certificate.Provider, Domains: certificate.Domains,
			Email: certificate.Email, DirectoryURL: certificate.DirectoryURL,
			ChallengeType: certificate.ChallengeType, DNSAccountID: certificate.DNSAccountID,
			CertificatePath: certificate.CertificatePath, PrivateKeyPath: certificate.PrivateKeyPath,
			SerialNumber: certificate.SerialNumber, Issuer: certificate.Issuer, Algorithm: "unknown",
			Status: certificate.Status, AutoRenew: certificate.AutoRenew, RenewBeforeDays: certificate.RenewBeforeDays,
			NotBefore: certificate.NotBefore, NotAfter: certificate.NotAfter, Remark: "",
			LastRenewAt: certificate.LastRenewAt, NextRenewAt: certificate.NextRenewAt, LastError: certificate.LastError,
			CreatedAt: certificate.CreatedAt, UpdatedAt: certificate.UpdatedAt,
		}
		if managed.RenewBeforeDays == 0 {
			managed.RenewBeforeDays = 30
		}
		migrationErr := db.Transaction(func(tx *gorm.DB) error {
			if err := tx.Where("id = ?", managed.ID).First(&models.ManagedCertificate{}).Error; err != nil {
				if !errors.Is(err, gorm.ErrRecordNotFound) {
					return err
				}
				if err := tx.Create(&managed).Error; err != nil {
					return err
				}
			}
			return tx.Model(&models.Certificate{}).Where("id = ?", certificate.ID).Update("managed_id", managed.ID).Error
		})
		if migrationErr != nil {
			return fmt.Errorf("migrate legacy certificate %s: %w", certificate.ID, migrationErr)
		}
	}
	return nil
}

func migrateContainerTasks() error {
	if err := db.Model(&models.ContainerTask{}).
		Where("operation IS NULL OR operation = ''").
		Update("operation", models.ContainerTaskOperationCreate).Error; err != nil {
		return fmt.Errorf("backfill container task operation: %w", err)
	}
	// Legacy container tasks only persisted status. The new phase column uses
	// the same values for the existing task lifecycle states.
	if err := db.Model(&models.ContainerTask{}).
		Where("phase = 'queued' AND status <> 'queued'").
		Update("phase", gorm.Expr("status")).Error; err != nil {
		return fmt.Errorf("backfill container task phase: %w", err)
	}
	return nil
}

func initContainerRegistry() error {
	var registry models.ContainerRegistry
	result := db.Where("name = ?", "Docker Hub").First(&registry)
	if result.Error == nil {
		return nil
	}
	if !errors.Is(result.Error, gorm.ErrRecordNotFound) {
		return result.Error
	}
	return db.Create(&models.ContainerRegistry{
		Name: "Docker Hub", Address: "docker.io", Protocol: "https",
		Status: models.RegistryStatusSuccess,
	}).Error
}

func migrateStoredCredentials() error {
	type credentialRecord struct {
		table   string
		purpose string
		id      int64
		value   string
	}
	var storages []models.Storage
	if err := db.Select("id", "password").
		Where("password <> ''").
		Find(&storages).Error; err != nil {
		return fmt.Errorf("list storage credentials: %w", err)
	}
	var libraries []models.Library
	if err := db.Select("id", "password").
		Where("password <> ''").
		Find(&libraries).Error; err != nil {
		return fmt.Errorf("list library credentials: %w", err)
	}
	records := make([]credentialRecord, 0, len(storages)+len(libraries))
	for _, record := range storages {
		records = append(records, credentialRecord{
			table:   "storages",
			purpose: utils.CredentialPurposeStoragePassword,
			id:      record.ID,
			value:   record.Password,
		})
	}
	for _, record := range libraries {
		records = append(records, credentialRecord{
			table:   "libraries",
			purpose: utils.CredentialPurposeLibraryPassword,
			id:      record.ID,
			value:   record.Password,
		})
	}
	if len(records) == 0 {
		return nil
	}
	if !utils.CredentialCipherReady() {
		return errors.New("stored database credentials exist but credential encryption key is not configured")
	}
	return db.Transaction(func(tx *gorm.DB) error {
		for _, record := range records {
			if utils.IsEncryptedCredential(record.value) {
				if _, err := utils.DecryptCredential(record.value, record.purpose); err != nil {
					return fmt.Errorf(
						"validate encrypted credential in %s record %d: %w",
						record.table,
						record.id,
						err,
					)
				}
				continue
			}
			encrypted, err := utils.EncryptCredential(record.value, record.purpose)
			if err != nil {
				return fmt.Errorf("encrypt credential in %s record %d: %w", record.table, record.id, err)
			}
			if err := tx.Table(record.table).
				Where("id = ?", record.id).
				UpdateColumn("password", encrypted).Error; err != nil {
				return fmt.Errorf("persist encrypted credential in %s record %d: %w", record.table, record.id, err)
			}
		}
		return nil
	})
}

func migrateSoftwareInstallCredentials() error {
	var rows []models.Software
	if err := db.
		Where("installed = ? AND COALESCE(credential_params_ciphertext, '') = ''", true).
		Find(&rows).Error; err != nil {
		return fmt.Errorf("list software install credentials: %w", err)
	}
	for _, row := range rows {
		component := strings.ToLower(strings.TrimSpace(row.Component))
		if component == "" {
			component = strings.ToLower(strings.TrimSpace(row.Key))
		}
		secretKey := ""
		storageType := ""
		defaultPort := ""
		switch component {
		case "db", "mysql", "mariadb", "percona":
			secretKey, storageType, defaultPort = "mysql-password", "mysql", "3306"
		case "redis":
			secretKey, storageType, defaultPort = "redis-password", "redis", "6379"
		case "mongodb":
			secretKey = "mongodb-admin-password"
		}
		if secretKey == "" {
			continue
		}
		password := ""
		if storageType != "" {
			port := strings.TrimSpace(row.HttpPort)
			if port == "" {
				port = softwareRuntimeParameter(row.RuntimeParamsJSON, "port", storageType+"-port")
			}
			if port == "" {
				port = defaultPort
			}
			var storage models.Storage
			result := db.
				Where("type = ? AND port = ? AND addr IN ? AND remark LIKE ?", storageType, port, []string{"127.0.0.1", "localhost"}, "%面板自动管理%").
				Order("id ASC").First(&storage)
			if result.Error == nil && strings.TrimSpace(storage.Password) != "" {
				decrypted, err := utils.DecryptCredential(storage.Password, utils.CredentialPurposeStoragePassword)
				if err != nil {
					return fmt.Errorf("decrypt managed %s credential for software %d: %w", storageType, row.Id, err)
				}
				password = decrypted
			} else if result.Error != nil && !errors.Is(result.Error, gorm.ErrRecordNotFound) {
				return fmt.Errorf("read managed %s credential for software %d: %w", storageType, row.Id, result.Error)
			}
		}
		if password == "" {
			password = row.RootPwd
		}
		if password == "" {
			continue
		}
		encoded, err := json.Marshal(map[string]string{secretKey: password})
		if err != nil {
			return fmt.Errorf("encode software credential migration for %d: %w", row.Id, err)
		}
		ciphertext, err := utils.EncryptCredential(string(encoded), utils.CredentialPurposeSoftwareInstall)
		if err != nil {
			return fmt.Errorf("encrypt software credential migration for %d: %w", row.Id, err)
		}
		if err := db.Model(&models.Software{}).Where("id = ?", row.Id).Updates(map[string]interface{}{
			"credential_params_ciphertext": ciphertext,
			"root_pwd":                     "",
		}).Error; err != nil {
			return fmt.Errorf("save software credential migration for %d: %w", row.Id, err)
		}
	}
	return nil
}

func softwareRuntimeParameter(raw string, names ...string) string {
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	var values map[string]string
	if json.Unmarshal([]byte(raw), &values) != nil {
		return ""
	}
	for _, name := range names {
		target := strings.NewReplacer("-", "", "_", "", ".", "").Replace(strings.ToLower(strings.TrimSpace(name)))
		for key, value := range values {
			candidate := strings.NewReplacer("-", "", "_", "", ".", "").Replace(strings.ToLower(strings.TrimSpace(key)))
			if candidate == target && strings.TrimSpace(value) != "" {
				return strings.TrimSpace(value)
			}
		}
	}
	return ""
}

func initSoftware() error {
	softToSeed := []*models.Software{
		{
			Name:      "Mysql",
			Key:       "db",
			Icon:      "data:image/png;base64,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",
			Type:      "",
			Status:    0,
			Resource:  "local",
			Installed: false,
			Describe:  "Mysql数据库",

			Version: "5.7",
			Tags:    "数据库",
			Params: `
	[{
		"key": "port",
		"name": "port",
		"rule": "port",
		"required": "true",
		"type": "number"
	},
	{
		"key": "pwd",
		"name": "pwd",
		"rule": "pwd",
		"required": "true",
		"type": "input"
	},
	{
		"key": "username",
		"name": "username",
		"rule": "username",
		"required": "true",
		"type": "username"
	}]`,
		},
		{
			Name:      "Mysql",
			Key:       "db",
			Icon:      "data:image/png;base64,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",
			Type:      "",
			Status:    0,
			Resource:  "local",
			Installed: false,
			Version:   "8.0",
			Describe:  "Mysql数据库",

			Tags: "数据库",
			Params: `
	[{
		"key": "port",
		"name": "port",
		"rule": "port",
		"required": "true",
		"type": "number"
	},
	{
		"key": "pwd",
		"name": "pwd",
		"rule": "pwd",
		"required": "true",
		"type": "input"
	},
	{
		"key": "username",
		"name": "username",
		"rule": "username",
		"required": "true",
		"type": "username"
	}]`,
		},
		{
			Name:      "Redis",
			Key:       "redis",
			Icon:      "data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAUAAAAFACAMAAAD6TlWYAAAAGXRFWHRTb2Z0d2FyZQBBZG9iZSBJbWFnZVJlYWR5ccllPAAAA3hpVFh0WE1MOmNvbS5hZG9iZS54bXAAAAAAADw/eHBhY2tldCBiZWdpbj0i77u/IiBpZD0iVzVNME1wQ2VoaUh6cmVTek5UY3prYzlkIj8+IDx4OnhtcG1ldGEgeG1sbnM6eD0iYWRvYmU6bnM6bWV0YS8iIHg6eG1wdGs9IkFkb2JlIFhNUCBDb3JlIDUuNi1jMTM4IDc5LjE1OTgyNCwgMjAxNi8wOS8xNC0wMTowOTowMSAgICAgICAgIj4gPHJkZjpSREYgeG1sbnM6cmRmPSJodHRwOi8vd3d3LnczLm9yZy8xOTk5LzAyLzIyLXJkZi1zeW50YXgtbnMjIj4gPHJkZjpEZXNjcmlwdGlvbiByZGY6YWJvdXQ9IiIgeG1sbnM6eG1wTU09Imh0dHA6Ly9ucy5hZG9iZS5jb20veGFwLzEuMC9tbS8iIHhtbG5zOnN0UmVmPSJodHRwOi8vbnMuYWRvYmUuY29tL3hhcC8xLjAvc1R5cGUvUmVzb3VyY2VSZWYjIiB4bWxuczp4bXA9Imh0dHA6Ly9ucy5hZG9iZS5jb20veGFwLzEuMC8iIHhtcE1NOk9yaWdpbmFsRG9jdW1lbnRJRD0ieG1wLmRpZDo4ZGIyMWU1Yy1iNzVkLTQzMzQtOGFiOC01NWYxOThhYTg5MzgiIHhtcE1NOkRvY3VtZW50SUQ9InhtcC5kaWQ6NjNCNDBCNzA1QzEyMTFFNzhENUREREUyODY3MDhERTEiIHhtcE1NOkluc3RhbmNlSUQ9InhtcC5paWQ6NjNCNDBCNkY1QzEyMTFFNzhENUREREUyODY3MDhERTEiIHhtcDpDcmVhdG9yVG9vbD0iQWRvYmUgUGhvdG9zaG9wIENDIDIwMTcgKE1hY2ludG9zaCkiPiA8eG1wTU06RGVyaXZlZEZyb20gc3RSZWY6aW5zdGFuY2VJRD0ieG1wLmlpZDowZWMyMTFlYy03NGYyLTRmZDAtODkxZi1hYjRlYWRmYWVkNzciIHN0UmVmOmRvY3VtZW50SUQ9InhtcC5kaWQ6OGRiMjFlNWMtYjc1ZC00MzM0LThhYjgtNTVmMTk4YWE4OTM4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",
			Type:      "",
			Status:    0,
			Resource:  "local",
			Installed: false,
			Version:   "7.2.3",
			Describe:  "Redis缓存",
			Tags:      "数据库",
			Params:    "",
		},
		{
			Name:      "Nginx",
			Key:       "webserver",
			Icon:      "data:image/png;base64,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",
			Type:      "",
			Status:    0,
			Resource:  "local",
			Installed: false,
			Version:   "1.24.0",
			Describe:  "Nginx代理服务",
			Tags:      "web服务器",
			Params:    "",
		},
		{
			Name:      "PHP",
			Key:       "php",
			Icon:      "data:image/png;base64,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",
			Type:      "",
			Status:    0,
			Resource:  "local",
			Installed: false,
			Version:   "5.6",
			Tags:      "运行环境",
			Params:    "",
		},
		{
			Name:      "PHP",
			Key:       "php",
			Icon:      "data:image/png;base64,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",
			Type:      "",
			Status:    0,
			Resource:  "local",
			Installed: false,
			Version:   "7.4",
			Tags:      "运行环境",
			Params:    "",
		},
		{
			Name:      "PHP",
			Key:       "php",
			Icon:      "data:image/png;base64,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",
			Type:      "",
			Status:    0,
			Resource:  "local",
			Installed: false,
			Version:   "8.1",
			Tags:      "php",
			Params:    "",
		},
		{
			Name:      "phpmyadmin",
			Key:       "phpmyadmin",
			Icon:      "data:image/png;base64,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",
			Type:      "",
			Status:    0,
			Resource:  "local",
			Installed: false,
			Version:   "5.2.1",
			Tags:      "php",
			Params:    "",
		},
		{
			Name:      "Java",
			Key:       "java",
			Icon:      "data:image/png;base64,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",
			Type:      "",
			Status:    0,
			Resource:  "local",
			Installed: false,
			Version:   "11",
			Tags:      "运行环境",
			Params:    "",
		},
		{
			Name:      "Java",
			Key:       "java",
			Icon:      "data:image/png;base64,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",
			Type:      "",
			Status:    0,
			Resource:  "local",
			Installed: false,
			Version:   "18",
			Tags:      "运行环境",
			Params:    "",
		},
	}
	var soft models.Software
	result := db.Where("resource = ?", "local").First(&soft)
	if result.Error != nil && !errors.Is(result.Error, gorm.ErrRecordNotFound) {
		return result.Error
	}
	if soft.Id == 0 {
		tx := db.CreateInBatches(softToSeed, len(softToSeed))
		if tx.Error != nil {
			return tx.Error
		}
	}
	return syncCenterSoftwareCatalog()
}

// syncCenterSoftwareCatalog adds versions backed by the production Center
// packages without rewriting installed or legacy catalog rows.
func syncCenterSoftwareCatalog() error {
	// Keep the local bootstrap catalog compatible with the signed Center
	// manifest. The password is intentionally absent; the task pipeline either
	// consumes an explicit password or generates and encrypts one server-side.
	const mysqlCatalogParametersJSON = `[
  {"key":"software-version","name":"软件版本","rule":"exact:8.0.45","required":"true","type":"input","default":"8.0.45"},
  {"key":"mysql-port","name":"MySQL端口","rule":"port","required":"false","type":"port","default":"3306"},
  {"key":"mysql-bind-address","name":"绑定地址","required":"false","type":"input","default":"127.0.0.1"},
  {"key":"install-dir","name":"安装目录","required":"false","type":"path","default":"/usr/local/mysql"},
  {"key":"data-dir","name":"数据目录","required":"false","type":"path","default":"/data/mysql"},
  {"key":"log-dir","name":"日志目录","required":"false","type":"path","default":"/data/mysql"},
  {"key":"run-user","name":"运行用户","required":"false","type":"username","default":"mysql"},
  {"key":"run-group","name":"运行用户组","required":"false","type":"username","default":"mysql"},
  {"key":"mysql-username","name":"MySQL 登录用户","required":"false","type":"username","default":"root"},
  {"key":"mysql-password","name":"MySQL 管理密码","required":"false","type":"password"},
  {"key":"migrate-external-mysql","name":"接管外部MySQL","required":"false","type":"boolean","default":"false"},
  {"key":"migrate-external-confirm","name":"确认接管外部MySQL","required":"false","type":"boolean","default":"false"},
  {"key":"component-state-dir","name":"组件状态目录","required":"false","type":"path","default":"/var/lib/oneinstack/components"}
]`
	const redisCatalogParametersJSON = `[
  {"key":"software-version","name":"Redis 版本","required":"true","type":"input","default":"8.4.0"},
  {"key":"install-dir","name":"安装目录","required":"false","type":"path","default":"/usr/local/redis"},
  {"key":"data-dir","name":"数据目录","required":"false","type":"path","default":"/data/redis"},
  {"key":"redis-port","name":"监听端口","rule":"port","required":"false","type":"port","default":"6379"},
  {"key":"redis-bind","name":"监听地址","required":"false","type":"input","default":"127.0.0.1 ::1"},
  {"key":"redis-username","name":"Redis 登录用户","rule":"username","required":"false","type":"username","default":"default"},
  {"key":"redis-password","name":"Redis 密码","required":"false","type":"password"}
]`
	if err := db.Model(&models.Software{}).
		Where("`key` = ?", "db").
		Updates(map[string]any{
			"name":   "MySQL",
			"params": mysqlCatalogParametersJSON,
		}).Error; err != nil {
		return fmt.Errorf("normalize MySQL catalog parameters: %w", err)
	}
	if err := db.Model(&models.Software{}).
		Where("`key` = ?", "redis").
		Updates(map[string]any{
			"name":   "Redis",
			"params": redisCatalogParametersJSON,
		}).Error; err != nil {
		return fmt.Errorf("normalize Redis catalog parameters: %w", err)
	}
	if err := hideUnsupportedBundledVersions(); err != nil {
		return err
	}
	versions := []struct {
		key     string
		name    string
		version string
	}{
		{key: "db", name: "MySQL", version: "8.0.45"},
		{key: "webserver", name: "Nginx", version: "1.28.2"},
		{key: "redis", name: "Redis", version: "7.4.8"},
		{key: "php", name: "PHP", version: "8.1"},
		{key: "php", name: "PHP", version: "8.2"},
		{key: "php", name: "PHP", version: "8.3"},
	}
	for _, item := range versions {
		var count int64
		if err := db.Model(&models.Software{}).
			Where("`key` = ? AND version = ?", item.key, item.version).
			Count(&count).Error; err != nil {
			return err
		}
		if count > 0 {
			continue
		}
		var template models.Software
		if err := db.Where("`key` = ?", item.key).Order("id DESC").First(&template).Error; err != nil {
			return fmt.Errorf("find %s catalog template: %w", item.key, err)
		}
		template.Id = 0
		template.Name = item.name
		template.Version = item.version
		template.Status = models.Soft_Status_Default
		template.Installed = false
		template.InstallVersion = ""
		template.InstallTime = time.Time{}
		template.Log = ""
		template.IsUpdate = false
		template.CatalogChannel = "stable"
		if item.key == "db" {
			template.Component = "mysql"
			template.ServiceName = "mysql"
			template.RuntimeGroup = "database"
			template.CatalogManaged = true
			template.CatalogVisible = true
			template.Installable = true
			template.Recommended = true
			template.VersionLine = "8.0.x"
			template.AllowCustomVersion = false
			template.Params = mysqlCatalogParametersJSON
		}
		if err := db.Create(&template).Error; err != nil {
			return fmt.Errorf("create %s %s catalog entry: %w", item.name, item.version, err)
		}
	}
	const firewalldCatalogParametersJSON = `[
  {"key":"status-scope","name":"状态探测范围","rule":"string","required":"false","type":"input","default":"service"},
  {"key":"software-version","name":"软件版本","rule":"","required":"true","type":"input","default":"2.1.1"},
  {"key":"component-state-dir","name":"组件状态目录","rule":"path","required":"false","type":"path","default":"/var/lib/oneinstack/components"},
  {"key":"panel-port","name":"Panel端口","rule":"port","required":"false","type":"port","default":"0"},
  {"key":"migrate-external-firewall","name":"迁移外部防火墙后端","rule":"boolean","required":"false","type":"boolean","default":"true"},
  {"key":"uninstall-data-policy","name":"卸载数据策略","rule":"select:preserve,delete","required":"false","type":"input","default":"preserve"},
  {"key":"uninstall-confirm-data-deletion","name":"确认删除数据","rule":"boolean","required":"false","type":"boolean","default":"false"}
]`
	firewalldVersions := []struct {
		version     string
		line        string
		order       int
		recommended bool
		notes       string
	}{
		{version: "0.3.0", line: "0.x", order: 1, notes: "firewalld 0.x 官方仓库精确版本"},
		{version: "1.3.0", line: "1.x", order: 2, notes: "firewalld 1.x 官方仓库精确版本"},
		{version: "2.1.1", line: "2.x", order: 3, recommended: true, notes: "推荐版本；其余发行版按兼容版本线解析官方仓库精确版本"},
	}
	for _, item := range firewalldVersions {
		var row models.Software
		result := db.Where("`key` = ? AND version = ?", "firewalld", item.version).First(&row)
		if errors.Is(result.Error, gorm.ErrRecordNotFound) {
			row = models.Software{
				Name: "firewalld", Key: "firewalld", Component: "firewalld",
				Describe: "Linux 动态防火墙管理服务", Status: models.Soft_Status_Default,
				Resource: "local", Installed: false, Version: item.version, Tags: "安全",
			}
		} else if result.Error != nil {
			return fmt.Errorf("read firewalld catalog entry: %w", result.Error)
		}
		updates := map[string]any{
			"name": "firewalld", "component": "firewalld", "service_name": "firewalld",
			"runtime_group": "firewall", "manage_scopes": `["security"]`,
			"describe": "Linux 动态防火墙管理服务", "tags": "安全", "resource": "local",
			"catalog_managed": true, "catalog_visible": true, "installable": true,
			"recommended": item.recommended, "version_line": item.line, "allow_custom_version": true,
			"catalog_channel": "stable", "catalog_order": 50, "version_order": item.order,
			"params": firewalldCatalogParametersJSON, "release_notes": item.notes,
		}
		if row.Id == 0 {
			row.Name = "firewalld"
			row.Key = "firewalld"
			row.Component = "firewalld"
			row.Version = item.version
			row.Describe = "Linux 动态防火墙管理服务"
			row.Status = models.Soft_Status_Default
			row.Resource = "local"
			row.Tags = "安全"
			row.ServiceName = "firewalld"
			row.RuntimeGroup = "firewall"
			row.ManageScopesJSON = `["security"]`
			row.CatalogManaged = true
			row.CatalogVisible = true
			row.Installable = true
			row.Recommended = item.recommended
			row.VersionLine = item.line
			row.AllowCustomVersion = true
			row.CatalogChannel = "stable"
			row.CatalogOrder = 50
			row.VersionOrder = item.order
			row.Params = firewalldCatalogParametersJSON
			row.ReleaseNotes = item.notes
			if err := db.Create(&row).Error; err != nil {
				return fmt.Errorf("create firewalld catalog entry %s: %w", item.version, err)
			}
			continue
		}
		if err := db.Model(&models.Software{}).Where("id = ?", row.Id).Updates(updates).Error; err != nil {
			return fmt.Errorf("normalize firewalld catalog entry %s: %w", item.version, err)
		}
	}
	return nil
}

func hideUnsupportedBundledVersions() error {
	for key, versions := range bundledCatalogVersions {
		if err := db.Model(&models.Software{}).
			Where("catalog_managed = ?", false).
			Where("`key` = ? AND installed = ?", key, false).
			Where("`version` NOT IN ?", versions).
			Updates(map[string]any{
				"catalog_visible": false,
				"installable":     false,
			}).Error; err != nil {
			return fmt.Errorf("hide unsupported %s catalog versions: %w", key, err)
		}
		if err := db.Model(&models.Software{}).
			Where("catalog_managed = ?", false).
			Where("`key` = ? AND version IN ?", key, versions).
			Updates(map[string]any{
				"catalog_visible": true,
				"installable":     true,
				"catalog_channel": "stable",
			}).Error; err != nil {
			return fmt.Errorf("normalize supported %s catalog versions: %w", key, err)
		}
	}
	return nil
}

func initDic() error {
	r := []*models.Dictionary{{
		Key:   "数据库",
		Value: "数据库",
		Q:     "soft_tags",
	},
		{
			Key:   "缓存",
			Value: "缓存",
			Q:     "soft_tags",
		},
		{
			Key:   "web服务",
			Value: "web服务",
			Q:     "soft_tags",
		},
		{
			Key:   "php",
			Value: "php",
			Q:     "soft_tags",
		}}
	var dic models.Dictionary
	result := db.First(&dic)
	if result.Error != nil && !errors.Is(result.Error, gorm.ErrRecordNotFound) {
		return result.Error
	}
	if dic.ID > 0 {
		return nil
	}
	tx := db.CreateInBatches(r, len(r))
	return tx.Error
}

func initRemark() error {
	r := &models.Remark{
		Content: "",
	}
	result := db.First(r)
	if result.Error != nil && !errors.Is(result.Error, gorm.ErrRecordNotFound) {
		return result.Error
	}
	if r.ID > 0 {
		return nil
	}
	tx := db.Create(r)
	return tx.Error
}

func InitUser(userName string, password string) error {
	hasUsers, err := HasUsers()
	if err != nil {
		return err
	}
	if hasUsers {
		return nil
	}
	return setupAdminUser(userName, password)
}

// InitializeAdminAuto creates the first administrator with cryptographically
// random credentials and stores the plaintext only in the protected bootstrap
// file until one default consumes it.
func InitializeAdminAuto() (*BootstrapCredentials, error) {
	hasUsers, err := HasUsers()
	if err != nil {
		return nil, err
	}
	if hasUsers {
		return nil, ErrInitialAdminExists
	}

	credentials, err := generateBootstrapCredentials()
	if err != nil {
		return nil, err
	}
	bootstrapPath := BootstrapCredentialsPath()
	if _, err := os.Stat(bootstrapPath); err == nil {
		return nil, errors.New("bootstrap credentials already exist; run one default before initializing again")
	} else if !os.IsNotExist(err) {
		return nil, fmt.Errorf("stat bootstrap credentials: %w", err)
	}
	if err := writeBootstrapCredentials(bootstrapPath, credentials); err != nil {
		return nil, err
	}

	hashed, err := crypto.HashPassword(credentials.Password)
	if err != nil {
		_ = os.Remove(bootstrapPath)
		return nil, err
	}
	user := &models.User{
		Username:           credentials.Username,
		Password:           hashed,
		MustChangePassword: true,
		SecurityVersion:    1,
	}
	if err := DB().Create(user).Error; err != nil {
		_ = os.Remove(bootstrapPath)
		return nil, err
	}
	if err := accessservice.NewService(DB()).AssignRoles(user.ID, 0, []string{accessservice.RoleSuperAdmin}); err != nil {
		_ = DB().Delete(user).Error
		_ = os.Remove(bootstrapPath)
		return nil, err
	}
	return credentials, nil
}

func generateBootstrapCredentials() (*BootstrapCredentials, error) {
	random := make([]byte, 3)
	if _, err := cryptorand.Read(random); err != nil {
		return nil, fmt.Errorf("generate administrator username: %w", err)
	}
	password, err := utils.GenerateSecurePassword(24)
	if err != nil {
		return nil, err
	}
	for attempt := 0; attempt < 16; attempt++ {
		if utils.ValidatePassword(password) == nil {
			return &BootstrapCredentials{
				Username: "one-" + hex.EncodeToString(random),
				Password: password,
			}, nil
		}
		password, err = utils.GenerateSecurePassword(24)
		if err != nil {
			return nil, err
		}
	}
	return nil, errors.New("generate administrator password did not satisfy the password policy")
}

func BootstrapCredentialsPath() string {
	return filepath.Join(GetBasePath(), bootstrapCredentialsFileName)
}

func writeBootstrapCredentials(path string, credentials *BootstrapCredentials) error {
	if err := os.MkdirAll(filepath.Dir(path), 0750); err != nil {
		return fmt.Errorf("create bootstrap credential directory: %w", err)
	}
	encoded, err := json.Marshal(credentials)
	if err != nil {
		return fmt.Errorf("encode bootstrap credentials: %w", err)
	}
	temporary, err := os.CreateTemp(filepath.Dir(path), ".bootstrap-credentials.*")
	if err != nil {
		return fmt.Errorf("create bootstrap credential file: %w", err)
	}
	temporaryName := temporary.Name()
	defer os.Remove(temporaryName)
	if err := temporary.Chmod(0600); err != nil {
		temporary.Close()
		return fmt.Errorf("secure bootstrap credential file: %w", err)
	}
	if _, err := temporary.Write(append(encoded, '\n')); err != nil {
		temporary.Close()
		return fmt.Errorf("write bootstrap credentials: %w", err)
	}
	if err := temporary.Sync(); err != nil {
		temporary.Close()
		return fmt.Errorf("sync bootstrap credentials: %w", err)
	}
	if err := temporary.Close(); err != nil {
		return fmt.Errorf("close bootstrap credentials: %w", err)
	}
	// Link instead of rename so a concurrent initializer cannot replace an
	// already committed credential file. The first completed link wins.
	if err := os.Link(temporaryName, path); err != nil {
		return fmt.Errorf("persist bootstrap credentials: %w", err)
	}
	return nil
}

// LoadBootstrapCredentials returns whether a bootstrap file existed. When
// consume is true, an atomic rename claims the file before reading it so two
// concurrent one default invocations cannot both reveal the password.
func LoadBootstrapCredentials(consume bool) (*BootstrapCredentials, bool, error) {
	path := BootstrapCredentialsPath()
	readPath := path
	if consume {
		readPath = fmt.Sprintf("%s.consuming-%d", path, os.Getpid())
		if err := os.Rename(path, readPath); err != nil {
			if os.IsNotExist(err) {
				return nil, false, nil
			}
			return nil, false, fmt.Errorf("claim bootstrap credentials: %w", err)
		}
		defer os.Remove(readPath)
	}
	encoded, err := os.ReadFile(readPath)
	if err != nil {
		return nil, false, fmt.Errorf("read bootstrap credentials: %w", err)
	}
	var credentials BootstrapCredentials
	if err := json.Unmarshal(encoded, &credentials); err != nil {
		return nil, false, fmt.Errorf("decode bootstrap credentials: %w", err)
	}
	if strings.TrimSpace(credentials.Username) == "" || credentials.Password == "" {
		return nil, false, errors.New("bootstrap credentials are incomplete")
	}
	return &credentials, true, nil
}

func PrimaryAdminUsername() (string, error) {
	var username string
	if err := DB().Table("users AS u").
		Joins("JOIN user_roles ur ON ur.user_id = u.id").
		Joins("JOIN roles r ON r.id = ur.role_id").
		Where("r.code = ?", accessservice.RoleSuperAdmin).
		Order("u.id ASC").Pluck("u.username", &username).Error; err != nil {
		return "", err
	}
	if username == "" {
		return "", gorm.ErrRecordNotFound
	}
	return username, nil
}

// ResetUserPassword is the privileged CLI reset path. It does not require the
// old password, but it still applies the shared strength policy, advances the
// security version, and revokes every active session for the user.
func ResetUserPassword(username, newPassword string) error {
	username = strings.TrimSpace(username)
	if username == "" {
		return errors.New("username is required")
	}
	if err := utils.ValidatePassword(newPassword); err != nil {
		return err
	}
	hashed, err := crypto.HashPassword(newPassword)
	if err != nil {
		return err
	}
	return DB().Transaction(func(tx *gorm.DB) error {
		var user models.User
		if err := tx.Where("username = ?", username).First(&user).Error; err != nil {
			return err
		}
		nextVersion := user.EffectiveSecurityVersion() + 1
		if err := tx.Model(&models.User{}).Where("id = ?", user.ID).Updates(map[string]any{
			"password":               hashed,
			"must_change_password":   false,
			"password_change_reason": "",
			"security_version":       nextVersion,
		}).Error; err != nil {
			return err
		}
		return tx.Model(&models.UserSession{}).
			Where("user_id = ? AND revoked_at IS NULL", user.ID).
			Updates(map[string]any{
				"revoked_at": nowUTC(), "revocation_reason": "password_changed",
			}).Error
	})
}

func nowUTC() time.Time {
	return time.Now().UTC()
}

// HasUsers reports whether initial administrator setup has already completed.
func HasUsers() (bool, error) {
	var count int64 = 0
	tx := DB().Model(models.User{}).Count(&count)
	if tx.Error != nil {
		return false, tx.Error
	}
	return count > 0, nil
}

func setupAdminUser(userName string, password string) error {
	if err := utils.ValidateUsername(userName); err != nil {
		return err
	}
	if err := utils.ValidatePassword(password); err != nil {
		return err
	}
	hashed, err := crypto.HashPassword(password)
	if err != nil {
		return err
	}
	user := &models.User{
		Username:           userName,
		Password:           hashed,
		MustChangePassword: true,
		SecurityVersion:    1,
	}
	tx := DB().Create(user)
	if tx.Error != nil {
		return tx.Error
	}
	if err := accessservice.NewService(DB()).AssignRoles(user.ID, 0, []string{accessservice.RoleSuperAdmin}); err != nil {
		_ = DB().Delete(user).Error
		return err
	}
	return nil
}

func InitSystem() error {
	r := &models.System{
		Title: "OneStack", NavigationHiddenPaths: "[]",
	}
	var count int64 = 0
	tx := DB().Model(models.System{}).Count(&count)
	if tx.Error != nil {
		return tx.Error
	}
	if count > 0 {
		return nil
	}
	tx = DB().Create(r)
	return tx.Error
}
