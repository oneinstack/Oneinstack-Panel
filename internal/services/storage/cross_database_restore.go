package storage

import (
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"oneinstack/app"
	"oneinstack/internal/models"
	"oneinstack/internal/services/databasetask"
	"oneinstack/utils"
)

// Cross-database imports never execute as the connection administrator. A
// target-only account is a second boundary even if dump SQL names another DB.
func restrictedRestoreConnection(ctx context.Context, libraryID int64, expectedName, revision string) (*models.Library, *models.Storage, error) {
	library, connection, err := loadMySQLLibrary(libraryID)
	if err != nil {
		return nil, nil, err
	}
	if library.Name != expectedName || isSystemDatabase(library.Name) {
		return nil, nil, errors.New("跨库恢复目标已变化或属于系统数据库")
	}
	current, err := databasetask.DatabaseTargetRevision(app.DB(), library)
	if err != nil || current != revision {
		return nil, nil, errors.New("跨库恢复目标连接或专用账号已变化，请重新提交任务")
	}
	if library.User == "" || library.Password == "" {
		return nil, nil, errors.New("跨库恢复要求目标库的专用账号，请先在数据库账号管理中配置")
	}
	password, err := utils.DecryptCredential(library.Password, utils.CredentialPurposeLibraryPassword)
	if err != nil {
		return nil, nil, errors.New("无法读取目标数据库专用账号凭据")
	}
	restricted := *connection
	restricted.Root = library.User
	restricted.Password = password
	operation, err := newStorageOP(&restricted, library.Name)
	if err != nil {
		return nil, nil, err
	}
	mysql, ok := operation.(*MysqlOP)
	if !ok {
		return nil, nil, errors.New("跨库恢复仅支持 MySQL")
	}
	if err := mysql.ConnectContext(ctx); err != nil {
		return nil, nil, err
	}
	defer mysql.Close()
	database, err := mysql.DB.DB()
	if err != nil {
		return nil, nil, err
	}
	rows, err := database.QueryContext(ctx, "SHOW GRANTS FOR CURRENT_USER()")
	if err != nil {
		return nil, nil, errors.New("无法核实目标库专用账号权限，跨库恢复未开始")
	}
	defer rows.Close()
	expectedScope := quoteMySQLIdentifier(strings.NewReplacer("_", `\_`, "%", `\%`).Replace(library.Name)) + ".*"
	hasDatabaseGrant := false
	for rows.Next() {
		var grant string
		if err := rows.Scan(&grant); err != nil {
			return nil, nil, err
		}
		upper := strings.ToUpper(grant)
		on := strings.Index(upper, " ON ")
		to := strings.Index(upper, " TO ")
		if !strings.HasPrefix(upper, "GRANT ") || on < 0 || to < on {
			return nil, nil, errors.New("目标账号含角色或代理权限，请使用仅授权目标库的专用账号")
		}
		privileges := strings.TrimSpace(upper[len("GRANT "):on])
		scope := strings.TrimSpace(grant[on+4 : to])
		if scope == "*.*" && privileges == "USAGE" && !strings.Contains(upper, "WITH GRANT OPTION") {
			continue
		}
		if scope != expectedScope {
			return nil, nil, errors.New("目标账号具有全局、其他库或不完整的授权；跨库恢复仅允许目标库专用账号")
		}
		if privileges != "ALL PRIVILEGES" {
			return nil, nil, errors.New("目标库专用账号需要目标库的 ALL PRIVILEGES，当前权限不足以完整恢复表、视图及存储程序；目标库未修改")
		}
		hasDatabaseGrant = true
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	if !hasDatabaseGrant {
		return nil, nil, errors.New("目标账号缺少目标数据库授权")
	}
	return library, &restricted, nil
}

func (o *MySQLDatabaseOperator) ValidateCrossRestore(ctx context.Context, libraryID int64, targetName, revision string) error {
	_, _, err := restrictedRestoreConnection(ctx, libraryID, targetName, revision)
	return err
}
func (o *MySQLDatabaseOperator) RestoreCross(ctx context.Context, libraryID int64, source, sourceName, targetName, revision string, log io.Writer, report databasetask.ProgressReporter) error {
	library, connection, err := restrictedRestoreConnection(ctx, libraryID, targetName, revision)
	if err != nil {
		return err
	}
	if err := checkDatabaseBackupDiskSpace(filepath.Dir(source)); err != nil {
		return err
	}
	rejectPrograms, err := crossRestoreBinaryLogPolicy(ctx, library, connection)
	if err != nil {
		return err
	}
	input, err := os.Open(source)
	if err != nil {
		return err
	}
	defer input.Close()
	reader, err := gzip.NewReader(input)
	if err != nil {
		return err
	}
	defer reader.Close()
	temporary, err := os.CreateTemp(filepath.Dir(source), ".cross-restore-*.sql.gz")
	if err != nil {
		return err
	}
	name := temporary.Name()
	defer os.Remove(name)
	defer temporary.Close()
	writer := gzip.NewWriter(temporary)
	report(5, "正在准备目标库导入文件并校验库名及 DEFINER")
	if err := rewriteDatabaseDump(ctx, reader, writer, sourceName, targetName, rejectPrograms); err != nil {
		writer.Close()
		return fmt.Errorf("跨库导入文件校验失败，目标库未开始写入: %w", err)
	}
	if err := writer.Close(); err != nil {
		return err
	}
	if err := temporary.Sync(); err != nil {
		return err
	}
	if err := temporary.Close(); err != nil {
		return err
	}
	// Recheck privileges and the connection fingerprint after potentially long
	// decompression, before opening the SQL import connection.
	library, connection, err = restrictedRestoreConnection(ctx, libraryID, targetName, revision)
	if err != nil {
		return err
	}
	return restoreMySQLArchive(ctx, library, connection, name, log, report)
}

// A target-only account cannot bypass MySQL's binary-log creator policy using
// SUPER or SET sql_log_bin. Check it before any transformed SQL is imported.
func crossRestoreBinaryLogPolicy(ctx context.Context, library *models.Library, connection *models.Storage) (bool, error) {
	mysql := NewMysqlOP(connection, library.Name)
	if err := mysql.ConnectContext(ctx); err != nil {
		return false, err
	}
	defer mysql.Close()
	db, err := mysql.DB.DB()
	if err != nil {
		return false, err
	}
	var logging, trusted int
	if err := db.QueryRowContext(ctx, "SELECT @@GLOBAL.log_bin, @@GLOBAL.log_bin_trust_function_creators").Scan(&logging, &trusted); err != nil {
		return false, errors.New("无法确认 MySQL 二进制日志存储程序策略，跨库恢复未开始")
	}
	return logging != 0 && trusted == 0, nil
}
