package website

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"oneinstack/internal/models"
	"oneinstack/internal/services/legacyoneinstack"
)

// WebsiteRuntimePreview is the effective virtual-host change that will be
// applied by a website operation. It deliberately contains only managed
// configuration content; callers decide whether to expose the diff.
type WebsiteRuntimePreview struct {
	Website          models.Website
	BeforePath       string
	AfterPath        string
	AccessLogPath    string
	BeforeContent    string
	AfterContent     string
	CurrentVersion   string
	Reload           bool
	LayoutRepairPath string
}

func (service *Service) withManagedLayoutPreview(runtime WebsiteRuntimePreview) (WebsiteRuntimePreview, error) {
	if !runtime.Reload || strings.TrimSpace(runtime.AfterContent) == "" || runtime.Website.Origin == legacyoneinstack.Origin {
		return runtime, nil
	}
	p, err := service.publisherForSite(&runtime.Website)
	if err != nil {
		return WebsiteRuntimePreview{}, err
	}
	if !p.managesNginxLayout() || p.MainConfigPath == "" {
		return runtime, nil
	}
	snapshot, err := snapshotConfig(filepath.Base(p.MainConfigPath), p.MainConfigPath)
	if err != nil || !snapshot.exists {
		return runtime, err
	}
	updated, err := reorderManagedNginxInclude(string(snapshot.data), filepath.ToSlash(filepath.Clean(p.ConfigDir))+"/*.conf")
	if err != nil {
		return WebsiteRuntimePreview{}, err
	}
	if updated != string(snapshot.data) {
		runtime.LayoutRepairPath = p.MainConfigPath
	}
	return runtime, nil
}

// PreviewCreate renders the normalized website create candidate without
// creating directories, firewall rules, database rows, or Nginx files.
func (service *Service) PreviewCreate(ctx context.Context, param *models.Website) (WebsiteRuntimePreview, error) {
	// The operation preview receives the already normalized payload produced by
	// PrepareCreate; allow the same managed absolute path during this second
	// render while retaining the no-symlink managed-root validation.
	prepared, err := service.prepareCreate(param, true, true)
	if err != nil {
		return WebsiteRuntimePreview{}, err
	}
	var duplicate int64
	if err := service.DB.Model(&models.Website{}).
		Where("name = ? OR domain = ?", prepared.model.Name, prepared.model.Domain).
		Count(&duplicate).Error; err != nil {
		return WebsiteRuntimePreview{}, err
	}
	if duplicate > 0 {
		return WebsiteRuntimePreview{}, fmt.Errorf("%w: 网站 %s 已存在", ErrWebsiteConflict, prepared.model.Name)
	}
	path, err := service.ConfigFile(&prepared.model)
	if err != nil {
		return WebsiteRuntimePreview{}, err
	}
	if err := service.validateRuntimeCandidate(&prepared.model, path, prepared.config); err != nil {
		return WebsiteRuntimePreview{}, err
	}
	// A file-backed site cannot be created until its Web worker identity can
	// be resolved. Surface that prerequisite while the user is still reviewing
	// the operation. Execution checks it again before creating any files.
	if _, err := service.websiteRootOwner(ctx, prepared.model.Type); err != nil {
		return WebsiteRuntimePreview{}, err
	}
	version, err := service.CreateRevision(prepared.model.Engine)
	if err != nil {
		return WebsiteRuntimePreview{}, err
	}
	return service.withManagedLayoutPreview(WebsiteRuntimePreview{
		Website: prepared.model, AfterPath: path, AccessLogPath: websiteAccessLogPath(service.LogRoot, prepared.model),
		AfterContent: prepared.config, Reload: true, CurrentVersion: version,
	})
}

// CreateRevision binds a create preview to the selected engine and its main
// configuration, including any default-route layout repair shown for review.
func (service *Service) CreateRevision(engine string) (string, error) {
	p, err := service.publisherForSite(&models.Website{Engine: engine})
	if err != nil {
		return "", err
	}
	var content []byte
	if p.MainConfigPath != "" {
		content, err = readBoundedFile(p.MainConfigPath, maxWebServerConfigBytes)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
	}
	value, err := json.Marshal(struct {
		Engine, ConfigDir, MainConfigPath string
		Content                           []byte
	}{p.Engine, p.ConfigDir, p.MainConfigPath, content})
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(value)
	return hex.EncodeToString(digest[:]), nil
}

// RuntimeRevision hashes the database state and the current managed vhost.
// It is used as the optimistic concurrency token for operation previews.
func (service *Service) RuntimeRevision(id int64) (string, error) {
	if err := service.validate(); err != nil {
		return "", err
	}
	site, err := service.Get(id)
	if err != nil {
		return "", err
	}
	settings, record, err := service.loadSettings(id)
	if err != nil {
		return "", err
	}
	config := ""
	if path, pathErr := service.ConfigFile(site); pathErr == nil {
		if data, readErr := readBoundedFile(path, maxWebServerConfigBytes); readErr == nil {
			config = string(data)
		} else if !errors.Is(readErr, os.ErrNotExist) {
			return "", readErr
		}
	}
	var mainConfig []byte
	if site.Origin != legacyoneinstack.Origin {
		p, publisherErr := service.publisherForSite(site)
		if publisherErr != nil {
			return "", publisherErr
		}
		if p.managesNginxLayout() && p.MainConfigPath != "" {
			mainConfig, err = readBoundedFile(p.MainConfigPath, maxWebServerConfigBytes)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return "", err
			}
		}
	}
	value, err := json.Marshal(struct {
		Site       models.Website
		Settings   WebsiteSettings
		Record     *models.WebsiteSetting
		Config     string
		MainConfig []byte
	}{Site: *site, Settings: settings, Record: record, Config: config, MainConfig: mainConfig})
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(value)
	return hex.EncodeToString(digest[:]), nil
}

// PreviewWebsiteUpdate renders a candidate website model without changing
// the database, filesystem, firewall, or Nginx service.
func (service *Service) PreviewWebsiteUpdate(param *models.Website) (WebsiteRuntimePreview, error) {
	if err := service.validate(); err != nil {
		return WebsiteRuntimePreview{}, err
	}
	if param == nil || param.ID <= 0 {
		return WebsiteRuntimePreview{}, ErrWebsiteIDRequired
	}
	if err := validateWebsiteRootInput(service.WebRoot, param.RootDir, param.Dir, true); err != nil {
		return WebsiteRuntimePreview{}, err
	}
	var existing models.Website
	if err := service.DB.First(&existing, "id = ?", param.ID).Error; err != nil {
		return WebsiteRuntimePreview{}, err
	}
	if err := protectLegacyTemplate(&existing); err != nil {
		return WebsiteRuntimePreview{}, err
	}
	if err := service.ensureWebsiteOwnerActive(&existing); err != nil {
		return WebsiteRuntimePreview{}, err
	}
	ownerEngine, err := normalizeWebsiteEngine(existing.Engine)
	if err != nil {
		return WebsiteRuntimePreview{}, err
	}
	if strings.TrimSpace(param.Engine) != "" {
		requestedEngine, normalizeErr := normalizeWebsiteEngine(param.Engine)
		if normalizeErr != nil {
			return WebsiteRuntimePreview{}, wrapWebsiteParameterError(normalizeErr)
		}
		if requestedEngine != ownerEngine {
			return WebsiteRuntimePreview{}, fmt.Errorf(
				"%w: 网站 %s 的 Engine 已固定为 %s，不能修改为 %s",
				ErrWebsiteEngineImmutable,
				existing.Name,
				websiteEngineDisplayName(ownerEngine),
				websiteEngineDisplayName(requestedEngine),
			)
		}
	}
	param.Engine = ownerEngine
	if param.ListenPort == 0 {
		param.ListenPort = existing.ListenPort
	}
	_, settings, err := service.loadSettings(existing.ID)
	if err != nil {
		return WebsiteRuntimePreview{}, err
	}
	previousTLS, err := service.activeTLSOptions(existing.ID, existing.Domain)
	if err != nil {
		return WebsiteRuntimePreview{}, err
	}
	previous, err := prepareWebsiteWithTLSAndSettings(&existing, service.WebRoot, service.LogRoot, service.challengeRoot(), previousTLS, settings)
	if err != nil {
		return WebsiteRuntimePreview{}, err
	}
	prepared, err := prepareWebsiteWithTLSAndSettings(param, service.WebRoot, service.LogRoot, service.challengeRoot(), TLSOptions{}, settings)
	if err != nil {
		return WebsiteRuntimePreview{}, wrapWebsiteParameterError(err)
	}
	prepared.model.ID = existing.ID
	prepared.model.CreateTime = existing.CreateTime
	prepared.model.Enabled = existing.Enabled
	prepared.model.DisabledReason = existing.DisabledReason
	if err := normalizeWebsiteExpiration(&prepared.model, nowForWebsitePreview()); err != nil {
		return WebsiteRuntimePreview{}, err
	}
	tlsOptions, err := service.activeTLSOptions(existing.ID, prepared.model.Domain)
	if err != nil {
		return WebsiteRuntimePreview{}, err
	}
	if tlsOptions.Enabled {
		prepared, err = prepareWebsiteWithTLSAndSettings(param, service.WebRoot, service.LogRoot, service.challengeRoot(), tlsOptions, settings)
		if err != nil {
			return WebsiteRuntimePreview{}, wrapWebsiteParameterError(err)
		}
		prepared.model.ID = existing.ID
		prepared.model.CreateTime = existing.CreateTime
		prepared.model.Enabled = existing.Enabled
		prepared.model.DisabledReason = existing.DisabledReason
	}
	var duplicate int64
	if err := service.DB.Model(&models.Website{}).
		Where("id <> ? AND (name = ? OR domain = ?)", existing.ID, prepared.model.Name, prepared.model.Domain).
		Count(&duplicate).Error; err != nil {
		return WebsiteRuntimePreview{}, err
	}
	if duplicate > 0 {
		return WebsiteRuntimePreview{}, fmt.Errorf("%w: 网站 %s 已存在", ErrWebsiteConflict, prepared.model.Name)
	}
	oldPath, err := service.ConfigFile(&existing)
	if err != nil {
		return WebsiteRuntimePreview{}, err
	}
	newPath, err := service.ConfigFile(&prepared.model)
	if err != nil {
		return WebsiteRuntimePreview{}, err
	}
	before := ""
	if data, readErr := readBoundedFile(oldPath, maxWebServerConfigBytes); readErr == nil {
		before = string(data)
	} else if !errors.Is(readErr, os.ErrNotExist) {
		return WebsiteRuntimePreview{}, readErr
	}
	after := prepared.config
	if existing.Enabled {
		if before != "" {
			after = mergeWebsiteSettingsConfig(previous.config, prepared.config, before)
		}
	} else {
		after = ""
	}
	if existing.Enabled {
		if err := service.validateRuntimeCandidate(&prepared.model, newPath, after); err != nil {
			return WebsiteRuntimePreview{}, err
		}
	}
	version, err := service.RuntimeRevision(existing.ID)
	if err != nil {
		return WebsiteRuntimePreview{}, err
	}
	return service.withManagedLayoutPreview(WebsiteRuntimePreview{
		Website: existing, BeforePath: oldPath, AfterPath: newPath,
		AccessLogPath: websiteAccessLogPath(service.LogRoot, prepared.model),
		BeforeContent: before, AfterContent: after, CurrentVersion: version, Reload: existing.Enabled,
	})
}

// PreviewSettingsUpdate renders structured settings, including rewrite rules,
// using the same merge behavior as UpdateSettings.
func (service *Service) PreviewSettingsUpdate(id int64, settings WebsiteSettings) (WebsiteRuntimePreview, error) {
	if err := service.validate(); err != nil {
		return WebsiteRuntimePreview{}, err
	}
	site, err := service.Get(id)
	if err != nil {
		return WebsiteRuntimePreview{}, err
	}
	if err := validateWebsiteRunningDirectory(site, settings); err != nil {
		return WebsiteRuntimePreview{}, err
	}
	if err := protectLegacyTemplate(site); err != nil {
		return WebsiteRuntimePreview{}, err
	}
	if err := service.ensureWebsiteOwnerActive(site); err != nil {
		return WebsiteRuntimePreview{}, err
	}
	_, previousRecord, err := service.loadSettings(id)
	if err != nil {
		return WebsiteRuntimePreview{}, err
	}
	settings.UpdatedAt = nowForWebsitePreview()
	record, err := settings.toModel(id)
	if err != nil {
		return WebsiteRuntimePreview{}, err
	}
	tlsOptions, err := service.activeTLSOptions(site.ID, site.Domain)
	if err != nil {
		return WebsiteRuntimePreview{}, err
	}
	previous, err := prepareWebsiteWithTLSAndSettings(site, service.WebRoot, service.LogRoot, service.challengeRoot(), tlsOptions, previousRecord)
	if err != nil {
		return WebsiteRuntimePreview{}, err
	}
	prepared, err := prepareWebsiteWithTLSAndSettings(site, service.WebRoot, service.LogRoot, service.challengeRoot(), tlsOptions, record)
	if err != nil {
		return WebsiteRuntimePreview{}, err
	}
	path, err := service.ConfigFile(site)
	if err != nil {
		return WebsiteRuntimePreview{}, err
	}
	before := ""
	if data, readErr := readBoundedFile(path, maxWebServerConfigBytes); readErr == nil {
		before = string(data)
	} else if !errors.Is(readErr, os.ErrNotExist) && site.Enabled {
		return WebsiteRuntimePreview{}, readErr
	}
	after := prepared.config
	if site.Enabled && before != "" {
		after, err = mergeStructuredWebsiteSettings(prepared.model.Engine, previous.config, prepared.config, before)
		if err != nil {
			return WebsiteRuntimePreview{}, err
		}
	}
	if site.Enabled {
		if err := service.validateRuntimeCandidate(site, path, after); err != nil {
			return WebsiteRuntimePreview{}, err
		}
	}
	version, err := service.RuntimeRevision(site.ID)
	if err != nil {
		return WebsiteRuntimePreview{}, err
	}
	return service.withManagedLayoutPreview(WebsiteRuntimePreview{
		Website: *site, BeforePath: path, AfterPath: path,
		AccessLogPath: websiteAccessLogPath(service.LogRoot, *site),
		BeforeContent: before, AfterContent: after, CurrentVersion: version, Reload: site.Enabled,
	})
}

// PreviewManagedConfig validates a site-level raw configuration candidate
// without writing it or reloading the service.
func (service *Service) PreviewManagedConfig(ctx context.Context, id int64, content, revision string) (WebsiteRuntimePreview, error) {
	site, err := service.Get(id)
	if err != nil {
		return WebsiteRuntimePreview{}, err
	}
	if err := service.ensureWebsiteOwnerActive(site); err != nil {
		return WebsiteRuntimePreview{}, err
	}
	manager, err := service.managedConfigManagerForSite(site)
	if err != nil {
		return WebsiteRuntimePreview{}, err
	}
	relative, err := service.managedConfigRelativePath(manager, site)
	if err != nil {
		return WebsiteRuntimePreview{}, err
	}
	current, err := manager.Read(relative)
	if err != nil {
		return WebsiteRuntimePreview{}, err
	}
	if !strings.EqualFold(current.Revision, strings.TrimSpace(revision)) {
		return WebsiteRuntimePreview{}, fmt.Errorf("%w: configuration changed after it was opened", ErrWebServerConfigConflict)
	}
	validationManager, err := service.managedConfigManager()
	if err != nil {
		return WebsiteRuntimePreview{}, err
	}
	if site.Origin == legacyoneinstack.Origin {
		validationManager = manager
	}
	configPath, err := service.ConfigFile(site)
	if err != nil {
		return WebsiteRuntimePreview{}, err
	}
	configRoot, validationRelative, err := service.websiteConfigValidationTarget(site, configPath)
	if err != nil {
		return WebsiteRuntimePreview{}, err
	}
	if err := validationManager.ValidateContentAtRoot(ctx, configRoot, validationRelative, content); err != nil {
		return WebsiteRuntimePreview{}, fmt.Errorf("%w: %w", ErrWebServerConfigValidate, err)
	}
	version, err := service.RuntimeRevision(id)
	if err != nil {
		return WebsiteRuntimePreview{}, err
	}
	return WebsiteRuntimePreview{
		Website: *site, BeforePath: current.Path, AfterPath: current.Path,
		BeforeContent: current.Content, AfterContent: content,
		CurrentVersion: version, Reload: site.Enabled,
	}, nil
}

// PreviewToggle describes the virtual-host file change caused by enabling or
// disabling a website. Website data and content are never removed by this
// operation.
func (service *Service) PreviewToggle(id int64, enabled bool) (WebsiteRuntimePreview, error) {
	if err := service.validate(); err != nil {
		return WebsiteRuntimePreview{}, err
	}
	site, err := service.Get(id)
	if err != nil {
		return WebsiteRuntimePreview{}, err
	}
	if err := service.ensureWebsiteOwnerActive(site); err != nil {
		return WebsiteRuntimePreview{}, err
	}
	path, err := service.ConfigFile(site)
	if err != nil {
		return WebsiteRuntimePreview{}, err
	}
	before := ""
	if data, readErr := readBoundedFile(path, maxWebServerConfigBytes); readErr == nil {
		before = string(data)
	} else if !errors.Is(readErr, os.ErrNotExist) {
		return WebsiteRuntimePreview{}, readErr
	}
	after := ""
	if site.Origin == legacyoneinstack.Origin {
		after, err = legacyToggleConfig(site, enabled)
		if err != nil {
			return WebsiteRuntimePreview{}, err
		}
		if enabled {
			if err := service.validateRuntimeCandidate(site, path, after); err != nil {
				return WebsiteRuntimePreview{}, err
			}
		}
	} else if enabled {
		_, record, loadErr := service.loadSettings(id)
		if loadErr != nil {
			return WebsiteRuntimePreview{}, loadErr
		}
		tlsOptions, tlsErr := service.activeTLSOptions(site.ID, site.Domain)
		if tlsErr != nil {
			return WebsiteRuntimePreview{}, tlsErr
		}
		prepared, prepareErr := prepareWebsiteWithTLSAndSettings(site, service.WebRoot, service.LogRoot, service.challengeRoot(), tlsOptions, record)
		if prepareErr != nil {
			return WebsiteRuntimePreview{}, wrapWebsiteParameterError(prepareErr)
		}
		after = prepared.config
		if err := service.validateRuntimeCandidate(site, path, after); err != nil {
			return WebsiteRuntimePreview{}, err
		}
	}
	version, err := service.RuntimeRevision(id)
	if err != nil {
		return WebsiteRuntimePreview{}, err
	}
	return service.withManagedLayoutPreview(WebsiteRuntimePreview{
		Website: *site, BeforePath: path, AfterPath: path,
		AccessLogPath: func() string {
			if enabled {
				return websiteAccessLogPath(service.LogRoot, *site)
			}
			return ""
		}(),
		BeforeContent: before, AfterContent: after, CurrentVersion: version, Reload: site.Enabled != enabled,
	})
}

func (service *Service) validateRuntimeCandidate(site *models.Website, path, content string) error {
	manager, err := service.managedConfigManager()
	if site != nil && site.Origin == legacyoneinstack.Origin {
		manager, err = service.managedConfigManagerForSite(site)
	}
	if err != nil {
		return err
	}
	configRoot, relative, err := service.websiteConfigValidationTarget(site, path)
	if err != nil || relative == "." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return errors.New("网站候选配置不属于当前 Web 服务器配置目录")
	}
	if err := manager.ValidateContentAtRoot(context.Background(), configRoot, filepath.ToSlash(relative), content); err != nil {
		return fmt.Errorf("%w: %w", ErrWebServerConfigValidate, err)
	}
	return nil
}

func (service *Service) websiteConfigValidationTarget(site *models.Website, configPath string) (string, string, error) {
	if site == nil {
		return "", "", errors.New("website is required")
	}
	configRoot, err := service.websiteConfigRoot(site)
	if err != nil {
		return "", "", err
	}
	configPath = filepath.Clean(strings.TrimSpace(configPath))
	if configPath == "." || !filepath.IsAbs(configPath) {
		return "", "", errors.New("website configuration path is invalid")
	}
	relative, err := filepath.Rel(configRoot, configPath)
	if err != nil || relative == "." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return "", "", errors.New("website configuration is outside its managed vhost root")
	}
	return configRoot, filepath.ToSlash(relative), nil
}

func nowForWebsitePreview() (t time.Time) {
	return time.Now()
}
