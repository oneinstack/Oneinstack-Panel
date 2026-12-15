package website

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"oneinstack/internal/models"
	"oneinstack/internal/services/legacyoneinstack"

	"gorm.io/gorm"
)

type WebsiteDirectoryBinding struct {
	Path      string `json:"path"`
	Directory string `json:"directory"`
	Enabled   bool   `json:"enabled"`
}

type WebsiteRedirectRule struct {
	Source  string `json:"source"`
	Target  string `json:"target"`
	Status  int    `json:"status"`
	Enabled bool   `json:"enabled"`
}

type WebsiteProxyRule struct {
	Path    string `json:"path"`
	Target  string `json:"target"`
	Host    string `json:"host"`
	Enabled bool   `json:"enabled"`
}

// WebsiteSettingsFieldError identifies a structured setting rejected before publication.
type WebsiteSettingsFieldError struct {
	Field string
	Err   error
}

func (err *WebsiteSettingsFieldError) Error() string { return err.Err.Error() }
func (err *WebsiteSettingsFieldError) Unwrap() error { return err.Err }

type WebsiteSettings struct {
	RunningDirectory  string                    `json:"running_directory"`
	DirectoryListing  bool                      `json:"directory_listing"`
	DefaultDocuments  string                    `json:"default_documents"`
	AllowedIPs        string                    `json:"allowed_ips"`
	DeniedIPs         string                    `json:"denied_ips"`
	RateLimitKB       int64                     `json:"rate_limit_kb"`
	RateLimitAfterKB  int64                     `json:"rate_limit_after_kb"`
	RewriteRules      string                    `json:"rewrite_rules"`
	Bindings          []WebsiteDirectoryBinding `json:"bindings"`
	Redirects         []WebsiteRedirectRule     `json:"redirects"`
	ProxyRules        []WebsiteProxyRule        `json:"proxy_rules"`
	HotlinkEnabled    bool                      `json:"hotlink_enabled"`
	HotlinkAllowEmpty bool                      `json:"hotlink_allow_empty"`
	HotlinkDomains    string                    `json:"hotlink_domains"`
	HotlinkExtensions string                    `json:"hotlink_extensions"`
	SecurityHeaders   bool                      `json:"security_headers"`
	DeniedPaths       string                    `json:"denied_paths"`
	PHPBackend        string                    `json:"php_backend"`
	TamperProtection  bool                      `json:"tamper_protection"`
	TrafficAlert      bool                      `json:"traffic_alert"`
	TrafficAlertBytes int64                     `json:"traffic_alert_bytes"`
	AccessLogEnabled  bool                      `json:"access_log_enabled"`
	ErrorLogEnabled   bool                      `json:"error_log_enabled"`
	UpdatedAt         time.Time                 `json:"updated_at,omitempty"`
}

type WebsiteSettingsDocument struct {
	Website  models.Website  `json:"website"`
	Settings WebsiteSettings `json:"settings"`
}

// ErrWebsiteDisabled indicates that a disabled website has no runtime
// configuration to read or edit.
var ErrWebsiteDisabled = errors.New("website is disabled")

type WebsiteLogDocument struct {
	Type      string `json:"type"`
	Path      string `json:"path"`
	Content   string `json:"content"`
	Lines     int    `json:"lines"`
	Size      int64  `json:"size"`
	Truncated bool   `json:"truncated"`
}

const MaxWebsiteLogLines = 5000

type renderedWebsiteSettings struct {
	RootDir           string
	DefaultDocuments  string
	AutoIndex         string
	PHPBackend        string
	RewriteDirectives string
	DenyLocations     string
	ServerDirectives  string
	ExtraLocations    string
	RootProxy         bool
	AccessLogEnabled  bool
	ErrorLogEnabled   bool
}

// ClusterSettingsIncompatibility checks the same generated directives used by
// website publishing before a cross-node sync task is queued. It returns
// setting identifiers rather than directive text so errors cannot disclose
// site-specific configuration values.
func ClusterSettingsIncompatibility(site models.Website, settings WebsiteSettings, targetEngine string) ([]string, error) {
	record, err := settings.toModel(site.ID)
	if err != nil {
		return nil, err
	}
	rendered, err := renderWebsiteSettings(&site, site.RootDir, record)
	if err != nil {
		return nil, err
	}
	_, err = renderWebsiteEngineConfig(targetEngine, site.Type, siteTemplateData{
		RewriteDirectives: rendered.RewriteDirectives,
		DenyLocations:     rendered.DenyLocations,
		ServerDirectives:  rendered.ServerDirectives,
		ExtraLocations:    rendered.ExtraLocations,
	})
	if err == nil {
		return nil, nil
	}
	if !strings.Contains(err.Error(), "UNSUPPORTED_ENGINE_DIRECTIVE") {
		return nil, err
	}
	features := make([]string, 0, 3)
	if strings.TrimSpace(rendered.RewriteDirectives) != "" || strings.TrimSpace(rendered.DenyLocations) != "" {
		features = append(features, "rewrite_rules")
	}
	if strings.TrimSpace(rendered.ServerDirectives) != "" {
		features = append(features, "server_directives")
	}
	if strings.TrimSpace(rendered.ExtraLocations) != "" {
		features = append(features, "extra_locations")
	}
	return features, nil
}

func defaultWebsiteSettings() WebsiteSettings {
	return WebsiteSettings{
		DefaultDocuments:  "index.php index.html index.htm",
		HotlinkAllowEmpty: true,
		HotlinkExtensions: "jpg jpeg png gif webp svg css js mp4 mp3",
		SecurityHeaders:   true,
		PHPBackend:        "unix:/dev/shm/php-cgi.sock",
		AccessLogEnabled:  true,
		ErrorLogEnabled:   true,
	}
}

func (service *Service) GetSettings(id int64) (*WebsiteSettingsDocument, error) {
	if err := service.validate(); err != nil {
		return nil, err
	}
	site, err := service.Get(id)
	if err != nil {
		return nil, err
	}
	settings, _, err := service.loadSettings(id)
	if err != nil {
		return nil, err
	}
	if isProxyWebsite(site) {
		settings.RunningDirectory = ""
	}
	return &WebsiteSettingsDocument{Website: *site, Settings: settings}, nil
}

func (service *Service) GetSettingsWithTraffic(id int64) (*WebsiteSettingsDocument, error) {
	document, err := service.GetSettings(id)
	if err != nil {
		return nil, err
	}
	traffic, err := websiteTrafficToday(service.DB, []int64{id})
	if err != nil {
		return nil, err
	}
	document.Website.TodayTrafficBytes = traffic[id].BytesSent
	document.Website.TodayRequests = traffic[id].RequestCount
	return document, nil
}

// GetSettings loads a website's structured settings using the active local
// Web server configuration. It is used by the cluster dispatcher when a
// website snapshot is sent to another Panel node.
func GetSettings(id int64) (*WebsiteSettingsDocument, error) {
	service, err := defaultService()
	if err != nil {
		return nil, err
	}
	return service.GetSettings(id)
}

func (service *Service) UpdateSettings(
	ctx context.Context,
	id int64,
	settings WebsiteSettings,
) (*WebsiteSettingsDocument, error) {
	if err := service.validate(); err != nil {
		return nil, err
	}
	site, err := service.Get(id)
	if err != nil {
		return nil, err
	}
	if err := validateWebsiteRunningDirectory(site, settings); err != nil {
		return nil, err
	}
	if err := protectLegacyTemplate(site); err != nil {
		return nil, err
	}
	if err := service.ensureWebsiteOwnerActive(site); err != nil {
		return nil, err
	}
	_, previousRecord, err := service.loadSettings(id)
	if err != nil {
		return nil, err
	}
	settings.UpdatedAt = time.Now()
	record, err := settings.toModel(id)
	if err != nil {
		return nil, err
	}
	tlsOptions, err := service.activeTLSOptions(site.ID, site.Domain)
	if err != nil {
		return nil, err
	}
	previous, err := prepareWebsiteWithTLSAndSettings(
		site,
		service.WebRoot,
		service.LogRoot,
		service.challengeRoot(),
		tlsOptions,
		previousRecord,
	)
	if err != nil {
		return nil, err
	}
	prepared, err := prepareWebsiteWithTLSAndSettings(
		site,
		service.WebRoot,
		service.LogRoot,
		service.challengeRoot(),
		tlsOptions,
		record,
	)
	if err != nil {
		return nil, err
	}

	content := prepared.config
	if site.Enabled {
		configPath, pathErr := service.ConfigFile(site)
		if pathErr != nil {
			return nil, pathErr
		}
		current, readErr := readBoundedFile(configPath, maxWebServerConfigBytes)
		if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
			return nil, readErr
		}
		if readErr == nil {
			content, err = mergeStructuredWebsiteSettings(prepared.model.Engine, previous.config, prepared.config, string(current))
			if err != nil {
				return nil, err
			}
		}
	}
	// Publish the runtime configuration before opening the database write
	// transaction. Caddy validation/reload can be slow or block on systemd;
	// keeping it inside the transaction would hold SQLite's write lock and
	// make a subsequent preview fail with "database is locked".
	var publication *Publication
	if site.Enabled {
		publisher, publisherErr := service.publisherForSite(site)
		if publisherErr != nil {
			return nil, publisherErr
		}
		published, publishErr := publisher.publishWithLayoutRepair(ctx, map[string]*string{
			prepared.configName: &content,
		})
		if publishErr != nil {
			return nil, publishErr
		}
		publication = published
	}
	err = service.DB.Transaction(func(tx *gorm.DB) error {
		if saveErr := tx.Save(record).Error; saveErr != nil {
			return saveErr
		}
		return nil
	})
	if err != nil {
		if publication != nil {
			err = errors.Join(err, publication.Rollback(context.Background()))
		}
		return nil, err
	}
	return &WebsiteSettingsDocument{Website: *site, Settings: settings}, nil
}

// Apply settings inside each matching server block. Comparing the full file
// by line can match a closing brace or a repeated directive in the wrong
// block, especially when live HTTPS isn't represented in the certificate DB.
func mergeStructuredWebsiteSettings(engine, previous, rendered, current string) (string, error) {
	if current == previous {
		return rendered, nil
	}
	if !nginxCompatible(engine) {
		return mergeWebsiteSettingsConfig(previous, rendered, current), nil
	}
	baseBlocks, err := nginxServerBlocks(previous)
	if err != nil {
		return "", err
	}
	desiredBlocks, err := nginxServerBlocks(rendered)
	if err != nil {
		return "", err
	}
	currentBlocks, err := nginxServerBlocks(current)
	if err != nil {
		return "", err
	}
	match := func(blocks []nginxServerBlock, live nginxServerBlock) (nginxServerBlock, bool) {
		var plain *nginxServerBlock
		for index, block := range blocks {
			if block.names != live.names {
				continue
			}
			if block.tls == live.tls {
				return block, true
			}
			if !block.tls {
				plain = &blocks[index]
			}
		}
		if plain != nil {
			return *plain, true
		}
		return nginxServerBlock{}, false
	}

	var result strings.Builder
	offset := 0
	matched := false
	for _, live := range currentBlocks {
		base, ok := match(baseBlocks, live)
		if !ok {
			continue
		}
		desired, ok := match(desiredBlocks, live)
		if !ok {
			continue
		}
		matched = true
		result.WriteString(current[offset:live.open])
		body, err := mergeNginxSettingsBlock(previous[base.open:base.end-1], rendered[desired.open:desired.end-1], current[live.open:live.end-1])
		if err != nil {
			return "", err
		}
		result.WriteString(body)
		offset = live.end - 1
	}
	if !matched {
		return "", fmt.Errorf("%w: 当前配置中未找到与站点域名匹配的 server 块", ErrWebsiteConflict)
	}
	result.WriteString(current[offset:])
	return result.String(), nil
}

type nginxSettingsDirective struct {
	key        string
	start, end int
}

func nginxSettingsDirectives(body string) ([]nginxSettingsDirective, error) {
	tokens, err := nginxConfigTokens(body)
	if err != nil {
		return nil, err
	}
	var directives []nginxSettingsDirective
	for start, index := 0, 0; index < len(tokens); index++ {
		token := tokens[index]
		delimiter := body[token.start:token.end]
		if token.depth != 0 || (delimiter != ";" && delimiter != "}") {
			continue
		}
		key := tokens[start].text
		switch key {
		case "location":
			end := start + 1
			for end < index && body[tokens[end].start:tokens[end].end] != "{" {
				end++
			}
			var parts []string
			for _, arg := range tokens[start+1 : end] {
				// Prefix and priority-prefix locations own the same path.
				if arg.text != "^~" {
					parts = append(parts, arg.text)
				}
			}
			key += " " + strings.Join(parts, " ")
		case "add_header":
			if start+1 < index {
				key += " " + strings.ToLower(tokens[start+1].text)
			}
		case "allow", "deny":
			// Nginx evaluates these rules in order, including the final deny all.
			key = "access"
		}
		directives = append(directives, nginxSettingsDirective{key: key, start: tokens[start].start, end: token.end})
		start = index + 1
	}
	return directives, nil
}

func mergeNginxSettingsBlock(previous, rendered, current string) (string, error) {
	base, err := nginxSettingsDirectives(previous)
	if err != nil {
		return "", err
	}
	desired, err := nginxSettingsDirectives(rendered)
	if err != nil {
		return "", err
	}
	live, err := nginxSettingsDirectives(current)
	if err != nil {
		return "", err
	}
	group := func(body string, directives []nginxSettingsDirective) map[string][]string {
		groups := make(map[string][]string)
		for _, item := range directives {
			groups[item.key] = append(groups[item.key], body[item.start:item.end])
		}
		return groups
	}
	before, after := group(previous, base), group(rendered, desired)
	changed := func(key string) bool { return !slices.Equal(before[key], after[key]) }
	if previous == rendered {
		return current, nil
	}

	var result strings.Builder
	offset := 0
	for _, item := range live {
		if !changed(item.key) {
			continue
		}
		// Drop the entire directive or nested block, keeping adjacent custom
		// directives, comments and other server blocks in place.
		start := strings.LastIndexByte(current[:item.start], '\n') + 1
		if start < offset || strings.TrimSpace(current[start:item.start]) != "" {
			start = item.start
		}
		end := item.end
		if newline := strings.IndexByte(current[end:], '\n'); newline >= 0 && strings.TrimSpace(current[end:end+newline]) == "" {
			end += newline + 1
		}
		result.WriteString(current[offset:start])
		offset = end
	}
	result.WriteString(current[offset:])
	for _, item := range desired {
		if changed(item.key) {
			result.WriteString("\n    ")
			result.WriteString(rendered[item.start:item.end])
		}
	}
	content := result.String()
	if !strings.HasSuffix(content, "\n") {
		content += "\n"
	}
	return content, nil
}

// mergeWebsiteSettingsConfig applies the structured-settings render while
// retaining lines added manually to the active configuration. It deliberately
// uses the previous generated config as the base: fields controlled by website
// settings still change, while additions such as comments, directives and
// location blocks remain at their original relative position.
func mergeWebsiteSettingsConfig(previous, rendered, current string) string {
	baseLines := configLines(previous)
	renderedLines := configLines(rendered)
	currentLines := configLines(current)
	baseToCurrent := lcsLineMatches(baseLines, currentLines)
	baseToRendered := lcsLineMatches(baseLines, renderedLines)
	if len(baseToCurrent) == len(baseLines) && len(currentLines) == len(baseLines) {
		return rendered
	}

	insertAfter := make(map[int][][]string)
	currentStart := 0
	previousBase := -1
	for baseIndex := 0; baseIndex <= len(baseLines); baseIndex++ {
		currentIndex, matched := baseToCurrent[baseIndex]
		if baseIndex == len(baseLines) {
			currentIndex = len(currentLines)
			matched = true
		}
		if !matched {
			continue
		}
		if currentStart < currentIndex {
			manual := filterConflictingManualConfig(
				currentLines[currentStart:currentIndex], renderedLines,
			)
			if len(manual) == 0 {
				if baseIndex < len(baseLines) {
					previousBase = baseIndex
					currentStart = currentIndex + 1
				}
				continue
			}
			if renderedIndex, ok := baseToRendered[previousBase]; ok {
				insertAfter[renderedIndex] = append(insertAfter[renderedIndex], manual)
			} else {
				insertAfter[-1] = append(insertAfter[-1], manual)
			}
		}
		if baseIndex < len(baseLines) {
			previousBase = baseIndex
			currentStart = currentIndex + 1
		}
	}

	merged := make([]string, 0, len(renderedLines)+len(currentLines)-len(baseLines))
	for _, block := range insertAfter[-1] {
		merged = append(merged, block...)
	}
	for index, line := range renderedLines {
		merged = append(merged, line)
		for _, block := range insertAfter[index] {
			merged = append(merged, block...)
		}
	}
	return strings.Join(merged, "\n") + "\n"
}

// filterConflictingManualConfig keeps manual additions unless the regenerated
// configuration now owns the same directive or location. This lets a
// structured setting take precedence over a conflicting manual edit while
// preserving unrelated, user-managed blocks.
func filterConflictingManualConfig(manual, rendered []string) []string {
	renderedLocations := make(map[string]struct{})
	renderedDirectives := make(map[string]struct{})
	for _, line := range rendered {
		if key, ok := configLocationKey(line); ok {
			renderedLocations[key] = struct{}{}
		}
		if key, ok := managedDirectiveKey(line); ok {
			renderedDirectives[key] = struct{}{}
		}
	}

	kept := make([]string, 0, len(manual))
	for index := 0; index < len(manual); {
		if key, ok := configLocationKey(manual[index]); ok {
			block, next := configBlock(manual, index)
			if _, conflict := renderedLocations[key]; !conflict {
				kept = append(kept, block...)
			}
			index = next
			continue
		}
		if key, ok := managedDirectiveKey(manual[index]); ok {
			if key == "rewrite" {
				// Structured settings own the complete rewrite set. An empty
				// rendered value must therefore remove stale rewrite lines too.
				index++
				continue
			}
			if _, conflict := renderedDirectives[key]; conflict {
				index++
				continue
			}
		}
		kept = append(kept, manual[index])
		index++
	}
	return kept
}

func configLocationKey(line string) (string, bool) {
	line = strings.TrimSpace(line)
	openBrace := strings.Index(line, "{")
	if openBrace < 0 {
		return "", false
	}
	fields := strings.Fields(strings.TrimSpace(line[:openBrace]))
	if len(fields) < 2 || fields[0] != "location" {
		return "", false
	}
	pathIndex := 1
	if fields[pathIndex] == "=" || fields[pathIndex] == "^~" ||
		fields[pathIndex] == "~" || fields[pathIndex] == "~*" {
		pathIndex++
	}
	if pathIndex >= len(fields) {
		return "", false
	}
	path := fields[pathIndex]
	if strings.HasPrefix(path, "/") {
		path = strings.TrimSuffix(path, "/")
		if path == "" {
			path = "/"
		}
	}
	return path, true
}

func configBlock(lines []string, start int) ([]string, int) {
	depth := 0
	for index := start; index < len(lines); index++ {
		depth += strings.Count(lines[index], "{") - strings.Count(lines[index], "}")
		if depth == 0 {
			return lines[start : index+1], index + 1
		}
	}
	return lines[start:], len(lines)
}

func managedDirectiveKey(line string) (string, bool) {
	fields := strings.Fields(strings.TrimSpace(line))
	if len(fields) == 0 {
		return "", false
	}
	switch fields[0] {
	case "ssl_certificate", "ssl_certificate_key", "root", "index", "autoindex", "access_log", "error_log", "limit_rate", "limit_rate_after", "try_files", "rewrite", "fastcgi_pass", "fastcgi_index", "include", "fastcgi_param":
		return fields[0], true
	case "add_header":
		if len(fields) > 1 {
			return fields[0] + " " + fields[1], true
		}
	}
	return "", false
}

// preserveCustomWebsiteConfig reapplies manually added configuration fragments
// while a managed website configuration is being regenerated. The caller must
// provide the configuration generated from the website's state before its
// change; that makes managed changes authoritative without discarding custom
// directives in the active file.
func (service *Service) preserveCustomWebsiteConfig(
	site *models.Website,
	previous, rendered string,
) (string, error) {
	configPath, err := service.ConfigFile(site)
	if err != nil {
		return "", err
	}
	current, err := readBoundedFile(configPath, maxWebServerConfigBytes)
	if errors.Is(err, os.ErrNotExist) {
		return rendered, nil
	}
	if err != nil {
		return "", err
	}
	return mergeWebsiteSettingsConfig(previous, rendered, string(current)), nil
}

func configLines(content string) []string {
	content = strings.TrimSuffix(content, "\n")
	if content == "" {
		return nil
	}
	return strings.Split(content, "\n")
}

// lcsLineMatches maps each line index in base to its identical line in other.
// Website configurations are intentionally bounded, making this predictable
// O(n*m) merge safe and easier to audit than a heuristic text replacement.
func lcsLineMatches(base, other []string) map[int]int {
	dp := make([][]int, len(base)+1)
	for i := range dp {
		dp[i] = make([]int, len(other)+1)
	}
	for i := len(base) - 1; i >= 0; i-- {
		for j := len(other) - 1; j >= 0; j-- {
			if base[i] == other[j] {
				dp[i][j] = dp[i+1][j+1] + 1
			} else if dp[i+1][j] >= dp[i][j+1] {
				dp[i][j] = dp[i+1][j]
			} else {
				dp[i][j] = dp[i][j+1]
			}
		}
	}
	matches := make(map[int]int)
	for i, j := 0, 0; i < len(base) && j < len(other); {
		if base[i] == other[j] {
			matches[i] = j
			i++
			j++
		} else if dp[i+1][j] >= dp[i][j+1] {
			i++
		} else {
			j++
		}
	}
	return matches
}

func (service *Service) ReadLog(id int64, logType string, lineLimit int) (*WebsiteLogDocument, error) {
	if err := service.validate(); err != nil {
		return nil, err
	}
	site, err := service.Get(id)
	if err != nil {
		return nil, err
	}
	logType = strings.ToLower(strings.TrimSpace(logType))
	if logType != "access" && logType != "error" {
		return nil, errors.New("日志类型只能是 access 或 error")
	}
	if lineLimit <= 0 {
		lineLimit = 200
	}
	if lineLimit > MaxWebsiteLogLines {
		lineLimit = MaxWebsiteLogLines
	}
	logRoot := filepath.Clean(strings.TrimSpace(service.LogRoot))
	logName := strings.ReplaceAll(site.Name, ".", "_") + "_" + logType + ".log"
	logPath := filepath.Join(logRoot, logName)
	if site.Origin == legacyoneinstack.Origin {
		logPath = legacyLogPath(*site, logType)
		if logPath == "" {
			return &WebsiteLogDocument{Type: logType}, nil
		}
		logRoot = filepath.Dir(logPath)
	}
	relative, err := filepath.Rel(logRoot, logPath)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return nil, errors.New("网站日志路径不安全")
	}
	rootInfo, err := os.Lstat(logRoot)
	if errors.Is(err, os.ErrNotExist) {
		return &WebsiteLogDocument{Type: logType, Path: logPath}, nil
	}
	if err != nil {
		return nil, err
	}
	if !rootInfo.IsDir() || rootInfo.Mode()&os.ModeSymlink != 0 {
		return nil, errors.New("网站日志根目录必须是真实目录")
	}
	directory, err := os.OpenRoot(logRoot)
	if errors.Is(err, os.ErrNotExist) {
		return &WebsiteLogDocument{Type: logType, Path: logPath}, nil
	}
	if err != nil {
		return nil, err
	}
	defer directory.Close()
	openedInfo, err := directory.Stat(".")
	if err != nil || !os.SameFile(rootInfo, openedInfo) {
		return nil, errors.New("网站日志根目录在读取前发生变化")
	}
	// Descriptor-relative access rejects both direct and chained symlinks
	// outside the configured log directory, including concurrent replacements.
	file, err := directory.Open(relative)
	if errors.Is(err, os.ErrNotExist) {
		return &WebsiteLogDocument{Type: logType, Path: logPath}, nil
	}
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("网站日志不是普通文件")
	}
	const maxTailBytes int64 = 4 << 20
	start := info.Size() - maxTailBytes
	if start < 0 {
		start = 0
	}
	// Include the preceding byte to avoid dropping a complete line when the
	// byte limit happens to land immediately after a newline.
	readStart := start
	if readStart > 0 {
		readStart--
	}
	if _, err := file.Seek(readStart, io.SeekStart); err != nil {
		return nil, err
	}
	data, err := io.ReadAll(io.LimitReader(file, info.Size()-readStart))
	if err != nil {
		return nil, err
	}
	truncated := start > 0
	if start > 0 && len(data) > 0 {
		cut := bytes.IndexByte(data, '\n')
		if cut < 0 {
			data = nil
		} else {
			data = data[cut+1:]
		}
	}
	lines := strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	if len(lines) > lineLimit {
		lines = lines[len(lines)-lineLimit:]
		truncated = true
	}
	return &WebsiteLogDocument{
		Type: logType, Path: logPath, Content: strings.Join(lines, "\n"), Lines: len(lines),
		Size: info.Size(), Truncated: truncated,
	}, nil
}

func (service *Service) ReadManagedConfig(
	ctx context.Context,
	id int64,
) (WebServerConfigDocument, error) {
	site, err := service.Get(id)
	if err != nil {
		return WebServerConfigDocument{}, err
	}
	manager, err := service.managedConfigManagerForSite(site)
	if err != nil {
		return WebServerConfigDocument{}, err
	}
	relative, err := service.managedConfigRelativePath(manager, site)
	if err != nil {
		return WebServerConfigDocument{}, err
	}
	document, err := manager.Read(relative)
	if err == nil {
		return document, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return WebServerConfigDocument{}, err
	}
	if !site.Enabled {
		return WebServerConfigDocument{}, fmt.Errorf("%w: 当前没有运行配置文件", ErrWebsiteDisabled)
	}
	currentEngine, currentErr := normalizeWebsiteEngine(service.Publisher.Engine)
	if currentErr != nil {
		return WebServerConfigDocument{}, currentErr
	}
	siteEngine, siteErr := normalizeWebsiteEngine(site.Engine)
	if siteErr != nil {
		return WebServerConfigDocument{}, siteErr
	}
	if siteEngine != currentEngine {
		return WebServerConfigDocument{}, fmt.Errorf(
			"%w: 网站 %s 属于 %s，当前没有可用的该归属运行配置文件",
			ErrWebsiteConfigUnavailable,
			site.Name,
			websiteEngineDisplayName(siteEngine),
		)
	}
	if err := service.restoreManagedConfig(ctx, site); err != nil {
		return WebServerConfigDocument{}, fmt.Errorf("恢复当前 Web Server 缺失的网站配置: %w", err)
	}
	return manager.Read(relative)
}

// RestoreMissingManagedConfigs rebuilds missing enabled website virtual hosts
// owned by the currently active Web Server. The database is the canonical
// source for managed website settings; existing files are deliberately left
// untouched so manual edits are not overwritten during a component reinstall.
func (service *Service) RestoreMissingManagedConfigs(ctx context.Context) (int, error) {
	if err := service.validate(); err != nil {
		return 0, err
	}
	var sites []models.Website
	if err := service.DB.
		Where("enabled = ?", true).
		Order("id ASC").
		Find(&sites).Error; err != nil {
		return 0, fmt.Errorf("读取启用的网站列表: %w", err)
	}
	type restoreBatch struct {
		publisher *Publisher
		changes   map[string]*string
	}
	batches := make(map[string]*restoreBatch)
	for i := range sites {
		site := &sites[i]
		if site.Origin == legacyoneinstack.Origin {
			continue
		}
		if err := service.ensureWebsiteOwnerActive(site); err != nil {
			if errors.Is(err, ErrWebsiteWebServerMismatch) {
				continue
			}
			return 0, fmt.Errorf("检查网站 %s 的 Web Server 归属: %w", site.Name, err)
		}
		configPath, err := service.ConfigFile(site)
		if err != nil {
			return 0, fmt.Errorf("检查网站 %s 的配置路径: %w", site.Name, err)
		}
		info, statErr := os.Lstat(configPath)
		switch {
		case statErr == nil:
			if !info.Mode().IsRegular() {
				return 0, fmt.Errorf("网站 %s 的配置路径不是普通文件", site.Name)
			}
			continue
		case !errors.Is(statErr, os.ErrNotExist):
			return 0, fmt.Errorf("检查网站 %s 的配置文件: %w", site.Name, statErr)
		}

		_, settings, err := service.loadSettings(site.ID)
		if err != nil {
			return 0, fmt.Errorf("读取网站 %s 的配置参数: %w", site.Name, err)
		}
		tlsOptions, err := service.activeTLSOptions(site.ID, site.Domain)
		if err != nil {
			return 0, fmt.Errorf("读取网站 %s 的证书配置: %w", site.Name, err)
		}
		prepared, err := prepareWebsiteWithTLSAndSettings(
			site,
			service.WebRoot,
			service.LogRoot,
			service.challengeRoot(),
			tlsOptions,
			settings,
		)
		if err != nil {
			return 0, fmt.Errorf("重新生成网站 %s 的配置: %w", site.Name, err)
		}
		content := prepared.config
		publisher, publisherErr := service.publisherForSite(site)
		if publisherErr != nil {
			return 0, fmt.Errorf("选择网站 %s 的 Web 引擎: %w", site.Name, publisherErr)
		}
		if filepath.IsAbs(publisher.NginxBinary) {
			info, statErr := os.Stat(publisher.NginxBinary)
			if errors.Is(statErr, os.ErrNotExist) {
				return 0, fmt.Errorf("网站 %s 的 Web 引擎程序不存在", site.Name)
			}
			if statErr != nil {
				return 0, fmt.Errorf("检查网站 %s 的 Web 引擎程序: %w", site.Name, statErr)
			}
			if !info.Mode().IsRegular() || info.Mode().Perm()&0111 == 0 {
				return 0, fmt.Errorf("网站 %s 的 Web 引擎程序不可执行", site.Name)
			}
		}
		batch := batches[publisher.ConfigDir]
		if batch == nil {
			batch = &restoreBatch{publisher: publisher, changes: make(map[string]*string)}
			batches[publisher.ConfigDir] = batch
		}
		batch.changes[prepared.configName] = &content
	}
	count := 0
	for _, batch := range batches {
		if len(batch.changes) == 0 {
			continue
		}
		if _, err := batch.publisher.Publish(ctx, batch.changes); err != nil {
			return 0, fmt.Errorf("发布恢复的网站配置: %w", err)
		}
		count += len(batch.changes)
	}
	if count == 0 {
		return 0, nil
	}
	return count, nil
}

func (service *Service) UpdateManagedConfig(
	ctx context.Context,
	id int64,
	content, revision string,
) (WebServerConfigUpdateResult, error) {
	site, err := service.Get(id)
	if err != nil {
		return WebServerConfigUpdateResult{}, err
	}
	if err := service.ensureWebsiteOwnerActive(site); err != nil {
		return WebServerConfigUpdateResult{}, err
	}
	if !site.Enabled {
		return WebServerConfigUpdateResult{}, errors.New("网站已停用，请先启用网站再编辑运行配置")
	}
	manager, err := service.managedConfigManagerForSite(site)
	if err != nil {
		return WebServerConfigUpdateResult{}, err
	}
	relative, err := service.managedConfigRelativePath(manager, site)
	if err != nil {
		return WebServerConfigUpdateResult{}, err
	}
	return manager.Update(ctx, WebServerConfigUpdate{
		Path: relative, Content: content, Revision: revision,
	})
}

func (service *Service) managedConfigManager() (*WebServerConfigManager, error) {
	if service != nil && service.ConfigManager != nil {
		return service.ConfigManager, nil
	}
	return NewDefaultWebServerConfigManager()
}

func (service *Service) managedConfigManagerForSite(site *models.Website) (*WebServerConfigManager, error) {
	manager, err := service.managedConfigManager()
	if err != nil {
		return nil, err
	}
	publisher, err := service.publisherForSite(site)
	if err != nil {
		return nil, err
	}
	copy := *manager
	if site.Origin == legacyoneinstack.Origin {
		copy.Server.ConfigRoot = filepath.Dir(publisher.MainConfigPath)
		copy.Server.SiteConfigDir = publisher.ConfigDir
		copy.preserveFileOwner = true
	} else if strings.TrimSpace(service.VhostRoot) != "" {
		copy.Server.ConfigRoot = publisher.ConfigDir
		copy.Server.SiteConfigDir = publisher.ConfigDir
	}
	if strings.TrimSpace(publisher.Engine) != "" {
		copy.Server.Component = publisher.Engine
	}
	if strings.TrimSpace(publisher.ServiceName) != "" {
		copy.Server.ServiceName = publisher.ServiceName
	}
	// Keep injected/test managers that use a command name such as "nginx".
	// Production publishers provide an absolute engine-specific binary path;
	// only those paths should replace the manager's validated executable.
	if filepath.IsAbs(strings.TrimSpace(publisher.NginxBinary)) {
		copy.Server.BinaryPath = publisher.NginxBinary
	}
	if strings.TrimSpace(publisher.MainConfigPath) != "" {
		copy.Server.MainConfigPath = publisher.MainConfigPath
	}
	if strings.TrimSpace(service.VhostRoot) != "" || strings.TrimSpace(publisher.ServiceName) != "" {
		copy.Server.Running = publisher.serviceActive(context.Background())
	}
	return &copy, nil
}

func (service *Service) managedConfigRelativePath(
	manager *WebServerConfigManager,
	site *models.Website,
) (string, error) {
	if manager == nil {
		return "", errors.New("Web 服务器配置管理器未初始化")
	}
	configPath, err := service.ConfigFile(site)
	if err != nil {
		return "", err
	}
	relative, err := filepath.Rel(manager.Server.ConfigRoot, configPath)
	if err != nil {
		return "", err
	}
	normalized := filepath.ToSlash(relative)
	if normalized == ".." || strings.HasPrefix(normalized, "../") {
		return "", fmt.Errorf(
			"网站配置目录 %s 不属于当前 %s 配置根目录 %s",
			filepath.Dir(configPath), manager.Server.Name, manager.Server.ConfigRoot,
		)
	}
	return normalized, nil
}

// restoreManagedConfig repairs a missing configuration only for the active
// Web Server owner. Cross-owner reads never call this function.
func (service *Service) restoreManagedConfig(ctx context.Context, site *models.Website) error {
	if err := protectLegacyTemplate(site); err != nil {
		return err
	}
	settings, record, err := service.loadSettings(site.ID)
	if err != nil {
		return err
	}
	if record == nil {
		record, err = settings.toModel(site.ID)
		if err != nil {
			return err
		}
	}
	tlsOptions, err := service.activeTLSOptions(site.ID, site.Domain)
	if err != nil {
		return err
	}
	prepared, err := prepareWebsiteWithTLSAndSettings(
		site,
		service.WebRoot,
		service.LogRoot,
		service.challengeRoot(),
		tlsOptions,
		record,
	)
	if err != nil {
		return err
	}
	content := prepared.config
	publisher, err := service.publisherForSite(site)
	if err != nil {
		return err
	}
	_, err = publisher.Publish(ctx, map[string]*string{
		prepared.configName: &content,
	})
	return err
}

func (service *Service) loadSettings(id int64) (WebsiteSettings, *models.WebsiteSetting, error) {
	var record models.WebsiteSetting
	err := service.DB.First(&record, "website_id = ?", id).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		defaults := defaultWebsiteSettings()
		model, modelErr := defaults.toModel(id)
		return defaults, model, modelErr
	}
	if err != nil {
		return WebsiteSettings{}, nil, err
	}
	settings, err := websiteSettingsFromModel(&record)
	return settings, &record, err
}

func websiteSettingsFromModel(record *models.WebsiteSetting) (WebsiteSettings, error) {
	settings := WebsiteSettings{
		RunningDirectory: record.RunningDirectory, DirectoryListing: record.DirectoryListing,
		DefaultDocuments: record.DefaultDocuments, AllowedIPs: record.AllowedIPs,
		DeniedIPs: record.DeniedIPs, RateLimitKB: record.RateLimitKB,
		RateLimitAfterKB: record.RateLimitAfterKB, RewriteRules: record.RewriteRules,
		HotlinkEnabled: record.HotlinkEnabled, HotlinkAllowEmpty: record.HotlinkAllowEmpty,
		HotlinkDomains: record.HotlinkDomains, HotlinkExtensions: record.HotlinkExtensions,
		SecurityHeaders: record.SecurityHeaders, DeniedPaths: record.DeniedPaths,
		PHPBackend: record.PHPBackend, TamperProtection: record.TamperProtection,
		TrafficAlert: record.TrafficAlert, TrafficAlertBytes: record.TrafficAlertBytes,
		AccessLogEnabled: record.AccessLogEnabled, ErrorLogEnabled: record.ErrorLogEnabled,
		UpdatedAt: record.UpdatedAt,
	}
	if strings.TrimSpace(settings.DefaultDocuments) == "" {
		settings.DefaultDocuments = defaultWebsiteSettings().DefaultDocuments
	}
	if strings.TrimSpace(settings.PHPBackend) == "" {
		settings.PHPBackend = defaultWebsiteSettings().PHPBackend
	}
	if strings.TrimSpace(settings.HotlinkExtensions) == "" {
		settings.HotlinkExtensions = defaultWebsiteSettings().HotlinkExtensions
	}
	if record.BindingsJSON != "" {
		if err := json.Unmarshal([]byte(record.BindingsJSON), &settings.Bindings); err != nil {
			return WebsiteSettings{}, fmt.Errorf("decode website directory bindings: %w", err)
		}
	}
	if record.RedirectsJSON != "" {
		if err := json.Unmarshal([]byte(record.RedirectsJSON), &settings.Redirects); err != nil {
			return WebsiteSettings{}, fmt.Errorf("decode website redirects: %w", err)
		}
	}
	if record.ProxyRulesJSON != "" {
		if err := json.Unmarshal([]byte(record.ProxyRulesJSON), &settings.ProxyRules); err != nil {
			return WebsiteSettings{}, fmt.Errorf("decode website proxy rules: %w", err)
		}
	}
	return settings, nil
}

func (settings WebsiteSettings) toModel(id int64) (*models.WebsiteSetting, error) {
	bindings, err := json.Marshal(settings.Bindings)
	if err != nil {
		return nil, err
	}
	redirects, err := json.Marshal(settings.Redirects)
	if err != nil {
		return nil, err
	}
	proxies, err := json.Marshal(settings.ProxyRules)
	if err != nil {
		return nil, err
	}
	return &models.WebsiteSetting{
		WebsiteID: id, RunningDirectory: settings.RunningDirectory,
		DirectoryListing: settings.DirectoryListing, DefaultDocuments: settings.DefaultDocuments,
		AllowedIPs: settings.AllowedIPs, DeniedIPs: settings.DeniedIPs,
		RateLimitKB: settings.RateLimitKB, RateLimitAfterKB: settings.RateLimitAfterKB,
		RewriteRules: settings.RewriteRules, BindingsJSON: string(bindings),
		RedirectsJSON: string(redirects), ProxyRulesJSON: string(proxies),
		HotlinkEnabled: settings.HotlinkEnabled, HotlinkAllowEmpty: settings.HotlinkAllowEmpty,
		HotlinkDomains: settings.HotlinkDomains, HotlinkExtensions: settings.HotlinkExtensions,
		SecurityHeaders: settings.SecurityHeaders, DeniedPaths: settings.DeniedPaths,
		PHPBackend: settings.PHPBackend, TamperProtection: settings.TamperProtection,
		TrafficAlert: settings.TrafficAlert, TrafficAlertBytes: settings.TrafficAlertBytes,
		AccessLogEnabled: settings.AccessLogEnabled, ErrorLogEnabled: settings.ErrorLogEnabled,
		UpdatedAt: settings.UpdatedAt,
	}, nil
}

func renderWebsiteSettings(
	site *models.Website,
	rootDir string,
	record *models.WebsiteSetting,
) (renderedWebsiteSettings, error) {
	settings := defaultWebsiteSettings()
	if record != nil {
		var err error
		settings, err = websiteSettingsFromModel(record)
		if err != nil {
			return renderedWebsiteSettings{}, err
		}
	}
	rendered := renderedWebsiteSettings{
		DefaultDocuments: settings.DefaultDocuments,
		AutoIndex:        "off", PHPBackend: settings.PHPBackend,
		AccessLogEnabled: settings.AccessLogEnabled,
		ErrorLogEnabled:  settings.ErrorLogEnabled,
	}
	if record == nil {
		rendered.AccessLogEnabled = true
		rendered.ErrorLogEnabled = true
	}
	if settings.DirectoryListing {
		rendered.AutoIndex = "on"
	}
	for _, proxy := range settings.ProxyRules {
		if proxy.Enabled && strings.TrimSpace(proxy.Path) == "/" {
			rendered.RootProxy = true
		}
	}
	if err := validateDefaultDocuments(settings.DefaultDocuments); err != nil {
		return renderedWebsiteSettings{}, err
	}
	if err := validatePHPBackend(settings.PHPBackend); err != nil {
		return renderedWebsiteSettings{}, err
	}
	if isProxyWebsite(site) {
		rendered.PHPBackend = "unix:/dev/shm/php-cgi.sock"
		// Older records can retain a directory from when the site served local
		// files. A proxy has no local content root, so publishing its existing
		// settings must not depend on that obsolete value.
		settings.RunningDirectory = ""
	}
	if rootDir == "" && strings.TrimSpace(settings.RunningDirectory) != "" {
		return renderedWebsiteSettings{}, &WebsiteSettingsFieldError{Field: "settings.running_directory", Err: errors.New("当前站点没有本地网站根目录，不能设置运行子目录；反代目标请配置 proxy_rules")}
	}
	if rootDir != "" && strings.TrimSpace(settings.RunningDirectory) != "" {
		runningRoot, err := managedRunningDirectory(rootDir, settings.RunningDirectory)
		if err != nil {
			return renderedWebsiteSettings{}, err
		}
		rendered.RootDir = runningRoot
	}

	rewrite, err := renderRewriteRules(settings.RewriteRules)
	if err != nil {
		return renderedWebsiteSettings{}, err
	}
	if (rendered.RootProxy || site != nil && strings.EqualFold(site.Type, "proxy")) && (rewrite.directives != "" || rewrite.locations != "") {
		return renderedWebsiteSettings{}, errors.New("反向代理网站不支持伪静态规则，请使用反向代理或重定向设置")
	}
	rendered.RewriteDirectives = rewrite.directives
	locations := rewrite.locations
	if site != nil && strings.EqualFold(site.Type, "php") {
		rendered.DenyLocations = rewrite.denyLocations
		locations = rewrite.phpLocations
	}
	serverDirectives, err := renderServerDirectives(settings)
	if err != nil {
		return renderedWebsiteSettings{}, err
	}
	rendered.ServerDirectives = serverDirectives
	extraLocations, err := renderExtraLocations(rootDir, settings)
	if err != nil {
		return renderedWebsiteSettings{}, err
	}
	if err := validateWebsiteRewriteLocationConflicts(rewrite, extraLocations); err != nil {
		return renderedWebsiteSettings{}, err
	}
	rendered.ExtraLocations = strings.Trim(extraLocations+"\n"+locations, "\n")
	return rendered, nil
}

func isProxyWebsite(site *models.Website) bool {
	return site != nil && strings.EqualFold(strings.TrimSpace(site.Type), "proxy")
}

func validateWebsiteRunningDirectory(site *models.Website, settings WebsiteSettings) error {
	directory := strings.TrimSpace(settings.RunningDirectory)
	if directory == "" {
		return nil
	}
	if isProxyWebsite(site) {
		return &WebsiteSettingsFieldError{Field: "settings.running_directory", Err: errors.New("反向代理站点没有本地网站根目录，请通过 proxy_rules 配置代理目标")}
	}
	// The UI also accepts a leading slash for a path relative to the site root.
	relative := filepath.Clean(strings.TrimLeft(directory, string(filepath.Separator)))
	if !filepath.IsLocal(relative) {
		return &WebsiteSettingsFieldError{Field: "settings.running_directory", Err: errors.New("运行目录必须位于网站根目录内")}
	}
	return nil
}

func managedRunningDirectory(root, value string) (string, error) {
	value = strings.TrimSpace(value)
	value = strings.TrimPrefix(filepath.Clean("/"+value), string(filepath.Separator))
	if value == "" || value == "." {
		return root, nil
	}
	target := filepath.Join(root, value)
	relative, err := filepath.Rel(root, target)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return "", errors.New("运行目录必须位于网站根目录内")
	}
	return target, nil
}

func validateDefaultDocuments(value string) error {
	items := strings.Fields(value)
	if len(items) == 0 || len(items) > 20 {
		return errors.New("默认文档必须包含 1–20 个文件名")
	}
	pattern := regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	for _, item := range items {
		if !pattern.MatchString(item) {
			return fmt.Errorf("默认文档 %q 格式无效", item)
		}
	}
	return nil
}

func validatePHPBackend(value string) error {
	value = strings.TrimSpace(value)
	if strings.HasPrefix(value, "unix:") {
		path := strings.TrimPrefix(value, "unix:")
		if !filepath.IsAbs(path) || strings.ContainsAny(path, "\r\n\t ;{}\"'$`") {
			return errors.New("PHP Unix Socket 路径无效")
		}
		return nil
	}
	host, port, err := net.SplitHostPort(value)
	if err != nil || (host != "127.0.0.1" && host != "::1" && host != "localhost") {
		return errors.New("PHP 后端必须是本机 Unix Socket 或回环地址端口")
	}
	parsedPort, err := strconv.Atoi(port)
	if err != nil || parsedPort < 1 || parsedPort > 65535 {
		return errors.New("PHP 后端端口无效")
	}
	return nil
}

func renderServerDirectives(settings WebsiteSettings) (string, error) {
	var lines []string
	allowed, err := validateIPLines(settings.AllowedIPs)
	if err != nil {
		return "", fmt.Errorf("访问白名单: %w", err)
	}
	denied, err := validateIPLines(settings.DeniedIPs)
	if err != nil {
		return "", fmt.Errorf("访问黑名单: %w", err)
	}
	for _, value := range denied {
		lines = append(lines, "    deny "+value+";")
	}
	for _, value := range allowed {
		lines = append(lines, "    allow "+value+";")
	}
	if len(allowed) > 0 {
		lines = append(lines, "    deny all;")
	}
	if settings.RateLimitKB < 0 || settings.RateLimitKB > 10<<20 ||
		settings.RateLimitAfterKB < 0 || settings.RateLimitAfterKB > 10<<20 {
		return "", errors.New("流量限制必须在 0–10485760 KB/s 范围内")
	}
	if settings.RateLimitAfterKB > 0 {
		lines = append(lines, fmt.Sprintf("    limit_rate_after %dk;", settings.RateLimitAfterKB))
	}
	if settings.RateLimitKB > 0 {
		lines = append(lines, fmt.Sprintf("    limit_rate %dk;", settings.RateLimitKB))
	}
	if settings.SecurityHeaders {
		lines = append(lines,
			`    add_header X-Content-Type-Options "nosniff" always;`,
			`    add_header X-Frame-Options "SAMEORIGIN" always;`,
			`    add_header Referrer-Policy "strict-origin-when-cross-origin" always;`,
		)
	}
	return strings.Join(lines, "\n"), nil
}

func renderExtraLocations(rootDir string, settings WebsiteSettings) (string, error) {
	var blocks []string
	seen := make(map[string]struct{})
	for _, binding := range settings.Bindings {
		if !binding.Enabled {
			continue
		}
		path, err := validateLocationPath(binding.Path)
		if err != nil {
			return "", fmt.Errorf("子目录绑定: %w", err)
		}
		if _, exists := seen[path]; exists {
			return "", fmt.Errorf("路径 %s 被重复配置", path)
		}
		seen[path] = struct{}{}
		directory, err := managedRunningDirectory(rootDir, binding.Directory)
		if err != nil {
			return "", err
		}
		blocks = append(blocks, fmt.Sprintf(
			"    location ^~ %s/ {\n        alias %s/;\n        index %s;\n        try_files $uri $uri/ =404;\n    }",
			strings.TrimSuffix(path, "/"), directory, settings.DefaultDocuments,
		))
	}
	for index, redirect := range settings.Redirects {
		if !redirect.Enabled {
			continue
		}
		path, err := validateLocationPath(redirect.Source)
		if err != nil {
			return "", &WebsiteSettingsFieldError{Field: fmt.Sprintf("settings.redirects[%d].source", index), Err: err}
		}
		if _, exists := seen[path]; exists {
			return "", fmt.Errorf("路径 %s 被重复配置", path)
		}
		seen[path] = struct{}{}
		if redirect.Status != 301 && redirect.Status != 302 && redirect.Status != 307 && redirect.Status != 308 {
			return "", &WebsiteSettingsFieldError{Field: fmt.Sprintf("settings.redirects[%d].status", index), Err: errors.New("重定向状态码只能是 301、302、307 或 308")}
		}
		target, err := validateRedirectTarget(redirect.Target)
		if err != nil {
			return "", &WebsiteSettingsFieldError{Field: fmt.Sprintf("settings.redirects[%d].target", index), Err: err}
		}
		blocks = append(blocks, fmt.Sprintf(
			"    location = %s {\n        return %d %s;\n    }", path, redirect.Status, target,
		))
	}
	for index, proxy := range settings.ProxyRules {
		if !proxy.Enabled {
			continue
		}
		path := strings.TrimSpace(proxy.Path)
		var err error
		if path != "/" {
			path, err = validateLocationPath(proxy.Path)
		}
		if err != nil {
			return "", &WebsiteSettingsFieldError{Field: fmt.Sprintf("settings.proxy_rules[%d].path", index), Err: err}
		}
		if _, exists := seen[path]; exists {
			return "", fmt.Errorf("路径 %s 被重复配置", path)
		}
		seen[path] = struct{}{}
		// A trailing slash controls Nginx prefix matching and proxy_pass URI
		// replacement. Keep it in the rendered location while using the
		// normalized path above to detect /api and /api/ collisions.
		locationPath := path
		if path != "/" && strings.HasSuffix(strings.TrimSpace(proxy.Path), "/") {
			locationPath += "/"
		}
		target, err := validateProxyTarget(proxy.Target)
		if err != nil {
			return "", &WebsiteSettingsFieldError{Field: fmt.Sprintf("settings.proxy_rules[%d].target", index), Err: err}
		}
		host := strings.TrimSpace(proxy.Host)
		if host == "" {
			host = "$host"
		}
		if host != "$host" && host != "$http_host" {
			if _, err := validateDomainList(host); err != nil {
				return "", &WebsiteSettingsFieldError{Field: fmt.Sprintf("settings.proxy_rules[%d].host", index), Err: errors.New("反向代理 Host 必须是域名、IP、$host 或 $http_host")}
			}
		}
		blocks = append(blocks, fmt.Sprintf(
			"    location %s {\n        proxy_pass %s;\n        proxy_set_header Host %s;\n        proxy_set_header X-Real-IP $remote_addr;\n        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;\n        proxy_set_header X-Forwarded-Proto $scheme;\n    }",
			locationPath, target, host,
		))
	}
	deniedPaths := splitSettingLines(settings.DeniedPaths)
	for _, path := range deniedPaths {
		path, err := validateLocationPath(path)
		if err != nil {
			return "", fmt.Errorf("禁止访问路径: %w", err)
		}
		if _, exists := seen[path]; exists {
			return "", fmt.Errorf("路径 %s 被重复配置", path)
		}
		seen[path] = struct{}{}
		blocks = append(blocks, fmt.Sprintf("    location ^~ %s { return 403; }", path))
	}
	if settings.HotlinkEnabled {
		domains, err := validateDomainList(settings.HotlinkDomains)
		if err != nil {
			return "", fmt.Errorf("防盗链域名: %w", err)
		}
		extensions := strings.Fields(strings.ReplaceAll(settings.HotlinkExtensions, ",", " "))
		if len(extensions) == 0 || len(extensions) > 50 {
			return "", errors.New("防盗链扩展名必须包含 1–50 项")
		}
		extensionPattern := regexp.MustCompile(`^[A-Za-z0-9]{1,16}$`)
		for _, extension := range extensions {
			if !extensionPattern.MatchString(extension) {
				return "", fmt.Errorf("防盗链扩展名 %q 无效", extension)
			}
		}
		referers := []string{"blocked", "server_names"}
		if settings.HotlinkAllowEmpty {
			referers = append([]string{"none"}, referers...)
		}
		referers = append(referers, domains...)
		blocks = append(blocks, fmt.Sprintf(
			"    location ~* \\.(%s)$ {\n        valid_referers %s;\n        if ($invalid_referer) { return 403; }\n    }",
			strings.Join(extensions, "|"), strings.Join(referers, " "),
		))
	}
	sort.Strings(blocks)
	return strings.Join(blocks, "\n"), nil
}

func validateIPLines(value string) ([]string, error) {
	values := splitSettingLines(value)
	if len(values) > 200 {
		return nil, errors.New("IP 规则不能超过 200 条")
	}
	for _, item := range values {
		if net.ParseIP(item) == nil {
			if _, _, err := net.ParseCIDR(item); err != nil {
				return nil, fmt.Errorf("IP/CIDR %q 无效", item)
			}
		}
	}
	return values, nil
}

func validateDomainList(value string) ([]string, error) {
	values := strings.Fields(strings.ReplaceAll(value, ",", " "))
	if len(values) > 100 {
		return nil, errors.New("域名不能超过 100 个")
	}
	pattern := regexp.MustCompile(`^(?:\*\.)?[A-Za-z0-9][A-Za-z0-9.-]{0,252}$`)
	for _, item := range values {
		if !pattern.MatchString(item) || strings.Contains(item, "..") {
			return nil, fmt.Errorf("域名 %q 无效", item)
		}
	}
	return values, nil
}

func validateLocationPath(value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "/" {
		return "", errors.New("根路径 / 由网站类型管理，不能在附加路径规则中覆盖；整站反代请创建反向代理类型的网站")
	}
	if value == "" || !strings.HasPrefix(value, "/") ||
		strings.Contains(value, "..") || strings.ContainsAny(value, "\r\n\t ;{}\"'$`?") {
		return "", errors.New("站点路径必须以 / 开头，例如 /app，且不能包含空白、越界或配置控制字符")
	}
	if value == "/.well-known" || strings.HasPrefix(value, "/.well-known/acme-challenge") {
		return "", errors.New("不能覆盖 ACME 证书验证路径")
	}
	return strings.TrimSuffix(value, "/"), nil
}

func validateRedirectTarget(value string) (string, error) {
	value = strings.TrimSpace(value)
	if strings.HasPrefix(value, "/") && !strings.ContainsAny(value, "\r\n\t ;{}\"'`") {
		return value, nil
	}
	parsed, err := url.Parse(value)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" || parsed.User != nil {
		return "", errors.New("重定向目标必须是站内路径或 HTTP/HTTPS 地址")
	}
	if strings.ContainsAny(value, "\r\n\t ;{}\"'`") {
		return "", errors.New("重定向目标包含不安全字符")
	}
	return value, nil
}

func validateProxyTarget(value string) (string, error) {
	value = strings.TrimSpace(value)
	parsed, err := url.Parse(value)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" || parsed.User != nil {
		return "", errors.New("反向代理目标必须包含 http:// 或 https:// 和主机，例如 http://127.0.0.1:9000")
	}
	if strings.ContainsAny(value, "\r\n\t ;{}\"'`$") {
		return "", errors.New("反向代理目标包含不安全字符")
	}
	return value, nil
}

func splitSettingLines(value string) []string {
	seen := make(map[string]struct{})
	var result []string
	for _, item := range strings.FieldsFunc(value, func(r rune) bool {
		return r == '\n' || r == '\r' || r == ','
	}) {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		if _, exists := seen[item]; exists {
			continue
		}
		seen[item] = struct{}{}
		result = append(result, item)
	}
	return result
}

// ReloadManagedConfiguration is used by the component task after installation.
// DefaultService may have just added the managed include to the main config;
// existing vhosts still need a reload even when no vhost file was missing.
func (service *Service) ReloadManagedConfiguration(ctx context.Context) error {
	if err := service.validate(); err != nil {
		return err
	}
	if err := service.Publisher.runEngine(ctx, "validate"); err != nil {
		return err
	}
	return service.Publisher.runEngine(ctx, "reload")
}
