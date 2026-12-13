package scriptregistry

import (
	"bytes"
	"fmt"
	"io"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

var (
	componentIDPattern = regexp.MustCompile(`^[a-z][a-z0-9-]{1,63}$`)
	versionPattern     = regexp.MustCompile(`^v?[0-9]+(?:\.[0-9]+){1,2}(?:[-+][0-9A-Za-z.-]+)?$`)
	// "system" is the Fail2ban distribution-package mode: it has no pinned
	// upstream release but still carries a source record per architecture.
	softwareVersionPattern     = regexp.MustCompile(`^(?:system|v?[0-9]+(?:\.[0-9]+){1,3}(?:[-+][0-9A-Za-z.-]+)?)$`)
	minioReleasePattern        = regexp.MustCompile(`^RELEASE\.[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}-[0-9]{2}-[0-9]{2}Z$`)
	softwareVersionLinePattern = regexp.MustCompile(`^v?[0-9]+(?:\.[0-9]+)*\.x$`)
	parameterPattern           = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]{1,63}$`)
	environmentPattern         = regexp.MustCompile(`^[A-Z][A-Z0-9_]{1,63}$`)
	configurationKeyPattern    = regexp.MustCompile(`^[a-z][A-Za-z0-9-]{0,63}$`)
	runtimeGroupPattern        = regexp.MustCompile(`^[a-z][a-z0-9-]{1,63}$`)
	serviceNamePattern         = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.@-]{0,127}$`)
	packageNamePattern         = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9+._:-]{0,127}$`)
	buildIDPattern             = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
)

// IsServerOwnedInstallParameterName reports whether an installation parameter
// is controlled by Panel and must never be accepted from or exposed to clients.
func IsServerOwnedInstallParameterName(value string) bool {
	compact := strings.NewReplacer("-", "", "_", "", ".", "", " ", "").Replace(strings.ToLower(strings.TrimSpace(value)))
	switch compact {
	case "oneinstacknginxmigration", "migrateexistingnginx", "installmode", "oneinstackinstallmode",
		"offlinepackageid", "oneinstackofflinepackageid",
		"offlinepackagepath", "oneinstackofflinepackagepath",
		"componentstate", "componentstatedir", "oneinstackcomponentstate",
		"bundleid", "oneinstackbundleid", "oneinstackofflinebundleid",
		"bundledigest", "oneinstackbundledigest", "oneinstackofflinebundledigest":
		return true
	default:
		return false
	}
}

type Manifest struct {
	SchemaVersion int           `json:"schemaVersion" yaml:"schemaVersion"`
	Component     Component     `json:"component" yaml:"component"`
	Compatibility Compatibility `json:"compatibility" yaml:"compatibility"`
	Dependencies  Dependencies  `json:"dependencies,omitempty" yaml:"dependencies,omitempty"`
	Conflicts     []string      `json:"conflicts,omitempty" yaml:"conflicts,omitempty"`
	RuntimeGroup  string        `json:"runtimeGroup,omitempty" yaml:"runtimeGroup,omitempty"`
	ServiceName   string        `json:"serviceName,omitempty" yaml:"serviceName,omitempty"`
	Actions       Actions       `json:"actions" yaml:"actions"`
	Parameters    []Parameter   `json:"parameters,omitempty" yaml:"parameters,omitempty"`
	Configuration Configuration `json:"configuration,omitempty" yaml:"configuration,omitempty"`
	// Preview remains optional for compatibility with historical signed
	// manifests. When present it is the strict lifecycle-preview allowlist.
	Preview *Preview `json:"preview,omitempty" yaml:"preview,omitempty"`
	// Sources is optional for compatibility with historical signed manifests.
	Sources  *Sources `json:"sources,omitempty" yaml:"sources,omitempty"`
	Timeouts Timeouts `json:"timeouts" yaml:"timeouts"`
}

type Component struct {
	ID                 string   `json:"id" yaml:"id"`
	Name               string   `json:"name" yaml:"name"`
	Version            string   `json:"version" yaml:"version"`
	SoftwareVersions   []string `json:"softwareVersions" yaml:"softwareVersions"`
	Channel            string   `json:"channel" yaml:"channel"`
	AllowCustomVersion bool     `json:"allowCustomVersion,omitempty" yaml:"allowCustomVersion,omitempty"`
	Description        string   `json:"description,omitempty" yaml:"description,omitempty"`
}

type Compatibility struct {
	Panel         string   `json:"panel,omitempty" yaml:"panel,omitempty"`
	Systems       []System `json:"systems" yaml:"systems"`
	Architectures []string `json:"architectures" yaml:"architectures"`
}

type System struct {
	ID       string   `json:"id" yaml:"id"`
	Versions []string `json:"versions" yaml:"versions"`
}

type Dependencies struct {
	Components []ComponentDependency `json:"components,omitempty" yaml:"components,omitempty"`
	Packages   map[string][]string   `json:"packages,omitempty" yaml:"packages,omitempty"`
}

type ComponentDependency struct {
	ID         string `json:"id" yaml:"id"`
	Constraint string `json:"constraint,omitempty" yaml:"constraint,omitempty"`
	Optional   bool   `json:"optional,omitempty" yaml:"optional,omitempty"`
}

type Actions struct {
	Precheck      string `json:"precheck" yaml:"precheck"`
	Install       string `json:"install" yaml:"install"`
	Configure     string `json:"configure,omitempty" yaml:"configure,omitempty"`
	Verify        string `json:"verify" yaml:"verify"`
	Upgrade       string `json:"upgrade,omitempty" yaml:"upgrade,omitempty"`
	Rollback      string `json:"rollback,omitempty" yaml:"rollback,omitempty"`
	Uninstall     string `json:"uninstall" yaml:"uninstall"`
	Status        string `json:"status,omitempty" yaml:"status,omitempty"`
	Start         string `json:"start,omitempty" yaml:"start,omitempty"`
	Stop          string `json:"stop,omitempty" yaml:"stop,omitempty"`
	Restart       string `json:"restart,omitempty" yaml:"restart,omitempty"`
	Reload        string `json:"reload,omitempty" yaml:"reload,omitempty"`
	ConfigGet     string `json:"configGet,omitempty" yaml:"configGet,omitempty"`
	ConfigApply   string `json:"configApply,omitempty" yaml:"configApply,omitempty"`
	CredentialGet string `json:"credentialGet,omitempty" yaml:"credentialGet,omitempty"`
}

type Parameter struct {
	Name             string `json:"name" yaml:"name"`
	Env              string `json:"env,omitempty" yaml:"env,omitempty"`
	Type             string `json:"type" yaml:"type"`
	Required         bool   `json:"required,omitempty" yaml:"required,omitempty"`
	Secret           bool   `json:"secret,omitempty" yaml:"secret,omitempty"`
	Purge            bool   `json:"purge,omitempty" yaml:"purge,omitempty"`
	HideAfterInstall bool   `json:"hideAfterInstall,omitempty" yaml:"hideAfterInstall,omitempty"`
	Default          string `json:"default,omitempty" yaml:"default,omitempty"`
	Description      string `json:"description,omitempty" yaml:"description,omitempty"`
}

type Configuration struct {
	ApplyMode string               `json:"applyMode,omitempty" yaml:"applyMode,omitempty"`
	Fields    []ConfigurationField `json:"fields,omitempty" yaml:"fields,omitempty"`
}

type ConfigurationField struct {
	Key         string   `json:"key" yaml:"key"`
	Label       string   `json:"label" yaml:"label"`
	Type        string   `json:"type" yaml:"type"`
	Env         string   `json:"env" yaml:"env"`
	Default     string   `json:"default,omitempty" yaml:"default,omitempty"`
	Unit        string   `json:"unit,omitempty" yaml:"unit,omitempty"`
	Description string   `json:"description,omitempty" yaml:"description,omitempty"`
	Min         *int     `json:"min,omitempty" yaml:"min,omitempty"`
	Max         *int     `json:"max,omitempty" yaml:"max,omitempty"`
	Options     []string `json:"options,omitempty" yaml:"options,omitempty"`
	AllowEmpty  bool     `json:"allowEmpty,omitempty" yaml:"allowEmpty,omitempty"`
}

type Preview struct {
	Services []PreviewService             `json:"services,omitempty" yaml:"services,omitempty"`
	Packages map[string]PreviewPackageSet `json:"packages,omitempty" yaml:"packages,omitempty"`
	Paths    []PreviewPath                `json:"paths,omitempty" yaml:"paths,omitempty"`
	Rollback map[string]PreviewRollback   `json:"rollback,omitempty" yaml:"rollback,omitempty"`
}

type PreviewService struct {
	Name    string   `json:"name" yaml:"name"`
	Actions []string `json:"actions" yaml:"actions"`
}

type PreviewPackageSet struct {
	Names                 []string `json:"names,omitempty" yaml:"names,omitempty"`
	InstalledAlternatives []string `json:"installedAlternatives,omitempty" yaml:"installedAlternatives,omitempty"`
	SoftwareVersions      []string `json:"softwareVersions,omitempty" yaml:"softwareVersions,omitempty"`
}

type PreviewPath struct {
	Parameter        string   `json:"parameter,omitempty" yaml:"parameter,omitempty"`
	Path             string   `json:"path,omitempty" yaml:"path,omitempty"`
	Role             string   `json:"role" yaml:"role"`
	PreserveAction   string   `json:"preserveAction" yaml:"preserveAction"`
	DeleteAction     string   `json:"deleteAction" yaml:"deleteAction"`
	SoftwareVersions []string `json:"softwareVersions,omitempty" yaml:"softwareVersions,omitempty"`
}

type PreviewRollback struct {
	Supported     bool     `json:"supported" yaml:"supported"`
	Strategy      string   `json:"strategy" yaml:"strategy"`
	Summary       string   `json:"summary,omitempty" yaml:"summary,omitempty"`
	Unrecoverable []string `json:"unrecoverable,omitempty" yaml:"unrecoverable,omitempty"`
}

type Sources struct {
	Releases []SourceRelease `json:"releases,omitempty" yaml:"releases,omitempty"`
}

type SourceRelease struct {
	SoftwareVersion      string   `json:"softwareVersion" yaml:"softwareVersion"`
	Architecture         string   `json:"architecture" yaml:"architecture"`
	Runtime              string   `json:"runtime,omitempty" yaml:"runtime,omitempty"`
	Systems              []System `json:"systems,omitempty" yaml:"systems,omitempty"`
	BuildID              string   `json:"buildId,omitempty" yaml:"buildId,omitempty"`
	URL                  string   `json:"url" yaml:"url"`
	SignatureURL         string   `json:"signatureUrl" yaml:"signatureUrl"`
	SHA256               string   `json:"sha256" yaml:"sha256"`
	PublisherFingerprint string   `json:"publisherFingerprint" yaml:"publisherFingerprint"`
}

type Timeouts struct {
	Precheck      int `json:"precheck" yaml:"precheck"`
	Install       int `json:"install" yaml:"install"`
	Configure     int `json:"configure,omitempty" yaml:"configure,omitempty"`
	Verify        int `json:"verify" yaml:"verify"`
	Upgrade       int `json:"upgrade,omitempty" yaml:"upgrade,omitempty"`
	Rollback      int `json:"rollback" yaml:"rollback"`
	Uninstall     int `json:"uninstall" yaml:"uninstall"`
	Status        int `json:"status,omitempty" yaml:"status,omitempty"`
	Start         int `json:"start,omitempty" yaml:"start,omitempty"`
	Stop          int `json:"stop,omitempty" yaml:"stop,omitempty"`
	Restart       int `json:"restart,omitempty" yaml:"restart,omitempty"`
	Reload        int `json:"reload,omitempty" yaml:"reload,omitempty"`
	ConfigGet     int `json:"configGet,omitempty" yaml:"configGet,omitempty"`
	ConfigApply   int `json:"configApply,omitempty" yaml:"configApply,omitempty"`
	CredentialGet int `json:"credentialGet,omitempty" yaml:"credentialGet,omitempty"`
}

type Host struct {
	PanelVersion  string `json:"panelVersion"`
	SystemID      string `json:"systemId"`
	SystemVersion string `json:"systemVersion"`
	Architecture  string `json:"architecture"`
	GlibcVersion  string `json:"glibcVersion,omitempty"`
}

type ResolveRequest struct {
	Version         string `json:"version,omitempty"`
	Component       string `json:"component"`
	SoftwareVersion string `json:"softwareVersion,omitempty"`
	Channel         string `json:"channel"`
	Host            Host   `json:"host"`
}

type Metadata struct {
	Manifest             Manifest   `json:"manifest"`
	SHA256               string     `json:"sha256"`
	Signature            string     `json:"signature"`
	KeyID                string     `json:"keyId"`
	Size                 int64      `json:"size"`
	DownloadURL          string     `json:"downloadUrl"`
	PublisherFingerprint string     `json:"publisherFingerprint,omitempty"`
	TargetOS             string     `json:"targetOS,omitempty"`
	TargetOSVersion      string     `json:"targetOSVersion,omitempty"`
	TargetArch           string     `json:"targetArch,omitempty"`
	ReleaseRevision      string     `json:"releaseRevision,omitempty"`
	PublishedAt          *time.Time `json:"publishedAt,omitempty"`
}

type APIError struct {
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

type Package struct {
	Manifest Manifest
	Root     string
	Source   string
	Metadata Metadata
}

// PackagePin is the immutable package identity captured during preview and
// carried through the encrypted operation-preview payload.
type PackagePin struct {
	Component            string `json:"component"`
	SoftwareVersion      string `json:"softwareVersion"`
	Channel              string `json:"channel"`
	ResolvedVersion      string `json:"resolvedVersion"`
	PackageSource        string `json:"packageSource"`
	PackageURL           string `json:"packageURL,omitempty"`
	PackageSHA256        string `json:"packageSHA256"`
	Signature            string `json:"signature,omitempty"`
	KeyID                string `json:"keyId,omitempty"`
	PublisherFingerprint string `json:"publisherFingerprint,omitempty"`
	TargetOS             string `json:"targetOS,omitempty"`
	TargetOSVersion      string `json:"targetOSVersion,omitempty"`
	TargetArch           string `json:"targetArch,omitempty"`
	ReleaseRevision      string `json:"releaseRevision,omitempty"`
}

func parseManifest(contents []byte) (Manifest, error) {
	var result Manifest
	decoder := yaml.NewDecoder(bytes.NewReader(contents))
	decoder.KnownFields(true)
	if err := decoder.Decode(&result); err != nil {
		return Manifest{}, fmt.Errorf("decode manifest: %w", err)
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			return Manifest{}, fmt.Errorf("decode manifest: multiple YAML documents are not allowed")
		}
		return Manifest{}, fmt.Errorf("decode manifest: %w", err)
	}
	if err := result.validate(); err != nil {
		return Manifest{}, err
	}
	return result, nil
}

func (m Manifest) validate() error {
	if m.SchemaVersion != 1 {
		return fmt.Errorf("unsupported manifest schemaVersion %d", m.SchemaVersion)
	}
	if !componentIDPattern.MatchString(m.Component.ID) {
		return fmt.Errorf("invalid component id %q", m.Component.ID)
	}
	if !versionPattern.MatchString(m.Component.Version) {
		return fmt.Errorf("invalid component package version %q", m.Component.Version)
	}
	if len(m.Component.SoftwareVersions) == 0 {
		return fmt.Errorf("component softwareVersions is required")
	}
	for _, supported := range m.Component.SoftwareVersions {
		supported = strings.TrimSpace(supported)
		if m.Component.ID == "minio" && !minioReleasePattern.MatchString(supported) {
			return fmt.Errorf("MinIO requires an exact RELEASE timestamp version, got %q", supported)
		}
		if supported == "" {
			return fmt.Errorf("component contains an empty software version")
		}
	}
	switch m.Component.Channel {
	case "stable", "beta", "development":
	default:
		return fmt.Errorf("invalid component channel %q", m.Component.Channel)
	}
	for name, action := range m.actionMap() {
		if action == "" {
			if name == "precheck" || name == "install" || name == "verify" || name == "uninstall" {
				return fmt.Errorf("required action %s is missing", name)
			}
			continue
		}
		if action == "." || path.IsAbs(action) || path.Clean(action) != action ||
			strings.HasPrefix(action, "../") || strings.Contains(action, "\\") {
			return fmt.Errorf("invalid %s action path", name)
		}
	}
	serviceActions := map[string]string{
		"status":  m.Actions.Status,
		"start":   m.Actions.Start,
		"stop":    m.Actions.Stop,
		"restart": m.Actions.Restart,
	}
	serviceActionCount := 0
	for _, action := range serviceActions {
		if action != "" {
			serviceActionCount++
		}
	}
	if (serviceActionCount != 0 && serviceActionCount != len(serviceActions)) ||
		(m.Actions.Reload != "" && serviceActionCount != len(serviceActions)) {
		return fmt.Errorf("service actions status, start, stop, and restart must be declared together")
	}
	if m.RuntimeGroup != "" && !runtimeGroupPattern.MatchString(m.RuntimeGroup) {
		return fmt.Errorf("invalid runtime group %q", m.RuntimeGroup)
	}
	if m.ServiceName != "" && !serviceNamePattern.MatchString(m.ServiceName) {
		return fmt.Errorf("invalid service name %q", m.ServiceName)
	}
	if m.ServiceName != "" && serviceActionCount == 0 {
		return fmt.Errorf("service name requires service actions")
	}
	if m.RuntimeGroup != "" && m.ServiceName == "" {
		return fmt.Errorf("runtime group requires a service name")
	}
	if (m.Actions.ConfigGet == "") != (m.Actions.ConfigApply == "") {
		return fmt.Errorf("configGet and configApply actions must be declared together")
	}
	for name, timeout := range map[string]int{
		"status":        m.Timeouts.Status,
		"start":         m.Timeouts.Start,
		"stop":          m.Timeouts.Stop,
		"restart":       m.Timeouts.Restart,
		"reload":        m.Timeouts.Reload,
		"configGet":     m.Timeouts.ConfigGet,
		"configApply":   m.Timeouts.ConfigApply,
		"credentialGet": m.Timeouts.CredentialGet,
	} {
		action := m.actionMap()[name]
		if action == "" {
			continue
		}
		if timeout < 1 || timeout > 3600 {
			return fmt.Errorf("%s timeout must be between 1 and 3600 seconds", name)
		}
	}
	for _, parameter := range m.Parameters {
		if !parameterPattern.MatchString(parameter.Name) {
			return fmt.Errorf("invalid parameter name %q", parameter.Name)
		}
		switch parameter.Name {
		case "PATH", "LD_PRELOAD", "LD_LIBRARY_PATH", "BASH_ENV", "ENV", "SHELLOPTS", "IFS", "CDPATH",
			"path", "ld-preload", "ld-library-path", "bash-env", "env", "shellopts", "ifs", "cdpath":
			return fmt.Errorf("parameter name %s is reserved", parameter.Name)
		}
		if parameter.Env != "" && !environmentPattern.MatchString(parameter.Env) {
			return fmt.Errorf("invalid parameter environment name %q", parameter.Env)
		}
		switch parameter.Type {
		case "string", "integer", "boolean", "port", "password", "path":
		default:
			return fmt.Errorf("invalid parameter type %q", parameter.Type)
		}
		if parameter.Secret && parameter.Default != "" {
			return fmt.Errorf("secret parameter %s cannot have a default", parameter.Name)
		}
		if parameter.Purge && parameter.Type != "path" {
			return fmt.Errorf("purge parameter %s must use path type", parameter.Name)
		}
		if parameter.Purge && IsServerOwnedInstallParameterName(parameter.Name) {
			return fmt.Errorf("server-owned parameter %s cannot be a purge path", parameter.Name)
		}
	}
	if len(m.Configuration.Fields) > 0 {
		if m.Actions.ConfigGet == "" || m.Actions.ConfigApply == "" {
			return fmt.Errorf("configuration fields require configGet and configApply actions")
		}
		switch m.Configuration.ApplyMode {
		case "reload", "restart":
		default:
			return fmt.Errorf("invalid configuration apply mode %q", m.Configuration.ApplyMode)
		}
		seen := make(map[string]struct{}, len(m.Configuration.Fields))
		for _, field := range m.Configuration.Fields {
			if !configurationKeyPattern.MatchString(field.Key) || strings.TrimSpace(field.Label) == "" {
				return fmt.Errorf("invalid configuration field %q", field.Key)
			}
			if _, exists := seen[field.Key]; exists {
				return fmt.Errorf("duplicate configuration field %q", field.Key)
			}
			seen[field.Key] = struct{}{}
			if field.Env != "" && !environmentPattern.MatchString(field.Env) {
				return fmt.Errorf("invalid configuration environment parameter %q", field.Env)
			}
			switch field.Type {
			case "string", "integer", "boolean", "select", "port", "path", "worker_processes", "json":
			default:
				return fmt.Errorf("invalid configuration field type %q", field.Type)
			}
			if field.Min != nil && field.Max != nil && *field.Min > *field.Max {
				return fmt.Errorf("configuration field %s has an invalid range", field.Key)
			}
			if field.AllowEmpty && field.Type != "string" {
				return fmt.Errorf("configuration field %s can allow empty values only for string type", field.Key)
			}
		}
	}
	if err := m.validatePreview(); err != nil {
		return err
	}
	if m.Sources != nil {
		seenSources := make(map[string][]SourceRelease, len(m.Sources.Releases))
		for _, source := range m.Sources.Releases {
			if !softwareVersionPattern.MatchString(source.SoftwareVersion) {
				return fmt.Errorf("invalid source software version %q", source.SoftwareVersion)
			}
			if !m.supportsSoftwareVersion(source.SoftwareVersion) {
				return fmt.Errorf("source software version %s is not declared by the component", source.SoftwareVersion)
			}
			switch source.Architecture {
			case "amd64", "arm64":
			default:
				return fmt.Errorf("unsupported source architecture %q", source.Architecture)
			}
			// buildId is optional for historical and fixed-digest-only source
			// releases. When present, it must still use the canonical format.
			if source.BuildID != "" && !buildIDPattern.MatchString(source.BuildID) {
				return fmt.Errorf("invalid source buildId for %s %s", source.SoftwareVersion, source.Architecture)
			}
			key := source.SoftwareVersion + "\x00" + source.Architecture + "\x00" + source.Runtime
			for _, existing := range seenSources[key] {
				if sourceSystemSelectorsOverlap(existing.Systems, source.Systems) {
					return fmt.Errorf("duplicate source for %s %s: system selectors overlap", source.SoftwareVersion, source.Architecture)
				}
			}
			seenSources[key] = append(seenSources[key], source)
			if !strings.HasPrefix(source.URL, "https://") {
				return fmt.Errorf("source URL must use HTTPS")
			}
			// Historical manifests and fixed-digest-only releases may omit a
			// detached signature. When a signature is supplied, keep the same
			// HTTPS and publisher-fingerprint guarantees as Center.
			if source.SignatureURL != "" && !strings.HasPrefix(source.SignatureURL, "https://") {
				return fmt.Errorf("source signatureUrl must use HTTPS")
			}
			if !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(source.SHA256) {
				return fmt.Errorf("source SHA-256 for %s %s is invalid", source.SoftwareVersion, source.Architecture)
			}
			if source.SignatureURL != "" && !regexp.MustCompile(`^[A-Fa-f0-9]{16,64}$`).MatchString(source.PublisherFingerprint) {
				return fmt.Errorf("source publisher fingerprint for %s %s is invalid", source.SoftwareVersion, source.Architecture)
			}
			if source.Runtime != "" && !regexp.MustCompile(`^[a-z][a-z0-9.+_-]{0,31}$`).MatchString(source.Runtime) {
				return fmt.Errorf("invalid source runtime %q", source.Runtime)
			}
			for _, system := range source.Systems {
				if !componentIDPattern.MatchString(system.ID) || len(system.Versions) == 0 {
					return fmt.Errorf("invalid source system %q", system.ID)
				}
			}
		}
	}
	return nil
}

func (m Manifest) validatePreview() error {
	if m.Preview == nil {
		return nil
	}
	declaredParameters := make(map[string]Parameter, len(m.Parameters))
	for _, parameter := range m.Parameters {
		declaredParameters[parameter.Name] = parameter
	}
	validAction := func(action string) bool {
		if action == "uninstall" {
			return m.Actions.Uninstall != ""
		}
		path, ok := m.actionMap()[action]
		return ok && path != ""
	}
	for _, service := range m.Preview.Services {
		if !serviceNamePattern.MatchString(service.Name) || len(service.Actions) == 0 {
			return fmt.Errorf("preview service %q is invalid", service.Name)
		}
		seen := make(map[string]struct{}, len(service.Actions))
		for _, action := range service.Actions {
			if !validAction(action) {
				return fmt.Errorf("preview service %s declares unsupported action %q", service.Name, action)
			}
			if _, exists := seen[action]; exists {
				return fmt.Errorf("preview service %s repeats action %q", service.Name, action)
			}
			seen[action] = struct{}{}
		}
	}
	for manager, packages := range m.Preview.Packages {
		switch manager {
		case "apt", "dnf", "yum", "zypper":
		default:
			return fmt.Errorf("preview package manager %q is unsupported", manager)
		}
		if len(packages.Names) == 0 && len(packages.InstalledAlternatives) == 0 {
			return fmt.Errorf("preview package manager %s has no packages", manager)
		}
		for _, name := range append(append([]string{}, packages.Names...), packages.InstalledAlternatives...) {
			if !packageNamePattern.MatchString(name) {
				return fmt.Errorf("preview package name %q is invalid", name)
			}
		}
		for _, version := range packages.SoftwareVersions {
			if !SupportsSoftwareVersion(m.Component.SoftwareVersions, version) {
				return fmt.Errorf("preview package version %q is not declared by the component", version)
			}
		}
	}
	for _, target := range m.Preview.Paths {
		if (target.Parameter == "") == (target.Path == "") {
			return fmt.Errorf("preview path must declare exactly one of parameter or path")
		}
		if target.Parameter != "" {
			parameter, ok := declaredParameters[target.Parameter]
			if !ok || parameter.Type != "path" {
				return fmt.Errorf("preview path parameter %q is not a declared path parameter", target.Parameter)
			}
		} else if !strings.HasPrefix(target.Path, "/") || path.Clean(target.Path) != target.Path || target.Path == "/" {
			return fmt.Errorf("preview path %q must be a normalized absolute path", target.Path)
		}
		switch target.Role {
		case "program", "config", "data", "log", "state", "integration":
		default:
			return fmt.Errorf("preview path role %q is unsupported", target.Role)
		}
		for _, action := range []string{target.PreserveAction, target.DeleteAction} {
			switch action {
			case "preserve", "remove", "delete", "remove_contents", "remove_managed":
			default:
				return fmt.Errorf("preview path action %q is unsupported", action)
			}
		}
		for _, version := range target.SoftwareVersions {
			if !SupportsSoftwareVersion(m.Component.SoftwareVersions, version) {
				return fmt.Errorf("preview path version %q is not declared by the component", version)
			}
		}
	}
	for action, rollback := range m.Preview.Rollback {
		if !validAction(action) {
			return fmt.Errorf("preview rollback declares unsupported action %q", action)
		}
		switch rollback.Strategy {
		case "none", "best_effort", "automatic":
		default:
			return fmt.Errorf("preview rollback strategy %q is unsupported", rollback.Strategy)
		}
		if rollback.Supported && rollback.Strategy == "none" {
			return fmt.Errorf("preview rollback action %s cannot be supported with strategy none", action)
		}
	}
	return nil
}

func sourceSystemSelectorsOverlap(left, right []System) bool {
	if len(left) == 0 || len(right) == 0 {
		return true
	}
	for _, leftSystem := range left {
		for _, rightSystem := range right {
			if !strings.EqualFold(strings.TrimSpace(leftSystem.ID), strings.TrimSpace(rightSystem.ID)) {
				continue
			}
			for _, leftVersion := range leftSystem.Versions {
				for _, rightVersion := range rightSystem.Versions {
					if systemVersionMatches(leftVersion, rightVersion) || systemVersionMatches(rightVersion, leftVersion) {
						return true
					}
				}
			}
		}
	}
	return false
}

func (m Manifest) actionMap() map[string]string {
	return map[string]string{
		"precheck":      m.Actions.Precheck,
		"install":       m.Actions.Install,
		"configure":     m.Actions.Configure,
		"verify":        m.Actions.Verify,
		"upgrade":       m.Actions.Upgrade,
		"rollback":      m.Actions.Rollback,
		"uninstall":     m.Actions.Uninstall,
		"status":        m.Actions.Status,
		"start":         m.Actions.Start,
		"stop":          m.Actions.Stop,
		"restart":       m.Actions.Restart,
		"reload":        m.Actions.Reload,
		"configGet":     m.Actions.ConfigGet,
		"configApply":   m.Actions.ConfigApply,
		"credentialGet": m.Actions.CredentialGet,
	}
}

func (m Manifest) supportsSoftwareVersion(requested string) bool {
	return SupportsSoftwareVersion(m.Component.SoftwareVersions, requested)
}

func (m Manifest) sourceAvailableForHost(softwareVersion string, host Host) bool {
	if m.Sources == nil || len(m.Sources.Releases) == 0 {
		return true
	}
	softwareVersion = strings.TrimSpace(softwareVersion)
	architecture := strings.TrimSpace(host.Architecture)
	for _, source := range m.Sources.Releases {
		if strings.TrimSpace(source.SoftwareVersion) != softwareVersion ||
			!strings.EqualFold(strings.TrimSpace(source.Architecture), architecture) {
			continue
		}
		if source.Runtime == "" || sourceRuntimeMatches(source.Runtime, host.GlibcVersion) {
			if len(source.Systems) == 0 || sourceSystemMatches(source.Systems, host) {
				return true
			}
		}
	}
	return false
}

func sourceSystemMatches(systems []System, host Host) bool {
	for _, system := range systems {
		if system.ID != host.SystemID {
			continue
		}
		for _, version := range system.Versions {
			if systemVersionMatches(version, host.SystemVersion) {
				return true
			}
		}
	}
	return false
}

func sourceRuntimeMatches(constraint, actual string) bool {
	constraint = strings.ToLower(strings.TrimSpace(constraint))
	actual = strings.TrimSpace(actual)
	if !strings.HasPrefix(constraint, "glibc") {
		return true
	}
	actualVersion := parseRuntimeVersion(actual)
	if actualVersion == nil {
		return false
	}
	constraintVersion := parseRuntimeVersion(strings.TrimPrefix(constraint, "glibc"))
	if constraintVersion == nil {
		return false
	}
	if strings.HasSuffix(constraint, "+") {
		return compareRuntimeVersion(actualVersion, constraintVersion) >= 0
	}
	return compareRuntimeVersion(actualVersion, constraintVersion) == 0
}

func parseRuntimeVersion(value string) []int {
	value = strings.TrimSuffix(strings.TrimSpace(value), "+")
	parts := strings.Split(value, ".")
	if len(parts) != 2 {
		return nil
	}
	result := make([]int, 2)
	for index, part := range parts {
		parsed, err := strconv.Atoi(part)
		if err != nil || parsed < 0 {
			return nil
		}
		result[index] = parsed
	}
	return result
}

func compareRuntimeVersion(left, right []int) int {
	for index := 0; index < 2; index++ {
		if left[index] < right[index] {
			return -1
		}
		if left[index] > right[index] {
			return 1
		}
	}
	return 0
}

func SupportsSoftwareVersion(supported []string, requested string) bool {
	requested = strings.TrimSpace(requested)
	for _, version := range supported {
		version = strings.TrimSpace(version)
		if version == "*" || version == requested {
			return true
		}
	}
	if !softwareVersionPattern.MatchString(requested) {
		return false
	}
	for _, version := range supported {
		version = strings.TrimSpace(version)
		if !softwareVersionLinePattern.MatchString(version) {
			continue
		}
		prefix := strings.TrimSuffix(version, ".x")
		requestedParts := strings.Split(strings.TrimPrefix(requested, "v"), ".")
		lineParts := strings.Split(strings.TrimPrefix(prefix, "v"), ".")
		if len(requestedParts) >= len(lineParts) && strings.Join(requestedParts[:len(lineParts)], ".") == strings.Join(lineParts, ".") {
			return true
		}
	}
	return false
}

func (p Package) Action(name string) (string, error) {
	action, exists := p.Manifest.actionMap()[name]
	if !exists || action == "" {
		return "", fmt.Errorf("component %s has no %s action", p.Manifest.Component.ID, name)
	}
	return path.Join(p.Root, action), nil
}
