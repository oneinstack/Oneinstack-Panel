package website

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	"oneinstack/app"
	"oneinstack/internal/models"
	"oneinstack/internal/services/legacyoneinstack"
)

// Project config evidence without importing certificates or repairing files on
// a read. A certificate resource on disk does not enable the Panel TLS listener.
func enrichConfiguredTLS(site *models.Website) {
	if site == nil || !site.Enabled {
		return
	}
	engine, err := normalizeWebsiteEngine(site.Engine)
	if err != nil || !(engine == "nginx" || engine == "openresty" || engine == "tengine") {
		return
	}
	root := strings.TrimSpace(app.ONE_CONFIG.System.WebVhostRoot)
	if root == "" {
		root = filepath.Join(app.GetBasePath(), "vhost")
	}
	if !filepath.IsAbs(root) || !configNamePattern.MatchString(site.Name+".conf") {
		return
	}
	name := filepath.Join(root, engine, site.Name+".conf")
	if site.Origin == legacyoneinstack.Origin {
		name, err = legacyWebsiteConfigPath(site)
		if err != nil {
			return
		}
	}
	data, err := readBoundedFile(name, maxWebServerConfigBytes)
	if errors.Is(err, os.ErrNotExist) {
		site.SSLConfigKnown = true
		site.SSLConfigured = false
		return
	}
	if err != nil {
		return
	}
	blocks, err := nginxServerBlocks(string(data))
	if err != nil {
		return
	}
	domains, _, err := normalizeDomains(site.Domain, site.Name)
	if err != nil {
		return
	}
	names := map[string]bool{}
	for _, domain := range domains {
		names[strings.ToLower(domain)] = true
	}
	site.SSLConfigKnown = true
	for _, block := range blocks {
		if !block.tls || !block.sslListener || !block.hasCertificate || !block.hasCertificateKey {
			continue
		}
		matches := false
		for _, domain := range strings.Fields(block.names) {
			if names[domain] {
				matches = true
			}
		}
		if matches {
			site.SSLConfigured = true
			break
		}
	}
	if site.SSLConfigSource == "" && site.SSLConfigured {
		site.SSLConfigSource = "external_config"
		site.SSLEnabled = true
		if site.CertificateStatus == "" {
			site.CertificateStatus = "external_config"
		}
	}
}
