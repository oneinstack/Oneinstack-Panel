package software

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"gorm.io/gorm"
	"oneinstack/app"
	"oneinstack/internal/models"
	"oneinstack/internal/services/componentstate"
	"oneinstack/internal/services/legacyoneinstack"
	"oneinstack/internal/services/script"
	"oneinstack/internal/services/scriptregistry"
	"oneinstack/router/input"
	"oneinstack/router/output"
)

type PHPRuntime struct {
	Version           string `json:"version"`
	RuntimeVersion    string `json:"runtimeVersion,omitempty"`
	Backend           string `json:"backend"`
	ServiceName       string `json:"serviceName"`
	Parallel          bool   `json:"parallel,omitempty"`
	Ready             bool   `json:"ready"`
	UnavailableReason string `json:"unavailableReason,omitempty"`
}

func installedPHPParameters(row models.Software) (string, map[string]string, error) {
	version := strings.TrimSpace(row.InstallVersion)
	if version == "" {
		version = strings.TrimSpace(row.Version)
	}
	values, err := componentstate.ParsePHPRuntimeParameters(row.RuntimeParamsJSON)
	if err != nil {
		return version, nil, err
	}
	if componentstate.PHPRuntimeSlot(version, values) == "invalid" {
		return version, nil, errors.New("PHP_RUNTIME_STATE_INVALID: invalid PHP runtime identity")
	}
	return version, values, nil
}

// A stale socket or installation row is not evidence of a usable PHP runtime.
// Both the exact binary version and the selected socket must be available.
func ListPHPRuntimes(ctx context.Context, db *gorm.DB) ([]PHPRuntime, error) {
	if db == nil {
		return nil, errors.New("software database is unavailable")
	}
	ctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	var rows []models.Software
	if err := db.WithContext(ctx).Where("`key` = ? AND installed = ?", "php", true).Order("install_time DESC, id DESC").Find(&rows).Error; err != nil {
		return nil, err
	}
	result := make([]PHPRuntime, 0, len(rows))
	for _, row := range rows {
		version, values, err := installedPHPParameters(row)
		item := PHPRuntime{Version: version}
		if err != nil {
			item.UnavailableReason = "PHP_RUNTIME_STATE_INVALID"
			result = append(result, item)
			continue
		}
		socket := installParameterValue(values, "socket-path", "socketPath")
		service := installParameterValue(values, "service-name", "serviceName")
		installDir := installParameterValue(values, "install-dir", "installDir")
		slot := componentstate.PHPRuntimeSlot(version, values)
		if slot != "default" {
			item.Parallel = row.Origin != models.SoftwareOriginOneinstackScript
			socket, service, installDir = "/dev/shm/php-"+slot+".sock", "php-fpm-"+slot, "/usr/local/php-"+slot
		}
		if service == "" {
			service = phpServiceNameForVersion(version)
			if service == "" {
				service = "php-fpm"
			}
		}
		if socket == "" {
			socket = phpFPMDefaultSocket
			if name := phpServiceNameForVersion(version); name != "" {
				socket = "/dev/shm/php-" + strings.TrimPrefix(name, "php-fpm-") + ".sock"
			}
		}
		if installDir == "" {
			installDir = "/usr/local/php"
		}
		item.Backend, item.ServiceName = "unix:"+socket, service
		if !filepath.IsAbs(installDir) || filepath.Clean(installDir) != installDir || !filepath.IsAbs(socket) || filepath.Clean(socket) != socket {
			item.UnavailableReason = "PHP_RUNTIME_STATE_INVALID"
			result = append(result, item)
			continue
		}
		probeCtx, stop := context.WithTimeout(ctx, time.Second)
		var output phpVersionOutput
		cmd := exec.CommandContext(probeCtx, filepath.Join(installDir, "bin/php"), "-n", "-r", "echo PHP_VERSION;")
		cmd.Stdout = &output
		cmd.Stderr = io.Discard
		cmd.WaitDelay = 100 * time.Millisecond
		err = cmd.Run()
		stop()
		if err != nil {
			item.UnavailableReason = "PHP_RUNTIME_VERSION_UNAVAILABLE"
		} else {
			item.RuntimeVersion = strings.TrimSpace(output.text.String())
			if item.RuntimeVersion != version {
				item.UnavailableReason = "PHP_RUNTIME_VERSION_MISMATCH"
			} else {
				socketCtx, closeProbe := context.WithTimeout(ctx, 300*time.Millisecond)
				conn, connectErr := (&net.Dialer{}).DialContext(socketCtx, "unix", socket)
				closeProbe()
				if connectErr != nil {
					item.UnavailableReason = "PHP_RUNTIME_SOCKET_UNAVAILABLE"
				} else {
					conn.Close()
					item.Ready = true
				}
			}
		}
		if item.Ready && db.Migrator().HasTable(&models.SoftwareTask{}) {
			var pending int64
			if err := db.WithContext(ctx).Model(&models.SoftwareTask{}).Where("component = ? AND operation IN ? AND (requested_version = ? OR requested_version = '') AND status NOT IN ?", "php", []string{"stop", "uninstall"}, version, []string{"succeeded", "failed", "canceled", "interrupted"}).Count(&pending).Error; err != nil {
				return nil, err
			}
			if pending > 0 {
				item.Ready = false
				item.UnavailableReason = "PHP_RUNTIME_BUSY"
			}
		}
		result = append(result, item)
	}
	return result, nil
}

type phpVersionOutput struct{ text strings.Builder }

func (out *phpVersionOutput) Write(data []byte) (int, error) {
	remaining := 128 - out.text.Len()
	if len(data) > remaining {
		if remaining > 0 {
			out.text.Write(data[:remaining])
		}
		return remaining, io.ErrShortWrite
	}
	return out.text.Write(data)
}

func validatePHPParallelTarget(db *gorm.DB, version string, values map[string]string) error {
	slot := componentstate.PHPRuntimeSlot(version, values)
	if slot == "invalid" {
		return errors.New("PHP_RUNTIME_STATE_INVALID: invalid PHP runtime identity")
	}
	if db == nil {
		return nil
	}
	var rows []models.Software
	if err := db.Where("`key` = ? AND installed = ?", "php", true).Find(&rows).Error; err != nil {
		return err
	}
	return validatePHPParallelTargetRows(rows, version, slot)
}

func phpRuntimeLine(version string) string {
	if n := strings.LastIndex(version, "."); n > 0 {
		return version[:n]
	}
	return version
}

func validatePHPParallelTargetRows(rows []models.Software, version, slot string) error {
	for _, row := range rows {
		installedVersion, installedValues, err := installedPHPParameters(row)
		if err != nil {
			return err
		}
		installedSlot := componentstate.PHPRuntimeSlot(installedVersion, installedValues)
		if phpRuntimeLine(installedVersion) != phpRuntimeLine(version) || installedSlot == slot {
			continue
		}
		// A newer, distinct patch version can take over sites from an adopted
		// default runtime without overwriting its installation or its socket.
		if row.Origin == models.SoftwareOriginOneinstackScript && installedSlot == "default" && slot != "default" &&
			scriptregistry.ComparePackageVersions(version, installedVersion) > 0 && ValidatePHPInstallationVersion(version) == nil {
			continue
		}
		return fmt.Errorf("PHP %s is already installed in another runtime slot; select a different version line", installedVersion)
	}
	return nil
}

func adoptedPHPParallelInstall(db *gorm.DB, sourceVersion string, options []output.VersionOption, rows []models.Software) *output.PHPParallelInstall {
	values := map[string]string{"parallel-runtime": "true"}
	occupied := make(map[string]bool)
	for _, row := range rows {
		version, params, err := installedPHPParameters(row)
		if err != nil {
			return nil
		}
		occupied[componentstate.PHPRuntimeSlot(version, params)] = true
	}
	result := &output.PHPParallelInstall{}
	for _, option := range options {
		version := option.Version
		if !option.Enabled || !option.Installable || ValidatePHPInstallationVersion(version) != nil {
			continue
		}
		slot := componentstate.PHPRuntimeSlot(version, values)
		if slot == "invalid" || occupied[slot] ||
			validatePHPParallelTargetRows(rows, version, slot) != nil ||
			legacyoneinstack.ProtectInstallation(db, "php", version, values) != nil {
			continue
		}
		result.Versions = append(result.Versions, version)
		if slot == phpRuntimeLine(sourceVersion) &&
			(result.RecommendedVersion == "" || scriptregistry.ComparePackageVersions(version, result.RecommendedVersion) > 0) {
			result.RecommendedVersion = version
		}
	}
	if len(result.Versions) == 0 {
		return nil
	}
	return result
}

// Nil parameters select an exact installed version for maintenance. Installation
// parameters select a default or parallel slot; patch upgrades retain that slot.
func InstalledRuntime(db *gorm.DB, key, version string, parameters map[string]string) (models.Software, error) {
	if db == nil {
		return models.Software{}, gorm.ErrRecordNotFound
	}
	var rows []models.Software
	if err := db.Where("`key` = ? AND installed = ?", key, true).Order("install_time DESC, id DESC").Find(&rows).Error; err != nil {
		return models.Software{}, err
	}
	for _, row := range rows {
		if key != "php" {
			return row, nil
		}
		installedVersion := strings.TrimSpace(row.InstallVersion)
		if installedVersion == "" {
			installedVersion = row.Version
		}
		if parameters == nil && version != "" && installedVersion != version {
			continue
		}
		_, values, err := installedPHPParameters(row)
		if err != nil {
			return models.Software{}, err
		}
		if parameters == nil {
			return row, nil
		}
		slot := componentstate.PHPRuntimeSlot(version, parameters)
		if slot == "invalid" {
			return models.Software{}, errors.New("PHP_RUNTIME_STATE_INVALID: invalid PHP runtime identity")
		}
		if componentstate.PHPRuntimeSlot(installedVersion, values) == slot {
			return row, nil
		}
	}
	return models.Software{}, gorm.ErrRecordNotFound
}

// Runtime identity comes from the installed record. Maintenance requests cannot
// replace it with another slot or a manifest's default paths.
func applyPHPInstanceParameters(info *script.ScriptInfo, params *input.InstallParams) {
	fail := func(message string) { info.Params["ONEINSTACK_PHP_RUNTIME_ERROR"] = message }
	if message := params.Parameters[componentstate.PHPRuntimeErrorParameter]; message != "" {
		fail(message)
		return
	}
	slot := componentstate.PHPRuntimeSlot(params.Version, params.Parameters)
	if slot == "invalid" {
		fail("PHP_RUNTIME_STATE_INVALID: invalid PHP runtime identity")
		return
	}
	if slot != "default" {
		info.Params["ONEINSTACK_PHP_PARALLEL_REQUIRED"] = "true"
	}
	var stored map[string]string
	if app.DB() != nil {
		selection := params.Parameters
		if info.ActionName != "" && info.ActionName != "install" && info.ActionName != "upgrade" {
			selection = nil
		} else if selection == nil {
			selection = map[string]string{}
		}
		row, err := InstalledRuntime(app.DB(), "php", params.Version, selection)
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			fail("PHP_RUNTIME_STATE_INVALID: cannot read the selected PHP runtime")
			return
		}
		if err == nil {
			_, stored, err = installedPHPParameters(row)
			if err != nil {
				fail(err.Error())
				return
			}
		}
	}
	if root := installParameterValue(stored, "component-state-dir", "ONEINSTACK_COMPONENT_STATE"); root != "" {
		info.Params["ONEINSTACK_COMPONENT_STATE"] = root
	}
	if slot != "default" {
		info.Params["ONEINSTACK_PHP_PARALLEL_SUPPORTED"] = "true"
		info.Params["INSTALL_DIR"] = "/usr/local/php-" + slot
		info.Params["LOG_DIR"] = "/var/log/php-fpm-" + slot
		info.Params["SOCKET_PATH"] = "/dev/shm/php-" + slot + ".sock"
		info.Params["ONEINSTACK_COMPONENT_STATE"] = componentstate.PHPStateRoot(info.Params["ONEINSTACK_COMPONENT_STATE"], slot)
	}
	if stored != nil {
		for name, env := range map[string]string{"install-dir": "INSTALL_DIR", "socket-path": "SOCKET_PATH"} {
			value := installParameterValue(stored, name)
			if value != "" && info.Params[env] != "" && value != info.Params[env] {
				fail("PHP_RUNTIME_IDENTITY_CONFLICT: installation and socket paths cannot be changed during maintenance; select the intended runtime")
				return
			}
		}
	}
}
