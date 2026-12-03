package bastion

import (
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"oneinstack/app"
	"oneinstack/internal/models"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

// buildSSHClientConfig 根据服务器的认证方式构建 SSH 客户端配置。
// password 认证使用密码；key 认证读取本地私钥文件。
// 探测与采集共用此函数，避免双轨认证逻辑。
func buildSSHClientConfig(server *models.BastionServer, password string, timeout time.Duration) (*ssh.ClientConfig, error) {
	if server == nil {
		return nil, errors.New("SSH 服务器未配置")
	}
	config := &ssh.ClientConfig{
		User:    server.Username,
		Timeout: timeout,
	}
	switch server.AuthMethod {
	case models.BastionAuthKey:
		path, err := resolvePrivateKeyPath(server)
		if err != nil {
			return nil, err
		}
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() {
			return nil, errors.New("受控私钥文件不存在或不是普通文件")
		}
		key, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("读取私钥文件: %w", err)
		}
		signer, err := ssh.ParsePrivateKey(key)
		if err != nil {
			return nil, fmt.Errorf("解析私钥: %w", err)
		}
		config.Auth = []ssh.AuthMethod{ssh.PublicKeys(signer)}
	default: // BastionAuthPassword 或未指定
		if password == "" {
			return nil, errors.New("密码不能为空")
		}
		config.Auth = []ssh.AuthMethod{ssh.Password(password)}
	}
	callback, err := bastionHostKeyCallback()
	if err != nil {
		return nil, err
	}
	config.HostKeyCallback = callback
	config.HostKeyAlgorithms, err = bastionHostKeyAlgorithms(server, callback)
	if err != nil {
		return nil, err
	}
	return config, nil
}

func bastionKnownHostsPath() string {
	return filepath.Join(app.GetBasePath(), ".ssh", "known_hosts")
}

// Trust is provisioned by the administrator through an independent channel.
// Neither a probe nor a scheduled collection may enroll keys from the network.
func bastionHostKeyCallback() (ssh.HostKeyCallback, error) {
	path := bastionKnownHostsPath()
	directory, err := os.Lstat(filepath.Dir(path))
	if err != nil || !directory.IsDir() || directory.Mode()&os.ModeSymlink != 0 || directory.Mode().Perm()&0022 != 0 {
		return nil, fmt.Errorf("SSH 信任库目录必须是不可被组或其他用户写入的真实目录，请核验服务器公钥后配置 %s", path)
	}
	info, err := os.Lstat(path)
	if err != nil {
		return nil, fmt.Errorf("SSH 主机信任库不可用，请核验服务器公钥后登记到 %s: %w", path, err)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0022 != 0 {
		return nil, errors.New("SSH known_hosts 必须是不可被组或其他用户写入的普通文件")
	}
	verify, err := knownhosts.New(path)
	if err != nil {
		return nil, fmt.Errorf("读取 SSH 主机信任库失败: %w", err)
	}
	return func(hostname string, remote net.Addr, key ssh.PublicKey) error {
		if err := verify(hostname, remote, key); err != nil {
			return fmt.Errorf("SSH 主机密钥未受信任或已变化（%s），请通过可信渠道核验并更新 known_hosts: %w", ssh.FingerprintSHA256(key), err)
		}
		return nil
	}, nil
}

// A server may offer several host keys while known_hosts pins only one.
// Prefer algorithms backed by a matching trusted key, so negotiation does
// not select another, unregistered key before the callback can verify it.
func bastionHostKeyAlgorithms(server *models.BastionServer, verify ssh.HostKeyCallback) ([]string, error) {
	contents, err := os.ReadFile(bastionKnownHostsPath())
	if err != nil {
		return nil, fmt.Errorf("读取 SSH 主机信任库失败: %w", err)
	}
	address := net.JoinHostPort(server.Host, strconv.Itoa(server.Port))
	remote := &net.TCPAddr{IP: net.IPv4zero, Port: server.Port}
	trustedTypes := make(map[string]bool)
	for len(contents) > 0 {
		marker, _, key, _, rest, err := ssh.ParseKnownHosts(contents)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("解析 SSH 主机信任库失败: %w", err)
		}
		contents = rest
		// Use the library callback for hostname, hashed-host and port matching
		// as well as revocation. CA entries keep certificate negotiation below.
		if marker == "" && verify(address, remote, key) == nil {
			trustedTypes[key.Type()] = true
		}
	}
	// Preserve this pinned SSH library's default available algorithm set,
	// including legacy algorithms; host-key verification remains mandatory.
	available := append(ssh.SupportedAlgorithms().HostKeys, ssh.InsecureAlgorithms().HostKeys...)
	var preferred, fallback []string
	for _, algorithm := range available {
		keyType := algorithm
		if algorithm == ssh.KeyAlgoRSASHA256 || algorithm == ssh.KeyAlgoRSASHA512 {
			keyType = ssh.KeyAlgoRSA
		}
		if trustedTypes[keyType] {
			preferred = append(preferred, algorithm)
		} else {
			fallback = append(fallback, algorithm)
		}
	}
	return append(preferred, fallback...), nil
}
