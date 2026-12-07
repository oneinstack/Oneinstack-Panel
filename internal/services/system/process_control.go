package system

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/shirou/gopsutil/v4/process"
)

const maxTerminationProcesses = 256

var ErrProcessControlUnsupported = errors.New("当前系统或内核不支持安全进程终止；需要 Linux pidfd 能力，请使用受管服务控制或运维控制台")
var ErrProcessIdentityChanged = errors.New("进程身份或子进程集合已变化，请刷新后重新预览")

type ProcessTerminationRequest struct {
	PID        int32 `json:"pid"`
	CreateTime int64 `json:"createTime"`
	Tree       bool  `json:"tree"`
	Force      bool  `json:"force"`
}
type ProcessIdentity struct {
	PID        int32  `json:"pid"`
	PPID       int32  `json:"ppid"`
	Name       string `json:"name"`
	Executable string `json:"executable"`
	CreateTime int64  `json:"createTime"`
	StartToken string `json:"startToken"`
}
type ProcessTerminationPlan struct {
	ProcessTerminationRequest
	Targets  []ProcessIdentity `json:"targets"`
	Revision string            `json:"revision"`
}
type processHandle interface {
	Signal(force, stop, resume bool) error
	Exited() bool
	Close() error
}

func processIdentity(ctx context.Context, pid int32) (ProcessIdentity, error) {
	p, err := process.NewProcess(pid)
	if err != nil {
		return ProcessIdentity{}, ErrProcessNotAvailable
	}
	name, err := p.NameWithContext(ctx)
	if err != nil {
		return ProcessIdentity{}, ErrProcessNotAvailable
	}
	created, err := p.CreateTimeWithContext(ctx)
	if err != nil || created <= 0 {
		return ProcessIdentity{}, ErrProcessNotAvailable
	}
	parent, err := p.PpidWithContext(ctx)
	if err != nil {
		return ProcessIdentity{}, ErrProcessNotAvailable
	}
	executable, err := p.ExeWithContext(ctx)
	if err != nil || executable == "" {
		return ProcessIdentity{}, errors.New("不能结束无法确认可执行文件身份的进程")
	}
	token, err := processStartToken(pid)
	if err != nil {
		return ProcessIdentity{}, err
	}
	return ProcessIdentity{PID: pid, PPID: parent, Name: name, Executable: executable, CreateTime: created, StartToken: token}, nil
}
func protectTerminationTarget(identity ProcessIdentity, ancestors map[int32]bool) error {
	if identity.PID <= 2 || ancestors[identity.PID] {
		return errors.New("不能结束内核、初始化、面板自身或面板的父进程")
	}
	name := strings.ToLower(identity.Name)
	if regexp.MustCompile(`^php(?:-fpm(?:-?[0-9]+(?:\.[0-9]+)*)?|[0-9]+(?:\.[0-9]+)*-fpm)$`).MatchString(name) ||
		regexp.MustCompile(`^php(?:-fpm(?:-?[0-9]+(?:\.[0-9]+)*)?|[0-9]+(?:\.[0-9]+)*-fpm)$`).MatchString(strings.ToLower(filepath.Base(identity.Executable))) {
		return errors.New("该进程属于 PHP-FPM 实例，请通过对应版本的组件服务控制操作")
	}
	for _, protected := range []string{"systemd", "init", "sshd", "sshd-session", "dbus-daemon", "systemd-logind", "systemd-journal", "systemd-udevd", "login", "agetty", "dockerd", "containerd", "mysqld", "mariadbd", "postgres", "redis-server", "nginx", "openresty", "tengine", "httpd", "apache2", "caddy", "php-fpm"} {
		if name == protected || strings.HasPrefix(name, protected+"-") || strings.HasPrefix(name, protected+":") {
			return errors.New("该进程属于关键系统或受管服务，请通过对应组件的服务控制操作")
		}
	}
	executable, _ := os.Executable()
	if executable != "" && identity.Executable == executable {
		return errors.New("不能结束面板进程")
	}
	return nil
}

func PrepareProcessTermination(ctx context.Context, request ProcessTerminationRequest) (ProcessTerminationPlan, error) {
	plan := ProcessTerminationPlan{ProcessTerminationRequest: request}
	if request.PID <= 2 || request.CreateTime <= 0 {
		return plan, errors.New("pid 必须大于 2，createTime 必须为列表中的进程启动时间")
	}
	root, err := processIdentity(ctx, request.PID)
	if err != nil {
		return plan, err
	}
	if root.CreateTime != request.CreateTime {
		return plan, ErrProcessIdentityChanged
	}
	ancestors := map[int32]bool{}
	for pid := int32(os.Getpid()); pid > 0 && !ancestors[pid]; {
		ancestors[pid] = true
		p, err := process.NewProcess(pid)
		if err != nil {
			break
		}
		next, err := p.PpidWithContext(ctx)
		if err != nil {
			break
		}
		pid = next
	}
	if err := protectTerminationTarget(root, ancestors); err != nil {
		return plan, err
	}
	plan.Targets = []ProcessIdentity{root}
	if request.Tree {
		all, err := process.ProcessesWithContext(ctx)
		if err != nil {
			return plan, err
		}
		children := map[int32][]int32{}
		for _, p := range all {
			parent, err := p.PpidWithContext(ctx)
			if err == nil {
				children[parent] = append(children[parent], p.Pid)
			}
		}
		seen := map[int32]bool{request.PID: true}
		for index := 0; index < len(plan.Targets); index++ {
			for _, pid := range children[plan.Targets[index].PID] {
				if seen[pid] {
					return plan, ErrProcessIdentityChanged
				}
				seen[pid] = true
				if len(plan.Targets) >= maxTerminationProcesses {
					return plan, errors.New("进程树超过 256 个进程，请缩小目标范围")
				}
				identity, err := processIdentity(ctx, pid)
				if err != nil {
					return plan, ErrProcessIdentityChanged
				}
				if err := protectTerminationTarget(identity, ancestors); err != nil {
					return plan, err
				}
				plan.Targets = append(plan.Targets, identity)
			}
		}
	}
	// Opening a pidfd during preview detects unsupported older kernels without
	// sending a signal; execution opens and rechecks all descriptors again.
	handle, err := openProcessHandle(root)
	if err != nil {
		return plan, err
	}
	handle.Close()
	sort.Slice(plan.Targets, func(i, j int) bool { return plan.Targets[i].PID < plan.Targets[j].PID })
	data, _ := json.Marshal(struct {
		Request ProcessTerminationRequest
		Targets []ProcessIdentity
	}{request, plan.Targets})
	hash := sha256.Sum256(data)
	plan.Revision = hex.EncodeToString(hash[:])
	return plan, nil
}

func ValidateProcessTermination(ctx context.Context, plan ProcessTerminationPlan) error {
	current, err := PrepareProcessTermination(ctx, plan.ProcessTerminationRequest)
	if err != nil {
		return err
	}
	if current.Revision != plan.Revision {
		return ErrProcessIdentityChanged
	}
	return nil
}

func ExecuteProcessTermination(ctx context.Context, plan ProcessTerminationPlan, log io.Writer) error {
	if err := ValidateProcessTermination(ctx, plan); err != nil {
		return err
	}
	handles := make([]processHandle, 0, len(plan.Targets))
	resumeOnExit := make([]bool, len(plan.Targets))
	defer func() {
		for index, handle := range handles {
			if resumeOnExit[index] {
				_ = handle.Signal(false, false, true)
			}
			_ = handle.Close()
		}
	}()
	// No signal is sent until every reviewed process has a pinned identity.
	for _, identity := range plan.Targets {
		handle, err := openProcessHandle(identity)
		if err != nil {
			return err
		}
		handles = append(handles, handle)
	}
	if plan.Tree {
		// Freeze only this reviewed set, then reject newly forked children. All
		// stopped processes are resumed on every exit path, including cancellation.
		order := make([]int, 0, len(handles))
		for index, identity := range plan.Targets {
			if identity.PID == plan.PID {
				order = append(order, index)
			}
		}
		for index, identity := range plan.Targets {
			if identity.PID != plan.PID {
				order = append(order, index)
			}
		}
		for _, index := range order {
			p, err := process.NewProcess(plan.Targets[index].PID)
			if err != nil {
				return ErrProcessIdentityChanged
			}
			statuses, err := p.StatusWithContext(ctx)
			if err != nil {
				return err
			}
			stopped := false
			for _, status := range statuses {
				if status == "stop" || status == "stopped" || status == "T" {
					stopped = true
				}
			}
			if !stopped {
				if err := handles[index].Signal(false, true, false); err != nil {
					return err
				}
				resumeOnExit[index] = true
			}
		}
		// SIGSTOP delivery is asynchronous. Do not treat a sent signal as a
		// stopped tree; wait for every pinned process before the final census.
		stopCtx, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		for index, identity := range plan.Targets {
			if err := waitProcessStopped(stopCtx, identity, handles[index]); err != nil {
				return err
			}
		}
		if err := ValidateProcessTermination(ctx, plan); err != nil {
			return err
		}
	}
	for index := len(handles) - 1; index >= 0; index-- {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := handles[index].Signal(plan.Force, false, false); err != nil {
			return fmt.Errorf("结束 PID %d 失败: %w", plan.Targets[index].PID, err)
		}
		if plan.Tree {
			_ = handles[index].Signal(false, false, true)
		}
		fmt.Fprintf(log, "已向 PID %d 发送 %s\n", plan.Targets[index].PID, map[bool]string{true: "SIGKILL", false: "SIGTERM"}[plan.Force])
	}
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		remaining := 0
		for _, handle := range handles {
			if !handle.Exited() {
				remaining++
			}
		}
		if remaining == 0 {
			fmt.Fprintf(log, "已确认预览中的 %d 个进程退出\n", len(handles))
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			return fmt.Errorf("仍有 %d 个进程未退出；请刷新，确认后选择强制结束", remaining)
		case <-ticker.C:
		}
	}
}

func waitProcessStopped(ctx context.Context, identity ProcessIdentity, handle processHandle) error {
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		if handle.Exited() {
			return ErrProcessIdentityChanged
		}
		p, err := process.NewProcess(identity.PID)
		if err != nil {
			return ErrProcessIdentityChanged
		}
		statuses, err := p.StatusWithContext(ctx)
		if err != nil {
			return err
		}
		for _, status := range statuses {
			if status == "stop" || status == "stopped" || status == "T" {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("无法确认 PID %d 已冻结，未开始结束操作: %w", identity.PID, ctx.Err())
		case <-ticker.C:
		}
	}
}
