package legacyoneinstack

import (
	"context"
	_ "embed"
	"errors"
	"path/filepath"
	"strings"

	"oneinstack/internal/models"
	"oneinstack/internal/services/componentstate"
)

//go:embed service.sh
var ServiceScript string

// VerifiedParallelPHPService checks the unit derived from installed slot
// parameters. The catalog service name alone does not identify an installation.
func VerifiedParallelPHPService(ctx context.Context, row models.Software, excludedUnit string) string {
	if row.Key != "php" || row.Origin == Origin || !row.Installed {
		return ""
	}
	params, err := componentstate.ParsePHPRuntimeParameters(row.RuntimeParamsJSON)
	if err != nil {
		return ""
	}
	version := row.InstallVersion
	if version == "" {
		version = row.Version
	}
	slot := componentstate.PHPRuntimeSlot(version, params)
	if slot == "default" || slot == "invalid" {
		return ""
	}
	name := "php-fpm-" + slot
	binary := filepath.Join("/usr/local", "php-"+slot, "sbin/php-fpm")
	if err := ValidatePath(binary); err != nil {
		return ""
	}
	values, err := unit(ctx, name)
	if err != nil || values["Id"] != name+".service" || values["Id"] == excludedUnit ||
		!strings.HasPrefix(values["ExecStart"], "{ path="+binary+" ;") {
		return ""
	}
	return name
}

func ServiceRevision(ctx context.Context, service string) (string, error) {
	values, err := unit(ctx, service)
	if err != nil {
		return "", err
	}
	return unitIdentity(values), nil
}

// VerifyService binds controls to the exact service discovered during import.
// A replacement unit must be scanned again before Panel can control it.
func VerifyService(ctx context.Context, c Component) (map[string]string, error) {
	if c.Service == "" || c.UnitIdentity == "" || !safeName.MatchString(c.Service) {
		return nil, errors.New("EXTERNAL_SERVICE_CONFLICT: service identity has not been verified")
	}
	values, err := unit(ctx, c.Service)
	if err != nil {
		return nil, err
	}
	if unitIdentity(values) != c.UnitIdentity {
		return nil, errors.New("CONFIG_REVISION_CONFLICT: the legacy service changed; scan the environment again")
	}
	return values, nil
}

func RuntimeVersion(ctx context.Context, c Component) string {
	args := []string{"--version"}
	if c.ID == "memcached" {
		args = []string{"-h"}
	}
	if c.ID == "nginx" || c.ID == "openresty" || c.ID == "tengine" || c.ID == "apache" || strings.HasPrefix(c.ID, "php") {
		args = []string{"-v"}
	}
	data, err := command(ctx, c.Binary, args...)
	if err != nil {
		return ""
	}
	return runtimeVersion(c.ID, string(data))
}
