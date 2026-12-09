package input

import (
	"encoding/json"
	"errors"
)

type IptablesRuleParam struct {
	Q         string `json:"q"`
	ID        int64  `json:"id"`
	Direction string `json:"direction"`
	RuleType  string `json:"ruleType"`
	State     *int   `json:"state"`
	Page
}

type FirewallToggleParam struct {
	Enabled bool   `json:"enabled"`
	Confirm string `json:"confirm"`
}

func (p *FirewallToggleParam) UnmarshalJSON(data []byte) error {
	var raw struct {
		Enabled *bool  `json:"enabled"`
		Confirm string `json:"confirm"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	if raw.Enabled == nil {
		return errors.New("enabled 必须显式提供 true 或 false")
	}
	p.Enabled, p.Confirm = *raw.Enabled, raw.Confirm
	return nil
}

type FirewallPingParam struct {
	Blocked bool `json:"blocked"`
}

type FirewallRuleStateParam struct {
	ID      int64   `json:"id"`
	IDs     []int64 `json:"ids"`
	Enabled *bool   `json:"enabled"`
	State   *int    `json:"state"`
}

type FirewallRuleBatchParam struct {
	IDs    []int64 `json:"ids" binding:"required"`
	Action string  `json:"action" binding:"required"`
}

type FirewallRuleImportParam struct {
	Rules []FirewallRuleImportItem `json:"rules" binding:"required"`
}

type FirewallRuleImportItem struct {
	RuleType  string  `json:"ruleType"`
	Direction string  `json:"direction"`
	Protocol  string  `json:"protocol"`
	Strategy  string  `json:"strategy"`
	IPs       string  `json:"ips"`
	Ports     string  `json:"ports"`
	State     int     `json:"state"`
	Remark    string  `json:"remark"`
	Location  string  `json:"location"`
	ExpiresAt *string `json:"expiresAt"`
}

type FirewallPortForwardParam struct {
	Q     string `json:"q"`
	State *int   `json:"state"`
	Page
}

type FirewallPortForwardStateParam struct {
	ID      int64 `json:"id" binding:"required"`
	Enabled *bool `json:"enabled"`
	State   *int  `json:"state"`
}

type FirewallAutoBlockParam struct {
	Enabled       bool `json:"enabled"`
	Threshold     int  `json:"threshold"`
	WindowMinutes int  `json:"windowMinutes"`
	BanMinutes    int  `json:"banMinutes"`
}

// ResolveFirewallState requires an explicit intent. Missing booleans must never
// silently disable a rule; accept the legacy 0/1 state representation as well.
func ResolveFirewallState(enabled *bool, state *int) (bool, error) {
	if state != nil && *state != 0 && *state != 1 {
		return false, errors.New("state 只能是 0 或 1")
	}
	if enabled == nil && state == nil {
		return false, errors.New("请提供 enabled（true/false）或 state（0/1）")
	}
	if enabled != nil {
		if state != nil && *enabled != (*state == 1) {
			return false, errors.New("enabled 与 state 不一致")
		}
		return *enabled, nil
	}
	return *state == 1, nil
}
