package software

import (
	"encoding/json"
	"fmt"
	"net"
	"oneinstack/app"
	"oneinstack/internal/i18n"
	"oneinstack/internal/models"
	"oneinstack/internal/services"
	"oneinstack/internal/services/artifactpolicy"
	"oneinstack/internal/services/componentstate"
	"oneinstack/internal/services/legacyoneinstack"
	"oneinstack/internal/services/scriptregistry"
	"oneinstack/router/input"
	"oneinstack/router/output"
	"oneinstack/utils"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"gorm.io/gorm"
)

var softwareCategoryOrder = []string{
	"建站",
	"数据库",
	"Web服务器",
	"运行环境",
	"缓存",
	"实用工具",
	"容器",
	"安全",
	"云存储",
	"AI / 大模型",
}

const defaultComponentStateRoot = "/var/lib/oneinstack/components"

func reconcileStalePhpMyAdminState(database *gorm.DB) error {
	if database == nil {
		return nil
	}
	var rows []models.Software
	if err := database.
		Where("installed = ? AND (`key` = ? OR component = ?)", true, "phpmyadmin", "phpmyadmin").
		Find(&rows).Error; err != nil {
		return fmt.Errorf("find installed phpMyAdmin state: %w", err)
	}
	for _, row := range rows {
		stateExists, stateKnown := phpMyAdminManagedStateExists(row.RuntimeParamsJSON)
		installDir, installDirKnown := phpMyAdminInstallDir(row.RuntimeParamsJSON)
		if !stateKnown || !installDirKnown || stateExists {
			continue
		}
		if _, err := os.Lstat(installDir); err == nil {
			continue
		} else if !os.IsNotExist(err) {
			continue
		}
		if err := database.Model(&models.Software{}).
			Where("id = ? AND installed = ?", row.Id, true).
			Updates(map[string]interface{}{
				"installed":                 false,
				"install_version":           "",
				"installed_package_version": "",
				"http_port":                 "",
				"runtime_params":            "",
				"is_update":                 false,
				"status":                    models.Soft_Status_Default,
			}).Error; err != nil {
			return fmt.Errorf("reconcile stale phpMyAdmin state: %w", err)
		}
	}
	return nil
}

func reconcileStalePhpMyAdminStateForInstall(params *input.InstallParams) error {
	if params == nil || !strings.EqualFold(strings.TrimSpace(params.Key), "phpmyadmin") {
		return nil
	}
	return reconcileStalePhpMyAdminState(app.DB())
}

func phpMyAdminManagedStateExists(runtimeParameters string) (bool, bool) {
	stateRoots, known := phpMyAdminStateRoots(runtimeParameters)
	if !known {
		return false, false
	}
	for _, root := range stateRoots {
		state, err := componentstate.Read(filepath.Join(root, "phpmyadmin"))
		if err == nil && state != nil {
			return true, true
		}
		if err != nil && !os.IsNotExist(err) {
			return false, false
		}
	}
	return false, true
}

func phpMyAdminStateRoots(runtimeParameters string) ([]string, bool) {
	stateRoots := []string{defaultComponentStateRoot}
	if configured := strings.TrimSpace(os.Getenv("ONEINSTACK_COMPONENT_STATE")); configured != "" {
		stateRoots = append(stateRoots, configured)
	}
	var persisted map[string]string
	if strings.TrimSpace(runtimeParameters) != "" {
		if err := json.Unmarshal([]byte(runtimeParameters), &persisted); err != nil {
			return nil, false
		}
		for key, value := range persisted {
			if !componentstate.IsStateRootParameter(key) {
				continue
			}
			if strings.TrimSpace(value) != "" {
				stateRoots = append(stateRoots, strings.TrimSpace(value))
			}
		}
	}
	seen := make(map[string]struct{}, len(stateRoots))
	roots := make([]string, 0, len(stateRoots))
	for _, root := range stateRoots {
		root = filepath.Clean(strings.TrimSpace(root))
		if root == "" || root == "." || !filepath.IsAbs(root) || root == "/" {
			return nil, false
		}
		if _, exists := seen[root]; exists {
			continue
		}
		seen[root] = struct{}{}
		roots = append(roots, root)
	}
	return roots, true
}

func phpMyAdminInstallDir(runtimeParameters string) (string, bool) {
	if strings.TrimSpace(runtimeParameters) == "" {
		return "", false
	}
	var persisted map[string]string
	if err := json.Unmarshal([]byte(runtimeParameters), &persisted); err != nil {
		return "", false
	}
	for key, value := range persisted {
		if componentstate.NormalizeParameterName(key) != "install-dir" {
			continue
		}
		path := filepath.Clean(strings.TrimSpace(value))
		if path == "." || path == "/" || !filepath.IsAbs(path) {
			return "", false
		}
		return path, true
	}
	return "", false
}

type Category struct {
	Name  string `json:"name"`
	Value string `json:"value"`
	Count int    `json:"count"`
}

func ListCategories(param *input.SoftwareCategoryParam) ([]Category, error) {
	var rows []struct {
		Key       string
		Tags      string
		Installed int
		IsUpdate  int
	}
	if err := app.DB().Model(&models.Software{}).
		Where("(catalog_visible = ? OR installed = ?)", true, true).
		Select(
			"MAX(CASE WHEN installed = 1 THEN origin ELSE '' END) as origin," +
				"`key`, tags," +
				"MAX(CASE WHEN installed = 1 THEN 1 ELSE 0 END) as installed," +
				"MAX(CASE WHEN is_update = 1 THEN 1 ELSE 0 END) as is_update",
		).
		Group("`key`, tags").
		Scan(&rows).Error; err != nil {
		return nil, err
	}

	counts := make(map[string]int)
	productKeys := make(map[string]struct{})
	productCategories := make(map[string]map[string]struct{})
	productStates := make(map[string]struct {
		installed int
		isUpdate  int
	})
	for _, row := range rows {
		state := productStates[row.Key]
		if row.Installed > state.installed {
			state.installed = row.Installed
		}
		if row.IsUpdate > state.isUpdate {
			state.isUpdate = row.IsUpdate
		}
		productStates[row.Key] = state
	}
	if param != nil && (param.Installed != nil || param.IsUpdate != nil) {
		for key := range dockerHostInstallations() {
			if state, exists := productStates[key]; exists && state.installed == 0 {
				state.installed, state.isUpdate = 1, 0
				productStates[key] = state
			}
		}
	}
	for _, row := range rows {
		state := productStates[row.Key]
		if param != nil && param.Installed != nil && state.installed != boolToInt(*param.Installed) {
			continue
		}
		if param != nil && param.IsUpdate != nil && state.isUpdate != boolToInt(*param.IsUpdate) {
			continue
		}
		productKeys[row.Key] = struct{}{}
		if productCategories[row.Key] == nil {
			productCategories[row.Key] = make(map[string]struct{})
		}
		for _, value := range strings.Split(row.Tags, ",") {
			name := i18n.NormalizeSoftwareCategory(value)
			if name == "" {
				continue
			}
			if _, exists := productCategories[row.Key][name]; exists {
				continue
			}
			productCategories[row.Key][name] = struct{}{}
			counts[name]++
		}
	}
	otherCount := 0
	for key := range productKeys {
		if len(productCategories[key]) == 0 {
			otherCount++
		}
	}

	categories := []Category{{Name: "全部", Value: "", Count: len(productKeys)}}
	for _, name := range softwareCategoryOrder {
		categories = append(categories, Category{Name: name, Value: i18n.SoftwareCategoryValue(name), Count: counts[name]})
		delete(counts, name)
	}
	remaining := make([]string, 0, len(counts))
	for name := range counts {
		remaining = append(remaining, name)
	}
	slices.Sort(remaining)
	for _, name := range remaining {
		categories = append(categories, Category{Name: name, Value: i18n.SoftwareCategoryValue(name), Count: counts[name]})
	}
	categories = append(categories, Category{Name: "其他", Value: i18n.SoftwareCategoryValue("其他"), Count: otherCount})
	return categories, nil
}

func boolToInt(value bool) int {
	if value {
		return 1
	}
	return 0
}

func RunInstall(p *input.InstallParams) (string, error) {
	if err := reconcileStalePhpMyAdminStateForInstall(p); err != nil {
		return "", err
	}
	op, err := NewInstallOP(p)
	if err != nil {
		return "", err
	}
	return op.Install()
}

func Exploration(param *input.SoftwareParam) bool {
	sf := &models.Software{}
	tx := app.DB().Model(&models.Software{}).Where("id = ?", param.Id).First(sf)
	if tx.Error != nil {
		return false
	}
	if strings.Contains(strings.ToLower(sf.Name), "mysql") {
		return checkMySQL(sf)
	}
	if strings.EqualFold(strings.TrimSpace(sf.Component), "mariadb") ||
		strings.EqualFold(strings.TrimSpace(sf.Key), "mariadb") ||
		strings.Contains(strings.ToLower(sf.Name), "mariadb") {
		return checkMySQL(sf)
	}
	if strings.Contains(strings.ToLower(sf.Name), "nginx") {
		return checkNginx(sf)
	}
	if strings.EqualFold(strings.TrimSpace(sf.Component), "apache") ||
		strings.EqualFold(strings.TrimSpace(sf.Key), "apache") ||
		strings.Contains(strings.ToLower(sf.Name), "apache") {
		return checkApache(sf)
	}
	if strings.Contains(strings.ToLower(sf.Name), "phpmyadmin") {
		return checkPhpMyAdmin(sf)
	}
	if strings.Contains(strings.ToLower(sf.Name), "redis") {
		return checkRedis(sf)
	}
	return false
}

func checkMySQL(sf *models.Software) bool {
	processName := "mysqld"
	if sf != nil && (strings.EqualFold(strings.TrimSpace(sf.Component), "mariadb") || strings.EqualFold(strings.TrimSpace(sf.Key), "mariadb")) {
		processName = "mariadbd"
	}
	output, err := utils.GetProcessList(processName)
	if err != nil {
		return false
	}
	return len(strings.TrimSpace(string(output))) > 0
}

func checkNginx(sf *models.Software) bool {
	output, err := utils.GetProcessList("nginx")
	if err != nil {
		return false
	}
	return len(strings.TrimSpace(string(output))) > 0
}

func checkApache(sf *models.Software) bool {
	for attempt := 0; attempt < 5; attempt++ {
		if checkApacheOnce(sf) {
			return true
		}
		if attempt < 4 {
			time.Sleep(250 * time.Millisecond)
		}
	}
	return false
}

func checkApacheOnce(sf *models.Software) bool {
	serviceName := "oneinstack-httpd"
	installDir := apacheInstallDir(sf)
	if !apacheOwnershipVerified(installDir) {
		return false
	}
	active, err := utils.CheckServiceStatus(serviceName)
	if err != nil || !active {
		return false
	}
	output, err := utils.GetProcessList("httpd")
	if err != nil {
		return false
	}
	expectedBinary := filepath.Join(installDir, "bin", "httpd")
	processFound := false
	for _, line := range strings.Split(string(output), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 8 {
			continue
		}
		command := filepath.Clean(fields[7])
		if command == expectedBinary {
			processFound = true
			break
		}
	}
	if !processFound {
		return false
	}
	port := apachePort(sf)
	if port == 0 {
		return false
	}
	connection, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), 500*time.Millisecond)
	if err != nil {
		return false
	}
	_ = connection.Close()
	return true
}

func apacheOwnershipVerified(installDir string) bool {
	stateRoot := strings.TrimSpace(os.Getenv("ONEINSTACK_COMPONENT_STATE"))
	if stateRoot == "" {
		stateRoot = filepath.Dir(defaultApacheStateDir)
	}
	statePath := filepath.Join(stateRoot, "apache", "installed.json")
	stateBytes, err := os.ReadFile(statePath)
	if err != nil {
		return false
	}
	var state struct {
		Component string `json:"component"`
	}
	if json.Unmarshal(stateBytes, &state) != nil || !strings.EqualFold(strings.TrimSpace(state.Component), "apache") {
		return false
	}
	unitBytes, err := os.ReadFile("/etc/systemd/system/oneinstack-httpd.service")
	if err != nil {
		return false
	}
	return strings.Contains(string(unitBytes), "ExecStart="+filepath.Join(installDir, "bin", "httpd")+" -DFOREGROUND")
}

func apacheResidueUnverified(installDir string) bool {
	if apacheOwnershipVerified(installDir) {
		return false
	}
	for _, path := range []string{installDir, "/etc/systemd/system/oneinstack-httpd.service"} {
		if _, err := os.Lstat(path); err == nil {
			return true
		}
	}
	return false
}

func checkPhpMyAdmin(sf *models.Software) bool {
	for _, path := range []string{
		"/data/wwwroot/phpMyAdmin/index.php",
		"/data/wwwroot/phpmyadmin/index.php",
		"/data/wwwroot/default/phpMyAdmin/index.php",
		"/data/wwwroot/default/phpmyadmin/index.php",
		"/usr/share/phpmyadmin/index.php",
	} {
		info, err := os.Stat(path)
		if err == nil && !info.IsDir() {
			return true
		}
	}
	return false
}

func checkRedis(sf *models.Software) bool {
	output, err := utils.GetProcessList("redis-server")
	if err != nil {
		return false
	}
	return len(strings.TrimSpace(string(output))) > 0
}

func apacheInstallDir(sf *models.Software) string {
	values := detectApacheInstallParameters()
	if value := strings.TrimSpace(values["install-dir"]); value != "" {
		return filepath.Clean(value)
	}
	if sf != nil {
		var runtime map[string]string
		if json.Unmarshal([]byte(sf.RuntimeParamsJSON), &runtime) == nil {
			if value := installParameterValue(runtime, "install-dir", "apache-install-dir", "installDir"); value != "" {
				return filepath.Clean(value)
			}
		}
	}
	return defaultApacheInstallDir
}

func apachePort(sf *models.Software) int {
	values := detectApacheInstallParameters()
	if port, ok := parseServicePort(values["port"]); ok {
		return port
	}
	if sf != nil {
		if port, ok := parseServicePort(sf.HttpPort); ok {
			return port
		}
		var runtime map[string]string
		if json.Unmarshal([]byte(sf.RuntimeParamsJSON), &runtime) == nil {
			if port, ok := parseServicePort(installParameterValue(runtime, "port", "apache-port", "apachePort")); ok {
				return port
			}
		}
	}
	return 0
}

func List(param *input.SoftwareParam) (*services.PaginatedResult[output.Software], error) {
	filterByUpdate := param.IsUpdate != nil
	var dockerInstallations map[string]*output.HostInstallation
	tx := app.DB().
		Where("(catalog_visible = ? OR installed = ?)", true, true).
		Select(
			"MAX(id) as id," +
				"MAX(CASE WHEN installed = 1 THEN origin ELSE '' END) as origin," +
				"`key`," +
				"MAX(component) as component," +
				"MAX(describe) as describe," +
				"GROUP_CONCAT(DISTINCT version) as versions," +
				"MAX(name) as name," +
				"MAX(icon) as icon," +
				"MAX(type) as type," +
				"COALESCE(MAX(CASE WHEN installed = 1 THEN status END), 0) as status," +
				"MAX(resource) as resource," +
				"MAX(is_update) as is_update," +
				"MAX(CASE WHEN installed = 1 THEN install_version ELSE '' END) as install_version," +
				"MAX(CASE WHEN installed = 1 THEN installed_package_version ELSE '' END) as installed_package_version," +
				"COALESCE(" +
				"MAX(CASE WHEN catalog_visible = 1 AND recommended = 1 THEN NULLIF(latest_package_version, '') END)," +
				"MAX(CASE WHEN catalog_visible = 1 AND installable = 1 THEN NULLIF(latest_package_version, '') END)," +
				"''" +
				") as latest_package_version," +
				"MAX(CASE WHEN installed = 1 THEN 1 ELSE 0 END) as installed," +
				"MAX(CASE WHEN catalog_visible = 1 AND installable = 1 THEN 1 ELSE 0 END) as installable," +
				"MAX(CASE WHEN catalog_visible = 1 AND recommended = 1 THEN version ELSE '' END) as recommended_version," +
				"MAX(CASE WHEN installed = 1 THEN http_port ELSE '' END) as http_port," +
				"MAX(CASE WHEN installed = 1 THEN runtime_params ELSE '' END) as runtime_params," +
				"COALESCE(MAX(CASE WHEN installed = 1 THEN credential_params_ciphertext END), '') as credential_params_ciphertext," +
				"MAX(CASE WHEN catalog_managed = 1 THEN 1 ELSE 0 END) as catalog_managed," +
				"MAX(manage_scopes) as manage_scopes," +
				"COALESCE(MAX(CASE WHEN installed = 1 THEN NULLIF(service_name, '') END), MAX(service_name)) as service_name," +
				"MAX(params) as params," +
				"MAX(log) as log," +
				"MAX(tags) as tags").
		Group("`key`").
		Order("MIN(catalog_order) ASC, `key` ASC")
	if param.Id > 0 {
		tx = tx.Where("id = ?", param.Id)
	}

	if keyword := strings.TrimSpace(param.Name); keyword != "" {
		pattern := "%" + keyword + "%"
		tx = tx.Where("(name LIKE ? OR `key` LIKE ? OR component LIKE ?)", pattern, pattern, pattern)
	}

	if param.Key != "" {
		tx = tx.Where("key LIKE ?", "%"+param.Key+"%")
	}

	if param.Type != "" {
		tx = tx.Where("type = ?", param.Type)
	}

	if param.Status != "" {
		tx = tx.Where("status = ?", param.Status)
	}

	if param.Resource != "" {
		tx = tx.Where("resource = ?", param.Resource)
	}

	if param.Installed != nil {
		isi := 0
		if *param.Installed {
			isi = 1
		}
		dockerInstallations = dockerHostInstallations()
		if len(dockerInstallations) == 0 {
			tx = tx.Having("MAX(CASE WHEN installed = 1 THEN 1 ELSE 0 END) = ?", isi)
		} else {
			detectedKeys := make([]string, 0, len(dockerInstallations))
			for key := range dockerInstallations {
				detectedKeys = append(detectedKeys, key)
			}
			tx = tx.Having("MAX(CASE WHEN installed = 1 OR `key` IN ? THEN 1 ELSE 0 END) = ?", detectedKeys, isi)
		}
	}

	tag := i18n.NormalizeSoftwareCategory(param.Tags)
	if tag == "全部" {
		tag = ""
	}
	if tag != "" {
		if tag == "其他" {
			tx = tx.Having("MAX(CASE WHEN TRIM(COALESCE(tags, '')) <> '' THEN 1 ELSE 0 END) = 0")
		} else {
			tx = tx.Having(
				"MAX(CASE WHEN tags LIKE ? THEN 1 ELSE 0 END) = 1",
				"%"+tag+"%",
			)
		}
	}

	var (
		paginated *services.PaginatedResult[models.Softwares]
		err       error
	)
	if filterByUpdate {
		// Update state for components such as firewalld depends on a host probe
		// performed while building the response. Do not filter on the persisted
		// flag before that probe, otherwise stale rows can leak into the result.
		var rows []models.Softwares
		if err := tx.Find(&rows).Error; err != nil {
			return nil, err
		}
		page := param.Page.Page
		if page <= 0 {
			page = 1
		}
		pageSize := param.Page.PageSize
		if pageSize <= 0 {
			pageSize = 10
		}
		paginated = &services.PaginatedResult[models.Softwares]{
			Data:     rows,
			Total:    len(rows),
			Page:     page,
			PageSize: pageSize,
		}
	} else {
		paginated, err = services.Paginate[models.Softwares](tx, &models.Softwares{}, &input.Page{
			Page:     param.Page.Page,
			PageSize: param.Page.PageSize,
		})
		if err != nil {
			return nil, err
		}
	}
	versionOptions := make(map[string][]output.VersionOption)
	mysqlPackageVersions := make(map[string]map[string]string)
	var installedPHPRows []models.Software
	versionLines := make(map[string][]string)
	catalogActive := make(map[string]bool)
	hostHasPackage := make(map[string]bool)
	keys := make([]string, 0, len(paginated.Data))
	for _, item := range paginated.Data {
		keys = append(keys, item.Key)
		versionLines[item.Key] = []string{}
		versionOptions[item.Key] = []output.VersionOption{}
	}
	if len(keys) > 0 {
		var versionRows []models.Software
		if err := app.DB().Where("`key` IN ? AND (catalog_visible = ? OR installed = ?)", keys, true, true).
			Order("`key` ASC, version_order ASC, version ASC").Find(&versionRows).Error; err != nil {
			return nil, err
		}
		for _, row := range versionRows {
			if row.Key == "php" && row.Installed {
				installedPHPRows = append(installedPHPRows, row)
			}
			if row.CatalogVisible && row.Installable {
				catalogActive[row.Key] = true
			}
			installable := row.Installable
			if row.CatalogManaged {
				installable = installable && strings.TrimSpace(row.LatestPackageVersion) != ""
			}
			if row.CatalogVisible && installable {
				hostHasPackage[row.Key] = true
				if isManagedMySQLInstallKey(row.Key) {
					if mysqlPackageVersions[row.Key] == nil {
						mysqlPackageVersions[row.Key] = make(map[string]string)
					}
					mysqlPackageVersions[row.Key][row.Version] = strings.TrimSpace(row.LatestPackageVersion)
				}
			}
			versionOptions[row.Key] = append(versionOptions[row.Key], output.VersionOption{
				Version:            row.Version,
				Line:               row.VersionLine,
				Channel:            row.CatalogChannel,
				Enabled:            row.CatalogVisible || row.Installed,
				Recommended:        row.Recommended,
				AllowCustomVersion: row.AllowCustomVersion,
				Installable:        installable,
				ReleaseNotes:       row.ReleaseNotes,
			})
			line := strings.TrimSpace(row.VersionLine)
			if row.CatalogVisible && line != "" && !slices.Contains(versionLines[row.Key], line) {
				versionLines[row.Key] = append(versionLines[row.Key], line)
			}
		}
	}

	failedTaskByKey := make(map[string]models.SoftwareTask)
	latestTaskByKey := make(map[string]models.SoftwareTask)
	var failedTasks []models.SoftwareTask
	if taskErr := app.DB().
		Where("status IN ?", []string{
			models.SoftwareTaskStatusSucceeded,
			models.SoftwareTaskStatusFailed,
			models.SoftwareTaskStatusCanceled,
			models.SoftwareTaskStatusInterrupted,
		}).
		Order("created_at DESC").
		Find(&failedTasks).Error; taskErr == nil {
		for _, task := range failedTasks {
			if _, exists := latestTaskByKey[task.SoftwareKey]; exists {
				continue
			}
			if task.Status == models.SoftwareTaskStatusFailed || task.Status == models.SoftwareTaskStatusInterrupted {
				failedTaskByKey[task.SoftwareKey] = task
			}
			latestTaskByKey[task.SoftwareKey] = task
		}
	}

	// 转换版本格式
	groupedResults := make([]output.Software, 0, len(paginated.Data))
	for i, item := range paginated.Data {
		if item.Key == "php" && item.Origin == models.SoftwareOriginOneinstackScript {
			for _, row := range installedPHPRows {
				if row.Origin == models.SoftwareOriginOneinstackScript {
					item.InstallVersion = row.InstallVersion
					item.RuntimeVersion = row.RuntimeVersion
					item.InstalledPackageVersion = row.InstalledPackageVersion
					item.ServiceName = row.ServiceName
					break
				}
			}
		}
		installable := item.Installable
		if item.CatalogManaged {
			installable = false
			for _, option := range versionOptions[item.Key] {
				if option.Installable {
					installable = true
					break
				}
			}
		}
		port := strings.TrimSpace(item.HttpPort)
		if item.Installed && port == "" {
			port = models.DefaultSoftwarePort(item.Key, item.Component)
		}
		groupedResults = append(groupedResults, output.Software{
			Id:                      item.Id,
			Describe:                item.Describe,
			Installed:               item.Installed,
			Name:                    item.Name,
			Key:                     item.Key,
			Component:               item.Component,
			Icon:                    item.Icon,
			Type:                    item.Type,
			Status:                  item.Status,
			Resource:                item.Resource,
			InstallVersion:          item.InstallVersion,
			Origin:                  item.Origin,
			VersionLines:            versionLines[item.Key],
			Port:                    port,
			InstalledPackageVersion: item.InstalledPackageVersion,
			RuntimeVersion:          item.RuntimeVersion,
			LatestPackageVersion:    item.LatestPackageVersion,
			UpdateReason:            "",
			RecommendedVersion:      item.RecommendedVersion,
			VersionOptions:          versionOptions[item.Key],
			Installable:             installable,
			CatalogManaged:          item.CatalogManaged,
			IsUpdate:                item.IsUpdate,
			Log:                     item.Log,
			Tags:                    item.Tags,
			ManageScopes:            decodeManageScopes(item.ManageScopesJSON),
			ServiceName:             item.ServiceName,
			RuntimeGroup:            item.RuntimeGroup,
			Versions:                splitSoftwareVersions(item.Versions),
		})
		if strings.EqualFold(strings.TrimSpace(item.Component), "apache") || strings.EqualFold(strings.TrimSpace(item.Key), "apache") {
			groupedResults[i].ResidueUnverified = apacheResidueUnverified(defaultApacheInstallDir)
		}
		params := make([]*output.SoftParam, 0)
		_ = json.Unmarshal([]byte(item.Params), &params)
		if params == nil {
			params = make([]*output.SoftParam, 0)
		}
		params = slices.DeleteFunc(params, func(parameter *output.SoftParam) bool {
			if parameter == nil {
				return false
			}
			if scriptregistry.IsServerOwnedInstallParameterName(parameter.Key) {
				return true
			}
			if strings.EqualFold(strings.TrimSpace(item.Component), "apache") || strings.EqualFold(strings.TrimSpace(item.Key), "apache") {
				switch compactInstallParameterName(parameter.Key) {
				case "installdir", "webroot", "webvhostroot":
					return true
				}
			}
			return false
		})
		hydratePersistedInstallParameters(item.RuntimeParamsJSON, params)
		installParameterValues := hydrateNginxInstallParameters(item.Component, item.Key, params)
		if apacheValues := hydrateApacheInstallParameters(item.Component, item.Key, item.RuntimeParamsJSON, params); apacheValues != nil {
			installParameterValues = apacheValues
		}
		if tengineValues := hydrateTengineInstallParameters(item.Component, item.Key, params); tengineValues != nil {
			installParameterValues = tengineValues
		}
		if openRestyValues := hydrateOpenRestyInstallParameters(item.Component, item.Key, params); openRestyValues != nil {
			installParameterValues = openRestyValues
		}
		if caddyValues := hydrateCaddyInstallParameters(item.Component, item.Key, item.RuntimeParamsJSON, params); caddyValues != nil {
			installParameterValues = caddyValues
		}
		hydrateRedisInstallParameters(item.Component, item.Key, item.RuntimeParamsJSON, params)
		groupedResults[i].CredentialConfigured = markSoftwareParamCredentialStatus(item.CredentialCiphertext, params)
		if strings.EqualFold(strings.TrimSpace(item.Key), "firewalld") {
			for _, parameter := range params {
				if parameter != nil && strings.EqualFold(strings.TrimSpace(parameter.Key), "panel-port") {
					parameter.Default = strconv.Itoa(configuredPanelPort())
				}
			}
		}
		groupedResults[i].Params = params
		normalizeMySQLVersionPresentation(&groupedResults[i])
		if isManagedMySQLInstallKey(item.Key) {
			groupedResults[i].LatestPackageVersion = mysqlPackageVersions[item.Key][groupedResults[i].RecommendedVersion]
		}
		hydrateFirewalldInstallation(&groupedResults[i])
		normalizeExactVersionPresentation(&groupedResults[i])
		normalizeNginxVersionPresentation(&groupedResults[i])
		normalizeNodeJSVersionPresentation(&groupedResults[i])
		normalizeRedisVersionPresentation(&groupedResults[i])
		normalizeMongoDBVersionPresentation(&groupedResults[i])
		normalizeTomcatVersionPresentation(&groupedResults[i])
		normalizeOpenRestyVersionPresentation(&groupedResults[i])
		normalizeCaddyVersionPresentation(&groupedResults[i])
		normalizeSoftwareUpgrade(&groupedResults[i])
		normalizeMinIOVersionPresentation(&groupedResults[i])
		normalizeTengineVersionPresentation(&groupedResults[i])
		defaultVersion := strings.TrimSpace(groupedResults[i].RecommendedVersion)
		if defaultVersion == "" && groupedResults[i].Installed && slices.Contains(groupedResults[i].Versions, groupedResults[i].InstallVersion) {
			defaultVersion = strings.TrimSpace(groupedResults[i].InstallVersion)
		}
		if defaultVersion != "" {
			for _, parameter := range params {
				if parameter != nil && strings.EqualFold(strings.TrimSpace(parameter.Key), "software-version") {
					parameter.Default = defaultVersion
				}
			}
		}
		groupedResults[i].Runtime = mysqlRuntimeInfo(item)
		if item.Origin == models.SoftwareOriginOneinstackScript {
			groupedResults[i].ManagementNotice = legacyoneinstack.MigrationUnavailableNotice
			switch item.Component {
			case "php":
				groupedResults[i].PHPParallelInstall = adoptedPHPParallelInstall(app.DB(), item.InstallVersion, groupedResults[i].VersionOptions, installedPHPRows)
			case "nginx":
				groupedResults[i].ManagementNotice = "Nginx 已接管。支持已验证的服务控制和保留数据卸载；升级需通过显式迁移预检核对模块、配置、证书和服务身份。"
			case "tengine":
				if groupedResults[i].InstallVersion == TengineMigrationSourceVersion {
					groupedResults[i].TengineMigrationVersion = TengineMigrationTargetVersion
					groupedResults[i].ManagementNotice = "Tengine 已接管。迁移并升级前会校验原配置、证书和服务，确认后保留现有站点。"
				}
			case "redis":
				groupedResults[i].ManagementNotice = "Redis 已接管。支持已验证的服务控制和保留数据卸载；升级需通过显式迁移预检核对原地迁移条件。"
			case "mysql", "mariadb", "percona", "postgresql", "mongodb":
				groupedResults[i].ManagementNotice += " 如需管理数据库，请在数据库页面使用原有账号和密码添加连接。"
			}
			groupedResults[i].IsUpdate = false
			groupedResults[i].Installable = false
			groupedResults[i].UpdateReason = ""
			for j := range groupedResults[i].VersionOptions {
				groupedResults[i].VersionOptions[j].Installable = false
			}
		}
		if !item.Installed && dockerInstallKey(item.Key) {
			if dockerInstallations == nil {
				dockerInstallations = dockerHostInstallations()
			}
			if info := dockerInstallations[item.Key]; info != nil {
				groupedResults[i].HostInstallation = info
				groupedResults[i].RuntimeVersion = info.InstalledVersion
				groupedResults[i].Installable = false
				groupedResults[i].IsUpdate = false
				groupedResults[i].UpdateReason = ""
				for j := range groupedResults[i].VersionOptions {
					groupedResults[i].VersionOptions[j].Installable = false
				}
			}
		}
		if groupedResults[i].Runtime == nil {
			groupedResults[i].Runtime = apacheRuntimeInfo(item)
		}
		if port := strings.TrimSpace(installParameterValues["port"]); port != "" {
			groupedResults[i].Port = port
		}
		normalizeActionAvailability(&groupedResults[i], catalogActive[item.Key], hostHasPackage[item.Key])
		if groupedResults[i].Status == models.Soft_Status_Err {
			if failedTask, exists := failedTaskByKey[item.Key]; exists {
				groupedResults[i].FailureMessage = strings.TrimSpace(failedTask.ErrorMessage)
				if groupedResults[i].FailureMessage == "" {
					groupedResults[i].FailureMessage = strings.TrimSpace(failedTask.Message)
				}
			}
		}
	}

	total := paginated.Total
	totalPages := paginated.TotalPages
	if filterByUpdate {
		filtered := make([]output.Software, 0, len(groupedResults))
		for _, item := range groupedResults {
			if item.IsUpdate == *param.IsUpdate {
				filtered = append(filtered, item)
			}
		}
		total = len(filtered)
		pageSize := paginated.PageSize
		start := (paginated.Page - 1) * pageSize
		if start >= total {
			groupedResults = []output.Software{}
		} else {
			end := start + pageSize
			if end > total {
				end = total
			}
			groupedResults = filtered[start:end]
		}
		if total > 0 {
			totalPages = (total + pageSize - 1) / pageSize
		} else {
			totalPages = 0
		}
	}

	return &services.PaginatedResult[output.Software]{
		Data:       groupedResults,
		Total:      total,
		Page:       paginated.Page,
		PageSize:   paginated.PageSize,
		TotalPages: totalPages,
	}, nil
}

func splitSoftwareVersions(value string) []string {
	result := make([]string, 0)
	for _, version := range strings.Split(value, ",") {
		version = strings.TrimSpace(version)
		if version != "" {
			result = append(result, version)
		}
	}
	return result
}

// MySQL offers exact host-resolved releases. Installed instances only expose
// the qualified 8.0 patch path or their current exact LTS release.
func normalizeMySQLVersionPresentation(item *output.Software) {
	if item == nil || (!strings.EqualFold(strings.TrimSpace(item.Key), "db") &&
		!strings.EqualFold(strings.TrimSpace(item.Component), "mysql")) {
		return
	}
	catalogRecommendation := strings.TrimSpace(item.RecommendedVersion)
	item.VersionLines = []string{}
	item.Versions = []string{}
	item.RecommendedVersion = ""
	item.Installable = false
	source := strings.TrimSpace(item.RuntimeVersion)
	if source == "" {
		source = strings.TrimSpace(item.InstallVersion)
	}
	if item.Installed && (source == "" || strings.HasPrefix(source, "8.0.")) {
		item.SecurityWarning = mysqlEOLWarning
	}

	options := make([]output.VersionOption, 0, len(item.VersionOptions))
	if item.CatalogManaged {
		for _, option := range item.VersionOptions {
			option.Version = strings.TrimSpace(option.Version)
			if !mysqlInstallationVersionAllowed(option.Version) || !option.Enabled || !option.Installable ||
				slices.Contains(item.Versions, option.Version) {
				continue
			}
			if item.Installed && option.Version != source &&
				!(option.Version == managedMySQLPublishedVersion && mysqlPatchUpgradeSourceSupported(source)) {
				continue
			}
			option.Line = ""
			option.AllowCustomVersion = false
			options = append(options, option)
			item.Versions = append(item.Versions, option.Version)
		}
	}
	item.VersionOptions = options
	item.RecommendedVersion = mysqlPreferredInstallVersion(item.Versions)
	if catalogRecommendation != managedMySQLPublishedVersion && slices.Contains(item.Versions, catalogRecommendation) {
		item.RecommendedVersion = catalogRecommendation
	}
	item.Installable = len(options) > 0
	if !item.Installed && item.RecommendedVersion == managedMySQLPublishedVersion {
		item.SecurityWarning = mysqlEOLWarning
	}
	for i := range item.VersionOptions {
		item.VersionOptions[i].Recommended = item.VersionOptions[i].Version == item.RecommendedVersion
	}
}

// normalizeExactVersionPresentation hides internal version lines for the
// catalog-managed components. Only an enabled exact option with a resolved
// package is returned to the frontend contract.
func normalizeExactVersionPresentation(item *output.Software) {
	if item == nil || strings.EqualFold(strings.TrimSpace(item.Key), "firewalld") ||
		(strings.EqualFold(strings.TrimSpace(item.Key), "db") || strings.EqualFold(strings.TrimSpace(item.Component), "mysql")) {
		return
	}
	key := strings.ToLower(strings.TrimSpace(item.Key))
	component := strings.ToLower(strings.TrimSpace(item.Component))
	if key != "tomcat" && key != "redis" && key != "nodejs" && key != "mongodb" && key != "mariadb" && key != "php" && key != "adminer" && key != "webserver" && key != "nginx" && key != "openresty" && key != "caddy" && key != "apache" &&
		component != "tomcat" && component != "redis" && component != "nodejs" && component != "mongodb" && component != "mariadb" && component != "php" && component != "adminer" && component != "nginx" && component != "openresty" && component != "caddy" && component != "apache" {
		return
	}
	options := make([]output.VersionOption, 0, len(item.VersionOptions))
	versions := make([]string, 0, len(item.VersionOptions))
	recommended := ""
	for _, option := range item.VersionOptions {
		version := strings.TrimSpace(option.Version)
		versionPattern := phpExactVersionPattern
		if key == "openresty" || component == "openresty" {
			versionPattern = openRestyExactVersionPattern
		}
		if version == "" || !versionPattern.MatchString(version) || !option.Enabled || !option.Installable {
			continue
		}
		if ValidateInstallationSecurity(key, version) != nil || ValidateInstallationSecurity(component, version) != nil {
			continue
		}
		option.Line = ""
		option.AllowCustomVersion = false
		if recommended == "" && option.Recommended {
			recommended = version
		}
		options = append(options, option)
		versions = append(versions, version)
	}
	if recommended == "" && len(versions) > 0 {
		recommended = versions[0]
	}
	item.VersionOptions = options
	item.VersionLines = []string{}
	item.Versions = versions
	item.RecommendedVersion = recommended
	item.Installable = len(options) > 0
}

func mysqlRuntimeInfo(item models.Softwares) *output.SoftwareRuntime {
	component := strings.ToLower(strings.TrimSpace(item.Component))
	key := strings.ToLower(strings.TrimSpace(item.Key))
	if component != "mysql" && component != "mariadb" && key != "db" && key != "mysql" && key != "mariadb" {
		return nil
	}
	if !item.Installed {
		return nil
	}
	runtime := &output.SoftwareRuntime{Status: "not_running"}
	if checkMySQL(&item.Software) {
		runtime.Status = "running"
	}
	runtime.Port = strings.TrimSpace(item.HttpPort)
	var values map[string]string
	if strings.TrimSpace(item.RuntimeParamsJSON) != "" {
		_ = json.Unmarshal([]byte(item.RuntimeParamsJSON), &values)
	}
	if values != nil {
		if runtime.Port == "" {
			runtime.Port = installParameterValue(values, "port", "mysql-port", "mysqlPort", "mariadb-port", "mariadbPort")
		}
		runtime.BindAddress = installParameterValue(values, "mysql-bind-address", "mysqlBindAddress", "mariadb-bind-address", "mariadbBindAddress")
		runtime.InstallDir = installParameterValue(values, "install-dir", "installDir")
		runtime.DataDir = installParameterValue(values, "data-dir", "dataDir")
		runtime.LogDir = installParameterValue(values, "log-dir", "logDir")
		runtime.RunUser = installParameterValue(values, "run-user", "runUser")
		runtime.RunGroup = installParameterValue(values, "run-group", "runGroup")
	}
	return runtime
}

func apacheRuntimeInfo(item models.Softwares) *output.SoftwareRuntime {
	if strings.ToLower(strings.TrimSpace(item.Component)) != "apache" &&
		strings.ToLower(strings.TrimSpace(item.Key)) != "apache" {
		return nil
	}
	if !item.Installed {
		return nil
	}
	runtime := &output.SoftwareRuntime{Status: "not_running"}
	if checkApache(&item.Software) {
		runtime.Status = "running"
	}
	var values map[string]string
	if strings.TrimSpace(item.RuntimeParamsJSON) != "" {
		_ = json.Unmarshal([]byte(item.RuntimeParamsJSON), &values)
	}
	detected := detectApacheInstallParameters()
	runtime.Port = strconv.Itoa(apachePort(&item.Software))
	if runtime.Port == "0" {
		runtime.Port = strings.TrimSpace(item.HttpPort)
	}
	runtime.InstallDir = apacheInstallDir(&item.Software)
	if runtime.InstallDir == "" {
		runtime.InstallDir = "/usr/local/apache"
	}
	runtime.DataDir = ""
	runtime.LogDir = installParameterValue(detected, "log-dir", "apache-log-dir", "logDir")
	if runtime.LogDir == "" {
		runtime.LogDir = installParameterValue(values, "log-dir", "apache-log-dir", "logDir")
	}
	runtime.RunUser = installParameterValue(values, "run-user", "apache-run-user", "runUser")
	runtime.RunGroup = installParameterValue(values, "run-group", "apache-run-group", "runGroup")
	return runtime
}

func normalizeSoftwareUpgrade(item *output.Software) {
	if item == nil || !item.Installed {
		return
	}
	installedVersion := strings.TrimSpace(item.InstallVersion)
	if installedVersion == "" {
		return
	}
	installedPackageVersion := strings.TrimSpace(item.InstalledPackageVersion)
	component := strings.TrimSpace(item.Component)
	if component == "" {
		component = item.Key
	}
	item.ArchiveRetentionSupported = artifactpolicy.SupportsArchiveRetention(component, installedPackageVersion)
	latestPackageVersion := strings.TrimSpace(item.LatestPackageVersion)
	packageUpdate := installedPackageVersion != "" && latestPackageVersion != "" &&
		scriptregistry.ComparePackageVersions(latestPackageVersion, installedPackageVersion) > 0
	if strings.EqualFold(component, "adminer") && ValidateInstallationSecurity(component, installedVersion) != nil {
		item.SecurityWarning = adminerSecurityMessage
	}
	if strings.EqualFold(component, "php") {
		if ValidatePHPInstallationVersion(installedVersion) != nil {
			item.SecurityWarning = phpSecurityMessage
		}
		target := phpSecurityUpgradeTarget(installedVersion)
		versionPrefix := ""
		if target != "" {
			versionPrefix = target[:strings.LastIndex(target, ".")+1]
		}
		item.RecommendedVersion = ""
		for _, option := range item.VersionOptions {
			if versionPrefix != "" && strings.HasPrefix(option.Version, versionPrefix) &&
				ValidatePHPInstallationVersion(option.Version) == nil && option.Enabled && option.Installable &&
				(item.RecommendedVersion == "" || scriptregistry.ComparePackageVersions(option.Version, item.RecommendedVersion) > 0) {
				item.RecommendedVersion = option.Version
			}
		}
		if ValidatePHPInstallationVersion(installedVersion) != nil && item.RecommendedVersion == "" {
			item.IsUpdate = false
			item.UpdateReason = ""
			if item.HostInstallation != nil {
				item.HostInstallation.RecommendedVersion = ""
			}
			return
		}
	}
	if (strings.EqualFold(component, "redis") || strings.EqualFold(component, "mongodb") ||
		strings.EqualFold(component, "tomcat") || strings.EqualFold(component, "openresty") ||
		strings.EqualFold(component, "caddy")) && strings.TrimSpace(item.RecommendedVersion) == "" {
		item.IsUpdate = false
		item.UpdateReason = ""
		if item.HostInstallation != nil {
			item.HostInstallation.RecommendedVersion = ""
		}
		return
	}
	recommendedVersion := strings.TrimSpace(item.RecommendedVersion)
	softwareComparison := 0
	if recommendedVersion != "" {
		softwareComparison = scriptregistry.ComparePackageVersions(recommendedVersion, installedVersion)
	}

	// A component-package update keeps the software runtime version unchanged.
	// Never expose a stale or lower Center recommendation as the upgrade target;
	// otherwise the UI can ask the task pipeline to downgrade the runtime.
	if packageUpdate && (recommendedVersion == "" || softwareComparison <= 0) {
		item.RecommendedVersion = installedVersion
	} else if softwareComparison <= 0 {
		item.RecommendedVersion = ""
	}
	softwareUpdate := strings.TrimSpace(item.RecommendedVersion) != "" &&
		scriptregistry.ComparePackageVersions(item.RecommendedVersion, installedVersion) > 0
	item.IsUpdate = softwareUpdate || packageUpdate
	item.UpdateReason = softwareUpdateReason(*item)
	if item.HostInstallation != nil {
		item.HostInstallation.RecommendedVersion = item.RecommendedVersion
	}
}

func normalizeNodeJSVersionPresentation(item *output.Software) {
	const centOS7NodeVersion = "16.20.2"
	if item == nil || !isCentOS7Host() ||
		(!strings.EqualFold(strings.TrimSpace(item.Key), "nodejs") &&
			!strings.EqualFold(strings.TrimSpace(item.Component), "nodejs")) ||
		(item.Installed && strings.TrimSpace(item.InstallVersion) != centOS7NodeVersion) {
		return
	}

	var selected output.VersionOption
	available := false
	for _, option := range item.VersionOptions {
		if strings.TrimSpace(option.Version) != centOS7NodeVersion || !option.Enabled || !option.Installable {
			continue
		}
		selected = option
		selected.Recommended = true
		available = true
		break
	}
	if !available {
		return
	}

	item.VersionOptions = []output.VersionOption{selected}
	item.VersionLines = []string{}
	item.Versions = []string{centOS7NodeVersion}
	item.RecommendedVersion = centOS7NodeVersion
	item.Installable = true
	for _, parameter := range item.Params {
		if parameter != nil && strings.EqualFold(strings.TrimSpace(parameter.Key), "software-version") {
			parameter.Default = centOS7NodeVersion
		}
	}
}

func isCentOS7Host() bool {
	contents, err := os.ReadFile("/etc/os-release")
	if err != nil {
		return false
	}
	values := make(map[string]string, 4)
	for _, line := range strings.Split(string(contents), "\n") {
		key, value, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		values[key] = strings.Trim(strings.TrimSpace(value), "\"")
	}
	return strings.EqualFold(strings.TrimSpace(values["ID"]), "centos") &&
		strings.HasPrefix(strings.TrimSpace(values["VERSION_ID"]), "7")
}

func softwareUpdateReason(item output.Software) string {
	if !item.IsUpdate {
		return ""
	}
	softwareChanged := strings.TrimSpace(item.InstallVersion) != "" &&
		strings.TrimSpace(item.RecommendedVersion) != "" &&
		scriptregistry.ComparePackageVersions(
			item.RecommendedVersion,
			item.InstallVersion,
		) > 0
	packageChanged := strings.TrimSpace(item.InstalledPackageVersion) != "" &&
		strings.TrimSpace(item.LatestPackageVersion) != "" &&
		scriptregistry.ComparePackageVersions(
			item.LatestPackageVersion,
			item.InstalledPackageVersion,
		) > 0
	switch {
	case softwareChanged && packageChanged:
		return "both"
	case packageChanged:
		return "component_package"
	default:
		return "software_version"
	}
}

// remove software
func Remove(param *input.RemoveParams) (bool, error) {
	_, softwareKey, err := componentForRemove(param.Name)
	if err != nil {
		return false, err
	}
	stateQuery := app.DB().Model(&models.Software{}).Where("`key` = ? AND installed = ?", softwareKey, true)
	if softwareKey == "php" {
		row, readErr := InstalledRuntime(app.DB(), softwareKey, param.Version, nil)
		if readErr != nil {
			return false, readErr
		}
		param.Version = row.InstallVersion
		if param.Version == "" {
			param.Version = row.Version
		}
		stateQuery = stateQuery.Where("id = ?", row.Id)
	}
	installer := NewInstaller()
	logFile, err := installer.Uninstall(param, false)
	if err != nil {
		stateQuery.Updates(map[string]interface{}{"status": models.Soft_Status_Err, "log": logFile})
		return false, err
	}
	tx := stateQuery.Updates(map[string]interface{}{
		"status":                    models.Soft_Status_Default,
		"log":                       logFile,
		"installed":                 false,
		"install_version":           "",
		"installed_package_version": "",
		"is_update":                 false,
	})
	if tx.Error != nil {
		return false, tx.Error
	}
	return true, nil
}
