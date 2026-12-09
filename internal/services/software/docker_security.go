package software

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"oneinstack/internal/services/scriptregistry"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"
)

type DockerSecurityUpdateError struct {
	Component string
	Version   string
}

func (e *DockerSecurityUpdateError) ErrorCode() string { return "DOCKER_SECURITY_UPDATE_REQUIRED" }
func (e *DockerSecurityUpdateError) Error() string {
	return fmt.Sprintf("%s: %s %s requires the pinned security SDK", e.ErrorCode(), e.Component, e.Version)
}
func (e *DockerSecurityUpdateError) UserMessage(locale string) string {
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(locale)), "en") {
		return "Select a published Docker29.10.1 / Compose5.8.1 security component with updated containerd, runc and static dependencies. Existing services remain available for maintenance."
	}
	return "请选择已发布的 Docker29.10.1 / Compose5.8.1 安全组件包，并同步更新 containerd、runc 及静态依赖；存量服务仍可维护"
}
func validateDockerInstallationVersion(component, version string) error {
	expected := "29.10.1"
	if component == "docker-compose" {
		expected = "5.8.1"
	}
	if version == expected {
		return nil
	}
	return &DockerSecurityUpdateError{Component: component, Version: version}
}

func dockerPackageHasSecuritySource(document scriptregistry.Manifest, softwareVersion string) bool {
	component := document.Component.ID
	if component != "docker" && component != "docker-compose" {
		return true
	}
	floor, expected, artifact := "1.0.26", "29.10.1", "oneinstack-docker-29.10.1-security1-linux-"
	hashes := map[string]string{"amd64": "83f236bb6577860040038a283cadbbf823326eeb94a547f4aac290c22bda63ec", "arm64": "7d4d4eab533eaaaf37990420d6c3ddd457fe477a430c8ef3aca8182f24bca28d"}
	if component == "docker-compose" {
		floor, expected, artifact = "1.0.13", "5.8.1", "oneinstack-compose-5.8.1-security1-linux-"
		hashes = map[string]string{"amd64": "87e3cd9eccd7ad96f91cf1edb4c36c08112a76c8e5a11ba7aa6d7253c86d1f3e", "arm64": "f9e03c1889e0c106dc724418b636011e513fbf9084a749b3bc7274ccd59f2d22"}
	}
	comparison := scriptregistry.ComparePackageVersions(document.Component.Version, floor)
	if comparison < 0 || !regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`).MatchString(document.Component.Version) || softwareVersion != expected || document.Sources == nil {
		return false
	}
	found := false
	for _, source := range document.Sources.Releases {
		if source.SoftwareVersion != expected {
			continue
		}
		hash, ok := hashes[source.Architecture]
		if !ok || source.SHA256 != hash || source.BuildID == "" || !strings.HasSuffix(source.URL, "/"+artifact+source.Architecture+"-r5.tgz") {
			return false
		}
		found = true
	}
	return found
}

// All previews probe the local socket using an empty CLI configuration, so host
// environment/context settings cannot make a remote daemon satisfy dependencies.
func dockerDependencyProbe(ctx context.Context, binary, config string, args ...string) ([]byte, error) {
	command := exec.CommandContext(ctx, binary, append([]string{"--config", config, "--host", "unix:///run/docker.sock"}, args...)...)
	command.WaitDelay = time.Second
	blocked := map[string]bool{"DOCKER_HOST": true, "DOCKER_CONTEXT": true, "DOCKER_TLS": true, "DOCKER_TLS_VERIFY": true, "DOCKER_CERT_PATH": true, "DOCKER_API_VERSION": true, "DOCKER_CONFIG": true}
	for _, variable := range os.Environ() {
		key, _, _ := strings.Cut(variable, "=")
		if !blocked[key] {
			command.Env = append(command.Env, variable)
		}
	}
	return command.Output()
}

func qualifiedComposeEngine(ctx context.Context, binary, config string, serverJSON []byte) bool {
	link, err := os.Readlink("/usr/local/bin/docker")
	if err != nil {
		return false
	}
	root := filepath.Dir(link)
	switch root {
	case "/usr/local/lib/oneinstack/docker/29.10.1-oneinstack-security1-r5/bin",
		"/usr/local/libexec/oneinstack/docker/29.10.1-oneinstack-security1-r5/bin":
	default:
		return false
	}
	expected := map[string]map[string]string{
		"amd64": {
			"containerd":              "cd99cb72f234398e57363783e12f70fb8006f5d652c6176d6486bb60fc15f77b",
			"containerd-shim-runc-v2": "12b0d7bd3081e334ef71c4c977d2a4d1850e63dfa3dec7a59770a5beb52d5e9c",
			"ctr":                     "9a82483c66e32abbce1582c558ddfbee748bf79fcc7727ce72a40e33c059076f",
			"docker":                  "f71558dcbb6c2e028fc5c7cf67270ef6fafd9cc865570b73700d405b2c2ebc02",
			"docker-init":             "31b005e7546cdbb9ec1a376cb064569113da2a9410fb1f2aaf8a3b2427765b7c",
			"docker-proxy":            "136544fc08bbf49e7d485b9435f41038bd89a3f9f37111b22bc6522c47ce17ab",
			"dockerd":                 "6162188dc686f0c538f08ac2a44e285fa910ca0f0926d249ba3935bbe20cc933",
			"runc":                    "8801dd200d265fafdfc0bd1740d1f3b60060fd2826f50c8fa53aff51fd40d18c",
		},
		"arm64": {
			"containerd":              "d95297a26ec502b3c8c0d714761c920299842a2c6a41804fa58c86bbbf615cbf",
			"containerd-shim-runc-v2": "c89d73adcc3beb469358c06f9760c94da6e8f5c90f6716355a085d3f02fce40f",
			"ctr":                     "271e04b63d6f6367dbb0f2ab005a4bbc6a4ba1d40dc5c791565cdd67fc410b77",
			"docker":                  "18ef622cfd90a2790d6eb391e5ec191fe02c80035902b8d14ef1a8e87a9eee7c",
			"docker-init":             "ec361e88a6b6c5fb2a8766e67d4c9e0e3639e044b679d221c1ddfe2f6e65d1cd",
			"docker-proxy":            "034998e1f85079f75ef620d133899631146cf6839bac0127e06fc55fee9fbe9f",
			"dockerd":                 "9cc4bad9172f2b3bbf362fda8bdbf9d7dec25c161eade3ad3f608858a3c009c7",
			"runc":                    "aefabd27d0b618390115646733798899359651f1d9dacba60a1023336952da1d",
		},
	}[runtime.GOARCH]
	if len(expected) != 8 || binary != "/usr/local/bin/docker" {
		return false
	}
	for name, digest := range expected {
		target := filepath.Join(root, name)
		link, err := os.Readlink(filepath.Join("/usr/local/bin", name))
		if err != nil || link != target {
			return false
		}
		info, err := os.Lstat(target)
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0111 == 0 {
			return false
		}
		file, err := os.Open(target)
		if err != nil {
			return false
		}
		hash := sha256.New()
		_, err = io.Copy(hash, file)
		closeErr := file.Close()
		if err != nil || closeErr != nil || fmt.Sprintf("%x", hash.Sum(nil)) != digest {
			return false
		}
	}
	var server struct {
		Version    string
		GitCommit  string
		GoVersion  string
		Components []struct {
			Name    string
			Version string
		}
	}
	if json.Unmarshal(serverJSON, &server) != nil || server.Version != "29.10.1" || server.GitCommit != "54cd494+oneinstack.security1" || server.GoVersion != "go1.27.4" {
		return false
	}
	containerd, runc := false, false
	for _, component := range server.Components {
		containerd = containerd || component.Name == "containerd" && component.Version == "v2.4.3"
		runc = runc || component.Name == "runc" && component.Version == "1.6.0+oneinstack.security1"
	}
	if !containerd || !runc {
		return false
	}
	data, err := dockerDependencyProbe(ctx, binary, config, "info", "--format", "{{json .Runtimes.runc}}")
	var liveRuntime struct {
		Status map[string]string `json:"status"`
	}
	if err != nil || json.Unmarshal(data, &liveRuntime) != nil {
		return false
	}
	var features struct {
		Annotations map[string]string `json:"annotations"`
	}
	if json.Unmarshal([]byte(liveRuntime.Status["org.opencontainers.runtime-spec.features"]), &features) != nil {
		return false
	}
	return features.Annotations["io.github.seccomp.libseccomp.version"] == "2.6.2" && features.Annotations["com.cyphar.pathrs.libpathrs.version"] == "0.2.7" && features.Annotations["org.opencontainers.runc.version"] == "1.6.0+oneinstack.security1"
}
