package operationpreview

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"

	"oneinstack/app"
	"oneinstack/internal/models"
	"oneinstack/internal/services/scriptregistry"
	softwareService "oneinstack/internal/services/software"
	"oneinstack/internal/services/website"
	"oneinstack/router/input"
)

type webSwitchPayload struct {
	website.WebSwitchPlan
	Package *scriptregistry.PackagePin `json:"package,omitempty"`
}

func prepareWebSwitch(ctx context.Context, payload json.RawMessage) (json.RawMessage, error) {
	var request struct {
		Target string `json:"target"`
	}
	if err := json.Unmarshal(payload, &request); err != nil {
		return nil, err
	}
	target := strings.ToLower(strings.TrimSpace(request.Target))
	plan, err := website.PlanWebServerSwitch(ctx, target)
	if err != nil {
		return nil, err
	}
	result := webSwitchPayload{WebSwitchPlan: plan}
	if !plan.TargetInstalled {
		var row models.Software
		if err := app.DB().WithContext(ctx).Where("component = ? AND catalog_managed = ? AND catalog_visible = ? AND installable = ?",
			plan.Target, true, true, true).Order("recommended DESC, version_order ASC, id ASC").First(&row).Error; err != nil {
			return nil, errors.New("WEB_SWITCH_PACKAGE_UNAVAILABLE: 当前软件目录没有适用的目标组件")
		}
		params := &input.InstallParams{Key: row.Key, Version: row.Version, Port: strconv.Itoa(plan.DefaultPort), WebSwitchStandby: true}
		_, pin, err := softwareService.PreviewInstallationPackage(ctx, params)
		if err != nil {
			return nil, err
		}
		if !softwareService.SupportsWebSwitchStandby(&pin) {
			return nil, errors.New("WEB_SWITCH_PACKAGE_UNAVAILABLE: Center 尚未提供支持待机安装的目标组件包")
		}
		result.TargetVersion, result.Package = row.Version, &pin
	}
	return json.Marshal(result)
}
