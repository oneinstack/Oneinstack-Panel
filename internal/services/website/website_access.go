package website

import (
	"context"
	"errors"
	"fmt"
	"os"
	osuser "os/user"
	"path/filepath"
	"strconv"
	"strings"

	"oneinstack/internal/models"
	"oneinstack/internal/services/legacyoneinstack"
	"oneinstack/internal/services/software"
)

type websiteRootOwner struct {
	user   string
	uid    int
	gid    int
	groups []uint32
}

// PrepareRestoreTree checks the destination before any live files are moved.
// Archives intentionally do not trust numeric owners from another host: use
// the installed Web runtime identity for the private, newly extracted tree.
func (service *Service) PrepareRestoreTree(ctx context.Context, site *models.Website, stagedRoot string) error {
	if site == nil {
		return fmt.Errorf("website snapshot is required")
	}
	target, err := service.ManagedRoot(site)
	if err != nil || target == "" {
		return err
	}
	owner, err := service.websiteRootOwner(ctx, site.Type)
	if err != nil {
		return err
	}
	if err := owner.checkAccess(ctx, filepath.Dir(target), "-x"); err != nil {
		return err
	}
	if owner == nil {
		return nil
	}
	return filepath.Walk(stagedRoot, func(path string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return nil
		}
		file, err := os.Open(path)
		if err != nil {
			return err
		}
		defer file.Close()
		return file.Chown(owner.uid, owner.gid)
	})
}

var ErrWebsiteRuntimeIdentity = errors.New("website Web worker identity unavailable")

// Use the installed component's configuration probe, including its actual
// runtime identity, rather than Panel's identity or an install-time default.
func (service *Service) websiteRootOwner(ctx context.Context, siteType string) (*websiteRootOwner, error) {
	if siteType == "proxy" || service.ConfigManager == nil || strings.TrimSpace(service.ConfigManager.Server.Component) == "" {
		// Publisher-only services do not manage a host runtime identity.
		return nil, nil
	}
	server := service.ConfigManager.Server
	configuration, err := software.NewInstaller().InspectServiceConfiguration(ctx, server.Component, server.Version)
	if err != nil {
		var external legacyoneinstack.MigrationUnavailableError
		if errors.As(err, &external) && nginxCompatible(server.Component) {
			if owner, probeErr := verifiedWebWorkerOwner(ctx, server); probeErr == nil {
				return owner, nil
			}
		}
		return nil, fmt.Errorf("%w: %w", ErrWebsiteRuntimeIdentity, err)
	}
	username, groupname := configuration.Values["runUser"], configuration.Values["runGroup"]
	if configuration.Runtime != nil {
		if value := configuration.Runtime.RunUser; strings.TrimSpace(value) != "" {
			username = value
		}
		if value := configuration.Runtime.RunGroup; strings.TrimSpace(value) != "" {
			groupname = value
		}
	}
	if strings.TrimSpace(username) == "" || strings.TrimSpace(groupname) == "" {
		return nil, fmt.Errorf("%w: %s 未返回 Web 运行账号或用户组", ErrWebsiteRuntimeIdentity, server.Name)
	}
	account, err := osuser.Lookup(strings.TrimSpace(username))
	if err != nil {
		return nil, fmt.Errorf("%w: 查找 Web 运行账号 %s 失败: %w", ErrWebsiteRuntimeIdentity, username, err)
	}
	group, err := osuser.LookupGroup(strings.TrimSpace(groupname))
	if err != nil {
		return nil, fmt.Errorf("%w: 查找 Web 运行用户组 %s 失败: %w", ErrWebsiteRuntimeIdentity, groupname, err)
	}
	uid, err := strconv.ParseUint(account.Uid, 10, 32)
	if err != nil {
		return nil, fmt.Errorf("Web 运行账号 UID 无效: %w", err)
	}
	gid, err := strconv.ParseUint(group.Gid, 10, 32)
	if err != nil {
		return nil, fmt.Errorf("Web 运行用户组 GID 无效: %w", err)
	}
	groupIDs, err := account.GroupIds()
	if err != nil {
		return nil, fmt.Errorf("读取 Web 运行账号附加组失败: %w", err)
	}
	owner := &websiteRootOwner{user: account.Username, uid: int(uid), gid: int(gid)}
	for _, value := range groupIDs {
		id, err := strconv.ParseUint(value, 10, 32)
		if err != nil {
			return nil, fmt.Errorf("Web 运行账号附加组 GID 无效: %w", err)
		}
		owner.groups = append(owner.groups, uint32(id))
	}
	return owner, nil
}

func (owner *websiteRootOwner) prepareFile(file *os.File) error {
	if owner == nil {
		return nil
	}
	if err := file.Chown(owner.uid, owner.gid); err != nil {
		return fmt.Errorf("设置网站默认首页属主失败: %w", err)
	}
	// Explicitly apply the final mode so Panel's UMask cannot make the page
	// unreadable to the selected runtime. Only this newly created file changes.
	if err := file.Chmod(0640); err != nil {
		return fmt.Errorf("设置网站默认首页权限失败: %w", err)
	}
	return nil
}

// A stale external installation row can coexist with a verified namespaced
// runtime. Read its actual worker credentials without enabling component
// template configuration, migration, upgrades or uninstall.
func verifiedWebWorkerOwner(ctx context.Context, server WebServerInfo) (*websiteRootOwner, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if server.ServiceName == "" || server.ServiceName != webServiceName(server.Component) {
		return nil, errors.New("unverified Web service")
	}
	properties, err := systemctlShowProperties(server.ServiceName+".service", "ActiveState", "MainPID", "ExecStart")
	if err != nil || properties["ActiveState"] != "active" || canonicalPath(parseSystemdExecStartBinary(properties["ExecStart"])) != canonicalPath(server.BinaryPath) {
		return nil, errors.New("Web runtime identity is unavailable")
	}
	master, err := strconv.Atoi(properties["MainPID"])
	if err != nil || master <= 1 {
		return nil, errors.New("Web master PID is unavailable")
	}
	masterRoot := filepath.Join("/proc", strconv.Itoa(master))
	executable, err := os.Readlink(filepath.Join(masterRoot, "exe"))
	if err != nil || canonicalPath(executable) != canonicalPath(server.BinaryPath) {
		return nil, errors.New("Web master executable changed")
	}
	cgroup, err := readBoundedFile(filepath.Join(masterRoot, "cgroup"), 16384)
	if err != nil {
		return nil, err
	}
	inUnit := false
	for _, line := range strings.Split(string(cgroup), "\n") {
		parts := strings.SplitN(line, ":", 3)
		if len(parts) != 3 {
			continue
		}
		for _, component := range strings.Split(parts[2], "/") {
			if component == server.ServiceName+".service" {
				inUnit = true
			}
		}
	}
	if !inUnit {
		return nil, errors.New("Web master is outside its verified service")
	}
	children, err := readBoundedFile(filepath.Join(masterRoot, "task", strconv.Itoa(master), "children"), 16384)
	if err != nil {
		return nil, err
	}
	var selected *websiteRootOwner
	identity := ""
	for _, value := range strings.Fields(string(children)) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		pid, err := strconv.Atoi(value)
		if err != nil || pid <= 1 {
			continue
		}
		root := filepath.Join("/proc", strconv.Itoa(pid))
		executable, err := os.Readlink(filepath.Join(root, "exe"))
		if err != nil || canonicalPath(executable) != canonicalPath(server.BinaryPath) {
			continue
		}
		status, err := readBoundedFile(filepath.Join(root, "status"), 65536)
		if err != nil {
			continue
		}
		fields := make(map[string][]string)
		for _, line := range strings.Split(string(status), "\n") {
			parts := strings.Fields(line)
			if len(parts) > 1 {
				fields[strings.TrimSuffix(parts[0], ":")] = parts[1:]
			}
		}
		if len(fields["PPid"]) != 1 || fields["PPid"][0] != strconv.Itoa(master) || len(fields["Uid"]) < 2 || len(fields["Gid"]) < 2 {
			continue
		}
		uid, uidErr := strconv.ParseUint(fields["Uid"][1], 10, 32)
		gid, gidErr := strconv.ParseUint(fields["Gid"][1], 10, 32)
		if uidErr != nil || gidErr != nil {
			continue
		}
		owner := &websiteRootOwner{user: "uid:" + strconv.FormatUint(uid, 10), uid: int(uid), gid: int(gid)}
		if account, err := osuser.LookupId(strconv.FormatUint(uid, 10)); err == nil {
			owner.user = account.Username
		}
		for _, group := range fields["Groups"] {
			value, err := strconv.ParseUint(group, 10, 32)
			if err != nil {
				return nil, errors.New("invalid Web worker groups")
			}
			owner.groups = append(owner.groups, uint32(value))
		}
		current := fmt.Sprintf("%d:%d:%v", owner.uid, owner.gid, owner.groups)
		if selected != nil && current != identity {
			return nil, errors.New("Web worker identities are ambiguous")
		}
		selected, identity = owner, current
	}
	if selected == nil {
		return nil, errors.New("no verified Web worker is available")
	}
	return selected, nil
}
