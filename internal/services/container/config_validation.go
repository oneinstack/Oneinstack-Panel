package container

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

var (
	dockerConfigMu                      sync.Mutex
	ErrDockerConfigValidatorUnavailable = errors.New("Docker config validator unavailable")
	ErrDockerRestartFailed              = errors.New("Docker 重启失败")
)

// Reject duplicate keys before unmarshalling silently discards earlier values.
func rejectDuplicateDockerKeys(raw string) error {
	d := json.NewDecoder(strings.NewReader(raw))
	var value func() error
	value = func() error {
		t, err := d.Token()
		if err != nil {
			return err
		}
		delim, compound := t.(json.Delim)
		if !compound {
			return nil
		}
		seen := map[string]bool{}
		for d.More() {
			if delim == '{' {
				key, err := d.Token()
				if err != nil {
					return err
				}
				name, ok := key.(string)
				if !ok {
					return errors.New("object key must be a string")
				}
				if seen[name] {
					return fmt.Errorf("重复的 JSON 字段 %q", name)
				}
				seen[name] = true
			}
			if err := value(); err != nil {
				return err
			}
		}
		_, err = d.Token()
		return err
	}
	if err := value(); err != nil {
		return fmt.Errorf("%w: Docker 配置 JSON 无效：%v", ErrInvalidContainerConfig, err)
	}
	if _, err := d.Token(); err != io.EOF {
		return fmt.Errorf("%w: Docker 配置必须是单个 JSON 对象", ErrInvalidContainerConfig)
	}
	return nil
}

func validateDockerdConfig(ctx context.Context, raw string) error {
	binary, err := exec.LookPath("dockerd")
	if err != nil {
		// Static Docker packages commonly install outside the service PATH.
		for _, candidate := range []string{"/usr/bin/dockerd", "/usr/local/bin/dockerd", "/usr/sbin/dockerd"} {
			if info, e := os.Stat(candidate); e == nil && !info.IsDir() && info.Mode()&0111 != 0 {
				binary = candidate
				break
			}
		}
		if binary == "" {
			return ErrDockerConfigValidatorUnavailable
		}
	}
	f, err := os.CreateTemp("", "one-docker-validate-*.json")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.WriteString(raw); err != nil {
		f.Close()
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, binary, "--validate", "--config-file", f.Name()).CombinedOutput()
	if err != nil {
		if ctx.Err() != nil {
			return ErrDockerConfigValidatorUnavailable
		}
		detail := strings.ReplaceAll(strings.TrimSpace(string(out)), f.Name(), "daemon.json")
		// A daemon diagnostic can quote a URL; never return embedded credentials.
		detail = regexp.MustCompile(`(https?://)[^\s/@]+:[^\s/@]+@`).ReplaceAllString(detail, "${1}[redacted]@")
		if len(detail) > 2048 {
			detail = detail[:2048]
		}
		if detail == "" {
			return ErrDockerConfigValidatorUnavailable
		}
		return fmt.Errorf("%w: dockerd 配置预检失败：%s", ErrInvalidContainerConfig, detail)
	}
	return nil
}

type dockerConfigRollback struct {
	Exists        bool   `json:"exists"`
	Raw           string `json:"raw"`
	PendingDigest string `json:"pendingDigest"`
}

func dockerConfigDigest(raw string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(raw))) }
func dockerRollbackPath() string           { return dockerConfigPath() + ".panel-rollback.json" }

func readDockerRollback() (dockerConfigRollback, error) {
	var state dockerConfigRollback
	b, err := os.ReadFile(dockerRollbackPath())
	if err != nil {
		return state, err
	}
	err = json.Unmarshal(b, &state)
	return state, err
}

func saveValidatedDockerConfig(ctx context.Context, values map[string]any, normalized string) (map[string]any, error) {
	if err := validateDockerdConfig(ctx, normalized); err != nil {
		return nil, err
	}
	previous, exists, err := readDockerConfig()
	if err != nil {
		return nil, err
	}
	state, stateErr := readDockerRollback()
	if stateErr != nil && !errors.Is(stateErr, os.ErrNotExist) {
		return nil, stateErr
	}
	// Keep the original across several saves before applying. An external edit
	// breaks the digest chain and starts a new, explicitly tracked snapshot.
	if stateErr != nil || state.PendingDigest != dockerConfigDigest(previous) {
		state = dockerConfigRollback{Exists: exists, Raw: previous}
	}
	state.PendingDigest = dockerConfigDigest(normalized)
	b, err := json.Marshal(state)
	if err != nil {
		return nil, err
	}
	if err = writeDockerState(b); err != nil {
		return nil, err
	}
	result, err := saveDockerConfig(values, normalized)
	return result, err
}

func writeDockerState(data []byte) error {
	path := dockerRollbackPath()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".docker-rollback-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err = f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

func (s *Service) restartDockerWithRollback(ctx context.Context) error {
	dockerConfigMu.Lock()
	defer dockerConfigMu.Unlock()
	raw, _, err := readDockerConfig()
	if err != nil {
		return err
	}
	// Refuse to stop a healthy daemon for a configuration already known to fail.
	if err = validateDockerdConfig(ctx, raw); err != nil {
		return err
	}
	if err = runDockerServiceAction(ctx, "restart"); err == nil {
		err = s.waitDockerReady(ctx)
	}
	if err == nil {
		_ = os.Remove(dockerRollbackPath())
		return nil
	}
	recoveryCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 45*time.Second)
	defer cancel()
	state, stateErr := readDockerRollback()
	if stateErr != nil || state.PendingDigest != dockerConfigDigest(raw) || validateDockerdConfig(recoveryCtx, state.Raw) != nil {
		return fmt.Errorf("%w：无可用的本次变更前快照或配置已被外部修改；请检查 Docker 服务日志并修复配置后重试", ErrDockerRestartFailed)
	}
	if state.Exists {
		err = atomicWriteDockerConfig(state.Raw)
	} else {
		err = os.Remove(dockerConfigPath())
		if errors.Is(err, os.ErrNotExist) {
			err = nil
		}
	}
	if err == nil {
		err = runDockerServiceAction(recoveryCtx, "restart")
	}
	if err == nil {
		err = s.waitDockerReady(recoveryCtx)
	}
	if err != nil {
		return fmt.Errorf("%w：自动回滚未能恢复服务，请检查 Docker 服务日志；变更前快照已保留", ErrDockerRestartFailed)
	}
	_ = os.Remove(dockerRollbackPath())
	return fmt.Errorf("%w：已恢复变更前配置，Docker 服务已恢复运行；请检查存储、网络及 Docker 服务日志后重新配置", ErrDockerRestartFailed)
}

func (s *Service) waitDockerReady(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	for {
		if s.Runtime(ctx).Available {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
}

func pruneDockerConfigBackups(path string) {
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		return
	}
	prefix := filepath.Base(path) + ".bak."
	pattern := regexp.MustCompile(`^\d{14}(\.\d{9})?$`)
	var names []string
	for _, entry := range entries {
		if entry.Type().IsRegular() && strings.HasPrefix(entry.Name(), prefix) && pattern.MatchString(strings.TrimPrefix(entry.Name(), prefix)) {
			names = append(names, entry.Name())
		}
	}
	sort.Sort(sort.Reverse(sort.StringSlice(names)))
	for i := 5; i < len(names); i++ {
		_ = os.Remove(filepath.Join(filepath.Dir(path), names[i]))
	}
}
