package i18n

func LocalizeSoftwareActionReason(locale, code, fallback string) string {
	if Canonical(locale) != LocaleEnUS {
		return fallback
	}
	text := map[string]string{
		"security_policy_paused":         "The current security policy pauses MinIO community installs and upgrades. Mitigate existing services and review migration separately; historical packages cannot bypass this pause.",
		"managed_migration_required":     "This instance was adopted from scripts. Normal upgrades are unavailable. Use an existing explicit migration preview or validate migration separately. Existing programs, configuration and data are preserved.",
		"external_installation":          "An external installation was detected. Automatic takeover upgrades are not qualified. Verify ownership and review migration separately; existing services and data are preserved.",
		"host_repository_unavailable":    "The system repository or service conflicts do not satisfy installation or upgrade requirements. Resolve the host installation warning first; a package for another system cannot be substituted.",
		"no_safe_version":                "No installation version satisfies the security policy and component capabilities. Wait for a qualified release; historical packages cannot be substituted.",
		"newer_os_required":              "The current Node.js 22 component requires Linux 4.18+ and glibc 2.28+. CentOS 7 is unsupported. Migrate to a supported OS; end-of-life Node.js 16 is not offered as a substitute.",
		"catalog_paused":                 "The software catalog has not enabled installation or upgrade versions for this component. Historical packages do not authorize an upgrade. Wait for qualified versions to be explicitly enabled.",
		"offline_bundle_unavailable":     "The bundled offline catalog has no executable package qualified for this host. Import a matching qualified offline bundle or use a qualified online catalog.",
		"host_not_qualified":             "No qualified component package matches this system or architecture. Use a supported system or wait for this platform's package to be validated and published.",
		"mysql_patch_migration_required": "The installed MySQL version is outside this component's qualified patch upgrade and rollback range, or its actual version is unconfirmed. Verify the version and review migration separately; do not downgrade or replace another branch. The existing database is preserved.",
		"upgrade_branch_unavailable":     "No upgrade target satisfies the installed branch and downgrade protections. Review migration separately; a lower version or an unsupported branch cannot be selected automatically.",
		"current_branch_latest":          "The installed branch has reached its published version. No normal upgrade is available. Review migration separately if another branch is needed.",
	}[code]
	if text == "" {
		return fallback
	}
	return text
}
