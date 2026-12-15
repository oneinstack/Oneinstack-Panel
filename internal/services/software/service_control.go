package software

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"oneinstack/app"
	"oneinstack/internal/models"
	"oneinstack/internal/services/componentstate"
	"oneinstack/internal/services/legacyoneinstack"
	"oneinstack/internal/services/scriptregistry"
	"oneinstack/router/input"

	"gorm.io/gorm"
)

const maxServiceProbeBytes = 64 * 1024

var (
	serviceStatePattern        = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)
	serviceNamePattern         = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.@-]{0,127}$`)
	runtimeVersionPattern      = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z._:+-]{0,63}$`)
	softwareVersionPattern     = regexp.MustCompile(`^[0-9]+(?:\.[0-9]+){1,3}(?:[-+][0-9A-Za-z.-]+)?$`)
	phpVersionedServicePattern = regexp.MustCompile(`^php-fpm-[0-9]+\.[0-9]+$`)
)

type ComponentServiceDefinition struct {
	Component        string   `json:"component"`
	SoftwareKey      string   `json:"softwareKey"`
	DisplayName      string   `json:"displayName"`
	ServiceName      string   `json:"serviceName"`
	RuntimeGroup     string   `json:"runtimeGroup,omitempty"`
	ManageScopes     []string `json:"manageScopes,omitempty"`
	readinessPort    string
	readinessVersion string
}

type ComponentServiceProbe struct {
	BinaryPath       string   `json:"binaryPath,omitempty"`
	Component        string   `json:"component"`
	ServiceName      string   `json:"serviceName"`
	LoadState        string   `json:"loadState"`
	ActiveState      string   `json:"activeState"`
	SubState         string   `json:"subState"`
	UnitFileState    string   `json:"unitFileState"`
	RuntimeVersion   string   `json:"runtimeVersion,omitempty"`
	RuntimeComponent string   `json:"runtimeComponent,omitempty"`
	RecordedVersion  string   `json:"recordedVersion,omitempty"`
	VersionState     string   `json:"versionState,omitempty"`
	Ownership        string   `json:"ownership,omitempty"`
	SocketState      string   `json:"socketState,omitempty"`
	CanReload        bool     `json:"canReload"`
	AvailableActions []string `json:"availableActions"`
	PackageSource    string   `json:"packageSource"`
}

func SupportedComponentServices() []ComponentServiceDefinition {
	return []ComponentServiceDefinition{
		{Component: "nginx", SoftwareKey: "webserver", DisplayName: "Nginx", ServiceName: "oneinstack-nginx", RuntimeGroup: "web-server", ManageScopes: []string{"web_service"}},
		{Component: "openresty", SoftwareKey: "openresty", DisplayName: "OpenResty", ServiceName: "oneinstack-openresty", RuntimeGroup: "web-server", ManageScopes: []string{"web_service"}},
		{Component: "tengine", SoftwareKey: "tengine", DisplayName: "Tengine", ServiceName: "oneinstack-tengine", RuntimeGroup: "web-server", ManageScopes: []string{"web_service"}},
		{Component: "caddy", SoftwareKey: "caddy", DisplayName: "Caddy", ServiceName: "oneinstack-caddy", RuntimeGroup: "web-server", ManageScopes: []string{"web_service"}},
		{Component: "apache", SoftwareKey: "apache", DisplayName: "Apache HTTP Server", ServiceName: "oneinstack-httpd", RuntimeGroup: "web-server", ManageScopes: []string{"web_service"}},
		{Component: "mysql", SoftwareKey: "db", DisplayName: "MySQL", ServiceName: "mysql", RuntimeGroup: "database", ManageScopes: []string{"database"}},
		{Component: "mariadb", SoftwareKey: "mariadb", DisplayName: "MariaDB", ServiceName: "mariadb", RuntimeGroup: "database", ManageScopes: []string{"database"}},
		{Component: "php", SoftwareKey: "php", DisplayName: "PHP-FPM", ServiceName: "php-fpm", RuntimeGroup: "php-runtime", ManageScopes: []string{"runtime"}},
		{Component: "redis", SoftwareKey: "redis", DisplayName: "Redis", ServiceName: "redis-server", ManageScopes: []string{"cache"}},
		{Component: "opensearch", SoftwareKey: "opensearch", DisplayName: "OpenSearch", ServiceName: "opensearch", ManageScopes: []string{"middleware"}},
		{Component: "firewalld", SoftwareKey: "firewalld", DisplayName: "firewalld", ServiceName: "firewalld", RuntimeGroup: "firewall", ManageScopes: []string{"security"}},
		{Component: "fail2ban", SoftwareKey: "fail2ban", DisplayName: "Fail2ban", ServiceName: "fail2ban", ManageScopes: []string{"security"}},
	}
}

func NormalizeServiceComponent(value string) (ComponentServiceDefinition, error) {
	normalized := strings.ToLower(strings.TrimSpace(value))
	for _, definition := range SupportedComponentServices() {
		if normalized == definition.Component ||
			normalized == definition.SoftwareKey ||
			normalized == definition.ServiceName {
			return definition, nil
		}
	}
	if normalized == "mongodb" || normalized == "mongod" {
		return ComponentServiceDefinition{
			Component:    "mongodb",
			SoftwareKey:  "mongodb",
			DisplayName:  "MongoDB",
			ServiceName:  "mongod",
			ManageScopes: []string{"database"},
		}, nil
	}
	if normalized == "minio" {
		return ComponentServiceDefinition{
			Component:   "minio",
			SoftwareKey: "minio",
			DisplayName: "MinIO",
			ServiceName: "minio",
		}, nil
	}
	return ComponentServiceDefinition{}, fmt.Errorf("unsupported component service: %s", value)
}

// ResolveServiceComponent resolves built-in aliases and catalog-managed
// service metadata. Catalog applications without a serviceName remain
// unavailable to service control by default.
func ResolveServiceComponent(database *gorm.DB, value string) (ComponentServiceDefinition, error) {
	normalized := strings.ToLower(strings.TrimSpace(value))
	legacy, legacyErr := NormalizeServiceComponent(normalized)
	if database == nil {
		return legacy, legacyErr
	}
	var row models.Software
	query := database.Where("installed = ?", true)
	if normalized == "webserver" {
		query = query.Where(
			"(`key` = ? OR component = ?)",
			"webserver", "nginx",
		)
	} else if normalized == "nginx" {
		query = query.Where("component = ? OR ((component = '' OR component IS NULL OR component = ?) AND `key` = ?)", "nginx", "webserver", "webserver")
	} else {
		query = query.Where("(`key` = ? OR component = ?)", normalized, normalized)
	}
	err := query.Order("install_time DESC").First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		query = database.Where("catalog_managed = ?", true)
		if normalized == "webserver" {
			query = query.Where(
				"(`key` = ? OR component = ?)",
				"webserver", "nginx",
			)
		} else if normalized == "nginx" {
			query = query.Where("component = ? OR ((component = '' OR component IS NULL OR component = ?) AND `key` = ?)", "nginx", "webserver", "webserver")
		} else {
			query = query.Where("(`key` = ? OR component = ?)", normalized, normalized)
		}
		err = query.Order("catalog_visible DESC, id DESC").First(&row).Error
	}
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return ComponentServiceDefinition{}, err
	}
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return legacy, legacyErr
	}
	return serviceDefinitionFromRow(row, legacy, legacyErr)
}

// InstalledComponentServices returns the built-in service cards plus any
// installed catalog application that declares a serviceName. This keeps new
// applications out of service control until their package metadata is
// complete, while avoiding a code change for every new component.
func InstalledComponentServices(database *gorm.DB) ([]ComponentServiceDefinition, error) {
	definitions := SupportedComponentServices()
	if database == nil {
		return definitions, nil
	}
	var rows []models.Software
	if err := database.Where("installed = ?", true).
		Order("install_time DESC, id DESC").Find(&rows).Error; err != nil {
		return nil, err
	}
	byComponent := make(map[string]int, len(definitions))
	selected := make(map[string]bool)
	for index, definition := range definitions {
		byComponent[definition.Component] = index
	}
	for _, row := range rows {
		candidate := strings.TrimSpace(row.Component)
		if candidate == "" {
			candidate = strings.TrimSpace(row.Key)
		}
		legacy, legacyErr := NormalizeServiceComponent(candidate)
		definition, err := serviceDefinitionFromRow(row, legacy, legacyErr)
		if err != nil {
			continue
		}
		if selected[definition.Component] {
			continue
		}
		selected[definition.Component] = true
		if index, exists := byComponent[definition.Component]; exists {
			definitions[index] = definition
			continue
		}
		byComponent[definition.Component] = len(definitions)
		definitions = append(definitions, definition)
	}
	return definitions, nil
}

func serviceDefinitionFromRow(
	row models.Software,
	legacy ComponentServiceDefinition,
	legacyErr error,
) (ComponentServiceDefinition, error) {
	if legacyErr == nil {
		definition := legacy
		definition.readinessPort = normalizeServicePort(row.HttpPort)
		if strings.TrimSpace(row.Key) != "" {
			definition.SoftwareKey = strings.ToLower(strings.TrimSpace(row.Key))
		}
		if component := strings.ToLower(strings.TrimSpace(row.Component)); component != "" {
			if normalizedComponent, normalizeErr := NormalizeServiceComponent(component); normalizeErr == nil {
				// Catalog rows may store the software key (for example
				// webserver) in component. Keep the canonical component so
				// installing Apache cannot overwrite the Nginx status entry.
				definition.Component = normalizedComponent.Component
			} else {
				definition.Component = component
			}
		}
		if strings.TrimSpace(row.Name) != "" {
			definition.DisplayName = strings.TrimSpace(row.Name)
		}
		if strings.TrimSpace(row.ServiceName) != "" {
			definition.ServiceName = strings.TrimSpace(row.ServiceName)
		}
		if row.Origin == legacyoneinstack.Origin {
			// Empty means unverified, not the built-in managed unit name.
			definition.ServiceName = strings.TrimSpace(row.ServiceName)
		}
		if strings.TrimSpace(row.RuntimeGroup) != "" {
			definition.RuntimeGroup = strings.TrimSpace(row.RuntimeGroup)
		}
		definition.ManageScopes = decodeManageScopes(row.ManageScopesJSON)
		if len(definition.ManageScopes) == 0 {
			definition.ManageScopes = legacy.ManageScopes
		}
		return definition, nil
	}
	serviceName := strings.TrimSpace(row.ServiceName)
	if serviceName == "" || !serviceNamePattern.MatchString(serviceName) {
		return ComponentServiceDefinition{}, fmt.Errorf("service metadata is incomplete for %s", row.Component)
	}
	component := strings.ToLower(strings.TrimSpace(row.Component))
	if component == "" {
		return ComponentServiceDefinition{}, errors.New("service component is required")
	}
	softwareKey := strings.ToLower(strings.TrimSpace(row.Key))
	if softwareKey == "" {
		softwareKey = component
	}
	displayName := strings.TrimSpace(row.Name)
	if displayName == "" {
		displayName = component
	}
	return ComponentServiceDefinition{
		Component: component, SoftwareKey: softwareKey, DisplayName: displayName,
		ServiceName: serviceName, RuntimeGroup: strings.TrimSpace(row.RuntimeGroup),
		ManageScopes: decodeManageScopes(row.ManageScopesJSON), readinessPort: normalizeServicePort(row.HttpPort),
	}, nil
}

func decodeManageScopes(contents string) []string {
	var scopes []string
	if strings.TrimSpace(contents) == "" || json.Unmarshal([]byte(contents), &scopes) != nil {
		return nil
	}
	return scopes
}

func IsServiceAction(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "start", "stop", "restart", "reload":
		return true
	default:
		return false
	}
}

const (
	webServerRuntimeGroup = "web-server"
	phpFPMDefaultSocket   = "/dev/shm/php-cgi.sock"
	serviceReadyTimeout   = 30 * time.Second
)

func serviceUnitName(name string) string {
	name = strings.TrimSpace(name)
	if name == "" || strings.HasSuffix(name, ".service") {
		return name
	}
	return name + ".service"
}

func systemdShowProperty(ctx context.Context, unit, property string) (string, error) {
	output, err := exec.CommandContext(
		ctx, "systemctl", "show", unit, "--property="+property,
	).Output()
	if err != nil {
		return "", err
	}
	prefix := property + "="
	for _, line := range strings.Split(string(output), "\n") {
		if strings.HasPrefix(line, prefix) {
			return strings.TrimSpace(strings.TrimPrefix(line, prefix)), nil
		}
	}
	return "", fmt.Errorf("systemctl show output missing property %s", property)
}

func serviceIdentityName(name string) string {
	return strings.TrimSuffix(serviceUnitName(name), ".service")
}

func serviceUnitCandidates(definition ComponentServiceDefinition) []string {
	if definition.Component == "php" && definition.readinessVersion != "" {
		params := installedServiceInstallParams("php", "php", definition.readinessVersion)
		if slot := componentstate.PHPRuntimeSlot(params.Version, params.Parameters); slot != "default" && slot != "invalid" {
			return []string{"php-fpm-" + slot + ".service"}
		}
		if name := installParameterValue(params.Parameters, "service-name", "serviceName"); name != "" {
			return []string{serviceUnitName(name)}
		}
		if name := phpServiceNameForVersion(params.Version); name != "" {
			return []string{serviceUnitName(name)}
		}
		return []string{"php-fpm.service"}
	}
	names := []string{serviceUnitName(definition.ServiceName)}
	if strings.EqualFold(strings.TrimSpace(definition.Component), "php") {
		params := installedServiceInstallParams(definition.SoftwareKey, definition.Component, "")
		if serviceName := installParameterValue(params.Parameters, "service-name", "serviceName"); serviceName != "" {
			names = append(names, serviceUnitName(serviceName))
		}
		if serviceName := phpServiceNameForVersion(params.Version); serviceName != "" {
			names = append(names, serviceUnitName(serviceName))
		}
	}
	if strings.EqualFold(strings.TrimSpace(definition.Component), "redis") {
		// Managed Redis packages use redis.service. Older catalog rows and the
		// legacy service definition use redis-server.service instead.
		names = append(names, "redis.service", "redis-server.service")
	}
	result := make([]string, 0, len(names))
	seen := make(map[string]struct{}, len(names))
	for _, name := range names {
		if strings.TrimSpace(name) == "" {
			continue
		}
		if _, exists := seen[name]; exists {
			continue
		}
		seen[name] = struct{}{}
		result = append(result, name)
	}
	return result
}

func phpServiceNameForVersion(version string) string {
	switch strings.TrimSpace(version) {
	case "5.3.29":
		return "php-fpm-5.3"
	case "5.4.45":
		return "php-fpm-5.4"
	case "7.0.33":
		return "php-fpm-7.0"
	default:
		return ""
	}
}

func activeServiceUnit(ctx context.Context, definition ComponentServiceDefinition) string {
	for _, unit := range serviceUnitCandidates(definition) {
		if err := exec.CommandContext(ctx, "systemctl", "is-active", "--quiet", unit).Run(); err == nil {
			return unit
		}
	}
	return ""
}

// InspectHostService reads unit existence even for stopped/failed external
// installations. It never imports an installation or grants management rights.
func InspectHostService(ctx context.Context, definition ComponentServiceDefinition) (ComponentServiceProbe, bool, error) {
	var selected ComponentServiceProbe
	var selectedExec, selectedPID string
	webEngine := definition.Component == "nginx" || definition.Component == "tengine" || definition.Component == "openresty"
	units := serviceUnitCandidates(definition)
	if (definition.Component == "nginx" && serviceIdentityName(definition.ServiceName) == "oneinstack-nginx") ||
		(definition.Component == "tengine" && serviceIdentityName(definition.ServiceName) == "oneinstack-tengine") {
		// Older installations can run either engine under nginx.service.
		units = append(units, "nginx.service")
	}
	for _, unit := range units {
		output, err := exec.CommandContext(ctx, "systemctl", "show", unit,
			"--property=LoadState,ActiveState,SubState,UnitFileState,ExecStart,MainPID").Output()
		if err != nil {
			if ctx.Err() != nil {
				return ComponentServiceProbe{}, false, ctx.Err()
			}
			continue
		}
		fields := make(map[string]string)
		for _, line := range strings.Split(string(output), "\n") {
			key, value, ok := strings.Cut(line, "=")
			if ok {
				fields[key] = value
			}
		}
		if fields["LoadState"] == "" || fields["LoadState"] == "not-found" {
			continue
		}
		probe := ComponentServiceProbe{
			Component: definition.Component, ServiceName: serviceIdentityName(unit),
			LoadState: fields["LoadState"], ActiveState: fields["ActiveState"],
			SubState: fields["SubState"], UnitFileState: fields["UnitFileState"],
			Ownership: "external", PackageSource: "external", AvailableActions: []string{},
		}
		if selected.ServiceName == "" || probe.ActiveState == "active" {
			selected, selectedExec, selectedPID = probe, fields["ExecStart"], fields["MainPID"]
		}
		if webEngine || probe.ActiveState == "active" {
			break
		}
	}
	if selected.ServiceName == "" {
		return ComponentServiceProbe{}, false, nil
	}
	if match := regexp.MustCompile(`(?:^|[ {;])path=([^ ;}]+)`).FindStringSubmatch(selectedExec); len(match) == 2 && filepath.IsAbs(match[1]) {
		selected.BinaryPath = match[1]
	}
	if webEngine {
		if pid, err := strconv.Atoi(selectedPID); selected.ActiveState == "active" && err == nil && pid > 1 {
			binary, err := os.Readlink(fmt.Sprintf("/proc/%d/exe", pid))
			if err != nil {
				return selected, true, errors.New("无法确认运行中 Web 服务的可执行文件")
			}
			selected.BinaryPath = binary
		}
		identity, err := InspectWebBinary(ctx, selected.BinaryPath)
		if err != nil {
			return selected, true, err
		}
		selected.BinaryPath, selected.RuntimeVersion, selected.RuntimeComponent = identity.BinaryPath, identity.Version, identity.Component
		if identity.Component != definition.Component {
			if definition.Component == "tengine" && selected.ServiceName == "nginx" {
				return ComponentServiceProbe{}, false, nil
			}
			return selected, true, errors.New("unit 的实际 Web 二进制与组件身份不一致")
		}
	}
	if definition.Component == "redis" {
		// The unit's executable is authoritative; a catalog or an old managed
		// directory may describe a different Redis from the service actually used.
		match := regexp.MustCompile(`(?:^|[ {;])path=([^ ;}]+)`).FindStringSubmatch(selectedExec)
		if len(match) == 2 && filepath.IsAbs(match[1]) && filepath.Base(match[1]) == "redis-server" {
			selected.RuntimeVersion = legacyoneinstack.RuntimeVersion(ctx, legacyoneinstack.Component{ID: "redis", Binary: match[1]})
		}
	}
	return selected, true, nil
}

// verifyServiceActionReady checks the runtime result of a successful service
// script. A systemd command can return successfully before the process has
// created its listener or FastCGI socket, so service state alone is not enough
// for production traffic.
func verifyServiceActionReady(
	ctx context.Context,
	definition ComponentServiceDefinition,
	action string,
) error {
	action = strings.ToLower(strings.TrimSpace(action))
	serviceName := strings.TrimSpace(definition.ServiceName)
	if serviceName == "" {
		return fmt.Errorf("%s action verification failed: service name is missing", action)
	}
	if action == "stop" {
		loadedUnit := false
		for _, unit := range serviceUnitCandidates(definition) {
			loadState, err := systemdShowProperty(ctx, unit, "LoadState")
			if err != nil || loadState != "loaded" {
				continue
			}
			loadedUnit = true
			if definition.Component == "mysql" || definition.Component == "caddy" || definition.Component == "nginx" || definition.Component == "tengine" || definition.Component == "openresty" || definition.Component == "tomcat" || definition.Component == "docker" || definition.Component == "clamav" {
				state, stateErr := systemdShowProperty(ctx, unit, "ActiveState")
				if stateErr != nil {
					return fmt.Errorf("stop action verification failed: inspect service %s state: %w", serviceName, stateErr)
				}
				if state == "inactive" {
					// systemd may unload a healthy stopped unit before reset-failed.
					// No failure state exists to clear for an inactive managed unit.
					continue
				}
			}
			if err := exec.CommandContext(ctx, "systemctl", "is-active", "--quiet", unit).Run(); err == nil {
				return fmt.Errorf("stop action verification failed: service %s is still active", serviceName)
			}
			if err := exec.CommandContext(ctx, "systemctl", "reset-failed", unit).Run(); err != nil {
				return fmt.Errorf("stop action verification failed: clear service %s failure state: %w", serviceName, err)
			}
		}
		if !loadedUnit {
			return fmt.Errorf("stop action verification failed: service %s is not loaded", serviceName)
		}
		return nil
	}
	if action != "start" && action != "restart" && action != "reload" {
		return nil
	}
	if activeServiceUnit(ctx, definition) == "" {
		return fmt.Errorf("%s action verification failed: service %s is not active", action, serviceName)
	}
	if strings.EqualFold(strings.TrimSpace(definition.Component), "firewalld") {
		if err := exec.CommandContext(ctx, "firewall-cmd", "--state").Run(); err != nil {
			return fmt.Errorf("%s action verification failed: firewalld is not ready", action)
		}
		return nil
	}

	readyCtx, cancel := context.WithTimeout(ctx, serviceReadyTimeout)
	defer cancel()
	if strings.EqualFold(strings.TrimSpace(definition.Component), "php") {
		if err := waitForPHPFPMReady(readyCtx, managedPHPFPMReadinessSocket(definition)); err != nil {
			return fmt.Errorf("%s action verification failed: PHP-FPM socket is not ready: %w", action, err)
		}
	}
	if ports := serviceReadinessPorts(definition); len(ports) > 0 {
		if err := waitForServiceListener(readyCtx, ports); err != nil {
			return fmt.Errorf("%s action verification failed: service listener is not ready: %w", action, err)
		}
	}
	return nil
}

func waitForPHPFPMReady(ctx context.Context, configuredSocket ...string) error {
	paths := make([]string, 0, 4)
	for _, configured := range configuredSocket {
		if strings.TrimSpace(configured) != "" {
			paths = append(paths, strings.TrimSpace(configured))
		}
	}
	if len(paths) == 0 {
		paths = append(paths, phpFPMDefaultSocket, "/run/php/php-fpm.sock")
		if matches, err := filepath.Glob("/run/php/php*-fpm.sock"); err == nil {
			paths = append(paths, matches...)
		}
	}
	paths = uniqueStrings(paths)
	var lastErr error
	for {
		for _, path := range paths {
			info, err := os.Stat(path)
			if err != nil {
				lastErr = err
				continue
			}
			if info.Mode()&os.ModeSocket == 0 {
				lastErr = fmt.Errorf("%s is not a Unix socket", path)
				continue
			}
			probeCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
			connection, err := (&net.Dialer{}).DialContext(probeCtx, "unix", path)
			cancel()
			if err == nil {
				_ = connection.Close()
				return nil
			}
			lastErr = err
		}
		if !waitForReadinessRetry(ctx) {
			break
		}
	}
	if lastErr == nil {
		lastErr = errors.New("no supported PHP-FPM socket was found")
	}
	return lastErr
}

func managedPHPFPMReadinessSocket(definition ComponentServiceDefinition) string {
	params := installedServiceInstallParams(definition.SoftwareKey, definition.Component, definition.readinessVersion)
	if slot := componentstate.PHPRuntimeSlot(params.Version, params.Parameters); slot != "default" && slot != "invalid" {
		return "/dev/shm/php-" + slot + ".sock"
	}
	return installParameterValue(params.Parameters, "socket-path", "socketPath", "SOCKET_PATH")
}

func waitForServiceListener(ctx context.Context, ports []int) error {
	var lastErr error
	for {
		for _, port := range ports {
			probeCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
			connection, err := (&net.Dialer{}).DialContext(
				probeCtx,
				"tcp",
				fmt.Sprintf("127.0.0.1:%d", port),
			)
			cancel()
			if err == nil {
				_ = connection.Close()
				return nil
			}
			lastErr = err
		}
		if !waitForReadinessRetry(ctx) {
			break
		}
	}
	if lastErr == nil {
		lastErr = errors.New("configured service ports are not accepting TCP connections")
	}
	return lastErr
}

// serviceReadinessPorts returns the listener ports that should be checked
// after a managed service action. Component installation records provide the
// generic port source, while Nginx additionally reads its current managed
// configuration so a post-install port change is detected immediately.
func serviceReadinessPorts(definition ComponentServiceDefinition) []int {
	if strings.EqualFold(strings.TrimSpace(definition.Component), "nginx") ||
		strings.EqualFold(strings.TrimSpace(definition.SoftwareKey), "webserver") {
		if values := detectNginxInstallParameters(); values != nil {
			if port, ok := parseServicePort(values["port"]); ok {
				return []int{port}
			}
		}
	}
	if strings.EqualFold(strings.TrimSpace(definition.Component), "tengine") ||
		strings.EqualFold(strings.TrimSpace(definition.SoftwareKey), "tengine") {
		if values := detectTengineInstallParameters(); values != nil {
			if port, ok := parseServicePort(values["port"]); ok {
				return []int{port}
			}
		}
	}
	if strings.EqualFold(strings.TrimSpace(definition.Component), "apache") ||
		strings.EqualFold(strings.TrimSpace(definition.SoftwareKey), "apache") {
		if values := detectApacheInstallParameters(); values != nil {
			if port, ok := parseServicePort(values["port"]); ok {
				return []int{port}
			}
		}
	}
	if port, ok := parseServicePort(definition.readinessPort); ok {
		return []int{port}
	}
	if definition.RuntimeGroup == webServerRuntimeGroup {
		return []int{80, 443}
	}
	return nil
}

func normalizeServicePort(value string) string {
	port, ok := parseServicePort(value)
	if !ok {
		return ""
	}
	return strconv.Itoa(port)
}

func parseServicePort(value string) (int, bool) {
	port, err := strconv.Atoi(strings.TrimSpace(value))
	return port, err == nil && port >= 1 && port <= 65535
}

func waitForReadinessRetry(ctx context.Context) bool {
	timer := time.NewTimer(250 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}

func uniqueStrings(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	result := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		if _, exists := seen[value]; exists {
			continue
		}
		seen[value] = struct{}{}
		result = append(result, value)
	}
	return result
}

type RuntimeGroupOwner struct {
	Component   string `json:"component"`
	ServiceName string `json:"serviceName"`
}

// RuntimeGroupOwnerComponent returns the logical component represented by a
// runtime-group owner. Legacy web units are kept as explicit unmanaged owners
// for lifecycle safety, but their status should still be associated with the
// Web engine that owns their ExecStart binary.
func RuntimeGroupOwnerComponent(ctx context.Context, owner RuntimeGroupOwner) string {
	if owner.Component != "legacy-web" {
		return owner.Component
	}
	if owner.ServiceName == "nginx" {
		probe, _, _ := InspectHostService(ctx, ComponentServiceDefinition{Component: "nginx", ServiceName: "nginx"})
		if probe.RuntimeComponent != "" {
			return probe.RuntimeComponent
		}
		return owner.Component
	}
	execStart, err := systemdShowProperty(ctx, owner.ServiceName+".service", "ExecStart")
	if err != nil {
		return owner.Component
	}
	command := strings.ToLower(execStart)
	switch {
	case strings.Contains(command, "/apache/") || strings.Contains(command, "httpd"):
		return "apache"
	case strings.Contains(command, "/openresty/"):
		return "openresty"
	case strings.Contains(command, "/tengine/"):
		return "tengine"
	case strings.Contains(command, "nginx"):
		return "nginx"
	default:
		return owner.Component
	}
}

// ActiveRuntimeGroupOwners checks the actual systemd units for a runtime
// group, including legacy web units kept for safe migration detection.
func ActiveRuntimeGroupOwners(ctx context.Context, runtimeGroup, excludeComponent string) []RuntimeGroupOwner {
	var owners []RuntimeGroupOwner
	switch strings.TrimSpace(runtimeGroup) {
	case "web-server":
		owners = []RuntimeGroupOwner{
			{Component: "nginx", ServiceName: "oneinstack-nginx"},
			{Component: "openresty", ServiceName: "oneinstack-openresty"},
			{Component: "tengine", ServiceName: "oneinstack-tengine"},
			{Component: "caddy", ServiceName: "oneinstack-caddy"},
			{Component: "apache", ServiceName: "oneinstack-httpd"},
			{Component: "legacy-web", ServiceName: "nginx"},
			{Component: "legacy-web", ServiceName: "httpd"},
			{Component: "legacy-web", ServiceName: "apache2"},
			{Component: "legacy-web", ServiceName: "apache"},
			{Component: "legacy-web", ServiceName: "openresty"},
			{Component: "legacy-web", ServiceName: "tengine"},
			{Component: "legacy-web", ServiceName: "caddy"},
		}
	case "firewall":
		owners = []RuntimeGroupOwner{
			{Component: "firewalld", ServiceName: "firewalld"},
			{Component: "ufw", ServiceName: "ufw"},
			{Component: "nftables", ServiceName: "nftables"},
			{Component: "iptables", ServiceName: "iptables"},
		}
	default:
		return nil
	}
	result := make([]RuntimeGroupOwner, 0, len(owners))
	for _, owner := range owners {
		if owner.Component == excludeComponent {
			continue
		}
		if err := exec.CommandContext(ctx, "systemctl", "is-active", "--quiet", owner.ServiceName+".service").Run(); err == nil {
			result = append(result, owner)
		}
	}
	return result
}

func (installer *Installer) InspectService(
	ctx context.Context,
	component string,
	version string,
) (ComponentServiceProbe, error) {
	return installer.inspectService(ctx, component, version, false)
}

// InspectServiceLocal performs the same verified status probe as
// InspectService but only uses an already cached or bundled package. Scheduled
// health monitoring must remain independent from Center availability.
func (installer *Installer) InspectServiceLocal(
	ctx context.Context,
	component string,
	version string,
) (ComponentServiceProbe, error) {
	return installer.inspectService(ctx, component, version, true)
}

func (installer *Installer) inspectService(
	ctx context.Context,
	component string,
	version string,
	localOnly bool,
) (ComponentServiceProbe, error) {
	if probe, legacy, err := inspectLegacyService(ctx, component, version); legacy || err != nil {
		return probe, err
	}
	definition, err := ResolveServiceComponent(app.DB(), component)
	if err != nil {
		return ComponentServiceProbe{}, err
	}
	registry, err := scriptregistry.New(app.ONE_CONFIG.ScriptCenter)
	if err != nil {
		return ComponentServiceProbe{}, err
	}
	var componentPackage scriptregistry.Package
	if localOnly {
		componentPackage, err = registry.ResolveInstalledLocal(
			definition.Component,
			strings.TrimSpace(version),
			"status",
		)
	} else {
		componentPackage, err = registry.ResolveInstalled(
			ctx,
			definition.Component,
			strings.TrimSpace(version),
			"status",
		)
	}
	if err != nil {
		return ComponentServiceProbe{}, fmt.Errorf("resolve %s status package: %w", definition.Component, err)
	}
	return installer.inspectPreparedService(ctx, definition, version, componentPackage)
}

// InspectInstallationService probes the fixed installation package with the
// same validated paths and trusted state root as the installation itself.
func (installer *Installer) InspectInstallationService(ctx context.Context, params *input.InstallParams) (ComponentServiceProbe, error) {
	if params == nil || params.ResolvedPackage == nil {
		return ComponentServiceProbe{}, errors.New("fixed installation package is required for status inspection")
	}
	definition, err := NormalizeServiceComponent(params.Key)
	if err != nil {
		return ComponentServiceProbe{}, err
	}
	registry, err := scriptregistry.New(app.ONE_CONFIG.ScriptCenter)
	if err != nil {
		return ComponentServiceProbe{}, err
	}
	pkg, err := registry.ResolveFixed(definition.Component, params.Version, *params.ResolvedPackage)
	if err != nil {
		return ComponentServiceProbe{}, err
	}
	info, err := scriptInfoFromPackage(pkg, "status")
	if err != nil {
		return ComponentServiceProbe{}, err
	}
	installer.setScriptParams(info, params)
	output, err := installer.scriptManager.ExecuteProbe(ctx, info, maxServiceProbeBytes)
	if err != nil {
		return ComponentServiceProbe{}, err
	}
	return parseComponentServiceProbe(output, definition)
}

// InspectServiceWithPackage probes with the exact signed package used by a retest task.
func (installer *Installer) InspectServiceWithPackage(ctx context.Context, component, version string, pin scriptregistry.PackagePin) (ComponentServiceProbe, error) {
	definition, err := ResolveServiceComponent(app.DB(), component)
	if err != nil {
		return ComponentServiceProbe{}, err
	}
	registry, err := scriptregistry.New(app.ONE_CONFIG.ScriptCenter)
	if err != nil {
		return ComponentServiceProbe{}, err
	}
	pkg, err := registry.ResolveFixed(component, version, pin)
	if err != nil {
		return ComponentServiceProbe{}, err
	}
	return installer.inspectPreparedService(ctx, definition, version, pkg)
}

func (installer *Installer) inspectPreparedService(ctx context.Context, definition ComponentServiceDefinition, version string, componentPackage scriptregistry.Package) (ComponentServiceProbe, error) {
	scriptInfo, err := scriptInfoFromPackage(componentPackage, "status")
	if err != nil {
		return ComponentServiceProbe{}, err
	}
	params := installedServiceInstallParams(
		definition.SoftwareKey,
		definition.Component,
		strings.TrimSpace(version),
	)
	installer.setScriptParams(scriptInfo, params)
	output, err := installer.scriptManager.ExecuteProbe(ctx, scriptInfo, maxServiceProbeBytes)
	if err != nil {
		return ComponentServiceProbe{}, err
	}
	if definition.Component == "php" {
		definition.readinessVersion = params.Version
	}
	probe, err := parseComponentServiceProbe(output, definition)
	if err != nil {
		return ComponentServiceProbe{}, err
	}
	probe.PackageSource = componentPackage.Source
	probe.AvailableActions = availableServiceActions(componentPackage)
	probe.CanReload = probe.CanReload && componentPackage.Manifest.Actions.Reload != ""
	if probe.LoadState != "loaded" {
		probe.AvailableActions = []string{}
		probe.CanReload = false
	} else if !probe.CanReload {
		filtered := probe.AvailableActions[:0]
		for _, action := range probe.AvailableActions {
			if action != "reload" {
				filtered = append(filtered, action)
			}
		}
		probe.AvailableActions = filtered
	}
	return probe, nil
}

func availableServiceActions(componentPackage scriptregistry.Package) []string {
	actions := []struct {
		name string
		path string
	}{
		{name: "start", path: componentPackage.Manifest.Actions.Start},
		{name: "stop", path: componentPackage.Manifest.Actions.Stop},
		{name: "restart", path: componentPackage.Manifest.Actions.Restart},
		{name: "reload", path: componentPackage.Manifest.Actions.Reload},
	}
	result := make([]string, 0, len(actions))
	for _, action := range actions {
		if strings.TrimSpace(action.path) != "" {
			result = append(result, action.name)
		}
	}
	return result
}

func parseComponentServiceProbe(
	output []byte,
	definition ComponentServiceDefinition,
) (ComponentServiceProbe, error) {
	if len(output) == 0 || len(output) > maxServiceProbeBytes {
		return ComponentServiceProbe{}, fmt.Errorf("component status output size is invalid")
	}
	if legacyState := strings.TrimSpace(string(output)); legacyState == "running" || legacyState == "stopped" {
		if legacyState == "running" {
			return ComponentServiceProbe{
				Component:     definition.Component,
				ServiceName:   definition.ServiceName,
				LoadState:     "loaded",
				ActiveState:   "active",
				SubState:      "running",
				UnitFileState: "unknown",
			}, nil
		}
		return ComponentServiceProbe{
			Component:     definition.Component,
			ServiceName:   definition.ServiceName,
			LoadState:     "loaded",
			ActiveState:   "inactive",
			SubState:      "dead",
			UnitFileState: "unknown",
		}, nil
	}
	fields := make(map[string]string, 8)
	scanner := bufio.NewScanner(bytes.NewReader(output))
	scanner.Buffer(make([]byte, 1024), maxServiceProbeBytes)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, "=", 2)
		if len(parts) != 2 {
			return ComponentServiceProbe{}, fmt.Errorf("component status output contains an invalid line")
		}
		key := parts[0]
		switch key {
		case "component", "service", "load_state", "active_state", "sub_state",
			"unit_file_state", "runtime_version", "can_reload":
		case "recorded_version", "version_state", "ownership", "socket_state":
			if definition.Component != "php" && definition.Component != "firewalld" && definition.Component != "mariadb" && !(definition.Component == "minio" && key == "socket_state") {
				return ComponentServiceProbe{}, fmt.Errorf("component status output contains unknown field %q", key)
			}
		case "port":
			// Apache status scripts report the configured listener so the service
			// card can keep its runtime metadata in sync while the service is
			// stopped. The field is internal to the probe and is not exposed here.
			if definition.Component != "mysql" && definition.Component != "mariadb" && definition.Component != "mongodb" && definition.Component != "apache" {
				return ComponentServiceProbe{}, fmt.Errorf("component status output contains unknown field %q", key)
			}
		case "bind_address", "install_dir", "data_dir", "log_dir", "run_user", "run_group":
			// The managed MySQL status script also reports its effective runtime
			// metadata. These fields are intentionally accepted only for MySQL;
			// they are not part of the public probe response.
			if definition.Component != "mysql" && definition.Component != "mariadb" && definition.Component != "mongodb" {
				return ComponentServiceProbe{}, fmt.Errorf("component status output contains unknown field %q", key)
			}
		default:
			return ComponentServiceProbe{}, fmt.Errorf("component status output contains unknown field %q", key)
		}
		if _, exists := fields[key]; exists {
			return ComponentServiceProbe{}, fmt.Errorf("component status output contains duplicate field %q", key)
		}
		fields[key] = strings.TrimSpace(parts[1])
	}
	if err := scanner.Err(); err != nil {
		return ComponentServiceProbe{}, fmt.Errorf("read component status output: %w", err)
	}
	for _, key := range []string{
		"component", "service", "load_state", "active_state", "sub_state",
		"unit_file_state", "runtime_version", "can_reload",
	} {
		if _, exists := fields[key]; !exists {
			return ComponentServiceProbe{}, fmt.Errorf("component status output is missing field %q", key)
		}
	}
	if fields["component"] != definition.Component ||
		!serviceProbeIdentityMatches(definition, fields["service"]) {
		return ComponentServiceProbe{}, fmt.Errorf("component status output identity does not match request")
	}
	for _, key := range []string{"load_state", "active_state", "sub_state", "unit_file_state"} {
		if !serviceStatePattern.MatchString(fields[key]) {
			return ComponentServiceProbe{}, fmt.Errorf("component status output contains invalid %s", key)
		}
	}
	if fields["runtime_version"] != "" &&
		!runtimeVersionPattern.MatchString(fields["runtime_version"]) {
		return ComponentServiceProbe{}, fmt.Errorf("component status output contains invalid runtime version")
	}
	if fields["recorded_version"] != "" &&
		!softwareVersionPattern.MatchString(fields["recorded_version"]) {
		return ComponentServiceProbe{}, fmt.Errorf("component status output contains invalid recorded version")
	}
	if definition.Component == "apache" && fields["port"] != "" && fields["port"] != "unknown" {
		port, err := strconv.Atoi(fields["port"])
		if err != nil || port < 1 || port > 65535 {
			return ComponentServiceProbe{}, fmt.Errorf("component status output contains invalid port")
		}
	}
	if definition.Component == "php" {
		switch fields["version_state"] {
		case "matched", "drifted", "unavailable":
		default:
			return ComponentServiceProbe{}, fmt.Errorf("component status output contains invalid version state")
		}
		switch fields["ownership"] {
		case "managed", "external", "unknown":
		default:
			return ComponentServiceProbe{}, fmt.Errorf("component status output contains invalid ownership")
		}
		switch fields["socket_state"] {
		case "ready", "absent", "unknown":
		default:
			return ComponentServiceProbe{}, fmt.Errorf("component status output contains invalid socket state")
		}
	}
	if definition.Component == "minio" {
		switch fields["socket_state"] {
		case "ready", "service_inactive", "port_unreachable", "health_unavailable", "probe_missing":
		default:
			return ComponentServiceProbe{}, fmt.Errorf("MinIO status output contains invalid health state")
		}
	}
	if definition.Component == "firewalld" {
		if fields["version_state"] != "verified" {
			return ComponentServiceProbe{}, fmt.Errorf("component status output contains invalid version state")
		}
		switch fields["ownership"] {
		case "oneinstack", "external":
		default:
			return ComponentServiceProbe{}, fmt.Errorf("component status output contains invalid ownership")
		}
	}
	canReload, err := strconv.ParseBool(fields["can_reload"])
	if err != nil {
		return ComponentServiceProbe{}, fmt.Errorf("component status output contains invalid can_reload")
	}
	return ComponentServiceProbe{
		Component:       definition.Component,
		ServiceName:     serviceIdentityName(fields["service"]),
		LoadState:       fields["load_state"],
		ActiveState:     fields["active_state"],
		SubState:        fields["sub_state"],
		UnitFileState:   fields["unit_file_state"],
		RuntimeVersion:  fields["runtime_version"],
		RecordedVersion: fields["recorded_version"],
		VersionState:    fields["version_state"],
		Ownership:       fields["ownership"],
		SocketState:     fields["socket_state"],
		CanReload:       canReload,
	}, nil
}

func serviceProbeIdentityMatches(
	definition ComponentServiceDefinition,
	serviceName string,
) bool {
	expected := serviceIdentityName(definition.ServiceName)
	actual := serviceIdentityName(serviceName)
	if definition.Component == "php" && definition.readinessVersion != "" {
		for _, candidate := range serviceUnitCandidates(definition) {
			if serviceIdentityName(candidate) == actual {
				return true
			}
		}
		return false
	}
	if expected != "" && expected == actual {
		return true
	}
	if definition.Component == "php" && phpVersionedServicePattern.MatchString(actual) {
		return true
	}
	// Managed Redis packages use redis.service, while older catalog rows and
	// the legacy service definition use redis-server.service.
	return (definition.Component == "redis" &&
		(expected == "redis" || expected == "redis-server") &&
		(actual == "redis" || actual == "redis-server")) ||
		(definition.Component == "nginx" && serviceName == "nginx")
}

func ClassifyServiceProbeError(err error) (string, string) {
	if err == nil {
		return "", ""
	}
	switch {
	case strings.Contains(err.Error(), "LEGACY_METADATA_UNAVAILABLE"):
		return "legacy_metadata_unavailable", "外部组件记录已失效，请重新扫描接管"
	case strings.Contains(err.Error(), "EXTERNAL_SERVICE_CONFLICT"):
		return "external_service_unverified", "外部组件服务归属尚未验证"
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return "probe_timeout", "状态探测超时"
	case strings.Contains(err.Error(), "missing field"),
		strings.Contains(err.Error(), "duplicate field"),
		strings.Contains(err.Error(), "invalid line"),
		strings.Contains(err.Error(), "unknown field"),
		strings.Contains(err.Error(), "invalid runtime version"),
		strings.Contains(err.Error(), "invalid can_reload"),
		strings.Contains(err.Error(), "invalid port"),
		strings.Contains(err.Error(), "identity does not match request"):
		return "probe_output_invalid", "状态探针输出格式异常"
	case strings.Contains(err.Error(), "resolve"),
		strings.Contains(err.Error(), "package"),
		strings.Contains(err.Error(), "script"):
		return "probe_package_unavailable", "状态探针脚本不可用"
	default:
		return "probe_execution_failed", "状态探测失败"
	}
}
