package panelupdate

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
)

const recoveryPolicyMarker = "# Managed by OneinStack Panel recovery policy"

// EnsureServiceRecoveryPolicy upgrades only the installer's own system unit.
// It also runs from the new server binary, so an older updater need not know
// about the policy. Custom units and administrator drop-ins remain untouched.
func EnsureServiceRecoveryPolicy(ctx context.Context, installDir string) error {
	if runtime.GOOS != "linux" || os.Geteuid() != 0 {
		return nil
	}
	const unitPath = "/etc/systemd/system/one.service"
	// app.GetBasePath retains a trailing separator; the installer's unit does
	// not. Accept that representation without accepting traversal/alias paths.
	installDir = strings.TrimRight(installDir, string(filepath.Separator))
	if !filepath.IsAbs(installDir) || filepath.Clean(installDir) != installDir || installDir == "/" {
		return errors.New("invalid Panel install directory for service policy")
	}
	if _, err := os.Lstat(unitPath); os.IsNotExist(err) {
		return nil
	}
	if err := verifyPolicyPath(unitPath); err != nil {
		return err
	}
	unit, err := os.ReadFile(unitPath)
	if err != nil {
		return err
	}
	managed, matching := false, false
	for _, line := range strings.Split(string(unit), "\n") {
		managed = managed || strings.TrimSpace(line) == "# Managed by OneinStack Panel installer"
		matching = matching || strings.TrimSpace(line) == "ExecStart="+filepath.Join(installDir, "one")+" server start"
	}
	if !managed || !matching {
		return nil
	}
	runner := OSCommandRunner{}
	output, err := runner.Run(ctx, Command{Name: "systemctl", Args: []string{"--version"}})
	if err != nil {
		return err
	}
	fields := strings.Fields(string(output))
	if len(fields) < 2 || fields[0] != "systemd" {
		return errors.New("systemd version unavailable for service policy")
	}
	version, err := strconv.Atoi(fields[1])
	if err != nil || version < 1 {
		return errors.New("invalid systemd version for service policy")
	}
	content := recoveryPolicyMarker + "\n"
	if version >= 230 {
		content += "[Unit]\nStartLimitIntervalSec=0\n[Service]\n"
	} else {
		content += "[Service]\nStartLimitInterval=0\n"
	}
	content += "Restart=on-failure\nRestartSec=10s\nRestartPreventExitStatus=78\n"
	dir := unitPath + ".d"
	if err := verifyPolicyPath(dir); err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	path := filepath.Join(dir, "20-oneinstack-recovery.conf")
	if err := verifyPolicyPath(path); err != nil {
		return err
	}
	old, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if err == nil && !strings.HasPrefix(string(old), recoveryPolicyMarker+"\n") {
		return errors.New("Panel recovery policy path contains an administrator-owned file")
	}
	if string(old) != content {
		file, err := os.CreateTemp(dir, ".oneinstack-recovery-*")
		if err != nil {
			return err
		}
		defer os.Remove(file.Name())
		if _, err = file.WriteString(content); err == nil {
			err = file.Chmod(0644)
		}
		if err == nil {
			err = file.Sync()
		}
		closeErr := file.Close()
		if err != nil {
			return err
		}
		if closeErr != nil {
			return closeErr
		}
		if err := os.Rename(file.Name(), path); err != nil {
			return err
		}
	}
	// Reload even after a previous attempt wrote the file but failed to reload.
	_, err = runner.Run(ctx, Command{Name: "systemctl", Args: []string{"daemon-reload"}})
	return err
}

func verifyPolicyPath(path string) error {
	for current := path; current != "/"; current = filepath.Dir(current) {
		info, err := os.Lstat(current)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		owner, ok := info.Sys().(*syscall.Stat_t)
		if !ok || owner.Uid != 0 || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm()&0022 != 0 {
			return fmt.Errorf("untrusted Panel recovery policy path")
		}
	}
	return nil
}
