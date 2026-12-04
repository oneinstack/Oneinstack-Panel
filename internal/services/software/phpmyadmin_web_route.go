package software

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"oneinstack/app"
	"oneinstack/internal/services/script"
)

// PhpMyAdminHTTPPort follows the active Nginx-family default site, whose
// listener can differ from the managed websites' ports. Other engines retain
// their existing entry semantics; this lookup performs no configuration writes.
func PhpMyAdminHTTPPort(ctx context.Context) (int, error) {
	owners := ActiveRuntimeGroupOwners(ctx, webServerRuntimeGroup, "")
	if len(owners) != 1 {
		return 0, errors.New("phpMyAdmin requires one active Web server")
	}
	if !strings.HasPrefix(owners[0].ServiceName, "oneinstack-") {
		return 80, nil
	}
	component := RuntimeGroupOwnerComponent(ctx, owners[0])
	switch component {
	case "nginx", "openresty", "tengine":
		definition, err := ResolveServiceComponent(app.DB(), component)
		if err != nil {
			return 0, err
		}
		parameters := installedServiceInstallParams(definition.SoftwareKey, component, "")
		configuration, err := NewInstaller().InspectServiceConfiguration(ctx, component, parameters.Version)
		if err != nil {
			return 0, err
		}
		value := ""
		for _, key := range []string{component + "Port", "nginxPort"} {
			if configuration.Values[key] != "" {
				value = configuration.Values[key]
				break
			}
		}
		if value == "" && configuration.Runtime != nil {
			value = configuration.Runtime.Port
		}
		port, err := strconv.Atoi(strings.TrimSpace(value))
		if err != nil || port < 1 || port > 65535 {
			return 0, errors.New("phpMyAdmin default site has no valid HTTP listener")
		}
		return port, nil
	default:
		return 80, nil
	}
}

var (
	phpMyAdminNginxRoot            = regexp.MustCompile(`(?m)^[[:space:]]*root[[:space:]]+([^;[:space:]]+);`)
	phpMyAdminApacheRoot           = regexp.MustCompile(`(?m)^[[:space:]]*DocumentRoot[[:space:]]+"?([^"[:space:]]+)"?`)
	phpMyAdminApacheManagedInclude = regexp.MustCompile(`(?m)^[[:space:]]*Include(Optional)?[[:space:]]+[^\n]*oneinstack\.conf`)
	phpMyAdminCaddyRoot            = regexp.MustCompile(`(?m)^[[:space:]]*root[[:space:]]+\*[[:space:]]+([^[:space:]{}]+)`)
)

// preparePhpMyAdminWebRoute supplies server-owned values only for packages
// declaring this contract. Older immutable packages retain their own behavior.
func preparePhpMyAdminWebRoute(ctx context.Context, info *script.ScriptInfo) error {
	if info == nil || info.Name != "phpmyadmin" {
		return nil
	}
	declared := make(map[string]bool)
	for _, parameter := range info.ParameterSpecs {
		declared[strings.ToUpper(strings.TrimSpace(parameter.Name))] = true
	}
	if !declared["ONEINSTACK_WEB_SERVER_KIND"] || !declared["ONEINSTACK_WEB_DOCUMENT_ROOT"] {
		return nil
	}
	owners := ActiveRuntimeGroupOwners(ctx, webServerRuntimeGroup, "")
	if len(owners) == 0 {
		return &InstallParameterError{Field: "web-server", Message: "PHPMA_WEB_SERVER_NOT_FOUND"}
	}
	if len(owners) != 1 || !strings.HasPrefix(owners[0].ServiceName, "oneinstack-") {
		return &InstallParameterError{Field: "web-server", Message: "PHPMA_WEB_SERVER_AMBIGUOUS_OR_UNMANAGED"}
	}
	kind := owners[0].Component
	root, err := managedDefaultDocumentRoot(kind)
	if err != nil {
		return &InstallParameterError{Field: "web-server", Message: "PHPMA_DOCUMENT_ROOT_UNAVAILABLE"}
	}
	info.Params["ONEINSTACK_WEB_SERVER_KIND"] = kind
	info.Params["ONEINSTACK_WEB_DOCUMENT_ROOT"] = root
	return nil
}

func managedDefaultDocumentRoot(kind string) (string, error) {
	var path string
	var pattern *regexp.Regexp
	switch kind {
	case "nginx":
		installDir := detectNginxInstallParameters()["install-dir"]
		path = filepath.Join(installDir, "conf/conf.d/default.conf")
		main := filepath.Join(installDir, "conf/nginx.conf")
		if config, err := os.ReadFile(main); err == nil && nginxSingleInlineSite(config) {
			path = main
		}
		pattern = phpMyAdminNginxRoot
	case "tengine":
		path = filepath.Join(detectTengineInstallParameters()["install-dir"], "conf/conf.d/default.conf")
		pattern = phpMyAdminNginxRoot
	case "openresty":
		path = filepath.Join(detectOpenRestyInstallParameters()["install-dir"], "nginx/conf/conf.d/default.conf")
		pattern = phpMyAdminNginxRoot
	case "apache":
		installDir := detectApacheInstallParameters()["install-dir"]
		path = filepath.Join(installDir, "conf/httpd.conf")
		if mainConfig, err := os.ReadFile(path); err == nil && phpMyAdminApacheManagedInclude.Match(mainConfig) {
			managedConfigFound := false
			for _, relative := range []string{"conf/oneinstack/oneinstack.conf", "conf/extra/oneinstack.conf", "conf/oneinstack.conf"} {
				candidate := filepath.Join(installDir, relative)
				contents, err := os.ReadFile(candidate)
				if err == nil && phpMyAdminApacheRoot.Match(contents) {
					path = candidate
					managedConfigFound = true
					break
				}
			}
			if !managedConfigFound {
				return "", errors.New("managed Apache default site configuration is unavailable")
			}
		}
		pattern = phpMyAdminApacheRoot
	case "caddy":
		path = "/usr/local/caddy/conf/Caddyfile"
		mainConfig, err := os.ReadFile(path)
		if err != nil {
			return "", err
		}
		managedPath := "/usr/local/caddy/conf/oneinstack-default.caddy"
		importPattern := regexp.MustCompile(`(?m)^[[:space:]]*import[[:space:]]+` + regexp.QuoteMeta(managedPath) + `[[:space:]]*$`)
		if importPattern.Match(mainConfig) {
			path = managedPath
		}
		pattern = phpMyAdminCaddyRoot
	default:
		return "", errors.New("unsupported managed web server")
	}
	contents, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	root := ""
	for _, match := range pattern.FindAllSubmatch(contents, -1) {
		candidate := string(match[1])
		if root != "" && candidate != root {
			return "", errors.New("ambiguous default document root")
		}
		root = candidate
	}
	if root == "" || !filepath.IsAbs(root) || filepath.Clean(root) != root || root == "/" || strings.ContainsAny(root, "\r\n\x00") {
		return "", errors.New("invalid default document root")
	}
	switch root {
	case "/usr", "/usr/local", "/etc", "/var", "/data", "/home", "/root":
		return "", errors.New("default document root is too broad")
	}
	if stat, err := os.Stat(root); err != nil || !stat.IsDir() {
		return "", errors.New("default document root is unavailable")
	}
	return root, nil
}
