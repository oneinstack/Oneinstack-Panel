package software

import (
	"oneinstack/internal/services/scriptregistry"
)

// SupportsWebSwitchStandby gates the server-owned flag on signed component
// releases that verify the target remains stopped and disabled after install.
func SupportsWebSwitchStandby(pin *scriptregistry.PackagePin) bool {
	if pin == nil || pin.Channel != "stable" || len(pin.PackageSHA256) != 64 {
		return false
	}
	var minimum string
	switch pin.Component {
	case "nginx":
		minimum = "1.0.58"
	case "tengine":
		minimum = "1.0.32"
	default:
		return false
	}
	return scriptregistry.ComparePackageVersions(pin.ResolvedVersion, minimum) >= 0 &&
		scriptregistry.ComparePackageVersions(pin.ResolvedVersion, "2.0.0") < 0
}
