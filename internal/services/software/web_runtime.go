package software

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/shirou/gopsutil/v4/process"
)

type WebRuntimeProcess struct {
	Component    string `json:"component"`
	BinaryPath   string `json:"binaryPath"`
	Version      string `json:"version,omitempty"`
	ProcessCount int    `json:"processCount"`
}

var webProcessCache struct {
	sync.Mutex
	expires time.Time
	values  []WebRuntimeProcess
	err     error
}

var webVersionLine = regexp.MustCompile(`(?im)^(?:nginx|tengine) version: (nginx|tengine|openresty)/([0-9]+(?:\.[0-9]+)+)`)

// Identify the running executable, never nginx's shared process name. A binary
// from a user-writable directory must not be executed by this root-side probe.
func WebRuntimeProcesses(ctx context.Context) ([]WebRuntimeProcess, error) {
	webProcessCache.Lock()
	defer webProcessCache.Unlock()
	if time.Now().Before(webProcessCache.expires) {
		return append([]WebRuntimeProcess(nil), webProcessCache.values...), webProcessCache.err
	}
	values, err := inspectWebRuntimeProcesses(ctx)
	webProcessCache.values = values
	webProcessCache.err = err
	webProcessCache.expires = time.Now().Add(5 * time.Second)
	return append([]WebRuntimeProcess(nil), values...), err
}
func inspectWebRuntimeProcesses(ctx context.Context) ([]WebRuntimeProcess, error) {
	processes, err := process.ProcessesWithContext(ctx)
	if err != nil {
		return nil, err
	}
	byBinary := map[string]*WebRuntimeProcess{}
	unverified := false
	for _, p := range processes {
		name, err := p.NameWithContext(ctx)
		if err != nil {
			continue
		}
		name = strings.ToLower(name)
		if name != "nginx" && !strings.HasPrefix(name, "nginx:") && name != "openresty" && name != "tengine" {
			continue
		}
		binary, err := p.ExeWithContext(ctx)
		if err != nil {
			if exists, _ := process.PidExistsWithContext(ctx, p.Pid); exists {
				unverified = true
			}
			continue
		}
		if entry, known := byBinary[binary]; known {
			if entry != nil {
				entry.ProcessCount++
			}
			continue
		}
		byBinary[binary] = nil
		identity, err := InspectWebBinary(ctx, binary)
		if err != nil {
			unverified = true
			continue
		}
		identity.ProcessCount = 1
		byBinary[binary] = &identity
	}
	result := []WebRuntimeProcess{}
	for _, entry := range byBinary {
		if entry != nil {
			result = append(result, *entry)
		}
	}
	if unverified {
		return result, errors.New("存在无法安全确认可执行文件身份的 Web 进程，请核查 unit、实际二进制与目录权限")
	}
	return result, nil
}
func trustedWebExecutable(binary string) bool {
	if !filepath.IsAbs(binary) {
		return false
	}
	info, err := os.Stat(binary)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0111 == 0 {
		return false
	}
	for path := binary; ; path = filepath.Dir(path) {
		info, err := os.Lstat(path)
		if err != nil || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm()&0022 != 0 {
			return false
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok || stat.Uid != 0 {
			return false
		}
		if path == string(filepath.Separator) {
			break
		}
	}
	return true
}

// InspectWebBinary only executes a trusted, recognizable Web server binary.
func InspectWebBinary(ctx context.Context, binary string) (WebRuntimeProcess, error) {
	real, err := filepath.EvalSymlinks(binary)
	if err != nil || !trustedWebExecutable(real) {
		return WebRuntimeProcess{}, errors.New("Web 可执行文件路径或目录权限无法安全核实")
	}
	switch filepath.Base(real) {
	case "nginx", "openresty", "tengine":
	default:
		return WebRuntimeProcess{}, errors.New("Web unit 未直接指向可识别的 Web 服务器二进制")
	}
	versionCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	output, err := exec.CommandContext(versionCtx, real, "-V").CombinedOutput()
	if err != nil {
		return WebRuntimeProcess{}, errors.New("无法读取 Web 二进制身份")
	}
	identity := parseWebBinaryVersion(string(output))
	if identity.Component == "" {
		return WebRuntimeProcess{}, errors.New("Web 二进制未返回可识别的组件身份")
	}
	identity.BinaryPath = real
	return identity, nil
}

func parseWebBinaryVersion(output string) WebRuntimeProcess {
	var identity WebRuntimeProcess
	for _, match := range webVersionLine.FindAllStringSubmatch(output, -1) {
		component := strings.ToLower(match[1])
		if identity.Component == "" || component != "nginx" {
			identity.Component, identity.Version = component, match[2]
		}
	}
	return identity
}
