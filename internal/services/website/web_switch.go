package website

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"oneinstack/app"
	"oneinstack/internal/models"
	"oneinstack/internal/services/legacyoneinstack"

	"gorm.io/gorm"
)

type WebSwitchPlan struct {
	Source          string   `json:"source"`
	Target          string   `json:"target"`
	Revision        string   `json:"revision"`
	TargetInstalled bool     `json:"targetInstalled"`
	TargetVersion   string   `json:"targetVersion,omitempty"`
	DefaultPort     int      `json:"defaultPort"`
	Sites           int      `json:"sites"`
	Listeners       []string `json:"listeners"`
}

type switchRuntime struct {
	Engine, Unit, Binary, Prefix, Main, Version, Identity string
	PID                                                   int
	Enabled                                               bool
}

type switchProbe struct {
	Host, Endpoint, Protocol string
}

type switchResponse struct {
	Status       int
	Certificates string
}

type webSwitchState struct {
	WebSwitchPlan
	source         switchRuntime
	target         switchRuntime
	sites          []models.Website
	probes         []switchProbe
	vhostRoot      string
	sourceRevision string
}

type WebSwitchObserver interface {
	OnActionStart(string)
	OnActionComplete(string)
	OnRollbackStart()
	OnRollbackComplete(error)
}

func CanSwitchWebEngines(source, target string) bool {
	return source != target && (source == "nginx" || source == "tengine") && (target == "nginx" || target == "tengine")
}

func PlanWebServerSwitch(ctx context.Context, target string) (WebSwitchPlan, error) {
	if err := checkPendingWebSwitch(); err != nil {
		return WebSwitchPlan{}, err
	}
	state, err := inspectWebSwitch(ctx, target)
	return state.WebSwitchPlan, err
}

func inspectWebSwitch(ctx context.Context, target string) (webSwitchState, error) {
	var state webSwitchState
	database := app.DB()
	if database == nil {
		return state, errors.New("website database is not initialized")
	}
	active, err := DetectWebServer()
	if err != nil || !active.Running || !CanSwitchWebEngines(active.Component, target) {
		return state, runtimeActionError("WEB_SWITCH_UNAVAILABLE: 当前运行的 Web 引擎不支持此切换")
	}
	state.source, err = readSwitchRuntime(ctx, database, active.Component)
	if err != nil || state.source.PID == 0 || canonicalPath(active.BinaryPath) != state.source.Binary {
		return state, runtimeActionError("WEB_SWITCH_UNAVAILABLE: 无法确认当前受管 Web 服务的运行身份")
	}
	state.target, err = readSwitchRuntime(ctx, database, target)
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return state, err
	}
	if state.target.PID != 0 || state.target.Enabled {
		return state, runtimeActionError("WEB_SWITCH_UNAVAILABLE: 切换目标必须处于未启用的待机状态")
	}
	state.Source, state.Target = active.Component, target
	state.TargetInstalled = err == nil
	state.TargetVersion = state.target.Version
	state.vhostRoot = filepath.Dir(managedVhostDir(active.Component))
	state.Listeners, err = switchListeners(ctx, state.source.PID)
	if err != nil || len(state.Listeners) == 0 {
		return state, runtimeActionError("WEB_SWITCH_LISTENER_CHANGED: 无法确认源服务监听")
	}
	if err := database.WithContext(ctx).Order("id").Find(&state.sites).Error; err != nil {
		return state, err
	}
	hash := sha256.New()
	writeDigest := func(value any) error { return json.NewEncoder(hash).Encode(value) }
	if err := writeDigest(state.source); err != nil {
		return state, err
	}
	if err := writeDigest(state.Listeners); err != nil {
		return state, err
	}
	main, err := readBoundedFile(state.source.Main, maxWebServerConfigBytes)
	if err != nil {
		return state, err
	}
	if err := writeDigest(main); err != nil {
		return state, err
	}
	state.DefaultPort = defaultSwitchPort(state.source, state.Listeners)
	managed := make(map[string]bool, len(state.sites))
	for _, site := range state.sites {
		if site.Engine != active.Component || site.Origin == legacyoneinstack.Origin {
			return state, runtimeActionError("WEB_SWITCH_UNAVAILABLE: 网站配置需要先归入当前引擎的受管目录")
		}
		if err := writeDigest(site); err != nil {
			return state, err
		}
		if !site.Enabled {
			continue
		}
		if !configNamePattern.MatchString(site.Name + ".conf") {
			return state, runtimeActionError("WEB_SWITCH_UNAVAILABLE: 网站配置名称无效")
		}
		path := filepath.Join(state.vhostRoot, state.Source, site.Name+".conf")
		content, err := legacyoneinstack.ReadFile(path)
		if err != nil || len(content) == 0 {
			return state, runtimeActionError("WEB_SWITCH_UNAVAILABLE: 找不到已启用网站的受管配置")
		}
		if err := writeDigest(content); err != nil {
			return state, err
		}
		probes, err := webSwitchProbes(site, string(content), state.Listeners)
		if err != nil {
			return state, err
		}
		state.probes = append(state.probes, probes...)
		managed[path] = true
	}
	effectiveConfig, err := inspectSwitchConfig(ctx, state.source, managed)
	if err != nil {
		return state, err
	}
	if err := writeDigest(effectiveConfig); err != nil {
		return state, err
	}
	state.Sites = len(state.sites)
	state.sourceRevision = hex.EncodeToString(hash.Sum(nil))
	if err := writeDigest(state.target); err != nil {
		return state, err
	}
	state.Revision = hex.EncodeToString(hash.Sum(nil))
	return state, nil
}

func inspectSwitchConfig(ctx context.Context, runtime switchRuntime, managed map[string]bool) ([32]byte, error) {
	var digest [32]byte
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	dump, err := (OSCommandRunner{}).Run(ctx, runtime.Binary, "-T", "-p", ensureTrailingSeparator(runtime.Prefix), "-c", runtime.Main)
	if err != nil {
		return digest, runtimeActionError("WEB_SWITCH_UNAVAILABLE: 无法校验当前生效的 Web 配置树")
	}
	const marker = "# configuration file "
	loaded := make(map[string]bool)
	for _, segment := range strings.Split(string(dump), marker)[1:] {
		label, config, ok := strings.Cut(segment, "\n")
		if !ok || !strings.HasSuffix(label, ":") {
			continue
		}
		path := filepath.Clean(strings.TrimSuffix(label, ":"))
		if managed[path] {
			loaded[path] = true
			continue
		}
		tokens, err := nginxConfigTokens(config)
		if err != nil {
			return digest, runtimeActionError("WEB_SWITCH_UNAVAILABLE: 生效配置中包含无法识别的站点布局")
		}
		defaultFile := path == runtime.Main || path == filepath.Join(filepath.Dir(runtime.Main), "conf.d", "default.conf")
		for i := 0; i+1 < len(tokens); i++ {
			switch tokens[i].text {
			case "stream", "mail":
				if tokens[i+1].text == "{" {
					return digest, runtimeActionError("WEB_SWITCH_UNAVAILABLE: 自动切换仅支持受管 HTTP 和 HTTPS 站点")
				}
			case "server":
				if tokens[i+1].text == "{" && !defaultFile {
					return digest, runtimeActionError("WEB_SWITCH_UNAVAILABLE: 生效配置中有未登记为面板站点的虚拟主机")
				}
			case "server_name":
				for j := i + 1; j < len(tokens) && tokens[j].text != ";"; j++ {
					if tokens[j].text != "_" && tokens[j].text != "localhost" && tokens[j].text != "" {
						return digest, runtimeActionError("WEB_SWITCH_UNAVAILABLE: 存在未登记为面板站点的域名")
					}
				}
			case "ssl_certificate", "ssl_certificate_key":
				return digest, runtimeActionError("WEB_SWITCH_UNAVAILABLE: 站点证书需要在受管虚拟主机内配置，才能验证切换前后的证书")
			}
		}
	}
	if len(loaded) != len(managed) || !strings.Contains(string(dump), marker) {
		return digest, runtimeActionError("WEB_SWITCH_UNAVAILABLE: 受管站点配置未全部加载到源引擎")
	}
	// Diagnostics can contain transient process metadata, so hash only the
	// effective configuration printed by the native binary.
	return sha256.Sum256(dump[strings.Index(string(dump), marker):]), nil
}

func readSwitchRuntime(ctx context.Context, database *gorm.DB, engine string) (switchRuntime, error) {
	var row models.Software
	if err := database.WithContext(ctx).Where("installed = ? AND component = ?", true, engine).Order("id DESC").First(&row).Error; err != nil {
		return switchRuntime{}, err
	}
	unit := webServiceName(engine)
	values, err := systemctlShowProperties(unit+".service", "LoadState", "ActiveState", "MainPID", "UnitFileState", "ExecStart")
	if err != nil || values["LoadState"] != "loaded" || (values["UnitFileState"] != "enabled" && values["UnitFileState"] != "disabled") {
		return switchRuntime{}, runtimeActionError("WEB_SWITCH_UNAVAILABLE: 目标或源服务缺少可验证的 systemd 单元")
	}
	binary := parseSystemdExecStartBinary(values["ExecStart"])
	if binary == "" || (filepath.Base(binary) != engine && !(engine == "tengine" && filepath.Base(binary) == "nginx")) {
		return switchRuntime{}, runtimeActionError("WEB_SWITCH_UNAVAILABLE: Web 服务启动程序不符合组件记录")
	}
	prefix, configRoot, ok := inspectWebServerLayout(binary)
	if override := parseSystemdRuntimeFlag(values["ExecStart"], "-p"); override != "" {
		prefix = filepath.Clean(override)
	}
	if !ok {
		prefix, configRoot = defaultManagedWebServerLayout(engine, binary)
	}
	main := parseSystemdRuntimeFlag(values["ExecStart"], "-c")
	if main == "" {
		main = filepath.Join(configRoot, engine+".conf")
		if engine == "tengine" && !isRegularFile(main) {
			main = filepath.Join(configRoot, "nginx.conf")
		}
	} else if !filepath.IsAbs(main) {
		main = filepath.Join(prefix, main)
	}
	for _, path := range []string{binary, prefix, main} {
		if !filepath.IsAbs(path) || legacyoneinstack.ValidatePath(path) != nil {
			return switchRuntime{}, runtimeActionError("WEB_SWITCH_UNAVAILABLE: Web 服务配置路径无法核验")
		}
	}
	binary = canonicalPath(binary)
	pid, _ := strconv.Atoi(values["MainPID"])
	if values["ActiveState"] == "active" {
		executable, readErr := os.Readlink(fmt.Sprintf("/proc/%d/exe", pid))
		if pid == 0 || readErr != nil || canonicalPath(executable) != binary {
			return switchRuntime{}, runtimeActionError("WEB_SWITCH_UNAVAILABLE: Web 服务进程与单元不一致")
		}
	} else if pid != 0 || (values["ActiveState"] != "inactive" && values["ActiveState"] != "failed") {
		return switchRuntime{}, runtimeActionError("WEB_SWITCH_UNAVAILABLE: Web 服务正在改变运行状态")
	}
	version := inspectWebServerVersion(engine, binary)
	if version == "" || version != row.InstallVersion || (strings.TrimSpace(row.ServiceName) != "" && row.ServiceName != unit) {
		return switchRuntime{}, runtimeActionError("WEB_SWITCH_UNAVAILABLE: Web 服务实际版本与安装记录不一致")
	}
	identity, err := legacyoneinstack.ServiceRevision(ctx, unit)
	if err != nil {
		return switchRuntime{}, err
	}
	return switchRuntime{Engine: engine, Unit: unit + ".service", Binary: binary, Prefix: prefix, Main: filepath.Clean(main), Version: version, Identity: identity, PID: pid, Enabled: values["UnitFileState"] == "enabled"}, nil
}

func defaultSwitchPort(runtime switchRuntime, listeners []string) int {
	content, _ := readBoundedFile(filepath.Join(filepath.Dir(runtime.Main), "conf.d", "default.conf"), maxWebServerConfigBytes)
	for _, listener := range websiteListeners(runtime.Engine, string(content)) {
		if listener.Protocol == "http" {
			return listener.Port
		}
	}
	for _, listener := range listeners {
		if strings.HasSuffix(listener, ":80") {
			return 80
		}
	}
	_, port, _ := net.SplitHostPort(strings.TrimPrefix(strings.TrimPrefix(listeners[0], "4/"), "6/"))
	number, _ := strconv.Atoi(port)
	return number
}

func switchListeners(ctx context.Context, pid int) ([]string, error) {
	var result []string
	for _, protocol := range []string{"4", "6"} {
		output, err := (OSCommandRunner{}).Run(ctx, "ss", "-H", "-ltnp", "-"+protocol)
		if err != nil {
			return nil, err
		}
		for _, line := range strings.Split(string(output), "\n") {
			fields := strings.Fields(line)
			if len(fields) >= 5 && strings.Contains(line, "pid="+strconv.Itoa(pid)+",") {
				result = append(result, protocol+"/"+fields[3])
			}
		}
	}
	slices.Sort(result)
	return slices.Compact(result), nil
}

func webSwitchProbes(site models.Website, content string, endpoints []string) ([]switchProbe, error) {
	domains, _, err := normalizeDomains(site.Domain, site.Name)
	if err != nil {
		return nil, err
	}
	// Parse tokens so inline listen directives receive the same coverage.
	tokens, err := nginxConfigTokens(content)
	if err != nil {
		return nil, err
	}
	var probes []switchProbe
	for i := 0; i+1 < len(tokens); i++ {
		if tokens[i].text != "listen" || i > 0 && !slices.Contains([]string{"{", "}", ";"}, tokens[i-1].text) {
			continue
		}
		value := tokens[i+1].text
		_, port, splitErr := net.SplitHostPort(value)
		if splitErr != nil {
			port = value
		}
		if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
			return nil, runtimeActionError("WEB_SWITCH_UNAVAILABLE: 网站包含无法验证的监听")
		}
		protocol := "http"
		for j := i + 2; j < len(tokens) && tokens[j].text != ";"; j++ {
			switch tokens[j].text {
			case "ssl":
				protocol = "https"
			case "quic", "udp", "proxy_protocol":
				return nil, runtimeActionError("WEB_SWITCH_UNAVAILABLE: 此网站监听协议无法自动切换")
			}
		}
		for _, endpoint := range endpoints {
			if !strings.HasSuffix(endpoint, ":"+port) {
				continue
			}
			address, port, err := net.SplitHostPort(endpoint[2:])
			if err != nil {
				return nil, err
			}
			if address == "*" || address == "0.0.0.0" || address == "::" {
				address = "127.0.0.1"
				if strings.HasPrefix(endpoint, "6/") {
					address = "::1"
				}
			}
			for _, domain := range domains {
				probes = append(probes, switchProbe{Host: strings.Replace(domain, "*.", "oneinstack-switch.", 1), Endpoint: net.JoinHostPort(address, port), Protocol: protocol})
			}
		}
	}
	if len(probes) == 0 {
		return nil, runtimeActionError("WEB_SWITCH_UNAVAILABLE: 找不到网站可验证的 HTTP 或 HTTPS 监听")
	}
	return probes, nil
}

func sampleSwitchProbes(ctx context.Context, probes []switchProbe) (map[switchProbe]switchResponse, error) {
	result := make(map[switchProbe]switchResponse, len(probes))
	for _, probe := range probes {
		if _, seen := result[probe]; seen {
			continue
		}
		transport := &http.Transport{
			DisableKeepAlives: true,
			// The probe compares the served certificate chain byte-for-byte
			// with the source, including deployments with private trust roots.
			TLSClientConfig: &tls.Config{ServerName: probe.Host, InsecureSkipVerify: true},
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "tcp", probe.Endpoint)
			},
		}
		client := http.Client{Transport: transport, Timeout: 2 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		target := url.URL{Scheme: probe.Protocol, Host: probe.Host, Path: "/"}
		request, err := http.NewRequestWithContext(ctx, http.MethodHead, target.String(), nil)
		if err != nil {
			return nil, err
		}
		response, err := client.Do(request)
		if err != nil {
			return nil, runtimeActionError("WEB_SWITCH_PROBE_FAILED: 站点监听未通过 HTTP 或 HTTPS 探测")
		}
		response.Body.Close()
		fingerprint := ""
		if response.TLS != nil {
			hash := sha256.New()
			for _, certificate := range response.TLS.PeerCertificates {
				hash.Write(certificate.Raw)
			}
			fingerprint = hex.EncodeToString(hash.Sum(nil))
		}
		result[probe] = switchResponse{Status: response.StatusCode, Certificates: fingerprint}
	}
	return result, nil
}

func switchSystemctl(ctx context.Context, action string, runtime switchRuntime) error {
	_, err := (OSCommandRunner{}).Run(ctx, "systemctl", action, runtime.Unit)
	if err != nil {
		return runtimeActionError("WEB_SWITCH_SERVICE_FAILED: Web 服务启停或开机策略变更失败")
	}
	return nil
}

// ApplyWebServerSwitch runs inside the serialized Web runtime task. prepare
// installs a missing target as a stopped, disabled runtime using a pinned package.
func ApplyWebServerSwitch(ctx context.Context, taskID, target, revision string, prepare func(context.Context, int) error, observer WebSwitchObserver) error {
	observer.OnActionStart("precheck")
	if err := checkPendingWebSwitch(); err != nil {
		return err
	}
	state, err := inspectWebSwitch(ctx, target)
	if err != nil {
		return err
	}
	if state.Revision != revision {
		return runtimeActionError("CONFIG_REVISION_CONFLICT: Web 服务或站点已变化，请重新预览")
	}
	if !state.TargetInstalled {
		if prepare == nil {
			return runtimeActionError("WEB_SWITCH_UNAVAILABLE: 目标组件缺少可验证的待机制品")
		}
		if err := prepare(ctx, state.DefaultPort); err != nil {
			return err
		}
		prepared, err := inspectWebSwitch(ctx, target)
		if err != nil {
			return err
		}
		if !prepared.TargetInstalled || prepared.sourceRevision != state.sourceRevision {
			return runtimeActionError("CONFIG_REVISION_CONFLICT: 准备目标组件期间源服务已变化")
		}
		state = prepared
	}
	observer.OnActionComplete("precheck")

	database := app.DB()
	root := state.vhostRoot
	if err := os.MkdirAll(root, 0750); err != nil {
		return err
	}
	service := &Service{
		DB: database, VhostRoot: root, WebRoot: app.ONE_CONFIG.System.WebPath,
		LogRoot: app.ONE_CONFIG.System.LogPath, ChallengeRoot: app.ONE_CONFIG.System.ACMEChallengePath,
		Publisher: &Publisher{
			Engine: target, ConfigDir: filepath.Join(root, target), NginxBinary: state.target.Binary,
			MainConfigPath: state.target.Main, RuntimePrefix: state.target.Prefix, ServiceName: webServiceName(target),
			Runner: OSCommandRunner{},
		},
	}
	baseline, err := sampleSwitchProbes(ctx, state.probes)
	if err != nil {
		return err
	}
	if state.source.Main == state.target.Main || state.source.Prefix == state.target.Prefix || state.source.Binary == state.target.Binary ||
		pathWithinPath(state.source.Prefix, state.target.Prefix) || pathWithinPath(state.target.Prefix, state.source.Prefix) {
		return runtimeActionError("WEB_SWITCH_UNAVAILABLE: 两个组件需要独立的运行目录与配置")
	}
	attempted, started := false, false
	targetSites := make(map[string]bool)
	for _, site := range state.sites {
		if site.Enabled {
			targetSites[filepath.Join(root, target, site.Name+".conf")] = true
		}
	}
	checkpoint := webSwitchCheckpoint{Source: state.source, Target: state.target, Listeners: state.Listeners}
	for probe, response := range baseline {
		checkpoint.Probes = append(checkpoint.Probes, webSwitchCheck{probe, response})
	}
	activate := func(callCtx context.Context) error {
		if started {
			return service.Publisher.runNginx(callCtx, "-s", "reload")
		}
		if attempted {
			return nil
		}
		current, err := readSwitchRuntime(callCtx, database, state.Source)
		if err != nil || current != state.source {
			return runtimeActionError("CONFIG_REVISION_CONFLICT: 源服务已变化，请重新预览")
		}
		currentTarget, err := readSwitchRuntime(callCtx, database, state.Target)
		if err != nil || currentTarget != state.target {
			return runtimeActionError("CONFIG_REVISION_CONFLICT: 目标服务已变化，请重新预览")
		}
		if _, err := inspectSwitchConfig(callCtx, state.target, targetSites); err != nil {
			return err
		}
		attempted = true
		if err := stopSwitchRuntime(callCtx, database, state.source); err != nil {
			return err
		}
		if err := switchSystemctl(callCtx, "start", state.target); err != nil {
			return err
		}
		started = true
		return nil
	}
	verify := func(callCtx context.Context) error {
		if err := verifyWebSwitchRuntime(callCtx, database, state.target, state.Listeners, state.probes, baseline); err != nil {
			return err
		}
		if state.source.Enabled {
			if err := switchSystemctl(callCtx, "disable", state.source); err != nil {
				return err
			}
			if err := switchSystemctl(callCtx, "enable", state.target); err != nil {
				return err
			}
		}
		return nil
	}
	observer.OnActionStart("configure")
	_, err = service.migrateManagedWebsites(ctx, &webMigrationCutover{
		taskID: taskID,
		check: func(ctx context.Context) error {
			current, err := inspectWebSwitch(ctx, target)
			if err != nil {
				return err
			}
			if current.Revision != state.Revision {
				return runtimeActionError("CONFIG_REVISION_CONFLICT: 准备切换时发现服务或站点已变化")
			}
			return nil
		},
		activate: activate,
		verify:   verify,
		checkpoint: func(path string, sites []models.Website) error {
			return checkpoint.save(taskID, path, root, sites)
		},
	})
	if err == nil {
		if err := clearWebSwitchCheckpoint(taskID); err != nil {
			return runtimeActionError("STATE_REPAIR_REQUIRED: 切换已生效，任务恢复记录有待清理")
		}
		observer.OnActionComplete("configure")
		observer.OnActionStart("verify")
		observer.OnActionComplete("verify")
		return nil
	}
	var actionErr runtimeActionError
	if errors.As(err, &actionErr) && actionErr.ErrorCode() == "STATE_REPAIR_REQUIRED" {
		return err
	}
	if !attempted {
		if !(errors.As(err, &actionErr) && actionErr.ErrorCode() == "RECOVERY_REQUIRED") {
			_ = clearWebSwitchCheckpoint(taskID)
		}
		return err
	}
	observer.OnRollbackStart()
	rollbackCtx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	rollbackErr := stopSwitchRuntime(rollbackCtx, database, state.target)
	if rollbackErr == nil {
		rollbackErr = errors.Join(
			switchSystemctl(rollbackCtx, "disable", state.target),
			switchSystemctl(rollbackCtx, "start", state.source),
		)
		if state.source.Enabled {
			rollbackErr = errors.Join(rollbackErr, switchSystemctl(rollbackCtx, "enable", state.source))
		}
		rollbackErr = errors.Join(rollbackErr, verifyWebSwitchRuntime(rollbackCtx, database, state.source, state.Listeners, state.probes, baseline))
	}
	if errors.As(err, &actionErr) && actionErr.ErrorCode() == "RECOVERY_REQUIRED" {
		rollbackErr = errors.Join(rollbackErr, actionErr)
	}
	if rollbackErr == nil {
		rollbackErr = clearWebSwitchCheckpoint(taskID)
	}
	observer.OnRollbackComplete(rollbackErr)
	if rollbackErr != nil {
		return errors.Join(runtimeActionError("RECOVERY_REQUIRED: 无法确认原引擎已恢复，请检查任务恢复记录"), err, rollbackErr)
	}
	return err
}

func stopSwitchRuntime(ctx context.Context, database *gorm.DB, runtime switchRuntime) error {
	if err := switchSystemctl(ctx, "stop", runtime); err != nil {
		return err
	}
	state, err := readSwitchRuntime(ctx, database, runtime.Engine)
	if err != nil || state.PID != 0 || state.Identity != runtime.Identity {
		return runtimeActionError("WEB_SWITCH_SERVICE_FAILED: 无法确认 Web 服务已停止")
	}
	return nil
}

func pathWithinPath(base, path string) bool {
	relative, err := filepath.Rel(base, path)
	return err == nil && relative != "." && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))
}

func verifyWebSwitchRuntime(ctx context.Context, database *gorm.DB, expected switchRuntime, listeners []string,
	probes []switchProbe, baseline map[switchProbe]switchResponse,
) error {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	for {
		runtime, err := readSwitchRuntime(ctx, database, expected.Engine)
		if err == nil && runtime.PID != 0 && runtime.Binary == expected.Binary && runtime.Main == expected.Main {
			actual, err := switchListeners(ctx, runtime.PID)
			if err == nil && slices.Equal(actual, listeners) {
				responses, err := sampleSwitchProbes(ctx, probes)
				if err == nil {
					matches := true
					for probe, response := range baseline {
						if responses[probe] != response {
							matches = false
							break
						}
					}
					if matches {
						return nil
					}
				}
			}
		}
		select {
		case <-ctx.Done():
			return runtimeActionError("WEB_SWITCH_VERIFY_FAILED: 监听、站点响应或 HTTPS 证书与切换前不一致")
		case <-time.After(250 * time.Millisecond):
		}
	}
}
