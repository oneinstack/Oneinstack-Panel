package softwaretask

import (
	"context"
	"io"
	"os/exec"
	"regexp"
	"strings"
	"time"

	"oneinstack/internal/models"
	"oneinstack/internal/services/componentstate"
	"oneinstack/internal/services/legacyoneinstack"
	softwareService "oneinstack/internal/services/software"
	"oneinstack/internal/services/website"
)

// Keep the default/external PHP protection. Only a precisely identified managed
// parallel slot can be released while an independently verified Web server runs.
func (m *Manager) phpRuntimeDependency(ctx context.Context, version string) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	owners := activeRuntimeGroupOwners(ctx, "web-server", "")
	if len(owners) == 0 {
		return nil
	}
	blocked := &RuntimeDependencyBusyError{OwnerService: owners[0].ServiceName}
	row, err := softwareService.InstalledRuntime(m.db, "php", strings.TrimSpace(version), nil)
	if err != nil || strings.TrimSpace(version) == "" || row.Origin == legacyoneinstack.Origin {
		return blocked
	}
	values, err := componentstate.ParsePHPRuntimeParameters(row.RuntimeParamsJSON)
	if err != nil {
		return blocked
	}
	slot := componentstate.PHPRuntimeSlot(version, values)
	if slot == "default" || slot == "invalid" || len(owners) != 1 {
		return blocked
	}
	// Do not race a queued/running website mutation. Website runtime listings also
	// withhold slots while a stop/uninstall task is pending.
	if m.db.Migrator().HasTable(&models.WebsiteTask{}) {
		var busy int64
		if err := m.db.Model(&models.WebsiteTask{}).Where("status IN ?", []string{"queued", "running", "canceling"}).Count(&busy).Error; err != nil || busy > 0 {
			return blocked
		}
	}
	server, err := website.DetectWebServer()
	if err != nil || !server.Running || strings.TrimSuffix(server.ServiceName, ".service") != strings.TrimSuffix(owners[0].ServiceName, ".service") {
		return blocked
	}
	switch server.Component {
	case "nginx", "openresty", "tengine":
	default:
		return blocked
	}
	if server.BinaryPath == "" || server.MainConfigPath == "" {
		return blocked
	}
	args := []string{"-T", "-c", server.MainConfigPath}
	if server.Prefix != "" {
		args = append(args, "-p", server.Prefix)
	}
	var dump phpDependencyDump
	cmd := exec.CommandContext(ctx, server.BinaryPath, args...)
	cmd.Stdout = &dump
	cmd.Stderr = io.Discard
	cmd.WaitDelay = 100 * time.Millisecond
	if err := cmd.Run(); err != nil {
		return blocked
	}
	content := dump.text.String()
	if strings.Contains(content, "/dev/shm/php-"+slot+".sock") {
		return blocked
	}
	// A dynamic upstream cannot prove independence, including multiline
	// directives. Embedded scripting keeps the conservative protection too.
	if regexp.MustCompile(`(?s)\bfastcgi_pass\b[^;]*\$|\bserver[ \t\r\n]+[^;{}]*\$`).MatchString(content) ||
		strings.Contains(content, "_by_lua") || strings.Contains(content, "js_import") || strings.Contains(content, "perl_require") {
		return blocked
	}
	return nil
}

type phpDependencyDump struct{ text strings.Builder }

func (out *phpDependencyDump) Write(p []byte) (int, error) {
	if len(p) > 8*1024*1024-out.text.Len() {
		return 0, io.ErrShortWrite
	}
	return out.text.Write(p)
}
