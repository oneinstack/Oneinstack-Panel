package website

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"syscall"
)

const logRotationMarker = "# Managed by OneinStack Panel website log rotation\n"
const logRotationPath = "/etc/logrotate.d/oneinstack-websites"

// ConfigureLogRotation runs only from an explicitly confirmed component task.
// It does not install packages, rotate live logs, or modify administrator rules.
func (service *Service) ConfigureLogRotation(ctx context.Context) error {
	if err := service.validate(); err != nil {
		return err
	}
	if runtime.GOOS != "linux" || os.Geteuid() != 0 {
		return runtimeActionError("LOG_ROTATION_UNSUPPORTED: requires a root Linux Panel")
	}
	if !nginxCompatible(service.Publisher.Engine) {
		return runtimeActionError("LOG_ROTATION_UNSUPPORTED: this action supports Nginx, OpenResty and Tengine")
	}
	unit := service.Publisher.ServiceName
	if !regexp.MustCompile(`^[A-Za-z0-9_.@-]+$`).MatchString(unit) {
		return runtimeActionError("LOG_ROTATION_UNVERIFIED_SERVICE: refresh Web service discovery first")
	}
	logrotate, err := exec.LookPath("logrotate")
	if err != nil {
		return runtimeActionError("LOG_ROTATION_UNAVAILABLE: install the operating system logrotate package first")
	}
	systemctl, err := exec.LookPath("systemctl")
	if err != nil || !filepath.IsAbs(systemctl) || strings.ContainsAny(systemctl, " \t\n\r\"'\\;$`|&<>()") {
		return runtimeActionError("LOG_ROTATION_UNAVAILABLE: systemctl is unavailable")
	}
	const destination = logRotationPath
	if err := trustedLogRotationPath(); err != nil {
		return err
	}
	old, err := os.ReadFile(destination)
	existed := err == nil
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if existed && !bytes.HasPrefix(old, []byte(logRotationMarker)) {
		return runtimeActionError("LOG_ROTATION_CONFIG_CONFLICT: administrator-owned configuration was preserved")
	}
	root, err := normalizedBasePath(service.LogRoot, "website log root")
	if err != nil || strings.ContainsAny(root, "\x00\r\n\"\\*?[]{}") {
		return runtimeActionError("LOG_ROTATION_UNSAFE_LOG_ROOT: use a normalized literal log directory")
	}
	var body strings.Builder
	body.WriteString(logRotationMarker)
	for _, pattern := range []string{"*_access.log", "*_error.log", "*-access.log", "*-error.log", "access.log", "error.log"} {
		fmt.Fprintf(&body, "\"%s\" ", filepath.Join(root, pattern))
	}
	fmt.Fprintf(&body, `{
    daily
    rotate 14
    dateext
    compress
    missingok
    notifempty
    su root root
    create 0640
    sharedscripts
    postrotate
        if %s is-active --quiet %s.service; then
            %s kill --kill-who=main --signal=USR1 %s.service
        fi
    endscript
}
`, systemctl, unit, systemctl, unit)
	content := []byte(body.String())
	if err := atomicWriteConfig(filepath.Dir(destination), destination, content); err != nil {
		return err
	}
	// Validate the full host configuration to catch overlap with existing rules.
	// -d neither rotates files nor signals the service.
	if err := exec.CommandContext(ctx, logrotate, "-d", "/etc/logrotate.conf").Run(); err != nil {
		current, readErr := os.ReadFile(destination)
		if readErr != nil || !bytes.Equal(current, content) {
			return runtimeActionError("LOG_ROTATION_CONFIG_CHANGED: configuration changed during validation; inspect it manually")
		}
		if existed {
			err = atomicWriteConfig(filepath.Dir(destination), destination, old)
		} else {
			err = os.Remove(destination)
		}
		if err != nil {
			return errors.Join(runtimeActionError("RECOVERY_REQUIRED: previous log rotation configuration could not be restored; inspect the retained state"), err)
		}
		return runtimeActionError("LOG_ROTATION_CONFIG_INVALID: existing logrotate rules conflict or host configuration is invalid; previous configuration restored")
	}
	return nil
}

// Follow a confirmed engine switch only when the rule is already Panel-owned.
// Apache/Caddy do not use the Nginx USR1 policy. Keep that rule in the migration
// rollback copy and remove it rather than signalling the wrong old service.
func (service *Service) refreshOwnedLogRotation(ctx context.Context, backupDir string) (func() error, error) {
	noop := func() error { return nil }
	_, err := os.Lstat(logRotationPath)
	if errors.Is(err, os.ErrNotExist) {
		return noop, nil
	}
	if err := trustedLogRotationPath(); err != nil {
		return nil, err
	}
	old, err := os.ReadFile(logRotationPath)
	if err != nil {
		return nil, err
	}
	if !bytes.HasPrefix(old, []byte(logRotationMarker)) {
		return noop, nil
	}
	info, err := os.Lstat(logRotationPath)
	if err != nil || !info.Mode().IsRegular() {
		return nil, runtimeActionError("LOG_ROTATION_UNTRUSTED_PATH: managed rotation rule is not a regular file")
	}
	if err := os.WriteFile(filepath.Join(backupDir, "logrotate.conf.bak"), old, 0600); err != nil {
		return nil, err
	}
	var expected []byte
	if nginxCompatible(service.Publisher.Engine) {
		if err := service.ConfigureLogRotation(ctx); err != nil {
			return nil, err
		}
		expected, err = os.ReadFile(logRotationPath)
	} else {
		err = os.Remove(logRotationPath)
	}
	if err != nil {
		return nil, err
	}
	return func() error {
		current, err := os.ReadFile(logRotationPath)
		if len(expected) == 0 && !errors.Is(err, os.ErrNotExist) || len(expected) > 0 && (err != nil || !bytes.Equal(current, expected)) {
			return runtimeActionError("LOG_ROTATION_CONFIG_CHANGED: rotation rule changed after engine migration; rollback copy retained")
		}
		return atomicWriteConfig(filepath.Dir(logRotationPath), logRotationPath, old)
	}, nil
}

func trustedLogRotationPath() error {
	for path := logRotationPath; path != "/"; path = filepath.Dir(path) {
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) && path == logRotationPath {
			continue
		}
		if err != nil {
			return runtimeActionError("LOG_ROTATION_UNAVAILABLE: install the operating system logrotate configuration first")
		}
		owner, ok := info.Sys().(*syscall.Stat_t)
		if !ok || owner.Uid != 0 || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm()&0022 != 0 || path == logRotationPath && (!info.Mode().IsRegular() || info.Size() > maxWebServerConfigBytes) {
			return runtimeActionError("LOG_ROTATION_UNTRUSTED_PATH: configuration path must be root-owned without symlinks or writable parents")
		}
	}
	return nil
}
