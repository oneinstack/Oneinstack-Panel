package safe

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"oneinstack/app"
	"oneinstack/internal/models"
	"oneinstack/internal/services"
	"oneinstack/router/input"
	"oneinstack/router/output"
)

type Service struct {
	db             *gorm.DB
	runner         CommandRunner
	panelPort      int
	ufwBeforeRules string
}

var operationMu sync.Mutex

func NewService(db *gorm.DB, runner CommandRunner, panelPort int) *Service {
	if runner == nil {
		runner = OSCommandRunner{}
	}
	if panelPort < 1 || panelPort > 65535 {
		panelPort = 8089
	}
	return &Service{
		db: db, runner: runner, panelPort: panelPort,
		ufwBeforeRules: "/etc/ufw/before.rules",
	}
}

func NewDefaultService() *Service {
	return NewService(app.DB(), OSCommandRunner{}, parsePanelPort(app.ONE_CONFIG.System.Port))
}

// CleanupUninstalledBackend removes panel-owned protection markers for a
// backend that is no longer installed. The system package is removed by the
// component lifecycle; these database markers need an explicit cleanup so a
// later status probe cannot report a backend that no longer exists.
func (s *Service) CleanupUninstalledBackend(backend string) error {
	if s.db == nil || backend != BackendFirewalld {
		return nil
	}
	if _, err := s.runner.LookPath("firewall-cmd"); err == nil {
		return nil
	}
	return s.db.Where(
		"protected = ? AND backend = ?", true, backend,
	).Delete(&models.IptablesRule{}).Error
}

func (s *Service) Status(ctx context.Context) (*output.IptablesStatus, error) {
	state := s.detectBackend(ctx)
	runtimeBackend := state.Name
	if !state.Enabled && (state.Name == BackendUFW || state.Name == BackendFirewalld) {
		runtimeBackend = BackendNone
	}
	status := &output.IptablesStatus{
		Install: state.Installed, Enabled: state.Enabled, Backend: state.Name,
		RuntimeBackend: runtimeBackend,
		Persistent:     state.Persistent, CanToggle: state.CanToggle,
		CanManageOffline: state.CanManageOffline,
		RepairRequired:   state.RepairRequired,
		Warning:          state.Warning, PanelPort: s.panelPort,
	}
	if ports, err := s.ProtectedWebsitePorts(ctx); err == nil {
		status.ProtectedWebsitePorts = []int{}
		if state.Enabled {
			for _, port := range ports {
				var rule models.IptablesRule
				result := s.db.Where("protocol = ? AND strategy = ? AND ports = ? AND backend = ? AND state = ? AND (direction = ? OR direction = '') AND (ips = ? OR ips = '' OR ips IS NULL)", "tcp", "allow", strconv.Itoa(port), state.Name, 1, "in", "0.0.0.0/0").Order("id DESC").First(&rule)
				if result.Error != nil && !errors.Is(result.Error, gorm.ErrRecordNotFound) {
					return nil, result.Error
				}
				if errors.Is(result.Error, gorm.ErrRecordNotFound) {
					rule = models.IptablesRule{Backend: state.Name, Protocol: "tcp", Strategy: "allow", Ports: strconv.Itoa(port), IPs: "0.0.0.0/0", Protected: true, Direction: "in", RuleType: "port"}
				}
				if s.ruleExistsIn(ctx, &rule, state, false) {
					status.ProtectedWebsitePorts = append(status.ProtectedWebsitePorts, port)
				}
			}
		}
	} else {
		status.Warning = appendWarning(status.Warning, err.Error())
	}
	if s.db != nil {
		if err := s.CleanupUninstalledBackend(BackendFirewalld); err != nil {
			status.Warning = appendWarning(status.Warning, "清理已卸载 firewalld 的面板保护记录失败")
		}
		if err := s.deduplicateProtectedPortRules(ctx, state, s.panelPort); err != nil {
			status.Warning = appendWarning(status.Warning, "清理重复的面板端口保护记录失败")
		}
		if err := s.db.Model(&models.IptablesRule{}).Count(&status.ManagedRuleCount).Error; err != nil {
			return nil, err
		}
		if err := s.loadRuleCounts(&status.Counts); err != nil {
			return nil, err
		}
		var managedProtectedRule models.IptablesRule
		managedResult := s.db.Where(
			"protected = ? AND protocol = ? AND strategy = ? AND ports = ?",
			true, "tcp", "allow", fmt.Sprint(s.panelPort),
		).Order("id DESC").First(&managedProtectedRule)
		if managedResult.Error == nil {
			status.ManagedBackend = managedProtectedRule.Backend
			status.ManagedPanelRule = true
			if !status.Install && status.ManagedBackend != "" {
				status.Install = true
				status.Backend = status.ManagedBackend
				status.Persistent = backendPersistentDefault(status.ManagedBackend)
				status.Warning = "检测到面板受管防火墙规则，但当前未检测到对应防火墙运行时，请先修复主机防火墙环境"
			} else if status.ManagedBackend != "" &&
				runtimeBackend != BackendNone &&
				status.ManagedBackend != runtimeBackend {
				status.Warning = appendWarning(
					status.Warning,
					"受管规则后端与当前运行时后端不一致，请核对防火墙切换或持久化状态",
				)
			}
		} else if !errors.Is(managedResult.Error, gorm.ErrRecordNotFound) {
			return nil, managedResult.Error
		}
		var protectedRule models.IptablesRule
		result := s.db.Where(
			"protected = ? AND protocol = ? AND strategy = ? AND ports = ? AND backend = ?",
			true, "tcp", "allow", fmt.Sprint(s.panelPort), state.Name,
		).First(&protectedRule)
		if result.Error == nil {
			// A stored UFW/firewalld rule is only effective while its backend is
			// enabled. Keep the stored-rule signal separate from the runtime
			// protection signal so an inactive firewall cannot report a protected
			// panel port.
			status.PanelPortProtected = state.Enabled && s.ruleExistsIn(ctx, &protectedRule, state, false)
		} else if !errors.Is(result.Error, gorm.ErrRecordNotFound) {
			return nil, result.Error
		}
		if !status.PanelPortProtected && status.ManagedPanelRule {
			switch {
			case state.Name == BackendNone:
				status.Warning = appendWarning(status.Warning, "面板端口保护规则记录仍在，但当前无法确认系统规则已生效")
			case !state.Enabled:
				status.Warning = appendWarning(status.Warning, "面板端口保护规则已记录，但当前防火墙未运行，规则尚未生效")
			}
		}
	}
	blocked, err := s.pingBlocked(ctx, state)
	if err != nil && status.Install {
		status.Warning = appendWarning(status.Warning, "无法确认 ICMP 状态："+err.Error())
	} else {
		status.PingBlocked = blocked
	}
	return status, nil
}

func (s *Service) List(param *input.IptablesRuleParam) (*services.PaginatedResult[models.IptablesRule], error) {
	tx := s.db.Model(&models.IptablesRule{})
	if query := strings.TrimSpace(param.Q); query != "" {
		like := "%" + query + "%"
		tx = tx.Where("remark LIKE ? OR ips LIKE ? OR location LIKE ?", like, like, like)
	}
	if direction := strings.TrimSpace(param.Direction); direction != "" {
		tx = tx.Where("direction = ?", direction)
	}
	if ruleType := strings.TrimSpace(param.RuleType); ruleType != "" {
		if ruleType == "port" {
			tx = tx.Where("rule_type = ? OR rule_type IS NULL OR rule_type = ''", ruleType)
		} else {
			tx = tx.Where("rule_type = ?", ruleType)
		}
	}
	if param.State != nil {
		tx = tx.Where("state = ?", *param.State)
	}
	// ports is stored as a normalized string (for example, "22" or "80-90").
	// SQLite casts the leading numeric part of a range/list to an integer, which
	// gives the desired numeric ordering by the first port. Rules without ports
	// are placed after port rules.
	tx = tx.Order("CASE WHEN TRIM(COALESCE(ports, '')) = '' THEN 2147483647 ELSE CAST(ports AS INTEGER) END ASC, create_time DESC, id DESC")
	result, err := services.Paginate[models.IptablesRule](tx, &models.IptablesRule{}, &input.Page{
		Page: param.Page.Page, PageSize: param.Page.PageSize,
	})
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	state := backendState{}
	for _, rule := range result.Data {
		if rule.State == 1 {
			state = s.detectBackend(ctx)
			break
		}
	}
	for index := range result.Data {
		normalizeStoredRule(&result.Data[index])
		rule := &result.Data[index]
		rule.ApplicationState = "disabled"
		if rule.State == 1 {
			rule.ApplicationState = "pending"
			if state.Enabled && state.Name == rule.Backend {
				rule.Applied = s.ruleExists(ctx, rule, state)
				if rule.Applied {
					rule.ApplicationState = "applied"
				} else {
					rule.ApplicationState = "unverified"
				}
			}
		}
	}
	return result, nil
}

func (s *Service) Add(ctx context.Context, rule *models.IptablesRule) error {
	operationMu.Lock()
	defer operationMu.Unlock()
	normalized, err := normalizeRule(rule, s.panelPort)
	if err != nil {
		return err
	}
	if err := s.rejectRuleCollision(ctx, normalized, 0); err != nil {
		return err
	}
	return s.addLocked(ctx, rule)
}

func (s *Service) addLocked(ctx context.Context, rule *models.IptablesRule) error {
	normalized, err := normalizeRule(rule, s.panelPort)
	if err != nil {
		return err
	}
	state := s.detectBackend(ctx)
	if !state.Installed {
		return fmt.Errorf("%w: 未检测到受支持的防火墙", ErrUnsupported)
	}
	applyNormalized(rule, normalized)
	rule.ID = 0
	rule.Backend = state.Name
	rule.Token = uuid.NewString()
	rule.Protected = false
	if rule.Location == "" {
		rule.Location = describeIPLocation(rule.IPs)
	}
	var operations []commandOperation
	if rule.State == 1 {
		operations, err = s.ruleOperations(rule)
		if err != nil {
			return err
		}
		if err := s.runOperations(ctx, rule.Backend, operations); err != nil {
			return fmt.Errorf("应用防火墙规则失败: %w", err)
		}
		if !s.ruleExists(ctx, rule, state) {
			s.rollbackOperations(ctx, operations)
			_ = s.persist(ctx, rule.Backend)
			return errors.New("未确认新规则已持久化并生效，未保存启用状态")
		}
	}
	if err := s.db.Create(rule).Error; err != nil {
		if rule.State == 1 {
			s.rollbackOperations(ctx, operations)
			_ = s.persist(ctx, rule.Backend)
		}
		return fmt.Errorf("保存规则失败，系统规则已回滚: %w", err)
	}
	return nil
}

// EnsureWebsitePort opens an inbound TCP port only when the detected firewall
// is already enabled. Existing active rules that allow the port from all IPv4
// addresses are reused so creating several virtual hosts on port 80/443 does
// not create duplicate host rules.
func (s *Service) EnsureWebsitePort(
	ctx context.Context,
	port int,
	websiteName string,
) (int64, bool, error) {
	if port < 1 || port > 65535 {
		return 0, false, validationError("网站端口必须在 1-65535 之间")
	}
	websiteName = strings.TrimSpace(websiteName)
	if websiteName == "" {
		return 0, false, validationError("网站名称不能为空")
	}

	operationMu.Lock()
	defer operationMu.Unlock()

	state := s.detectBackend(ctx)
	if !state.Installed || !state.Enabled {
		return 0, false, nil
	}

	var candidates []models.IptablesRule
	if err := s.db.Where(
		"state = ? AND direction = ? AND strategy = ? AND protocol IN ?",
		1, "in", "allow", []string{"tcp", "all"},
	).Order("protected DESC, id DESC").Find(&candidates).Error; err != nil {
		return 0, false, err
	}
	for index := range candidates {
		candidate := &candidates[index]
		normalized, err := normalizeRule(candidate, s.panelPort)
		if err != nil || !containsAllIPv4(normalized.IPs) ||
			!portSetContains(normalized.Ports, port) {
			continue
		}
		if candidate.Backend != "" && candidate.Backend != state.Name {
			continue
		}
		if s.ruleExists(ctx, candidate, state) {
			return candidate.ID, false, nil
		}
	}

	rule := &models.IptablesRule{
		RuleType: "port", Direction: "in", Protocol: "tcp", Strategy: "allow",
		IPs: "0.0.0.0/0", Ports: strconv.Itoa(port), State: 1, Remark: websiteName,
	}
	normalized, err := normalizeRule(rule, s.panelPort)
	if err != nil {
		return 0, false, err
	}
	// Only the confirmed inactive UFW backend may be excluded here. Keep
	// unknown/empty backends and all deny/forward checks conservative. Ordinary
	// firewall CRUD keeps its existing collision semantics.
	var inactiveBackends []string
	if state.Name == BackendFirewalld {
		if output, statusErr := s.runner.Run(ctx, "ufw", "status"); statusErr == nil && strings.Contains(string(output), "Status: inactive") {
			inactiveBackends = []string{BackendUFW}
		}
	}
	if err := s.rejectRuleCollision(ctx, normalized, 0, inactiveBackends...); err != nil {
		return 0, false, err
	}
	if err := s.addLocked(ctx, rule); err != nil {
		return 0, false, err
	}
	return rule.ID, true, nil
}

func (s *Service) Update(ctx context.Context, requested *models.IptablesRule) error {
	operationMu.Lock()
	defer operationMu.Unlock()

	if requested.ID < 1 {
		return validationError("规则 ID 无效")
	}
	var old models.IptablesRule
	if err := s.db.First(&old, requested.ID).Error; err != nil {
		return err
	}
	if old.Protected {
		return fmt.Errorf("%w: 面板端口保护规则不能编辑", ErrProtected)
	}
	normalized, err := normalizeRule(requested, s.panelPort)
	if err != nil {
		return err
	}
	applyNormalized(requested, normalized)
	if err := s.rejectRuleCollision(ctx, normalized, old.ID); err != nil {
		return err
	}
	requested.Backend = old.Backend
	if requested.Backend == "" {
		requested.Backend = s.detectBackend(ctx).Name
	}
	requested.Token = old.Token
	if requested.Token == "" {
		requested.Token = uuid.NewString()
	}
	requested.Protected = false
	if requested.Location == "" {
		requested.Location = describeIPLocation(requested.IPs)
	}

	old.Backend = requested.Backend
	var oldOperations, newOperations []commandOperation
	var oldPersistBackend, newPersistBackend string
	if old.State == 1 {
		oldOperations, oldPersistBackend, err = s.ruleOperationsForMutation(ctx, &old)
		if err != nil {
			return err
		}
		if err := s.runOperations(ctx, oldPersistBackend, reverseOperations(oldOperations)); err != nil {
			return fmt.Errorf("删除旧系统规则失败，原规则已恢复: %w", err)
		}
	}
	if requested.State == 1 {
		newOperations, newPersistBackend, err = s.ruleOperationsForMutation(ctx, requested)
		if err != nil {
			if old.State == 1 {
				_ = s.runOperations(ctx, oldPersistBackend, oldOperations)
			}
			return err
		}
		if err := s.runOperations(ctx, newPersistBackend, newOperations); err != nil {
			if old.State == 1 {
				_ = s.runOperations(ctx, oldPersistBackend, oldOperations)
			}
			return fmt.Errorf("应用新规则失败，原规则已恢复: %w", err)
		}
	}
	updates := map[string]any{
		"rule_type": requested.RuleType,
		"direction": requested.Direction, "protocol": requested.Protocol,
		"strategy": requested.Strategy, "ips": requested.IPs, "ports": requested.Ports,
		"state": requested.State, "remark": requested.Remark, "location": requested.Location,
		"expires_at": requested.ExpiresAt, "backend": requested.Backend,
		"token": requested.Token,
	}
	if err := s.db.Model(&models.IptablesRule{}).Where("id = ?", old.ID).Updates(updates).Error; err != nil {
		if requested.State == 1 {
			_ = s.runOperations(ctx, newPersistBackend, reverseOperations(newOperations))
		}
		if old.State == 1 {
			_ = s.runOperations(ctx, oldPersistBackend, oldOperations)
		}
		return fmt.Errorf("保存规则失败，原规则已恢复: %w", err)
	}
	if err := s.db.First(requested, old.ID).Error; err != nil {
		return fmt.Errorf("读取更新后的规则失败: %w", err)
	}
	return nil
}

func (s *Service) Delete(ctx context.Context, id int64) error {
	operationMu.Lock()
	defer operationMu.Unlock()
	return s.deleteLocked(ctx, id)
}

func (s *Service) deleteLocked(ctx context.Context, id int64) error {
	if id < 1 {
		return validationError("规则 ID 无效")
	}
	var rule models.IptablesRule
	if err := s.db.First(&rule, id).Error; err != nil {
		return err
	}
	if rule.Protected {
		return fmt.Errorf("%w: 面板端口保护规则不能删除", ErrProtected)
	}
	if rule.Backend == "" {
		rule.Backend = s.detectBackend(ctx).Name
	}
	var operations []commandOperation
	var persistBackend string
	var err error
	if rule.State == 1 {
		operations, persistBackend, err = s.ruleOperationsForMutation(ctx, &rule)
		if err != nil {
			return err
		}
		if err := s.runOperations(ctx, persistBackend, reverseOperations(operations)); err != nil {
			return fmt.Errorf("删除系统规则失败，原规则已恢复: %w", err)
		}
	}
	if err := s.db.Delete(&models.IptablesRule{}, rule.ID).Error; err != nil {
		if rule.State == 1 {
			_ = s.runOperations(ctx, persistBackend, operations)
		}
		return fmt.Errorf("删除规则记录失败，系统规则已恢复: %w", err)
	}
	return nil
}

func (s *Service) SetRuleState(ctx context.Context, id int64, enabled bool) error {
	operationMu.Lock()
	defer operationMu.Unlock()
	return s.setRuleStateLocked(ctx, id, enabled)
}

func (s *Service) setRuleStateLocked(ctx context.Context, id int64, enabled bool) error {
	if id < 1 {
		return validationError("规则 ID 无效")
	}
	var rule models.IptablesRule
	if err := s.db.First(&rule, id).Error; err != nil {
		return err
	}
	if rule.Protected {
		return fmt.Errorf("%w: 面板端口保护规则不能停用", ErrProtected)
	}
	target := 0
	if enabled {
		target = 1
	}
	if rule.State == target {
		state := s.detectBackend(ctx)
		if !enabled || (state.Name == rule.Backend && s.ruleExists(ctx, &rule, state)) {
			return nil
		}
	}
	if enabled && rule.ExpiresAt != nil && !rule.ExpiresAt.After(time.Now()) {
		return validationError("过期规则不能重新启用，请先修改过期时间")
	}
	if enabled {
		normalized, err := normalizeRule(&rule, s.panelPort)
		if err != nil {
			return err
		}
		if err := s.rejectRuleCollision(ctx, normalized, rule.ID); err != nil {
			return err
		}
	}
	if rule.Backend == "" {
		rule.Backend = s.detectBackend(ctx).Name
	}
	operations, persistBackend, err := s.ruleOperationsForMutation(ctx, &rule)
	if err != nil {
		return err
	}
	run := operations
	if !enabled {
		run = reverseOperations(operations)
	}
	if err := s.runOperations(ctx, persistBackend, run); err != nil {
		return fmt.Errorf("更新系统规则状态失败: %w", err)
	}
	if enabled {
		state := s.detectBackend(ctx)
		if !s.ruleExists(ctx, &rule, state) {
			s.rollbackOperations(ctx, run)
			_ = s.persist(ctx, persistBackend)
			return errors.New("防火墙未确认规则已持久化并生效，规则状态未更新")
		}
	}
	if err := s.db.Model(&models.IptablesRule{}).Where("id = ?", id).Update("state", target).Error; err != nil {
		s.rollbackOperations(ctx, run)
		_ = s.persist(ctx, persistBackend)
		return fmt.Errorf("保存规则状态失败，系统规则已回滚: %w", err)
	}
	return nil
}

func (s *Service) Batch(ctx context.Context, ids []int64, action string) (int, error) {
	operationMu.Lock()
	defer operationMu.Unlock()
	if len(ids) == 0 {
		return 0, validationError("请选择至少一条规则")
	}
	if len(ids) > 500 {
		return 0, validationError("单次批量操作不能超过 500 条规则")
	}
	action = strings.ToLower(strings.TrimSpace(action))
	completed := 0
	for _, id := range uniqueIDs(ids) {
		var err error
		switch action {
		case "enable":
			err = s.setRuleStateLocked(ctx, id, true)
		case "disable":
			err = s.setRuleStateLocked(ctx, id, false)
		case "delete":
			err = s.deleteLocked(ctx, id)
		default:
			return completed, validationError("批量操作仅支持 enable、disable 或 delete")
		}
		if err != nil {
			return completed, fmt.Errorf("已完成 %d 条，第 %d 条失败: %w", completed, id, err)
		}
		completed++
	}
	return completed, nil
}

func (s *Service) CleanupExpired(ctx context.Context) (int, error) {
	if !operationMu.TryLock() {
		return 0, fmt.Errorf("%w: 另一项防火墙操作正在执行，请稍后重试", ErrOperationBusy)
	}
	defer operationMu.Unlock()
	var rules []models.IptablesRule
	if err := s.db.Where("expires_at IS NOT NULL AND expires_at <= ?", time.Now()).
		Order("id ASC").Find(&rules).Error; err != nil {
		return 0, err
	}
	cleaned := 0
	for _, rule := range rules {
		if rule.Protected {
			continue
		}
		if err := s.deleteLocked(ctx, rule.ID); err != nil {
			return cleaned, err
		}
		cleaned++
	}
	return cleaned, nil
}

func (s *Service) ExportRules(ruleType string) ([]models.IptablesRule, error) {
	tx := s.db.Where("protected = ?", false)
	if ruleType = strings.TrimSpace(ruleType); ruleType != "" {
		if ruleType == "port" {
			tx = tx.Where("rule_type = ? OR rule_type IS NULL OR rule_type = ''", ruleType)
		} else {
			tx = tx.Where("rule_type = ?", ruleType)
		}
	}
	var rules []models.IptablesRule
	if err := tx.Order("id ASC").Find(&rules).Error; err != nil {
		return nil, err
	}
	for index := range rules {
		normalizeStoredRule(&rules[index])
		rules[index].ID = 0
		rules[index].Backend = ""
		rules[index].Token = ""
		rules[index].Protected = false
	}
	return rules, nil
}

func (s *Service) ImportRules(ctx context.Context, rules []models.IptablesRule) (int, error) {
	if len(rules) == 0 {
		return 0, validationError("导入文件中没有规则")
	}
	if len(rules) > 500 {
		return 0, validationError("单次最多导入 500 条规则")
	}
	created := make([]int64, 0, len(rules))
	for index := range rules {
		rules[index].ID = 0
		rules[index].Protected = false
		if err := s.Add(ctx, &rules[index]); err != nil {
			for rollback := len(created) - 1; rollback >= 0; rollback-- {
				_ = s.Delete(ctx, created[rollback])
			}
			return 0, fmt.Errorf("第 %d 条规则导入失败，已回滚本次导入: %w", index+1, err)
		}
		created = append(created, rules[index].ID)
	}
	return len(created), nil
}

// ReplaceRules restores the non-protected managed rules as one compensated
// operation. The panel protection rule is never removed by this method.
func (s *Service) ReplaceRules(ctx context.Context, rules []models.IptablesRule) error {
	operationMu.Lock()
	defer operationMu.Unlock()
	if err := s.validateRuleSet(ctx, rules); err != nil {
		return err
	}
	var current []models.IptablesRule
	if err := s.db.Where("protected = ?", false).Order("id ASC").Find(&current).Error; err != nil {
		return err
	}
	for _, rule := range current {
		if err := s.deleteLocked(ctx, rule.ID); err != nil {
			return err
		}
	}
	created := make([]int64, 0, len(rules))
	for i := range rules {
		rules[i].ID = 0
		rules[i].Protected = false
		if err := s.addLocked(ctx, &rules[i]); err != nil {
			for j := len(created) - 1; j >= 0; j-- {
				_ = s.deleteLocked(ctx, created[j])
			}
			for j := range current {
				_ = s.addLocked(ctx, &current[j])
			}
			return fmt.Errorf("restore firewall rules at %d: %w", i+1, err)
		}
		created = append(created, rules[i].ID)
	}
	return nil
}

func (s *Service) SetEnabled(ctx context.Context, enabled bool, confirmation string) error {
	operationMu.Lock()
	defer operationMu.Unlock()

	state := s.detectBackend(ctx)
	if !state.Installed {
		return fmt.Errorf("%w: 未检测到受支持的防火墙", ErrUnsupported)
	}
	if state.Enabled == enabled {
		if enabled && (state.Name == BackendUFW || state.Name == BackendFirewalld) {
			if _, _, err := s.ensureEntryRules(ctx, state); err != nil {
				return err
			}
			return s.reconcileEnabledRules(ctx, state)
		}
		return nil
	}
	if !enabled && strings.TrimSpace(confirmation) != DisableConfirmation {
		return validationError("关闭防火墙需要输入确认文本 " + DisableConfirmation)
	}
	if enabled {
		bootEnabled := false
		if state.Name == BackendFirewalld {
			_, err := s.runner.Run(ctx, "systemctl", "is-enabled", "--quiet", "firewalld")
			bootEnabled = err == nil
		}
		if state.RepairRequired {
			return fmt.Errorf("%w: firewalld 配置校验失败，请先运行修复任务", ErrUnsupported)
		}
		if !state.CanToggle {
			return fmt.Errorf("%w: 当前环境没有可用的 systemd，无法启用主机 firewalld", ErrUnsupported)
		}
		if err := s.deduplicateProtectedPortRules(ctx, state, s.panelPort); err != nil {
			return err
		}
		if err := s.validateActiveCollisions(ctx); err != nil {
			return err
		}
		created, operations, err := s.ensureEntryRules(ctx, state)
		if err != nil {
			return err
		}
		if err := s.toggleBackend(ctx, state.Name, true); err != nil {
			if len(created) > 0 {
				s.rollbackOperations(ctx, operations)
				for _, rule := range created {
					_ = s.db.Delete(&models.IptablesRule{}, rule.ID).Error
				}
			}
			return err
		}
		activeState := state
		activeState.Enabled = true
		if err := s.reconcileEnabledRules(ctx, activeState); err != nil {
			stopErr := s.toggleBackend(ctx, state.Name, false)
			if bootEnabled && state.Name == BackendFirewalld {
				if _, restoreErr := s.runner.Run(ctx, "systemctl", "enable", "firewalld"); restoreErr != nil {
					stopErr = errors.Join(stopErr, restoreErr)
				}
			}
			if len(created) > 0 {
				s.rollbackOperations(ctx, operations)
				for _, rule := range created {
					_ = s.db.Delete(&models.IptablesRule{}, rule.ID).Error
				}
			}
			if stopErr != nil {
				return fmt.Errorf("防火墙已启动，但同步已有规则失败且回退失败: %v; %w", stopErr, err)
			}
			return fmt.Errorf("同步已有防火墙规则失败，防火墙已回退: %w", err)
		}
		return nil
	}
	return s.toggleBackend(ctx, state.Name, false)
}

// reconcileEnabledRules repairs the gap between the Panel rule records and the
// active firewall backend after a backend restart or enable operation. A rule
// marked enabled in the database is not proof that the system rule still
// exists, so only missing rules are re-applied and existing rules are left
// untouched.
func (s *Service) reconcileEnabledRules(ctx context.Context, state backendState) error {
	if s.db == nil || !state.Enabled || state.Name == BackendNone {
		return nil
	}
	if err := s.deduplicateProtectedPortRules(ctx, state, s.panelPort); err != nil {
		return err
	}
	if err := s.validateActiveCollisions(ctx); err != nil {
		return err
	}
	var rules []models.IptablesRule
	if err := s.db.Where("state = ? AND protected = ?", 1, false).
		Order("id ASC").Find(&rules).Error; err != nil {
		return err
	}
	operations := make([]commandOperation, 0)
	backendUpdates := make([]int64, 0)
	for index := range rules {
		rule := &rules[index]
		if rule.ExpiresAt != nil && !rule.ExpiresAt.After(time.Now()) {
			continue
		}
		effectiveRule := *rule
		if effectiveRule.Backend != state.Name {
			effectiveRule.Backend = state.Name
			backendUpdates = append(backendUpdates, rule.ID)
		}
		if s.ruleExists(ctx, &effectiveRule, state) {
			continue
		}
		ruleOperations, err := s.ruleOperations(&effectiveRule)
		if err != nil {
			return err
		}
		operations = append(operations, ruleOperations...)
	}
	if len(operations) > 0 {
		if err := s.runOperations(ctx, state.Name, operations); err != nil {
			return err
		}
	}
	if len(backendUpdates) == 0 {
		return nil
	}
	if err := s.db.Model(&models.IptablesRule{}).
		Where("id IN ?", backendUpdates).
		Update("backend", state.Name).Error; err != nil {
		if len(operations) > 0 {
			s.rollbackOperations(ctx, operations)
			_ = s.persist(ctx, state.Name)
		}
		return fmt.Errorf("保存防火墙规则后端失败，系统规则已回滚: %w", err)
	}
	return nil
}

func (s *Service) ensurePanelRule(ctx context.Context, state backendState) (*models.IptablesRule, []commandOperation, error) {
	return s.ensureProtectedPort(ctx, state, s.panelPort)
}

// deduplicateProtectedPortRules keeps one database marker for a panel port.
// The backend is an implementation detail of the marker, so a UFW marker and
// a firewalld marker for the same protected port must not be shown as two
// separate panel rules after a backend switch.
func (s *Service) deduplicateProtectedPortRules(ctx context.Context, state backendState, port int) error {
	if s.db == nil {
		return nil
	}
	var rules []models.IptablesRule
	if err := s.db.Where(
		"protected = ? AND direction = ? AND protocol = ? AND strategy = ? AND ports = ?",
		true, "in", "tcp", "allow", fmt.Sprint(port),
	).Order("id DESC").Find(&rules).Error; err != nil {
		return err
	}
	if len(rules) < 2 {
		return nil
	}

	keepID := rules[0].ID
	for index := range rules {
		rule := &rules[index]
		if rule.Backend != state.Name || !s.ruleExists(ctx, rule, state) {
			continue
		}
		keepID = rule.ID
		break
	}
	for _, rule := range rules {
		if rule.ID == keepID {
			continue
		}
		if err := s.db.Delete(&models.IptablesRule{}, rule.ID).Error; err != nil {
			return fmt.Errorf("删除重复的面板端口保护记录: %w", err)
		}
	}
	return nil
}

func (s *Service) ensureProtectedPort(ctx context.Context, state backendState, port int) (*models.IptablesRule, []commandOperation, error) {
	if err := s.deduplicateProtectedPortRules(ctx, state, port); err != nil {
		return nil, nil, err
	}
	if err := s.rejectProtectedPortForwardCollision(port); err != nil {
		return nil, nil, err
	}
	var existing models.IptablesRule
	result := s.db.Where(
		"protected = ? AND direction = ? AND protocol = ? AND strategy = ? AND ports = ? AND backend = ?",
		true, "in", "tcp", "allow", fmt.Sprint(port), state.Name,
	).First(&existing)
	if result.Error == nil {
		if s.ruleExists(ctx, &existing, state) {
			return nil, nil, nil
		}
		// A database-only protection marker must never suppress recreation of
		// the actual system rule. Remove the stale marker and create a fresh,
		// independently identifiable rule below.
		if err := s.db.Delete(&models.IptablesRule{}, existing.ID).Error; err != nil {
			return nil, nil, err
		}
	} else if !errors.Is(result.Error, gorm.ErrRecordNotFound) {
		return nil, nil, result.Error
	}
	// A single marker from a previous backend is still stale when the active
	// backend changes. Remove it before creating the canonical marker for the
	// current backend, otherwise a backend switch would create two UI rows.
	if err := s.db.Where(
		"protected = ? AND direction = ? AND protocol = ? AND strategy = ? AND ports = ?",
		true, "in", "tcp", "allow", fmt.Sprint(port),
	).Delete(&models.IptablesRule{}).Error; err != nil {
		return nil, nil, err
	}
	rule := &models.IptablesRule{
		Direction: "in", Protocol: "tcp", Strategy: "allow",
		IPs: "0.0.0.0/0", Ports: fmt.Sprint(port), State: 1,
		Remark: panelRuleRemark, Backend: state.Name, Token: uuid.NewString(), Protected: true,
	}
	if port != s.panelPort {
		rule.Remark = "网站访问端口保护"
	}
	normalized, err := normalizeRule(rule, s.panelPort)
	if err != nil {
		return nil, nil, err
	}
	if collisionErr := s.rejectRuleCollision(ctx, normalized, 0); collisionErr != nil &&
		!isRuleDuplicateCollision(collisionErr) {
		return nil, nil, collisionErr
	}
	var operations []commandOperation
	if state.Name == BackendFirewalld && !state.Enabled {
		if _, pathErr := s.runner.LookPath("firewall-offline-cmd"); pathErr != nil {
			return nil, nil, fmt.Errorf("%w: firewalld 未运行且缺少 firewall-offline-cmd，无法安全预置面板端口", ErrUnsupported)
		}
		operations = firewalldRuleOperations(rule, "firewall-offline-cmd", false)
	} else {
		operations, err = s.ruleOperations(rule)
		if err != nil {
			return nil, nil, err
		}
	}
	if err := s.runOperations(ctx, offlinePersistBackend(state), operations); err != nil {
		return nil, nil, fmt.Errorf("预置面板端口保护规则失败: %w", err)
	}
	if err := s.db.Create(rule).Error; err != nil {
		s.rollbackOperations(ctx, operations)
		_ = s.persist(ctx, offlinePersistBackend(state))
		return nil, nil, err
	}
	return rule, operations, nil
}

func (s *Service) ruleExists(ctx context.Context, rule *models.IptablesRule, state backendState) bool {
	return s.ruleExistsIn(ctx, rule, state, true)
}

func (s *Service) ruleExistsIn(ctx context.Context, rule *models.IptablesRule, state backendState, permanent bool) bool {
	switch rule.Backend {
	case BackendUFW:
		output, err := s.runner.Run(ctx, "ufw", "show", "added")
		return err == nil && rule.Token != "" && strings.Contains(string(output), "oneinstack:"+rule.Token)
	case BackendFirewalld:
		command := "firewall-cmd"
		if !state.Enabled {
			if !permanent {
				return false
			}
			if _, err := s.runner.LookPath("firewall-offline-cmd"); err != nil {
				return false
			}
			command = "firewall-offline-cmd"
			permanent = false
		}
		operations := firewalldRuleOperations(rule, command, permanent)
		if len(operations) == 0 {
			return false
		}
		for _, operation := range operations {
			args := append([]string{}, operation.args...)
			for index, argument := range args {
				switch {
				case argument == "--add-rule":
					args[index] = "--query-rule"
				case strings.HasPrefix(argument, "--add-rich-rule="):
					args[index] = "--query-rich-rule=" + strings.TrimPrefix(argument, "--add-rich-rule=")
				}
			}
			query := func(queryArgs []string) bool {
				_, err := s.runner.Run(ctx, command, queryArgs...)
				if err == nil {
					return true
				}
				// A public port rule also protects the entry port even if it
				// was not created using the Panel's rich-rule representation.
				if rule.Protected && rule.Protocol == "tcp" && (strings.TrimSpace(rule.IPs) == "" || rule.IPs == "0.0.0.0/0") && !strings.ContainsAny(rule.Ports, ",-") {
					fallback := []string{"--query-port=" + rule.Ports + "/tcp"}
					for _, arg := range queryArgs {
						if arg == "--permanent" {
							fallback = append([]string{arg}, fallback...)
						}
					}
					_, err = s.runner.Run(ctx, command, fallback...)
					return err == nil
				}
				return false
			}
			if !query(args) {
				return false
			}
			if state.Enabled && permanent {
				runtimeArgs := []string{}
				for _, arg := range args {
					if arg != "--permanent" {
						runtimeArgs = append(runtimeArgs, arg)
					}
				}
				if !query(runtimeArgs) {
					return false
				}
			}
		}
		return true
	case BackendIPTables:
		operations := iptablesRuleOperations(rule)
		if len(operations) == 0 {
			return false
		}
		for _, operation := range operations {
			args := append([]string{}, operation.args...)
			args[0] = "-C"
			if _, err := s.runner.Run(ctx, "iptables", args...); err != nil {
				return false
			}
		}
		return true
	default:
		return false
	}
}

// PreparePanelPort writes a protected allow rule before a panel port change.
// It returns the created rule ID so callers can roll it back if their own
// configuration transaction fails.
func (s *Service) PreparePanelPort(ctx context.Context, port int) (int64, bool, error) {
	if port < 1 || port > 65535 {
		return 0, false, validationError("面板端口必须在 1-65535 之间")
	}
	operationMu.Lock()
	defer operationMu.Unlock()

	state := s.detectBackend(ctx)
	if !state.Installed {
		return 0, false, nil
	}
	rule, _, err := s.ensureProtectedPort(ctx, state, port)
	if err != nil {
		return 0, false, err
	}
	if rule == nil {
		return 0, false, nil
	}
	return rule.ID, true, nil
}

func (s *Service) RollbackPreparedPanelPort(ctx context.Context, id int64) error {
	if id < 1 {
		return nil
	}
	operationMu.Lock()
	defer operationMu.Unlock()

	var rule models.IptablesRule
	if err := s.db.First(&rule, id).Error; err != nil {
		return err
	}
	if !rule.Protected {
		return fmt.Errorf("%w: 只能回滚系统创建的端口保护规则", ErrProtected)
	}
	operations, persistBackend, err := s.ruleOperationsForMutation(ctx, &rule)
	if err != nil {
		return err
	}
	if err := s.runOperations(ctx, persistBackend, reverseOperations(operations)); err != nil {
		return err
	}
	if err := s.db.Delete(&models.IptablesRule{}, rule.ID).Error; err != nil {
		_ = s.runOperations(ctx, persistBackend, operations)
		return err
	}
	return nil
}

func offlinePersistBackend(state backendState) string {
	if state.Name == BackendFirewalld && !state.Enabled {
		return backendFirewalldOffline
	}
	return state.Name
}

func (s *Service) toggleBackend(ctx context.Context, backend string, enabled bool) error {
	switch backend {
	case BackendUFW:
		action := "disable"
		if enabled {
			action = "enable"
		}
		_, err := s.runner.Run(ctx, "ufw", "--force", action)
		return err
	case BackendFirewalld:
		action := "stop"
		bootEnabled := false
		if enabled {
			_, probeErr := s.runner.Run(ctx, "systemctl", "is-enabled", "--quiet", "firewalld")
			bootEnabled = probeErr == nil
			if _, err := s.runner.Run(ctx, "systemctl", "enable", "firewalld"); err != nil {
				return err
			}
			action = "start"
		}
		_, err := s.runner.Run(ctx, "systemctl", action, "firewalld")
		if err != nil {
			if enabled && !bootEnabled {
				_, restoreErr := s.runner.Run(ctx, "systemctl", "disable", "firewalld")
				err = errors.Join(err, restoreErr)
			}
			return err
		}
		if enabled {
			_, err = s.runner.Run(ctx, "firewall-cmd", "--state")
			if err != nil {
				_, stopErr := s.runner.Run(ctx, "systemctl", "stop", "firewalld")
				err = errors.Join(err, stopErr)
				if !bootEnabled {
					_, restoreErr := s.runner.Run(ctx, "systemctl", "disable", "firewalld")
					err = errors.Join(err, restoreErr)
				}
			}
		} else {
			_, err = s.runner.Run(ctx, "systemctl", "disable", "firewalld")
		}
		return err
	default:
		return fmt.Errorf("%w: iptables 后端不支持从面板整体启停", ErrUnsupported)
	}
}

func (s *Service) SetPingBlocked(ctx context.Context, blocked bool) error {
	operationMu.Lock()
	defer operationMu.Unlock()

	state := s.detectBackend(ctx)
	if !state.Installed {
		return fmt.Errorf("%w: 未检测到受支持的防火墙", ErrUnsupported)
	}
	if err := s.rejectPingRuleCollision(blocked); err != nil {
		return err
	}
	current, statusErr := s.pingBlocked(ctx, state)
	if statusErr == nil && current == blocked {
		return nil
	}
	if statusErr != nil && state.Name == BackendUFW {
		return fmt.Errorf("读取 UFW ICMP 状态失败: %w", statusErr)
	}
	switch state.Name {
	case BackendUFW:
		return s.setUFWPingBlocked(ctx, blocked)
	case BackendFirewalld:
		action := "--remove-icmp-block=echo-request"
		if blocked {
			action = "--add-icmp-block=echo-request"
		}
		operations := []commandOperation{{
			name: "firewall-cmd", args: []string{"--permanent", action},
			undoName: "firewall-cmd", undoArgs: []string{"--permanent", oppositeICMPAction(blocked)},
		}}
		return s.runOperations(ctx, BackendFirewalld, operations)
	case BackendIPTables:
		if !state.Persistent {
			return fmt.Errorf("%w: iptables 缺少可用的持久化方式（netfilter-persistent 或 /etc/sysconfig/iptables 布局）", ErrUnsupported)
		}
		add := []string{"-A", "INPUT", "-p", "icmp", "--icmp-type", "echo-request", "-m", "comment", "--comment", "oneinstack:ping", "-j", "DROP"}
		del := append([]string{}, add...)
		del[0] = "-D"
		operation := commandOperation{name: "iptables", args: add, undoName: "iptables", undoArgs: del}
		if !blocked {
			operation = reverseOperations([]commandOperation{operation})[0]
		}
		return s.runOperations(ctx, BackendIPTables, []commandOperation{operation})
	default:
		return fmt.Errorf("%w: 不支持的防火墙后端", ErrUnsupported)
	}
}

func (s *Service) pingBlocked(ctx context.Context, state backendState) (bool, error) {
	switch state.Name {
	case BackendUFW:
		content, err := os.ReadFile(s.ufwBeforeRules)
		if err != nil {
			return false, err
		}
		for _, line := range strings.Split(string(content), "\n") {
			if strings.Contains(line, "-A ufw-before-input -p icmp --icmp-type echo-request") {
				return strings.Contains(line, "-j DROP"), nil
			}
		}
		return false, fmt.Errorf("未找到 UFW echo-request 规则")
	case BackendFirewalld:
		output, err := s.runner.Run(ctx, "firewall-cmd", "--query-icmp-block=echo-request")
		return err == nil && strings.TrimSpace(string(output)) == "yes", nil
	case BackendIPTables:
		_, err := s.runner.Run(ctx, "iptables", "-C", "INPUT", "-p", "icmp", "--icmp-type", "echo-request", "-m", "comment", "--comment", "oneinstack:ping", "-j", "DROP")
		return err == nil, nil
	default:
		return false, nil
	}
}

func (s *Service) setUFWPingBlocked(ctx context.Context, blocked bool) error {
	original, err := os.ReadFile(s.ufwBeforeRules)
	if err != nil {
		return err
	}
	lines := strings.Split(string(original), "\n")
	found := false
	for index, line := range lines {
		if !strings.Contains(line, "-A ufw-before-input -p icmp --icmp-type echo-request") {
			continue
		}
		found = true
		target := "ACCEPT"
		if blocked {
			target = "DROP"
		}
		if strings.Contains(line, "-j ACCEPT") {
			lines[index] = strings.Replace(line, "-j ACCEPT", "-j "+target, 1)
		} else if strings.Contains(line, "-j DROP") {
			lines[index] = strings.Replace(line, "-j DROP", "-j "+target, 1)
		} else {
			return validationError("UFW echo-request 规则缺少 ACCEPT/DROP 动作")
		}
		break
	}
	if !found {
		return validationError("未找到 UFW echo-request 规则")
	}
	updated := []byte(strings.Join(lines, "\n"))
	if string(updated) == string(original) {
		return nil
	}
	info, err := os.Stat(s.ufwBeforeRules)
	if err != nil {
		return err
	}
	if err := writeAtomic(s.ufwBeforeRules, updated, info.Mode()); err != nil {
		return err
	}
	if _, err := s.runner.Run(ctx, "ufw", "reload"); err != nil {
		_ = writeAtomic(s.ufwBeforeRules, original, info.Mode())
		_, _ = s.runner.Run(ctx, "ufw", "reload")
		return fmt.Errorf("重新加载 UFW 失败，配置已回滚: %w", err)
	}
	return nil
}

func writeAtomic(path string, content []byte, mode os.FileMode) error {
	temp, err := os.CreateTemp(filepath.Dir(path), ".oneinstack-firewall-*")
	if err != nil {
		return err
	}
	tempPath := temp.Name()
	defer os.Remove(tempPath)
	if err := temp.Chmod(mode); err != nil {
		temp.Close()
		return err
	}
	if _, err := temp.Write(content); err != nil {
		temp.Close()
		return err
	}
	if err := temp.Sync(); err != nil {
		temp.Close()
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}
	return os.Rename(tempPath, path)
}

func oppositeICMPAction(blocked bool) string {
	if blocked {
		return "--remove-icmp-block=echo-request"
	}
	return "--add-icmp-block=echo-request"
}

func appendWarning(current, message string) string {
	if current == "" {
		return message
	}
	return current + "；" + message
}

func (s *Service) loadRuleCounts(counts *output.FirewallRuleCounts) error {
	if counts == nil {
		return nil
	}
	type countRow struct {
		RuleType string
		Total    int64
	}
	var rows []countRow
	if err := s.db.Model(&models.IptablesRule{}).
		Select("COALESCE(NULLIF(rule_type, ''), 'port') AS rule_type, COUNT(*) AS total").
		Group("COALESCE(NULLIF(rule_type, ''), 'port')").
		Scan(&rows).Error; err != nil {
		return err
	}
	for _, row := range rows {
		switch row.RuleType {
		case "port":
			counts.PortRules = row.Total
		case "ip":
			counts.IPRules = row.Total
		case "region":
			counts.RegionRules = row.Total
		case "auto_block":
			counts.AutoBlockRules = row.Total
		}
	}
	return s.db.Model(&models.FirewallPortForward{}).Count(&counts.PortForwards).Error
}

func normalizeStoredRule(rule *models.IptablesRule) {
	if rule.RuleType == "" {
		rule.RuleType = "port"
	}
	if rule.Location == "" {
		rule.Location = describeIPLocation(rule.IPs)
	}
}

func describeIPLocation(raw string) string {
	values := splitValues(raw)
	if len(values) != 1 {
		if len(values) > 1 {
			return "多个地址"
		}
		return "全部 IPv4"
	}
	value := values[0]
	if value == "0.0.0.0/0" {
		return "全部 IPv4"
	}
	host := strings.SplitN(value, "/", 2)[0]
	ip := net.ParseIP(host)
	switch {
	case ip == nil:
		return "未知"
	case ip.IsLoopback():
		return "本机"
	case ip.IsPrivate():
		return "内网"
	default:
		return "公网地址"
	}
}

func uniqueIDs(ids []int64) []int64 {
	seen := make(map[int64]struct{}, len(ids))
	result := make([]int64, 0, len(ids))
	for _, id := range ids {
		if id < 1 {
			continue
		}
		if _, exists := seen[id]; exists {
			continue
		}
		seen[id] = struct{}{}
		result = append(result, id)
	}
	return result
}

// ProtectedWebsitePorts only preserves externally listening site entry ports.
// Database, Redis and arbitrary local listeners are never opened implicitly.
func (s *Service) ProtectedWebsitePorts(ctx context.Context) ([]int, error) {
	if s.db == nil || !s.db.Migrator().HasTable(&models.Website{}) {
		return nil, nil
	}
	var sites []models.Website
	if err := s.db.Where("enabled = ?", true).Find(&sites).Error; err != nil {
		return nil, err
	}
	if len(sites) == 0 {
		return nil, nil
	}
	output, err := s.runner.Run(ctx, "ss", "-H", "-lnt")
	if err != nil {
		return nil, errors.New("无法读取网站监听端口，请确认 iproute/ss 可用后重试；防火墙未启用")
	}
	listening := make(map[int]bool)
	for _, line := range strings.Split(string(output), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 4 {
			continue
		}
		host, port, splitErr := net.SplitHostPort(fields[3])
		if splitErr != nil {
			continue
		}
		ip := net.ParseIP(host)
		if ip != nil && ip.IsLoopback() {
			continue
		}
		number, parseErr := strconv.Atoi(port)
		if parseErr == nil {
			listening[number] = true
		}
	}
	selected := make(map[int]bool)
	for _, site := range sites {
		port := site.ListenPort
		if port == 0 {
			port = 80
		}
		if port > 0 && port <= 65535 && listening[port] {
			selected[port] = true
		}
	}
	if listening[443] {
		selected[443] = true
	}
	result := make([]int, 0, len(selected))
	for port := range selected {
		result = append(result, port)
	}
	sort.Ints(result)
	return result, nil
}

func (s *Service) ensureEntryRules(ctx context.Context, state backendState) ([]*models.IptablesRule, []commandOperation, error) {
	ports, err := s.ProtectedWebsitePorts(ctx)
	if err != nil {
		return nil, nil, err
	}
	ports = append(ports, s.panelPort)
	var created []*models.IptablesRule
	var operations []commandOperation
	for _, port := range ports {
		rule, applied, err := s.ensureProtectedPort(ctx, state, port)
		if err != nil {
			s.rollbackOperations(ctx, operations)
			for _, record := range created {
				_ = s.db.Delete(&models.IptablesRule{}, record.ID).Error
			}
			_ = s.persist(ctx, offlinePersistBackend(state))
			return nil, nil, err
		}
		if rule != nil {
			created = append(created, rule)
		}
		operations = append(operations, applied...)
	}
	return created, operations, nil
}
