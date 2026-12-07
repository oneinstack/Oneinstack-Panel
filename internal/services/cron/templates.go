package cron

import (
	"context"
	"errors"
	"fmt"
	"oneinstack/internal/models"
	softwareservice "oneinstack/internal/services/software"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"oneinstack/app"
)

const (
	TaskTypeShell    = "shell"
	TaskTypeTemplate = "template"
)

type TemplateParameter struct {
	Name        string   `json:"name"`
	Label       string   `json:"label"`
	Type        string   `json:"type"`
	Required    bool     `json:"required"`
	Description string   `json:"description,omitempty"`
	Options     []string `json:"options,omitempty"`
	Placeholder string   `json:"placeholder,omitempty"`
}

type TemplateDefinition struct {
	ID          string              `json:"id"`
	Name        string              `json:"name"`
	Description string              `json:"description"`
	Parameters  []TemplateParameter `json:"parameters"`
}

type templateSpec struct {
	definition TemplateDefinition
	validate   func(map[string]string) (map[string]string, error)
	command    func(map[string]string) (string, []string, error)
}

var safeNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

var phpUnitPattern = regexp.MustCompile(`^(?:php-fpm(?:-[0-9]+\.[0-9]+)?|php[0-9]+\.[0-9]+-fpm)(?:\.service)?$`)

var supportedServices = []string{
	"nginx", "oneinstack-nginx", "mysql", "mysqld", "redis", "redis-server", "php-fpm",
	"php8.1-fpm", "php8.2-fpm", "php8.3-fpm",
}

var templateRegistry = map[string]templateSpec{
	"website-backup": {
		definition: TemplateDefinition{
			ID: "website-backup", Name: "网站整站备份",
			Description: "通过网站任务引擎备份文件和配置；使用面板受管备份目录及全局保留天数，不填写 Shell 或密码。",
			Parameters:  []TemplateParameter{{Name: "websiteId", Label: "网站 ID", Type: "text", Required: true, Description: "选择需要备份的网站，不包含关联数据库；数据库请另外配置数据库备份模板。"}},
		},
		validate: func(parameters map[string]string) (map[string]string, error) {
			if err := requireOnlyParameters(parameters, "websiteId"); err != nil {
				return nil, err
			}
			id, err := strconv.ParseInt(strings.TrimSpace(parameters["websiteId"]), 10, 64)
			if err != nil || id <= 0 {
				return nil, errors.New("请选择有效的网站")
			}
			var site models.Website
			if err := app.DB().First(&site, id).Error; err != nil {
				return nil, errors.New("请选择已存在的网站")
			}
			if site.Origin == models.SoftwareOriginOneinstackScript {
				return nil, errors.New("接管站点不支持整站备份模板，请使用受管站点")
			}
			return map[string]string{"websiteId": strconv.FormatInt(id, 10)}, nil
		},
	},
	"database-backup": {
		definition: TemplateDefinition{
			ID: "database-backup", Name: "MySQL 数据库备份",
			Description: "通过数据库任务引擎备份指定数据库，凭据加密保存，不填写 Shell 或密码。",
			Parameters:  []TemplateParameter{{Name: "libraryId", Label: "数据库 ID", Type: "text", Required: true, Description: "填写数据库列表中的 ID，仅支持 MySQL。"}},
		},
		validate: func(parameters map[string]string) (map[string]string, error) {
			if err := requireOnlyParameters(parameters, "libraryId"); err != nil {
				return nil, err
			}
			id, err := strconv.ParseInt(strings.TrimSpace(parameters["libraryId"]), 10, 64)
			if err != nil || id <= 0 {
				return nil, errors.New("请选择有效的 MySQL 数据库")
			}
			var library models.Library
			if err := app.DB().First(&library, id).Error; err != nil || library.Type != "mysql" {
				return nil, errors.New("请选择已同步的 MySQL 数据库")
			}
			return map[string]string{"libraryId": strconv.FormatInt(id, 10)}, nil
		},
	},
	"disk-usage-report": {
		definition: TemplateDefinition{
			ID: "disk-usage-report", Name: "磁盘空间报告",
			Description: "使用 df 输出所有挂载点的容量和使用率，不执行 Shell。",
		},
		validate: noTemplateParameters,
		command: func(map[string]string) (string, []string, error) {
			executable, err := resolveExecutable("/bin/df", "/usr/bin/df")
			return executable, []string{"-P", "-h"}, err
		},
	},
	"service-status": {
		definition: TemplateDefinition{
			ID: "service-status", Name: "服务状态检查",
			Description: "检查受支持的 OneinStack 服务是否处于 active 状态。",
			Parameters: []TemplateParameter{{
				Name: "service", Label: "服务", Type: "select", Required: true,
				Options: supportedServices,
			}},
		},
		validate: validateServiceParameters,
		command: func(parameters map[string]string) (string, []string, error) {
			executable, err := resolveExecutable("/bin/systemctl", "/usr/bin/systemctl")
			if err != nil {
				return "", nil, err
			}
			name := parameters["service"]
			// An explicit PHP unit pins one runtime. Never resolve it via the latest
			// catalog row, which might belong to a different parallel PHP slot.
			if phpUnitPattern.MatchString(name) {
				return executable, []string{"is-active", "--", name}, nil
			}
			component := name
			switch name {
			case "oneinstack-nginx":
				component = "nginx"
			case "mysqld":
				component = "mysql"
			case "redis-server":
				component = "redis"
			case "php-fpm":
				component = "php"
			}
			if definition, resolveErr := softwareservice.ResolveServiceComponent(app.DB(), component); resolveErr == nil {
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				probe, found, probeErr := softwareservice.InspectHostService(ctx, definition)
				if probeErr != nil {
					return "", nil, probeErr
				}
				if found && probe.ServiceName != "" {
					name = probe.ServiceName
				}
			}
			return executable, []string{"is-active", "--", name}, nil
		},
	},
	"website-directory-size": {
		definition: TemplateDefinition{
			ID: "website-directory-size", Name: "网站目录容量报告",
			Description: "统计受管网站根目录下单个站点的占用空间，不接受任意路径。",
			Parameters: []TemplateParameter{{
				Name: "site", Label: "站点目录名", Type: "text", Required: true,
				Description: "只能填写网站根目录下的单级目录名。",
				Placeholder: "example.com",
			}},
		},
		validate: validateWebsiteParameters,
		command: func(parameters map[string]string) (string, []string, error) {
			executable, err := resolveExecutable("/usr/bin/du", "/bin/du")
			if err != nil {
				return "", nil, err
			}
			root := filepath.Clean(app.ONE_CONFIG.System.WebPath)
			target := filepath.Join(root, parameters["site"])
			if filepath.Dir(target) != root {
				return "", nil, errors.New("website directory escaped the managed root")
			}
			return executable, []string{"-s", "-h", "--", target}, nil
		},
	},
	"firewall-status": {
		definition: TemplateDefinition{
			ID: "firewall-status", Name: "防火墙状态检查",
			Description: "检查主机 firewalld 服务状态，适用于计划任务安全模板验证。",
		},
		validate: noTemplateParameters,
		command: func(map[string]string) (string, []string, error) {
			executable, err := resolveExecutable("/bin/systemctl", "/usr/bin/systemctl")
			return executable, []string{"is-active", "--", "firewalld"}, err
		},
	},
}

func Templates() []TemplateDefinition {
	ids := make([]string, 0, len(templateRegistry))
	for id := range templateRegistry {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	result := make([]TemplateDefinition, 0, len(ids))
	for _, id := range ids {
		definition := templateRegistry[id].definition
		definition.Parameters = append([]TemplateParameter(nil), definition.Parameters...)
		if id == "service-status" {
			options := append([]string(nil), supportedServices...)
			// Offer installed PHP units, including parallel slots and native distro
			// units, without maintaining another software-version list.
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			executable, err := resolveExecutable("/bin/systemctl", "/usr/bin/systemctl")
			var output []byte
			if err == nil {
				output, err = exec.CommandContext(ctx, executable, "list-unit-files", "--type=service", "--no-legend", "--no-pager").Output()
			}
			cancel()
			if err == nil {
				seen := map[string]bool{}
				for _, option := range options {
					seen[option] = true
				}
				for _, line := range strings.Split(string(output), "\n") {
					fields := strings.Fields(line)
					if len(fields) == 0 {
						continue
					}
					name := strings.TrimSuffix(fields[0], ".service")
					if phpUnitPattern.MatchString(name) && !seen[name] {
						options = append(options, name)
						seen[name] = true
					}
				}
			}
			definition.Parameters[0].Options = options
		}
		result = append(result, definition)
	}
	return result
}

func normalizeTemplate(
	templateID string,
	parameters map[string]string,
) (string, map[string]string, error) {
	templateID = strings.ToLower(strings.TrimSpace(templateID))
	spec, exists := templateRegistry[templateID]
	if !exists {
		return "", nil, errors.New("unsupported task template")
	}
	normalized, err := spec.validate(parameters)
	if err != nil {
		return "", nil, err
	}
	return templateID, normalized, nil
}

func templateCommand(
	templateID string,
	parameters map[string]string,
) (string, []string, error) {
	spec, exists := templateRegistry[templateID]
	if !exists {
		return "", nil, errors.New("unsupported task template")
	}
	if spec.command == nil {
		return "", nil, errors.New("this template runs through the database task engine")
	}
	return spec.command(parameters)
}

func noTemplateParameters(parameters map[string]string) (map[string]string, error) {
	if len(parameters) > 0 {
		return nil, errors.New("this template does not accept parameters")
	}
	return map[string]string{}, nil
}

func validateServiceParameters(parameters map[string]string) (map[string]string, error) {
	if err := requireOnlyParameters(parameters, "service"); err != nil {
		return nil, err
	}
	service := strings.ToLower(strings.TrimSpace(parameters["service"]))
	if phpUnitPattern.MatchString(service) {
		return map[string]string{"service": service}, nil
	}
	for _, allowed := range supportedServices {
		if service == allowed {
			return map[string]string{"service": service}, nil
		}
	}
	return nil, errors.New("unsupported service name")
}

func validateWebsiteParameters(parameters map[string]string) (map[string]string, error) {
	if err := requireOnlyParameters(parameters, "site"); err != nil {
		return nil, err
	}
	site := strings.TrimSpace(parameters["site"])
	if !safeNamePattern.MatchString(site) || site == "." || site == ".." {
		return nil, errors.New("site must be a single safe directory name")
	}
	return map[string]string{"site": site}, nil
}

func requireOnlyParameters(parameters map[string]string, names ...string) error {
	allowed := make(map[string]struct{}, len(names))
	for _, name := range names {
		allowed[name] = struct{}{}
		if strings.TrimSpace(parameters[name]) == "" {
			return fmt.Errorf("template parameter %s is required", name)
		}
	}
	for name := range parameters {
		if _, exists := allowed[name]; !exists {
			return fmt.Errorf("unknown template parameter %s", name)
		}
	}
	return nil
}

func resolveExecutable(candidates ...string) (string, error) {
	for _, candidate := range candidates {
		info, err := os.Stat(candidate)
		if err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0111 != 0 {
			return candidate, nil
		}
	}
	return "", errors.New("required template executable is not installed")
}
