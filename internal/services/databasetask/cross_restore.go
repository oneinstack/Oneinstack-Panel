package databasetask

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"

	"gorm.io/gorm"
	"oneinstack/internal/models"
)

type crossRestoreOperator interface {
	ValidateCrossRestore(context.Context, int64, string, string) error
	RestoreCross(context.Context, int64, string, string, string, string, io.Writer, ProgressReporter) error
}

// The fingerprint includes encrypted credentials and endpoint identity but is
// never returned to clients. Metadata changes invalidate an accepted target.
func DatabaseTargetRevision(db *gorm.DB, library *models.Library) (string, error) {
	var connection models.Storage
	if err := db.First(&connection, library.PID).Error; err != nil {
		return "", err
	}
	data, err := json.Marshal([]any{library.ID, library.PID, library.Name, library.User, library.Password, connection.Type, connection.Addr, connection.Port, connection.Root, connection.Password})
	if err != nil {
		return "", err
	}
	hash := sha256.Sum256(data)
	return hex.EncodeToString(hash[:]), nil
}

func (m *Manager) SubmitRestoreWithOptions(libraryID int64, backupID string, crossDatabase bool, requestedBy int64, expectedRevision ...string) (*models.DatabaseTask, error) {
	revision := ""
	if len(expectedRevision) > 0 {
		revision = expectedRevision[0]
	}
	return m.submit(Request{Operation: "restore", LibraryID: libraryID, BackupID: backupID, CrossDatabase: crossDatabase, ExpectedTargetRevision: revision}, requestedBy)
}
