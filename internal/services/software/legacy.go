package software

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"gorm.io/gorm"
	"oneinstack/app"
	"oneinstack/internal/models"
	"oneinstack/internal/services/componentstate"
	"oneinstack/internal/services/legacyoneinstack"
	"oneinstack/internal/services/script"
	"oneinstack/router/input"
)

var errLegacyMetadataUnavailable = errors.New("LEGACY_METADATA_UNAVAILABLE: refresh OneinStack discovery before controlling this external service")

// An exact PHP request belongs to that installed runtime. An adopted default
// must not shadow another managed slot or lend its service to a missing version.
func legacyServiceForVersion(component, version string) (*models.Software, error) {
	if component == "php" && strings.TrimSpace(version) != "" {
		row, err := InstalledRuntime(app.DB(), "php", strings.TrimSpace(version), nil)
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		if row.Origin != legacyoneinstack.Origin {
			return nil, nil
		}
		return &row, nil
	}
	return legacyoneinstack.Installed(app.DB(), component)
}

func inspectLegacyService(ctx context.Context, component, version string) (ComponentServiceProbe, bool, error) {
	row, err := legacyServiceForVersion(component, version)
	if err != nil || row == nil {
		return ComponentServiceProbe{}, false, err
	}
	probe := ComponentServiceProbe{Component: component, ServiceName: row.ServiceName, RecordedVersion: row.InstallVersion, Ownership: "external", PackageSource: legacyoneinstack.Origin, LoadState: "unknown", ActiveState: "unknown", AvailableActions: []string{}}
	c, err := legacyoneinstack.DecodeComponent(row.LegacyMetadata)
	if err != nil {
		return probe, true, errLegacyMetadataUnavailable
	}
	probe.Component, probe.ServiceName, probe.BinaryPath = c.ID, c.Service, c.Binary
	probe.RecordedVersion, probe.RuntimeVersion = c.Version, legacyoneinstack.RuntimeVersion(ctx, c)
	if strings.TrimSpace(row.ServiceName) == "" || c.Service == "" || c.UnitIdentity == "" || row.ServiceName != c.Service {
		probe.ServiceName = ""
		return probe, true, nil
	}
	v, err := legacyoneinstack.VerifyService(ctx, c)
	if err != nil {
		return probe, true, err
	}
	probe.LoadState = v["LoadState"]
	probe.ActiveState = v["ActiveState"]
	probe.SubState = v["SubState"]
	probe.UnitFileState = v["UnitFileState"]
	probe.CanReload = v["CanReload"] == "yes"
	probe.AvailableActions = []string{"start", "stop", "restart"}
	if probe.CanReload {
		probe.AvailableActions = append(probe.AvailableActions, "reload")
	}
	return probe, true, nil
}

// The adopted adapter rolls back inside its shell transaction. Relay its
// progress to the existing task observer so durable recovery status matches
// the actual file and service restoration without a second rollback action.
type legacyUninstallProgressObserver struct{ script.ExecutionObserver }

func (o legacyUninstallProgressObserver) OnActionProgress(action string, percent int, code, message string) {
	if action == "uninstall" {
		switch code {
		case "legacy_uninstall_rollback_started":
			o.OnRollbackStart()
			return
		case "legacy_uninstall_rollback_completed":
			o.OnRollbackComplete(nil)
			return
		case "legacy_uninstall_rollback_failed":
			o.OnRollbackComplete(errors.New("RECOVERY_REQUIRED: 接管组件回滚未完成，请保留归档并核对原目录与服务"))
			return
		}
	}
	o.ExecutionObserver.OnActionProgress(action, percent, code, message)
}

func legacyUninstallScript(ctx context.Context, params *input.RemoveParams) (*script.ScriptInfo, *input.InstallParams, bool, error) {
	policy := params.DataPolicy
	if policy == "" {
		policy = installParameterValue(params.Parameters, "data-policy")
	}
	plan, err := PlanAdoptedUninstall(ctx, app.DB(), params.Name, params.Version, policy)
	if err != nil || plan == nil {
		return nil, nil, plan != nil, err
	}
	revision := params.ExternalRevision
	if revision == "" {
		revision = params.Parameters["external-revision"]
	}
	if revision == "" || revision != plan.Revision {
		return nil, nil, true, errors.New("CONFIG_REVISION_CONFLICT: 接管组件卸载需要有效预览，请重新预览并确认")
	}
	c := plan.Component
	missing := "false"
	if plan.Missing {
		missing = "true"
	}
	info := &script.ScriptInfo{Name: c.ID, Type: script.ScriptTypeUninstall, Content: legacyoneinstack.UninstallScript,
		Source: legacyoneinstack.Origin, ActionName: "uninstall", Version: c.Version,
		Params:   map[string]string{"LEGACY_SERVICE": c.Service, "LEGACY_INSTALL_DIR": c.InstallDir, "LEGACY_UNIT_FILE": plan.UnitPath, "LEGACY_MISSING": missing, "LEGACY_DATA_POLICY": "preserve"},
		Timeouts: map[string]time.Duration{"uninstall": 120 * time.Second}}
	return info, &input.InstallParams{Key: c.Key, Version: c.Version}, true, nil
}

func (installer *Installer) legacyServiceAction(ctx context.Context, component, version, action, logPath string, observer script.ExecutionObserver) (string, bool, error) {
	row, err := legacyServiceForVersion(component, version)
	if err != nil || row == nil {
		return "", false, err
	}
	c, err := legacyoneinstack.DecodeComponent(row.LegacyMetadata)
	if err != nil {
		return "", true, errLegacyMetadataUnavailable
	}
	if strings.TrimSpace(row.ServiceName) == "" || row.ServiceName != c.Service {
		return "", true, errors.New("EXTERNAL_SERVICE_CONFLICT: service identity has not been verified")
	}
	v, err := legacyoneinstack.VerifyService(ctx, c)
	if err != nil {
		return "", true, err
	}
	if actual := legacyoneinstack.RuntimeVersion(ctx, c); actual == "" || actual != version {
		return "", true, errors.New("RUNTIME_VERSION_DRIFT: refresh OneinStack discovery before controlling the changed runtime")
	}
	if action == "reload" && v["CanReload"] != "yes" {
		return "", true, errors.New("service does not support reload")
	}
	if c.Key == "php" && action == "stop" {
		componentstate.WebServerConfigMu.Lock()
		defer componentstate.WebServerConfigMu.Unlock()
		if err := CheckAdoptedPHPDependencies(ctx, app.DB(), c); err != nil {
			return "", true, fmt.Errorf("RUNTIME_DEPENDENCY_BUSY: %w", err)
		}
	}
	info := &script.ScriptInfo{Name: c.ID, Content: legacyoneinstack.ServiceScript, Source: legacyoneinstack.Origin, ActionName: action, Version: c.Version, Params: map[string]string{"LEGACY_ACTION": action, "LEGACY_SERVICE": c.Service, "LEGACY_COMPONENT": c.ID, "LEGACY_BINARY": c.Binary, "LEGACY_CONFIG": c.Config, "LEGACY_INSTALL_DIR": c.InstallDir}, Timeouts: map[string]time.Duration{action: 120 * time.Second}}
	name, err := installer.scriptManager.ExecuteScriptTask(ctx, info, &input.InstallParams{Key: row.Key, Version: version}, logPath, observer)
	return name, true, err
}
