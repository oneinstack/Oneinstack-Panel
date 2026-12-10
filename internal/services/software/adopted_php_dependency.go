package software

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/shirou/gopsutil/v4/process"
	"gorm.io/gorm"

	"oneinstack/internal/models"
	"oneinstack/internal/services/legacyoneinstack"
)

func PlanAdoptedUninstall(ctx context.Context, db *gorm.DB, key, version, policy string) (*legacyoneinstack.UninstallPlan, error) {
	return legacyoneinstack.PlanUninstall(ctx, db, key, version, policy, CheckAdoptedPHPDependencies)
}

var (
	phpWebConfigUnknown  = errors.New("无法确认 Web 服务已加载的 PHP 配置，请核对配置并确认重载成功")
	phpWebBackendUnknown = errors.New("仍有 FastCGI 路由未确认切换到新版 PHP，请检查网站、默认站点和 phpMyAdmin 的 PHP 绑定")
	nginxConfigHeader    = regexp.MustCompile(`(?m)^# configuration file (/[^\r\n]+):$`)
	nginxConfigToken     = regexp.MustCompile(`#[^\r\n]*|"(?:\\.|[^"\\])*"|'(?:\\.|[^'\\])*'|(?:\\.|[^\s;{}#"'\\])+|[;{}]`)
	nginxFastCGISocket   = regexp.MustCompile(`^unix:(/dev/shm/php-([0-9]+\.[0-9]+)\.sock)$`)
)

// CheckAdoptedPHPDependencies only releases an adopted instance when every
// configured FastCGI route is absent or belongs to an independent live slot.
func CheckAdoptedPHPDependencies(ctx context.Context, db *gorm.DB, target legacyoneinstack.Component) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	unit, err := legacyoneinstack.VerifyService(ctx, target)
	if err != nil || unit["Id"] != target.Service+".service" {
		return errors.New("无法核实旧 PHP 的服务归属，请刷新接管信息")
	}
	// Stopping a unit can propagate to dependent services even if no socket is shared.
	for _, property := range []string{"RequiredBy", "BoundBy", "ConsistsOf"} {
		dependents, err := systemdShowProperty(ctx, unit["Id"], property)
		if err != nil || dependents != "" {
			return errors.New("无法排除其他服务依赖旧 PHP 的 systemd 单元，请核对服务依赖")
		}
	}
	var busy int64
	if db.Migrator().HasTable(&models.WebsiteTask{}) {
		if err := db.WithContext(ctx).Model(&models.WebsiteTask{}).
			Where("status IN ?", models.ActiveWebsiteTaskStatuses()).Count(&busy).Error; err != nil || busy > 0 {
			return errors.New("请等待网站任务结束后重试，以便核对当前 PHP 绑定")
		}
	}

	owners := ActiveRuntimeGroupOwners(ctx, webServerRuntimeGroup, "")
	runtimes, err := inspectWebRuntimeProcesses(ctx)
	if err != nil || len(owners) > 1 || len(runtimes) > 1 {
		return phpWebConfigUnknown
	}
	if len(owners) == 0 && len(runtimes) == 0 {
		var sites int64
		if err := db.WithContext(ctx).Model(&models.Website{}).Where("type = ? AND enabled = ?", "php", true).
			Count(&sites).Error; err != nil || sites > 0 {
			return phpWebConfigUnknown
		}
		return nil
	}
	if len(owners) != 1 || len(runtimes) != 1 {
		return phpWebConfigUnknown
	}
	web := runtimes[0]
	service := serviceUnitName(owners[0].ServiceName)
	if web.Component != owners[0].Component {
		return phpWebConfigUnknown
	}
	tokens, err := dumpRunningPHPWebConfig(ctx, service, web.BinaryPath)
	if err != nil {
		return err
	}
	sockets, err := configuredPHPWebSockets(tokens)
	if err != nil || len(sockets) == 0 {
		return err
	}

	var peers []models.Software
	if err := db.WithContext(ctx).Where("`key` = ? AND installed = ? AND COALESCE(origin, '') <> ?", "php", true, legacyoneinstack.Origin).
		Find(&peers).Error; err != nil {
		return phpWebBackendUnknown
	}
	for socket, slot := range sockets {
		if !independentPHPListener(ctx, peers, unit["Id"], slot, socket) {
			return phpWebBackendUnknown
		}
	}
	return nil
}

func dumpRunningPHPWebConfig(ctx context.Context, service, binary string) ([]string, error) {
	pid, err := systemdShowProperty(ctx, service, "MainPID")
	if err != nil || !liveServiceBinary(pid, binary) {
		return nil, phpWebConfigUnknown
	}
	start, err := systemdShowProperty(ctx, service, "ExecStart")
	if err != nil || !strings.HasPrefix(start, "{ path="+binary+" ;") {
		return nil, phpWebConfigUnknown
	}
	_, command, found := strings.Cut(start, "argv[]=")
	command, _, terminated := strings.Cut(command, " ; ")
	args, supported := phpWebConfigDumpArgs(command, binary)
	if !found || !terminated || !supported {
		return nil, phpWebConfigUnknown
	}

	started, err := oldestWebWorkerStart(ctx, pid)
	if err != nil {
		return nil, phpWebConfigUnknown
	}
	var dump phpWebConfigOutput
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.Stdout = &dump
	cmd.WaitDelay = 100 * time.Millisecond
	if err := cmd.Run(); err != nil {
		return nil, phpWebConfigUnknown
	}
	content := dump.text.String()
	files := nginxConfigHeader.FindAllStringSubmatch(content, -1)
	if len(files) == 0 {
		return nil, phpWebConfigUnknown
	}
	for _, file := range files {
		info, err := os.Stat(file[1])
		if err != nil || !info.Mode().IsRegular() || !info.ModTime().Before(started) {
			return nil, phpWebConfigUnknown
		}
	}
	// A deleted vhost disappears from -T even if an older worker still serves
	// it. Check include directories as well, including globs with no matches.
	configDir := filepath.Dir(files[0][1])
	tokens := nginxConfigToken.FindAllString(content, -1)
	for i, token := range tokens {
		if strings.Trim(token, "\"'") != "include" {
			continue
		}
		include := nginxDirectiveArgument(tokens[i+1:])
		if include == "" {
			return nil, phpWebConfigUnknown
		}
		if !filepath.IsAbs(include) {
			include = filepath.Join(configDir, include)
		}
		dir := filepath.Dir(include)
		info, err := os.Stat(dir)
		if err != nil || !info.IsDir() || !info.ModTime().Before(started) {
			return nil, phpWebConfigUnknown
		}
	}
	latestPID, err := systemdShowProperty(ctx, service, "MainPID")
	if err != nil || latestPID != pid || !liveServiceBinary(pid, binary) {
		return nil, phpWebConfigUnknown
	}
	return tokens, nil
}

// Reuse only the flags emitted by the managed Nginx family units. An
// unrecognized invocation may load a different configuration.
func phpWebConfigDumpArgs(command, binary string) ([]string, bool) {
	argv := strings.Fields(command)
	if len(argv) == 0 || argv[0] != binary {
		return nil, false
	}
	args := []string{"-T"}
	for i := 1; i < len(argv); i++ {
		switch argv[i] {
		case "-p", "-c":
			if i+1 >= len(argv) || !filepath.IsAbs(argv[i+1]) || strings.ContainsAny(argv[i+1], "\\\"'`$") {
				return nil, false
			}
			args = append(args, argv[i], argv[i+1])
			i++
		case "-g":
			if strings.TrimSpace(strings.Trim(strings.Join(argv[i+1:], " "), "\"'")) != "daemon off;" {
				return nil, false
			}
			return args, true
		default:
			return nil, false
		}
	}
	return args, true
}

func oldestWebWorkerStart(ctx context.Context, pid string) (time.Time, error) {
	id, err := strconv.ParseInt(pid, 10, 32)
	if err != nil {
		return time.Time{}, err
	}
	master := &process.Process{Pid: int32(id)}
	children, err := master.ChildrenWithContext(ctx)
	if err != nil {
		return time.Time{}, err
	}
	var oldest time.Time
	for _, worker := range children {
		cmdline, err := worker.CmdlineWithContext(ctx)
		if err != nil {
			return time.Time{}, err
		}
		title := strings.TrimRight(cmdline, "\x00 ")
		switch {
		case strings.HasSuffix(title, ": worker process"):
		case strings.Contains(title, ": worker process"):
			// An older worker may still be serving an in-flight request.
			return time.Time{}, phpWebConfigUnknown
		default:
			continue
		}
		millis, err := worker.CreateTimeWithContext(ctx)
		if err != nil || millis <= 0 {
			return time.Time{}, phpWebConfigUnknown
		}
		start := time.UnixMilli(millis)
		if oldest.IsZero() || start.Before(oldest) {
			oldest = start
		}
	}
	if oldest.IsZero() {
		return time.Time{}, phpWebConfigUnknown
	}
	return oldest, nil
}

func configuredPHPWebSockets(tokens []string) (map[string]string, error) {
	sockets := map[string]string{}
	for i, token := range tokens {
		token = strings.Trim(token, "\"'")
		if strings.HasPrefix(token, "#") {
			continue
		}
		if strings.Contains(token, "_by_lua") || strings.HasPrefix(token, "js_") || strings.HasPrefix(token, "perl") {
			return nil, phpWebConfigUnknown
		}
		if token != "fastcgi_pass" {
			continue
		}
		match := nginxFastCGISocket.FindStringSubmatch(nginxDirectiveArgument(tokens[i+1:]))
		if match == nil {
			return nil, phpWebBackendUnknown
		}
		sockets[match[1]] = match[2]
	}
	return sockets, nil
}

func nginxDirectiveArgument(tokens []string) string {
	for _, token := range tokens {
		if !strings.HasPrefix(token, "#") {
			return strings.Trim(token, "\"'")
		}
	}
	return ""
}

func independentPHPListener(ctx context.Context, peers []models.Software, excludedUnit, slot, socket string) bool {
	for _, peer := range peers {
		name := legacyoneinstack.VerifiedParallelPHPService(ctx, peer, excludedUnit)
		if name != "php-fpm-"+slot {
			continue
		}
		pid, err := systemdShowProperty(ctx, serviceUnitName(name), "MainPID")
		if err != nil || !liveServiceBinary(pid, "/usr/local/php-"+slot+"/sbin/php-fpm") {
			return false
		}
		return processOwnsUnixListener(pid, socket)
	}
	return false
}

func liveServiceBinary(pid, binary string) bool {
	id, err := strconv.ParseUint(pid, 10, 31)
	if err != nil || id == 0 || strconv.FormatUint(id, 10) != pid {
		return false
	}
	running, err := os.Readlink("/proc/" + pid + "/exe")
	return err == nil && running == binary
}

func processOwnsUnixListener(pid, socket string) bool {
	if info, err := os.Lstat(socket); err != nil || info.Mode()&os.ModeSocket == 0 {
		return false
	}
	table, err := os.ReadFile("/proc/" + pid + "/net/unix")
	if err != nil {
		return false
	}
	var inode string
	for _, line := range strings.Split(string(table), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 8 || fields[7] != socket || fields[3] != "00010000" || fields[4] != "0001" {
			continue
		}
		if inode != "" {
			return false
		}
		inode = fields[6]
	}
	if inode == "" {
		return false
	}
	dir := "/proc/" + pid + "/fd"
	files, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, file := range files {
		link, err := os.Readlink(filepath.Join(dir, file.Name()))
		if err == nil && link == "socket:["+inode+"]" {
			return true
		}
	}
	return false
}

type phpWebConfigOutput struct{ text strings.Builder }

func (out *phpWebConfigOutput) Write(data []byte) (int, error) {
	if len(data) > 8*1024*1024-out.text.Len() {
		return 0, errors.New("Web configuration dump exceeds inspection limit")
	}
	return out.text.Write(data)
}
