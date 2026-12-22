package system

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	stdnet "net"
	"net/netip"
	"oneinstack/app"
	"oneinstack/core"
	"oneinstack/internal/crypto"
	"oneinstack/internal/models"
	accessservice "oneinstack/internal/services/access"
	"oneinstack/router/output"
	"oneinstack/utils"

	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/shirou/gopsutil/v4/cpu"
	"github.com/shirou/gopsutil/v4/disk"
	"github.com/shirou/gopsutil/v4/host"
	"github.com/shirou/gopsutil/v4/mem"
	"github.com/shirou/gopsutil/v4/net"
	htmlparser "golang.org/x/net/html"
	"gorm.io/gorm"
)

var ErrCurrentPasswordInvalid = errors.New("current password is invalid")

var allowedNavigationPaths = map[string]struct{}{
	"/home": {}, "/website": {}, "/database": {}, "/software": {},
	"/container": {}, "/file": {}, "/terminal": {}, "/task": {},
	"/monitor": {}, "/bastion": {}, "/cluster": {}, "/runtime-log": {}, "/security": {},
	"/certificate": {}, "/approval-center": {}, "/log": {},
	"/config-snapshots": {}, "/system-management": {}, "/user-management": {},
}

type NavigationSettings struct {
	HiddenPaths []string `json:"hiddenPaths"`
}

func GetNavigationSettings() (*NavigationSettings, error) {
	var record models.System
	if err := app.DB().First(&record).Error; err != nil {
		return nil, err
	}
	settings := &NavigationSettings{HiddenPaths: []string{}}
	if strings.TrimSpace(record.NavigationHiddenPaths) == "" {
		return settings, nil
	}
	if err := json.Unmarshal([]byte(record.NavigationHiddenPaths), &settings.HiddenPaths); err != nil {
		return nil, fmt.Errorf("decode navigation settings: %w", err)
	}
	return settings, nil
}

func UpdateNavigationSettings(hiddenPaths []string) (*NavigationSettings, error) {
	seen := make(map[string]struct{}, len(hiddenPaths))
	normalized := make([]string, 0, len(hiddenPaths))
	for _, path := range hiddenPaths {
		path = strings.TrimSpace(path)
		if path == "" {
			continue
		}
		if _, ok := allowedNavigationPaths[path]; !ok {
			return nil, fmt.Errorf("unsupported navigation path %q", path)
		}
		if _, ok := seen[path]; ok {
			continue
		}
		seen[path] = struct{}{}
		normalized = append(normalized, path)
	}
	contents, err := json.Marshal(normalized)
	if err != nil {
		return nil, err
	}
	var record models.System
	if err := app.DB().First(&record).Error; err != nil {
		return nil, err
	}
	if err := app.DB().Model(&record).Update("navigation_hidden_paths", string(contents)).Error; err != nil {
		return nil, err
	}
	return &NavigationSettings{HiddenPaths: normalized}, nil
}

// PasswordStrengthError 表示可安全返回给调用方的密码强度校验错误。
type PasswordStrengthError struct {
	message string
}

func (e *PasswordStrengthError) Error() string {
	return e.message
}

func newPasswordStrengthError(message string) error {
	return &PasswordStrengthError{message: message}
}

// A dashboard response is a read-only host sample shared by all viewers. Active
// dashboards can use the last sample while one refresh is in progress. After
// an idle period the first reader waits for a fresh sample again.
type snapshotCache[T any] struct {
	mu        sync.Mutex
	value     T
	sampledAt time.Time
	pending   *snapshotRead[T]
}

type snapshotRead[T any] struct {
	done  chan struct{}
	value T
	err   error
}

func (cache *snapshotCache[T]) read(ctx context.Context, fresh, maxAge time.Duration, collect func() (T, error)) (T, error) {
	var zero T
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	cache.mu.Lock()
	age := time.Since(cache.sampledAt)
	value := cache.value
	if age < fresh {
		cache.mu.Unlock()
		return value, nil
	}
	call := cache.pending
	if call == nil {
		call = &snapshotRead[T]{done: make(chan struct{})}
		cache.pending = call
		go func() {
			call.value, call.err = collect()
			cache.mu.Lock()
			if call.err == nil {
				cache.value, cache.sampledAt = call.value, time.Now()
			}
			cache.pending = nil
			close(call.done)
			cache.mu.Unlock()
		}()
	}
	cache.mu.Unlock()
	if age < maxAge {
		return value, nil
	}
	// A timeout stops this waiter only. Keep pending so a stalled mount
	// cannot start another shared probe on every poll.
	select {
	case <-call.done:
		return call.value, call.err
	case <-ctx.Done():
		return zero, ctx.Err()
	}
}

var (
	monitorSnapshot     snapshotCache[map[string]interface{}]
	infoSnapshot        snapshotCache[*output.SystemInfo]
	cpuHardwareSnapshot snapshotCache[cpuHardware]
)

type cpuHardware struct {
	info              []cpu.InfoStat
	logical, physical int
}

func collectCPUHardware() (cpuHardware, error) {
	var hardware cpuHardware
	var err error
	if hardware.info, err = cpu.Info(); err != nil {
		return hardware, fmt.Errorf("collect CPU information: %w", err)
	}
	if hardware.logical, err = cpu.Counts(true); err != nil {
		return hardware, fmt.Errorf("collect logical CPU count: %w", err)
	}
	if hardware.physical, err = cpu.Counts(false); err != nil {
		return hardware, fmt.Errorf("collect physical CPU count: %w", err)
	}
	return hardware, nil
}

func GetSystemMonitor(ctx context.Context) (map[string]interface{}, error) {
	return monitorSnapshot.read(ctx, 4*time.Second, 10*time.Second, collectSystemMonitor)
}

func collectSystemMonitor() (map[string]interface{}, error) {
	var network []output.NetworkStats
	var netErr error
	var sampling sync.WaitGroup
	sampling.Go(func() { network, netErr = GetNetIOCounters() })
	disks, diskErr := GetDiskIOCounters()
	sampling.Wait()
	if netErr != nil {
		return nil, netErr
	}
	if diskErr != nil {
		return nil, diskErr
	}
	return map[string]interface{}{"network": network, "disk": disks, "sampled_at": time.Now().UTC()}, nil
}

func GetNetIOCounters() ([]output.NetworkStats, error) {
	initialStats, err := getNetIOCounters()
	if err != nil {
		return nil, err
	}
	started := time.Now()
	time.Sleep(100 * time.Millisecond)
	totalBytesSent := uint64(0)
	totalBytesRecv := uint64(0)
	totalPacketsSent := uint64(0)
	totalPacketsRecv := uint64(0)
	m := map[string]*output.NetworkStats{}
	for _, v := range initialStats {
		m[v.Name] = &output.NetworkStats{
			Name:        v.Name,
			BytesSent:   v.BytesSent,
			BytesRecv:   v.BytesRecv,
			PacketsSent: v.PacketsSent,
			PacketsRecv: v.PacketsRecv,
		}
		totalBytesSent += v.BytesSent
		totalBytesRecv += v.BytesRecv
		totalPacketsSent += v.PacketsSent
		totalPacketsRecv += v.PacketsRecv
	}
	// Get updated network IO counters
	updatedStats, err := getNetIOCounters()
	if err != nil {
		return nil, err
	}

	// Calculate the speed
	speeds, allSpeed, err := calculateSpeed(initialStats, updatedStats, time.Since(started))
	if err != nil {
		return nil, err
	}
	for _, speed := range speeds {
		ns := m[speed.Name]
		ns.SendRate = speed.SentRate
		ns.RecvRate = speed.RecvRate
		m[speed.Name] = ns
	}
	all := &output.NetworkStats{
		Name:        "all",
		BytesSent:   totalBytesSent,
		BytesRecv:   totalBytesRecv,
		PacketsSent: totalPacketsSent,
		PacketsRecv: totalPacketsRecv,
		SendRate:    allSpeed.SentRate,
		RecvRate:    allSpeed.RecvRate,
	}
	m["all"] = all
	ls := []output.NetworkStats{}
	for _, v := range m {
		ls = append(ls, *v)
	}
	return ls, nil
}

func GetDiskIOCounters() ([]*output.DiskIOSpeed, error) {
	initialStats, err := getDiskIOCounters()
	if err != nil {
		return nil, err
	}
	started := time.Now()
	time.Sleep(500 * time.Millisecond)

	updatedStats, err := getDiskIOCounters()
	if err != nil {
		return nil, err
	}

	// Calculate the speed and latency
	speeds, allSpeed, err := calculateDiskIOSpeed(initialStats, updatedStats, time.Since(started))
	if err != nil {
		return nil, err
	}
	allSpeed.Name = "all"
	speeds = append(speeds, allSpeed)
	return speeds, nil
}

// Use local interfaces only. NAT mappings are not observable from the host.
func interfaceAddresses() (public, private []string) {
	addresses, err := stdnet.InterfaceAddrs()
	if err != nil {
		return nil, nil
	}
	shared := netip.MustParsePrefix("100.64.0.0/10")
	seen := make(map[netip.Addr]bool)
	for _, address := range addresses {
		prefix, err := netip.ParsePrefix(address.String())
		if err != nil {
			continue
		}
		ip := prefix.Addr().Unmap()
		if !ip.IsGlobalUnicast() || seen[ip] {
			continue
		}
		seen[ip] = true
		if ip.IsPrivate() || shared.Contains(ip) {
			private = append(private, ip.String())
		} else {
			public = append(public, ip.String())
		}
	}
	return public, private
}

// GetSystemInfo 获取系统信息和磁盘使用情况
func GetSystemInfo(ctx context.Context) (*output.SystemInfo, error) {
	return infoSnapshot.read(ctx, 4*time.Second, 10*time.Second, collectSystemInfo)
}

func collectSystemInfo() (*output.SystemInfo, error) {
	info, err := host.Info()
	if err != nil {
		return nil, fmt.Errorf("collect host information: %w", err)
	}
	// CPU Info
	hardware, err := cpuHardwareSnapshot.read(context.Background(), 5*time.Minute, 5*time.Minute, collectCPUHardware)
	if err != nil {
		return nil, err
	}
	// CPU Usage and capacity. CPU capacity is represented by logical cores so
	// that used/available values remain meaningful on hosts with SMT enabled.
	cpuPercent, err := cpu.Percent(time.Second, false)
	if err != nil {
		return nil, fmt.Errorf("collect CPU usage: %w", err)
	}
	if len(cpuPercent) == 0 {
		return nil, fmt.Errorf("cpu usage is unavailable")
	}
	usedPercent := cpuPercent[0]
	if usedPercent < 0 {
		usedPercent = 0
	}
	if usedPercent > 100 {
		usedPercent = 100
	}
	totalCores := float64(hardware.logical)
	usedCores := totalCores * usedPercent / 100

	// Memory Info
	vmem, err := mem.VirtualMemory()
	if err != nil {
		return nil, fmt.Errorf("collect memory information: %w", err)
	}
	// Disk Info
	partitions, err := disk.Partitions(true)
	if err != nil {
		return nil, fmt.Errorf("list disk partitions: %w", err)
	}
	var diskUsages []disk.UsageStat
	for _, partition := range partitions {
		usage, err := disk.Usage(partition.Mountpoint)
		if err != nil {
			// The mount list and the filesystem state can change between the
			// two calls. A stale or inaccessible optional mount must not make
			// the whole system-info endpoint unavailable.
			log.Printf("system info: skip disk usage for mountpoint %q: %v", partition.Mountpoint, err)
			continue
		}
		if usage == nil {
			log.Printf("system info: skip disk usage for mountpoint %q: empty result", partition.Mountpoint)
			continue
		}
		diskUsages = append(diskUsages, *usage)
	}

	// Network Info
	interfaces, err := net.IOCounters(true)
	if err != nil {
		return nil, fmt.Errorf("collect network information: %w", err)
	}
	public, private := interfaceAddresses()
	sysinfo := &output.SystemInfo{
		SampledAt:  time.Now().UTC(),
		PublicIPs:  public,
		PrivateIPs: private,
		HostInfo:   info,
		CPUInfo:    hardware.info,
		CPU:        cpuPercent,
		CPUSummary: &output.CPUSummary{
			Total:         totalCores,
			Used:          usedCores,
			Available:     totalCores - usedCores,
			UsedPercent:   usedPercent,
			LogicalCores:  hardware.logical,
			PhysicalCores: hardware.physical,
		},
		Memory:        vmem,
		DiskUsage:     diskUsages,
		NetIOCounters: interfaces,
	}
	return sysinfo, nil
}

func getNetIOCounters() ([]*output.NetStats, error) {
	ioCounters, err := net.IOCounters(true)
	if err != nil {
		return nil, err
	}

	var stats []*output.NetStats
	for _, v := range ioCounters {
		stats = append(stats, &output.NetStats{
			Name:        v.Name,
			BytesSent:   v.BytesSent,
			BytesRecv:   v.BytesRecv,
			PacketsSent: v.PacketsSent,
			PacketsRecv: v.PacketsRecv,
		})
	}
	return stats, nil
}

func calculateSpeed(oldStats, newStats []*output.NetStats, duration time.Duration) ([]*output.NetSpeed, *output.NetSpeed, error) {
	var allSpeed output.NetSpeed
	allSpeed.SentRate = 0.0
	allSpeed.RecvRate = 0.0

	if len(oldStats) != len(newStats) {
		return nil, nil, errors.New("network interfaces changed while sampling")
	}
	speeds := make([]*output.NetSpeed, len(oldStats))
	for i, oldStat := range oldStats {
		newStat := newStats[i]
		if oldStat.Name != newStat.Name {
			return nil, nil, fmt.Errorf("network interface order changed")
		}

		sentRate := float64(newStat.BytesSent-oldStat.BytesSent) / duration.Seconds()
		recvRate := float64(newStat.BytesRecv-oldStat.BytesRecv) / duration.Seconds()

		allSpeed.SentRate += sentRate
		allSpeed.RecvRate += recvRate

		speeds[i] = &output.NetSpeed{
			Name:     oldStat.Name,
			SentRate: sentRate,
			RecvRate: recvRate,
		}
	}
	return speeds, &allSpeed, nil
}

func getDiskIOCounters() ([]*output.DiskIOStats, error) {
	ioCounters, err := disk.IOCounters()
	if err != nil {
		return nil, err
	}

	var stats []*output.DiskIOStats
	for name, v := range ioCounters {
		stats = append(stats, &output.DiskIOStats{
			Name:       name,
			ReadBytes:  v.ReadBytes,
			WriteBytes: v.WriteBytes,
			ReadCount:  v.ReadCount,
			WriteCount: v.WriteCount,
			IoTime:     v.IoTime,
		})
	}
	return stats, nil
}

func calculateDiskIOSpeed(oldStats, newStats []*output.DiskIOStats, duration time.Duration) ([]*output.DiskIOSpeed, *output.DiskIOSpeed, error) {
	var allSpeed output.DiskIOSpeed
	allSpeed.ReadSpeed = 0.0
	allSpeed.WriteSpeed = 0.0
	allSpeed.ReadOpsPerSec = 0.0
	allSpeed.WriteOpsPerSec = 0.0
	allSpeed.AvgIoLatency = 0.0

	if len(oldStats) != len(newStats) {
		return nil, nil, errors.New("disks changed while sampling")
	}
	speeds := make([]*output.DiskIOSpeed, len(oldStats))
	for _, oldStat := range oldStats {
		found := false
		for i, newStat := range newStats {
			if oldStat.Name == newStat.Name {
				found = true

				readSpeed := float64(newStat.ReadBytes-oldStat.ReadBytes) / duration.Seconds()
				writeSpeed := float64(newStat.WriteBytes-oldStat.WriteBytes) / duration.Seconds()

				readOpsPerSec := float64(newStat.ReadCount-oldStat.ReadCount) / duration.Seconds()
				writeOpsPerSec := float64(newStat.WriteCount-oldStat.WriteCount) / duration.Seconds()

				ioTimeDiff := float64(newStat.IoTime - oldStat.IoTime) // convert to ms
				ioOpsDiff := float64((newStat.ReadCount + newStat.WriteCount) - (oldStat.ReadCount + oldStat.WriteCount))
				avgIoLatency := 0.0
				if ioOpsDiff > 0 {
					avgIoLatency = ioTimeDiff / ioOpsDiff
				}

				allSpeed.ReadSpeed += readSpeed
				allSpeed.WriteSpeed += writeSpeed
				allSpeed.ReadOpsPerSec += readOpsPerSec
				allSpeed.WriteOpsPerSec += writeOpsPerSec
				allSpeed.AvgIoLatency += avgIoLatency

				speeds[i] = &output.DiskIOSpeed{
					Name:           oldStat.Name,
					ReadSpeed:      readSpeed,
					WriteSpeed:     writeSpeed,
					ReadOpsPerSec:  readOpsPerSec,
					WriteOpsPerSec: writeOpsPerSec,
					AvgIoLatency:   avgIoLatency,
				}
				break
			}
		}
		if !found {
			return nil, nil, fmt.Errorf("disk order changed")
		}
	}

	// Calculate average latency for all disks combined
	if len(speeds) > 0 {
		allSpeed.AvgIoLatency /= float64(len(speeds))
	}

	return speeds, &allSpeed, nil
}

func GetLibCount() (int64, error) {
	lib := models.Library{}
	var count int64
	tx := app.DB().Model(&lib).Count(&count)
	if tx.Error != nil {
		return 0, tx.Error
	}
	return count, nil
}

// 获取备忘录数量
func GetRemarkCount() (int64, error) {
	lib := models.Remark{}
	var count int64
	tx := app.DB().Model(&lib).Count(&count)
	if tx.Error != nil {
		return 0, tx.Error
	}
	return count, nil
}

func GetWebSiteCount() (int64, error) {
	lib := models.Website{}
	var count int64
	tx := app.DB().Model(&lib).Count(&count)
	if tx.Error != nil {
		return 0, tx.Error
	}
	return count, nil
}

func SystemInfo() (*output.PanelSettings, error) {
	port := app.ONE_CONFIG.System.Port
	u := models.User{}
	tx := app.DB().Model(&u).First(&u)
	if tx.Error != nil {
		return nil, tx.Error
	}
	s := models.System{}
	tx = app.DB().Model(&s).First(&s)
	if tx.Error != nil {
		return nil, tx.Error
	}
	access, err := accessservice.NewService(app.DB()).LoadUserPermissions(u.ID)
	if err != nil {
		return nil, err
	}
	info := &output.PanelSettings{
		Port: port,
		User: output.UserSummary{
			ID:         u.ID,
			Username:   u.Username,
			IsAdmin:    access.IsSuperAdmin,
			FirstJoin:  u.FirstJoin,
			CreateTime: u.CreateTime,
		},
		Title: NormalizePanelTitle(s.Title),
	}
	return info, nil
}

func UpdateSystemPort(port string) error {
	current, err := loadStoredPanelConfig()
	if err != nil {
		return err
	}
	_, err = UpdatePanelNetwork(UpdatePanelNetworkRequest{
		BindAddress:          current.BindAddress,
		HTTPPort:             strings.TrimSpace(port),
		HTTPSEnabled:         current.HTTPSEnabled,
		HTTPSPort:            current.HTTPSPort,
		HTTPSCertificateFile: current.CertificateFile,
		HTTPSPrivateKeyFile:  current.PrivateKeyFile,
		TrustedProxies:       current.TrustedProxies,
	})
	return err
}

func UpdateUser(userID int64, username string) error {
	username = strings.TrimSpace(username)
	if err := utils.ValidateUsername(username); err != nil {
		return err
	}
	u := models.User{}
	tx := app.DB().Where("id = ?", userID).First(&u)
	if tx.Error != nil {
		return tx.Error
	}
	u.Username = username
	tx = app.DB().Updates(u)
	if tx.Error != nil {
		return tx.Error
	}
	return nil
}

// ResetOtherUserPassword uses the same target-reset capability as the user
// management endpoint. The caller's password authenticates the actor only.
func ResetOtherUserPassword(actorID, targetID int64, currentPassword, newPassword string) (string, error) {
	actorAccess, err := accessservice.NewService(app.DB()).LoadUserPermissions(actorID)
	if err != nil {
		return "", err
	}
	if !actorAccess.IsSuperAdmin {
		return "", errors.New("只有超级管理员可以重置其他用户的密码")
	}
	if actorID <= 0 || targetID <= 0 || actorID == targetID {
		return "", errors.New("目标用户无效")
	}
	if err := validatePasswordStrength(newPassword); err != nil {
		return "", err
	}
	var actor, target models.User
	if err := app.DB().First(&actor, actorID).Error; err != nil {
		return "", err
	}
	if actor.MustChangePassword || !crypto.CheckPasswordHash(currentPassword, actor.Password) {
		return "", ErrCurrentPasswordInvalid
	}
	if err := app.DB().First(&target, targetID).Error; err != nil {
		return "", err
	}
	if err := accessservice.NewService(app.DB()).ResetUserPassword(targetID, newPassword); err != nil {
		return "", err
	}
	return target.Username, nil
}

func ResetPassword(userID int64, currentPassword, newPassword string) error {
	// 验证密码强度
	if err := validatePasswordStrength(newPassword); err != nil {
		return err
	}

	// 加密密码
	hashedPassword, err := crypto.HashPassword(newPassword)
	if err != nil {
		return fmt.Errorf("failed to hash password: %v", err)
	}
	return app.DB().Transaction(func(tx *gorm.DB) error {
		var u models.User
		if err := tx.Where("id = ?", userID).First(&u).Error; err != nil {
			return err
		}
		if !u.MustChangePassword && !crypto.CheckPasswordHash(currentPassword, u.Password) {
			return ErrCurrentPasswordInvalid
		}
		nextVersion := u.EffectiveSecurityVersion() + 1
		if err := tx.Model(&models.User{}).Where("id = ?", userID).Updates(map[string]interface{}{
			"password":               hashedPassword,
			"must_change_password":   false,
			"password_change_reason": "",
			"security_version":       nextVersion,
		}).Error; err != nil {
			return err
		}
		now := time.Now().UTC()
		return tx.Model(&models.UserSession{}).
			Where("user_id = ? AND revoked_at IS NULL", userID).
			Updates(map[string]interface{}{
				"revoked_at": now, "revocation_reason": "password_changed",
			}).Error
	})
}

// NormalizePanelTitle keeps aliases plain text in both browser titles and UI.
// Existing stored markup is normalized on reads without rewriting history.
func NormalizePanelTitle(title string) string {
	tokenizer := htmlparser.NewTokenizer(strings.NewReader(title))
	var text strings.Builder
	skip := false
	for {
		switch tokenizer.Next() {
		case htmlparser.ErrorToken:
			if tokenizer.Err() == io.EOF {
				return strings.TrimSpace(text.String())
			}
			return ""
		case htmlparser.StartTagToken:
			name, _ := tokenizer.TagName()
			if string(name) == "script" || string(name) == "style" {
				skip = true
			}
		case htmlparser.EndTagToken:
			name, _ := tokenizer.TagName()
			if string(name) == "script" || string(name) == "style" {
				skip = false
			}
		case htmlparser.TextToken:
			if !skip {
				text.Write(tokenizer.Text())
			}
		}
	}
}

func UpdateSystemTitle(title string) error {
	title = NormalizePanelTitle(title)
	if title == "" {
		return core.NewFieldError(core.ErrBadRequest, "面板别名不能为空", "title")
	}
	if utf8.RuneCountInString(title) > 64 {
		return core.NewFieldError(core.ErrBadRequest, "面板别名不能超过64个字符", "title")
	}
	s := models.System{}
	tx := app.DB().Model(&s).First(&s)
	if tx.Error != nil {
		return tx.Error
	}
	s.Title = title
	tx = app.DB().Updates(s)
	if tx.Error != nil {
		return tx.Error
	}
	return nil
}

func GetInfo() (*models.System, error) {
	s := models.System{}
	tx := app.DB().Model(&s).First(&s)
	if tx.Error != nil {
		return nil, tx.Error
	}
	s.Title = NormalizePanelTitle(s.Title)
	return &s, nil
}

// validatePasswordStrength 验证密码强度
func validatePasswordStrength(password string) error {
	if len(password) < 8 {
		return newPasswordStrengthError("密码长度不能少于 8 个字符")
	}

	if len(password) > 128 {
		return newPasswordStrengthError("密码长度不能超过 128 个字符")
	}

	var (
		hasUpper   = false
		hasLower   = false
		hasNumber  = false
		hasSpecial = false
	)

	for _, char := range password {
		switch {
		case unicode.IsUpper(char):
			hasUpper = true
		case unicode.IsLower(char):
			hasLower = true
		case unicode.IsNumber(char):
			hasNumber = true
		case unicode.IsPunct(char) || unicode.IsSymbol(char):
			hasSpecial = true
		}
	}

	if !hasUpper {
		return newPasswordStrengthError("密码必须包含至少一个大写字母")
	}
	if !hasLower {
		return newPasswordStrengthError("密码必须包含至少一个小写字母")
	}
	if !hasNumber {
		return newPasswordStrengthError("密码必须包含至少一个数字")
	}
	if !hasSpecial {
		return newPasswordStrengthError("密码必须包含至少一个特殊字符")
	}

	// 检查常见弱密码
	commonPasswords := []string{
		"password", "123456", "123456789", "12345678", "12345", "1234567",
		"admin", "administrator", "root", "user", "test", "guest",
	}

	for _, common := range commonPasswords {
		if matched, _ := regexp.MatchString("(?i)"+common, password); matched {
			return newPasswordStrengthError("密码不能包含 123456、password、admin 等常见弱密码片段")
		}
	}

	return nil
}
