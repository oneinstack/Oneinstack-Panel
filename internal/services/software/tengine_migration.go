package software

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"oneinstack/app"
	"oneinstack/internal/services/legacyoneinstack"
	"oneinstack/internal/services/script"
	"oneinstack/internal/services/scriptregistry"
	"oneinstack/router/input"
)

const (
	TengineMigrationSourceVersion = "3.1.0"
	TengineMigrationTargetVersion = "3.2.0"
	tengineMigrationMinPackage    = "1.0.31"
)

var (
	tengineMigrationArgv         = regexp.MustCompile(`argv\[\]=(.*?) ;`)
	tengineMigrationPath         = regexp.MustCompile(`^/(?:[a-zA-Z0-9._-]+/)*[a-zA-Z0-9._-]+$`)
	tengineMigrationUser         = regexp.MustCompile(`(?m)^\s*user\s+([a-z_][a-z0-9_-]*)(?:\s+([a-z_][a-z0-9_-]*))?\s*;`)
	tengineMigrationTLSDirective = regexp.MustCompile(`^(?:(?:proxy_|grpc_|uwsgi_)?ssl_(?:certificate(?:_key)?|trusted_certificate|client_certificate|crl|dhparam|session_ticket_key|password_file))$`)
	tengineMigrationConfigToken  = regexp.MustCompile(`#[^\r\n]*|"(?:[^"\\]|\\.)*"|'(?:[^'\\]|\\.)*'|[{};]|[^\s{};"'#]+`)
)

type TengineMigrationPlan struct {
	Revision        string                     `json:"revision"`
	Version         string                     `json:"version"`
	PreviousVersion string                     `json:"previousVersion"`
	InstallDir      string                     `json:"installDir"`
	Config          string                     `json:"config"`
	Package         *scriptregistry.PackagePin `json:"package"`
}

type tengineMigrationSource struct {
	TengineMigrationPlan
	params *input.InstallParams
}

func tengineMigrationError(reason string) error {
	return fmt.Errorf("TENGINE_MIGRATION_UNSUPPORTED: %s", reason)
}

func inspectTengineMigration(ctx context.Context) (tengineMigrationSource, error) {
	var source tengineMigrationSource
	row, err := legacyoneinstack.Installed(app.DB(), "tengine")
	if err != nil {
		return source, err
	}
	if row == nil || row.Key != "tengine" || row.InstallVersion != TengineMigrationSourceVersion {
		return source, tengineMigrationError("需要已接管的 Tengine 3.1.0 实例")
	}
	component, err := legacyoneinstack.DecodeComponent(row.LegacyMetadata)
	if err != nil || component.ID != "tengine" ||
		(component.Service != "oneinstack-tengine" && component.Service != "nginx" && component.Service != "tengine") ||
		(!strings.HasPrefix(component.InstallDir, "/usr/local/") && !strings.HasPrefix(component.InstallDir, "/opt/")) ||
		!tengineMigrationPath.MatchString(component.InstallDir) {
		return source, tengineMigrationError("无法确认独立的 Tengine 安装目录和服务，请刷新脚本接管记录")
	}
	dir := component.InstallDir
	nativeBinary, legacyBinary := filepath.Join(dir, "sbin/tengine"), filepath.Join(dir, "sbin/nginx")
	nativeConfig, legacyConfig := filepath.Join(dir, "conf/tengine.conf"), filepath.Join(dir, "conf/nginx.conf")
	if (component.Binary != nativeBinary && component.Binary != legacyBinary) ||
		(component.Config != nativeConfig && component.Config != legacyConfig) {
		return source, tengineMigrationError("程序和主配置必须位于原 Tengine 安装目录的标准位置")
	}
	if component.Config == legacyConfig {
		if _, err := os.Lstat(nativeConfig); !errors.Is(err, os.ErrNotExist) {
			return source, tengineMigrationError("发现两份主配置，请先确认实际使用的配置")
		}
	}
	for _, path := range []string{component.Binary, component.Config} {
		if err := validateRedisMigrationRootOwned(path); err != nil {
			return source, tengineMigrationError("程序与主配置必须由 root 持有，且路径不可由其他用户写入")
		}
	}
	probeCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	unit, err := legacyoneinstack.VerifyService(probeCtx, component)
	if err != nil {
		return source, err
	}
	if unit["Id"] != component.Service+".service" || unit["ActiveState"] != "active" ||
		unit["DropInPaths"] != "" || unit["SourcePath"] != "" ||
		(unit["User"] != "" && unit["User"] != "root") ||
		(unit["UnitFileState"] != "disabled" && unit["UnitFileState"] != "enabled") {
		return source, tengineMigrationError("仅支持原生 systemd 服务，需正在运行且无 drop-in 或自定义服务用户")
	}
	fragment := unit["FragmentPath"]
	if resolved, err := filepath.EvalSymlinks(fragment); err == nil {
		fragment = resolved
	}
	if (component.Service == "oneinstack-tengine" && fragment != "/etc/systemd/system/oneinstack-tengine.service") ||
		validateRedisMigrationRootOwned(fragment) != nil {
		return source, tengineMigrationError("原服务单元路径或权限不受支持")
	}
	if component.Service != "oneinstack-tengine" {
		out, err := exec.CommandContext(probeCtx, "systemctl", "show", "-p", "LoadState", "oneinstack-tengine.service").Output()
		if err != nil || strings.TrimSpace(string(out)) != "LoadState=not-found" {
			return source, tengineMigrationError("受管 Tengine 服务名已被占用")
		}
	}
	command := tengineMigrationArgv.FindStringSubmatch(unit["ExecStart"])
	common := component.Binary + " -p " + dir + "/ -c " + component.Config
	// Accept the standard native unit and the older native forking unit.
	if len(command) != 2 || strings.Count(unit["ExecStart"], "argv[]=") != 1 ||
		(command[1] != common+" -g daemon off;" && command[1] != common &&
			command[1] != component.Binary+" -c "+component.Config && command[1] != component.Binary) {
		return source, tengineMigrationError("原服务带有无法安全复用的启动参数")
	}
	pid := unit["MainPID"]
	if n, err := strconv.Atoi(pid); err != nil || n <= 1 {
		return source, tengineMigrationError("无法确认正在运行的 Tengine 主进程")
	}
	exe, err := os.Readlink(filepath.Join("/proc", pid, "exe"))
	if err != nil || exe != component.Binary || legacyoneinstack.RuntimeVersion(probeCtx, component) != TengineMigrationSourceVersion {
		return source, tengineMigrationError("实际运行的程序或版本与接管记录不符")
	}
	var config bytes.Buffer
	// A missing -p uses the executable's compiled prefix. The native dump
	// identifies the actual main config even when -c is absent.
	args := []string{"-T"}
	if strings.Contains(command[1], " -p ") {
		args = append(args, "-p", dir+"/")
	} else {
		build, err := exec.CommandContext(probeCtx, component.Binary, "-V").CombinedOutput()
		if err != nil || !tengineBuildPathMatches(build, "--prefix", dir) {
			return source, tengineMigrationError("无法确认原服务的编译默认目录")
		}
	}
	if strings.Contains(command[1], " -c ") {
		args = append(args, "-c", component.Config)
	}
	cmd := exec.CommandContext(probeCtx, component.Binary, args...)
	cmd.Stdout = &tengineMigrationConfigBuffer{buffer: &config}
	if err := cmd.Run(); err != nil {
		return source, tengineMigrationError("原 Tengine 配置校验失败或超过 4 MiB 检查上限")
	}
	if !bytes.HasPrefix(config.Bytes(), []byte("# configuration file "+component.Config+":\n")) {
		return source, tengineMigrationError("原服务实际加载的主配置与接管记录不符")
	}
	user := tengineMigrationUser.FindSubmatch(config.Bytes())
	if len(user) != 3 {
		return source, tengineMigrationError("无法确认原工作进程账号，请使用静态 user 指令")
	}
	group := string(user[2])
	if group == "" {
		group = string(user[1])
	}
	port := component.Port
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 || strconv.Itoa(n) != port {
		return source, tengineMigrationError("脚本接管记录没有可验证的 HTTP 端口")
	}
	listener, err := exec.CommandContext(probeCtx, "ss", "-H", "-ltnp", "sport = :"+port).Output()
	if err != nil || !bytes.Contains(listener, []byte("pid="+pid+",")) {
		return source, tengineMigrationError("无法证明记录中的端口由原 Tengine 主进程监听")
	}
	status, err := tengineMigrationHTTPStatus(probeCtx, port)
	if err != nil {
		return source, err
	}
	fileChecks, err := tengineMigrationFileChecks(component, fragment, config.Bytes())
	if err != nil {
		return source, err
	}
	configHash := fmt.Sprintf("%x", sha256.Sum256(config.Bytes()))
	revision := sha256.New()
	fmt.Fprintln(revision, row.Id, row.LegacyMetadata, pid, unit["UnitFileState"], configHash, status, fileChecks)

	values := map[string]string{"install-dir": dir, "tengine-port": port, "run-user": string(user[1]), "run-group": group}
	for key, value := range map[string]string{"web-root": strings.TrimSuffix(component.WebRoot, "/default"), "log-dir": component.LogRoot, "web-vhost-root": component.VhostDir} {
		if tengineMigrationPath.MatchString(value) && legacyoneinstack.ValidatePath(value) == nil {
			values[key] = value
		}
	}
	if match := tenginePHPFPMPathPattern.FindSubmatch(config.Bytes()); len(match) == 2 && tengineMigrationPath.Match(match[1]) {
		values["php-fpm-socket"] = string(match[1])
	}
	source.TengineMigrationPlan = TengineMigrationPlan{
		Revision: fmt.Sprintf("%x", revision.Sum(nil)), Version: TengineMigrationTargetVersion,
		PreviousVersion: TengineMigrationSourceVersion, InstallDir: dir, Config: component.Config,
	}
	source.params = &input.InstallParams{
		Key: "tengine", Version: TengineMigrationTargetVersion, Port: port, InstallMode: "center", Parameters: values,
		TengineMigration: &input.TengineMigrationSource{Service: component.Service, UnitPath: unit["FragmentPath"], PID: pid, Binary: component.Binary,
			Config: component.Config, ConfigSHA256: configHash, FileChecks: fileChecks, HTTPStatus: status, Enabled: unit["UnitFileState"] == "enabled"},
	}
	return source, nil
}

func tengineBuildPathMatches(build []byte, option, expected string) bool {
	for _, arg := range strings.Fields(string(build)) {
		path, ok := strings.CutPrefix(strings.Trim(arg, `"'`), option+"=")
		if ok {
			return filepath.Clean(strings.Trim(path, `"'`)) == expected
		}
	}
	return false
}

func tengineMigrationHTTPStatus(ctx context.Context, port string) (int, error) {
	client := &http.Client{
		Timeout:       5 * time.Second,
		Transport:     &http.Transport{DisableKeepAlives: true, DisableCompression: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://127.0.0.1:"+port+"/", nil)
	if err == nil {
		var response *http.Response
		response, err = client.Do(request)
		if err == nil {
			response.Body.Close()
			if response.StatusCode >= 200 && response.StatusCode < 500 {
				return response.StatusCode, nil
			}
		}
	}
	return 0, tengineMigrationError("原 Tengine 未通过本机 HTTP 健康检查")
}

type tengineMigrationConfigBuffer struct{ buffer *bytes.Buffer }

func (w *tengineMigrationConfigBuffer) Write(data []byte) (int, error) {
	if w.buffer.Len()+len(data) > 4<<20 {
		return 0, errors.New("Tengine configuration dump exceeds limit")
	}
	return w.buffer.Write(data)
}

func tengineMigrationFileChecks(component legacyoneinstack.Component, unitPath string, config []byte) (string, error) {
	paths := map[string]struct{}{component.Binary: {}, unitPath: {}}
	var directive string
	atDirectiveStart := true
	for _, match := range tengineMigrationConfigToken.FindAll(config, -1) {
		token := string(match)
		if strings.HasPrefix(token, "#") {
			continue
		}
		if token == "{" || token == "}" || token == ";" {
			directive, atDirectiveStart = "", true
			continue
		}
		if atDirectiveStart {
			directive, atDirectiveStart = token, false
			continue
		}
		if !tengineMigrationTLSDirective.MatchString(directive) {
			continue
		}
		directive = ""
		path := strings.Trim(token, `"'`)
		if strings.ContainsAny(path, "$\\") || filepath.Clean(path) != path || path == ".." || strings.HasPrefix(path, "../") {
			return "", tengineMigrationError("证书和密钥必须使用可验证的静态文件路径")
		}
		if !filepath.IsAbs(path) {
			path = filepath.Join(filepath.Dir(component.Config), path)
		}
		if !tengineMigrationPath.MatchString(path) {
			return "", tengineMigrationError("证书和密钥必须使用可验证的静态文件路径")
		}
		paths[path] = struct{}{}
	}
	if len(paths) > 256 {
		return "", tengineMigrationError("证书路径数量超出单次迁移检查范围")
	}
	checks := make([]string, 0, len(paths))
	for path := range paths {
		target, err := filepath.EvalSymlinks(path)
		if err != nil || validateRedisMigrationRootOwned(target) != nil {
			return "", tengineMigrationError("无法安全读取原证书、密钥或服务文件")
		}
		info, err := os.Stat(target)
		if err != nil || info.Size() > 64<<20 {
			return "", tengineMigrationError("原程序或证书文件超出检查范围")
		}
		data, err := os.ReadFile(target)
		if err != nil {
			return "", tengineMigrationError("无法读取迁移源文件")
		}
		checks = append(checks, fmt.Sprintf("%x  %s\n", sha256.Sum256(data), path))
	}
	sort.Strings(checks)
	manifest := strings.Join(checks, "")
	if len(manifest) > 64<<10 {
		return "", tengineMigrationError("证书路径清单超出单次迁移检查范围")
	}
	return manifest, nil
}

func ValidateTengineMigrationPackage(version string, pin *scriptregistry.PackagePin) error {
	if version != TengineMigrationTargetVersion || pin == nil || pin.Component != "tengine" || pin.SoftwareVersion != version || pin.Channel != "stable" ||
		len(pin.PackageSHA256) != 64 || scriptregistry.ComparePackageVersions(pin.ResolvedVersion, tengineMigrationMinPackage) < 0 {
		return tengineMigrationError("需要当前主机匹配的 Tengine 3.2.0 迁移组件包 1.0.31 或更新版")
	}
	return nil
}

func PreviewTengineMigration(ctx context.Context) (TengineMigrationPlan, error) {
	source, err := inspectTengineMigration(ctx)
	if err != nil {
		return TengineMigrationPlan{}, err
	}
	info, err := NewInstaller().resolveInstallParams(ctx, source.params)
	if err != nil {
		return TengineMigrationPlan{}, err
	}
	if err := ValidateTengineMigrationPackage(source.Version, info.PackagePin); err != nil {
		return TengineMigrationPlan{}, err
	}
	source.Package = info.PackagePin
	return source.TengineMigrationPlan, nil
}

func checkTengineMigrationRevision(ctx context.Context, revision string) (tengineMigrationSource, error) {
	source, err := inspectTengineMigration(ctx)
	if err != nil {
		return source, err
	}
	if revision == "" || source.Revision != revision {
		return source, errors.New("CONFIG_REVISION_CONFLICT: Tengine 原进程、配置或证书已变化，请重新预检")
	}
	return source, nil
}

func ValidateTengineMigrationRevision(ctx context.Context, revision string) error {
	_, err := checkTengineMigrationRevision(ctx, revision)
	return err
}

func ApplyTengineMigration(ctx context.Context, revision, version string, pin *scriptregistry.PackagePin, logPath string, observer script.ExecutionObserver) error {
	if err := ValidateTengineMigrationPackage(version, pin); err != nil {
		return err
	}
	source, err := checkTengineMigrationRevision(ctx, revision)
	if err != nil {
		return err
	}
	source.params.ResolvedPackage = pin
	_, err = NewInstaller().InstallTask(ctx, source.params, logPath, observer)
	if err == nil {
		if reporter, ok := observer.(interface{ OnRuntimeVersion(string) }); ok {
			reporter.OnRuntimeVersion(version)
		}
	}
	return err
}
