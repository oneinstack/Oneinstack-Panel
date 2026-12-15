package access

var operationPermissions = map[string]string{
	"redis.key.set":                   PermissionDatabaseWrite,
	"redis.key.delete":                PermissionDatabaseWrite,
	"website.create":                  PermissionWebsiteWrite,
	"website.update":                  PermissionWebsiteWrite,
	"website.settings.update":         PermissionWebsiteWrite,
	"website.config.update":           PermissionWebsiteWrite,
	"website.webserver.config.update": PermissionWebsiteWrite,
	"website.toggle":                  PermissionWebsiteWrite,
	"software.install":                PermissionSoftwareWrite,
	"software.nginx_migrate":          PermissionSoftwareWrite,
	"software.tengine_migrate":        PermissionSoftwareWrite,
	"software.web_switch":             PermissionSoftwareWrite,
	"software.redis_migrate":          PermissionSoftwareWrite,
	"software.uninstall":              PermissionSoftwareWrite,
	"software.service_action":         PermissionServiceWrite,
	"software.configure":              PermissionSoftwareWrite,
	"firewall.rule_change":            PermissionSecurityWrite,
	"firewall.port_forward":           PermissionSecurityWrite,
	"firewall.toggle":                 PermissionSecurityWrite,
	"firewall.ping":                   PermissionSecurityWrite,
	"fail2ban.policy_change":          PermissionSecurityWrite,
	"fail2ban.ban":                    PermissionSecurityWrite,
	"fail2ban.unban":                  PermissionSecurityWrite,
	"process.terminate":               PermissionProcessTerminate,
	"panel.network":                   PermissionSystemWrite,
	"artifact.cleanup":                PermissionSystemWrite,
	"container.create":                PermissionContainerWrite,
	"container.start":                 PermissionContainerWrite,
	"container.stop":                  PermissionContainerWrite,
	"container.restart":               PermissionContainerWrite,
	"container.pause":                 PermissionContainerWrite,
	"container.resume":                PermissionContainerWrite,
	"container.delete":                PermissionContainerDelete,
	"container.force_stop":            PermissionContainerForceAction,
	"container.force_delete":          PermissionContainerForceAction,
	"container.terminal":              PermissionContainerTerminal,
	"container.image.pull":            PermissionContainerImageWrite,
	"container.image.import":          PermissionContainerImageWrite,
	"container.image.build":           PermissionContainerImageWrite,
	"container.image.tag":             PermissionContainerImageWrite,
	"container.image.push":            PermissionContainerImageWrite,
	"container.image.delete":          PermissionContainerDelete,
	"container.image.cleanup":         PermissionContainerDangerousCleanup,
	"container.image.build-cache":     PermissionContainerDangerousCleanup,
	"container.network.change":        PermissionContainerNetworkWrite,
	"container.volume.change":         PermissionContainerVolumeWrite,
	"container.compose.change":        PermissionContainerComposeWrite,
	"container.compose.create":        PermissionContainerComposeWrite,
	"container.compose.edit":          PermissionContainerComposeWrite,
	"container.compose.start":         PermissionContainerComposeWrite,
	"container.compose.stop":          PermissionContainerComposeWrite,
	"container.compose.restart":       PermissionContainerComposeWrite,
	"container.compose.update":        PermissionContainerComposeWrite,
	"container.compose.delete":        PermissionContainerComposeWrite,
	"container.registry.change":       PermissionContainerRegistryWrite,
	"container.config.change":         PermissionContainerConfigWrite,
	"container.runtime.install":       PermissionContainerRuntimeInstall,
}

func OperationPermission(operation string) (string, bool) {
	permission, ok := operationPermissions[operation]
	return permission, ok
}

func OperationPermissions() map[string]string {
	permissions := make(map[string]string, len(operationPermissions))
	for operation, permission := range operationPermissions {
		permissions[operation] = permission
	}
	return permissions
}
