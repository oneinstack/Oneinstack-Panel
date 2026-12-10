package componentstate

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
)

const PHPRuntimeErrorParameter = "oneinstack-php-runtime-error"

// WebServerConfigMu serializes Web configuration publication with the final
// PHP dependency check and service action.
var WebServerConfigMu sync.Mutex

var phpExactVersion = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)

// PHPRuntimeSlot preserves the original default runtime and isolates optional
// parallel runtimes by major.minor. Patch upgrades stay in the same slot.
func PHPRuntimeSlot(version string, parameters map[string]string) string {
	flag := parameters["parallel-runtime"]
	if flag == "" || flag == "false" {
		return "default"
	}
	if flag != "true" || !phpExactVersion.MatchString(strings.TrimSpace(version)) {
		return "invalid"
	}
	parts := strings.Split(strings.TrimSpace(version), ".")
	if len(parts) != 3 {
		return "invalid"
	}
	return parts[0] + "." + parts[1]
}

func ParsePHPRuntimeParameters(raw string) (map[string]string, error) {
	values := map[string]string{}
	if strings.TrimSpace(raw) != "" {
		if err := json.Unmarshal([]byte(raw), &values); err != nil || values == nil {
			return nil, errors.New("PHP_RUNTIME_STATE_INVALID: installed runtime parameters are invalid; repair the installation record before continuing")
		}
	}
	if flag := values["parallel-runtime"]; flag != "" && flag != "false" && flag != "true" {
		return nil, errors.New("PHP_RUNTIME_STATE_INVALID: invalid parallel runtime identity")
	}
	return values, nil
}

// PHPStateRoot accepts both the shared root and an already isolated root.
func PHPStateRoot(root, slot string) string {
	if root == "" {
		root = "/var/lib/oneinstack/components"
	}
	if slot == "default" || slot == "invalid" {
		return root
	}
	suffix := "/php-runtimes/" + slot
	if strings.HasSuffix(root, suffix) {
		return root
	}
	return filepath.Join(root, "php-runtimes", slot)
}
