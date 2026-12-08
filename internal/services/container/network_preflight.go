package container

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// ValidateCreateNetwork checks the host device only for a local, rootful Linux
// daemon. Remote/rootless daemon interfaces do not belong to Panel's namespace.
// This is a read-only check: it never restarts Docker or edits existing networks.
func (s *Service) ValidateCreateNetwork(ctx context.Context, networks []string) error {
	usesDefault := len(networks) == 0
	for _, network := range networks {
		usesDefault = usesDefault || strings.TrimSpace(network) == "bridge"
	}
	if !usesDefault || runtime.GOOS != "linux" {
		return nil
	}
	endpoint := os.Getenv("DOCKER_HOST")
	if endpoint == "" || os.Getenv("DOCKER_CONTEXT") != "" {
		out, err := s.run(ctx, "context", "inspect", "--format", "{{json .Endpoints.docker.Host}}")
		if err != nil || json.Unmarshal([]byte(strings.TrimSpace(out)), &endpoint) != nil {
			return errors.New("无法核实 Docker daemon 所在主机，默认 bridge 预检未通过；请检查 Docker context 配置")
		}
	}
	if !strings.HasPrefix(endpoint, "unix://") {
		return nil
	}
	out, err := s.run(ctx, "network", "inspect", "--format", "{{json .}}", "bridge")
	if err != nil {
		return fmt.Errorf("读取 Docker 默认 bridge 网络失败: %w", err)
	}
	var network struct {
		Driver  string            `json:"Driver"`
		Options map[string]string `json:"Options"`
	}
	if json.Unmarshal([]byte(strings.TrimSpace(out)), &network) != nil || network.Driver != "bridge" {
		return errors.New("Docker 默认 bridge 网络信息无效，请检查 daemon 网络配置")
	}
	name := network.Options["com.docker.network.bridge.name"]
	if name == "" {
		name = "docker0"
	}
	if name == "." || name == ".." || filepath.Base(name) != name || len(name) > 15 || strings.ContainsAny(name, "\x00\r\n") {
		return errors.New("Docker 默认 bridge 设备名无效")
	}
	if _, err := os.Stat(filepath.Join("/sys/class/net", name)); err == nil {
		return nil
	} else if !os.IsNotExist(err) {
		return errors.New("无法检查 Docker 默认 bridge 设备，请检查主机权限")
	}
	security, err := s.run(ctx, "info", "--format", "{{json .SecurityOptions}}")
	if err != nil {
		return errors.New("无法核实 Docker rootless 状态，默认 bridge 预检未通过")
	}
	var options []string
	if json.Unmarshal([]byte(strings.TrimSpace(security)), &options) != nil {
		return errors.New("Docker 安全模式响应无效，默认 bridge 预检未通过")
	}
	for _, option := range options {
		if option == "name=rootless" || option == "rootless" {
			return nil
		}
	}
	return &ContainerValidationErrors{Items: []ContainerValidationError{{Field: "networks", Message: "Docker 默认 bridge 设备缺失，尚未创建或启动容器；请先检查 Docker daemon 日志和并行升级任务，或选择健康的自定义网络；如需重启 Docker，请先安排现有容器的维护窗口"}}}
}
