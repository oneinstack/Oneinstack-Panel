package softwaretask

import (
	"context"
	"errors"
	"reflect"

	"oneinstack/internal/models"
	"oneinstack/internal/services/legacyoneinstack"

	"gorm.io/gorm"
)

// SubmitLegacyImport uses the same durable queue, cancellation, events and
// component lock as other operations. A changed host produces a new task.
func (m *Manager) SubmitLegacyImport(ctx context.Context, sourceDir string, actor int64, webRuntimeRevision ...string) (*models.SoftwareTask, error) {
	repairWeb := len(webRuntimeRevision) > 0 && webRuntimeRevision[0] != ""
	// Web maintenance is pinned to the actual runtime, and never adopts
	// unrelated components or imports database connection metadata.
	if repairWeb {
		parameters := map[string]string{"web-runtime-revision": webRuntimeRevision[0], "web-action": "repair"}
		if len(webRuntimeRevision) > 1 && webRuntimeRevision[1] == "log-rotation" {
			parameters["web-action"] = "log-rotation"
		}
		return m.submit(InstallRequest{Operation: "adopt", Key: legacyoneinstack.TaskComponent, Version: "existing", Parameters: parameters}, actor)
	}
	report, err := legacyoneinstack.ScanInstalled(ctx, m.db, sourceDir)
	if err != nil {
		return nil, err
	}
	if !repairWeb && len(report.Components) == 0 && len(report.Sites) == 0 && len(report.MissingComponents) == 0 {
		return nil, nil
	}
	var previous models.SoftwareTask
	// A revision can recur after a different snapshot was imported. Only the
	// most recent successful import describes the metadata currently in use.
	err = m.db.WithContext(ctx).
		Where("operation = ? AND component = ? AND status = ?", "adopt", legacyoneinstack.TaskComponent, models.SoftwareTaskStatusSucceeded).
		Order("created_at DESC").First(&previous).Error
	if err == nil {
		if !repairWeb && previous.ReleaseRevision == report.Revision && legacyMetadataCurrent(m.db, report) {
			return &previous, nil
		}
	} else if !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, err
	}
	parameters := map[string]string{"source-dir": report.SourceDir, "source-revision": report.Revision}

	return m.submit(InstallRequest{Operation: "adopt", Key: legacyoneinstack.TaskComponent, Version: "existing", Parameters: parameters}, actor)
}

// A scan revision describes the host, not the database. A successful task
// cannot suppress repair of metadata that was damaged or restored later.
func legacyMetadataCurrent(db *gorm.DB, report *legacyoneinstack.Report) bool {
	if len(report.MissingComponents) > 0 {
		return false
	}
	accepted := make(map[string]bool)
	for _, component := range report.Components {
		var row models.Software
		if err := db.Where("installed = ? AND (component = ? OR ((component = '' OR component IS NULL) AND `key` = ?))", true, component.ID, component.Key).
			Order("install_time DESC, id DESC").First(&row).Error; err != nil {
			return false
		}
		if row.Origin != legacyoneinstack.Origin {
			if row.Origin == "" && row.InstalledPackageVersion == "" {
				return false
			}
			continue
		}
		stored, err := legacyoneinstack.DecodeComponent(row.LegacyMetadata)
		if err != nil || !reflect.DeepEqual(stored, component) || row.ServiceName != component.Service ||
			row.Component != component.ID || row.RuntimeGroup != component.RuntimeGroup || row.RuntimeVersion != component.Version {
			return false
		}
		accepted[component.ID] = true
	}
	for _, site := range report.Sites {
		if !accepted[site.Engine] {
			continue
		}
		var row models.Website
		if err := db.Where("name = ?", site.Name).First(&row).Error; err != nil {
			return false
		}
		if row.Origin != legacyoneinstack.Origin || !row.Enabled {
			continue
		}
		stored, err := legacyoneinstack.DecodeSite(row.LegacyMetadata)
		if err != nil || !reflect.DeepEqual(stored, site) {
			return false
		}
	}
	return true
}

func (m *Manager) activeRuntimeGroupOwners(ctx context.Context, group, exclude string) []RuntimeGroupOwner {
	owners := activeRuntimeGroupOwners(ctx, group, exclude)
	row, err := legacyoneinstack.Installed(m.db, exclude)
	if err != nil || row == nil {
		return owners
	}
	filtered := make([]RuntimeGroupOwner, 0, len(owners))
	for _, owner := range owners {
		if owner.ServiceName != row.ServiceName && !legacyoneinstack.IsProxyPeerService(m.db, row.Component, owner.ServiceName) {
			filtered = append(filtered, owner)
		}
	}
	return filtered
}
