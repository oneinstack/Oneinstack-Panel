package storage

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	mysqlDriver "github.com/go-sql-driver/mysql"
	"golang.org/x/mod/semver"
	"golang.org/x/sys/unix"
	"gorm.io/gorm"
	"oneinstack/app"
	"oneinstack/internal/models"
)

const managedMySQLSocketPrefix = "oneinstack-managed-v1:"

type managedMySQLSocket struct {
	Socket string
	Binary string
	PID    int
}

func init() {
	mysqlDriver.RegisterDialContext("unix", func(ctx context.Context, addr string) (net.Conn, error) {
		if strings.HasPrefix(addr, managedMySQLSocketPrefix) {
			return dialManagedMySQLSocket(ctx, strings.TrimPrefix(addr, managedMySQLSocketPrefix))
		}
		return (&net.Dialer{}).DialContext(ctx, "unix", addr)
	})
}

// Local sockets are secure transports under MySQL require_secure_transport.
// The kernel peer must be the actual managed service before authentication;
// an untrusted listener at the same pathname cannot collect SQL credentials.
func dialManagedMySQLSocket(ctx context.Context, addr string) (net.Conn, error) {
	if len(addr) > 8192 {
		return nil, errors.New("invalid managed MySQL socket identity")
	}
	b, err := base64.RawURLEncoding.DecodeString(addr)
	var expected managedMySQLSocket
	if err != nil || json.Unmarshal(b, &expected) != nil || expected.PID <= 0 ||
		!filepath.IsAbs(expected.Socket) || !filepath.IsAbs(expected.Binary) {
		return nil, errors.New("invalid managed MySQL socket identity")
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	pid, err := managedMySQLMainPID(ctx)
	if err != nil || pid != expected.PID {
		return nil, errors.New("managed MySQL process changed; retry after checking service state")
	}
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", expected.Socket)
	if err != nil {
		return nil, errors.New("managed MySQL secure local socket is unavailable")
	}
	valid := false
	defer func() {
		if !valid {
			_ = conn.Close()
		}
	}()
	uc, ok := conn.(*net.UnixConn)
	if !ok {
		return nil, errors.New("managed MySQL socket transport is invalid")
	}
	raw, err := uc.SyscallConn()
	if err != nil {
		return nil, errors.New("cannot inspect managed MySQL socket peer")
	}
	var peer *unix.Ucred
	var peerErr error
	if err = raw.Control(func(fd uintptr) { peer, peerErr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED) }); err != nil || peerErr != nil || peer == nil || int(peer.Pid) != expected.PID {
		return nil, errors.New("managed MySQL socket peer does not match the service")
	}
	if err := validateManagedMySQLExecutable(expected.PID, expected.Binary); err != nil {
		return nil, err
	}
	pid, err = managedMySQLMainPID(ctx)
	if err != nil || pid != expected.PID {
		return nil, errors.New("managed MySQL service identity changed")
	}
	valid = true
	return conn, nil
}

func managedMySQLMainPID(ctx context.Context) (int, error) {
	b, err := exec.CommandContext(ctx, "systemctl", "show", "mysql.service", "--property=MainPID", "--all").Output()
	if err != nil {
		return 0, errors.New("cannot inspect managed MySQL service")
	}
	property := strings.TrimSpace(string(b))
	if !strings.HasPrefix(property, "MainPID=") {
		return 0, errors.New("cannot inspect managed MySQL service")
	}
	pid, err := strconv.Atoi(strings.TrimPrefix(property, "MainPID="))
	if err != nil || pid <= 0 {
		return 0, errors.New("managed MySQL service is not running")
	}
	return pid, nil
}

func rootOwnedMySQLFile(path string) (os.FileInfo, error) {
	s, err := os.Lstat(path)
	if err != nil || !s.Mode().IsRegular() || s.Mode().Perm()&0022 != 0 {
		return nil, errors.New("managed MySQL program or configuration is not protected")
	}
	st, ok := s.Sys().(*syscall.Stat_t)
	if !ok || st.Uid != 0 {
		return nil, errors.New("managed MySQL program or configuration is not root owned")
	}
	return s, nil
}

func validateManagedMySQLExecutable(pid int, binary string) error {
	want, err := rootOwnedMySQLFile(binary)
	if err != nil {
		return err
	}
	actual, err := os.Stat(filepath.Join("/proc", strconv.Itoa(pid), "exe"))
	if err != nil || !os.SameFile(want, actual) {
		return errors.New("managed MySQL executable differs from the installed component")
	}
	return nil
}

func configureManagedMySQLTransport(ctx context.Context, s *MysqlOP, cfg *mysqlDriver.Config) (*localMySQLIdentity, error) {
	if !s.ManagedLocal || (s.Addr != "127.0.0.1" && s.Addr != "localhost") || app.DB() == nil {
		return nil, nil
	}
	var installed models.Software
	err := app.DB().Where("installed = ? AND component = ?", true, "mysql").Order("install_time DESC, id DESC").First(&installed).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if installed.Origin == models.SoftwareOriginOneinstackScript || installed.InstalledPackageVersion == "" {
		return nil, nil
	}
	// Earlier package lines may lack the protected runtime metadata contract.
	// Keep their existing TCP behavior until a qualified component upgrade.
	packageVersion := "v" + strings.TrimPrefix(strings.TrimSpace(installed.InstalledPackageVersion), "v")
	floor := map[string]string{"v1": "v1.0.41", "v2": "v2.0.15"}[semver.Major(packageVersion)]
	if floor == "" || !semver.IsValid(packageVersion) || semver.Prerelease(packageVersion) != "" || semver.Compare(packageVersion, floor) < 0 {
		return nil, nil
	}
	var params map[string]string
	if json.Unmarshal([]byte(installed.RuntimeParamsJSON), &params) != nil {
		return nil, errors.New("cannot inspect managed MySQL runtime parameters")
	}
	port := params["mysql-port"]
	if port == "" {
		port = params["port"]
	}
	if port == "" {
		port = "3306"
	}
	if port != s.Port {
		return nil, nil
	}
	portNumber, err := strconv.Atoi(port)
	if err != nil || portNumber <= 0 || portNumber > 65535 {
		return nil, errors.New("managed MySQL port is invalid")
	}
	root := params["install-dir"]
	if !filepath.IsAbs(root) || filepath.Clean(root) != root {
		return nil, errors.New("managed MySQL installation path is unavailable")
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	pid, err := managedMySQLMainPID(ctx)
	if err != nil {
		return nil, err
	}
	binary := filepath.Join(root, "bin", "mysqld")
	if err := validateManagedMySQLExecutable(pid, binary); err != nil {
		return nil, err
	}
	b, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "cmdline"))
	if err != nil {
		return nil, errors.New("cannot inspect managed MySQL options")
	}
	args := strings.Split(string(b), "\x00")
	if os.Getenv("MYSQL_GROUP_SUFFIX") != "" || os.Getenv("MYSQL_HOME") != "" {
		return nil, errors.New("managed MySQL option-file environment requires separate qualification")
	}
	b, err = os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "environ"))
	if err != nil {
		return nil, errors.New("cannot inspect managed MySQL option-file environment")
	}
	for _, entry := range strings.Split(string(b), "\x00") {
		if strings.HasPrefix(entry, "MYSQL_GROUP_SUFFIX=") || strings.HasPrefix(entry, "MYSQL_HOME=") {
			return nil, errors.New("managed MySQL service option-file environment requires separate qualification")
		}
	}
	config, socket := "", ""
	for i, arg := range args {
		name, value, hasValue := strings.Cut(arg, "=")
		switch strings.ReplaceAll(name, "_", "-") {
		case "--defaults-extra-file", "--defaults-group-suffix", "--no-defaults":
			return nil, errors.New("managed MySQL option-file overrides require a separately qualified component profile")
		case "--defaults-file", "--socket":
			if !hasValue && i+1 < len(args) {
				value = args[i+1]
			}
			if strings.ReplaceAll(name, "_", "-") == "--defaults-file" {
				config = value
			} else {
				socket = value
			}
		}
	}
	if config != "/etc/my.cnf" {
		return nil, errors.New("managed MySQL requires the qualified /etc/my.cnf option-file profile")
	}
	if socket == "" {
		if !filepath.IsAbs(config) {
			return nil, errors.New("managed MySQL socket configuration is unavailable")
		}
		if _, err := rootOwnedMySQLFile(config); err != nil {
			return nil, err
		}
		reader := filepath.Join(root, "bin", "my_print_defaults")
		if _, err := rootOwnedMySQLFile(reader); err != nil {
			return nil, err
		}
		b, err := exec.CommandContext(ctx, reader, "--defaults-file="+config, "mysql_cluster", "mysqld", "server", "mysqld-8.0").CombinedOutput()
		if err != nil || len(b) > 65536 {
			return nil, errors.New("cannot read managed MySQL socket configuration")
		}
		for _, line := range strings.Split(string(b), "\n") {
			if line == "" {
				continue
			}
			// The native reader can report a missing include with exit status 0.
			if !strings.HasPrefix(line, "--") {
				return nil, errors.New("cannot read all managed MySQL configuration options; repair native option-reader diagnostics")
			}
			name, value, hasValue := strings.Cut(line, "=")
			name = strings.TrimPrefix(strings.ToLower(strings.ReplaceAll(name, "_", "-")), "--")
			name = strings.TrimPrefix(name, "loose-")
			if name == "socket" && hasValue {
				socket = value
			}
		}
	}
	if !filepath.IsAbs(socket) || filepath.Clean(socket) != socket || len(socket) > 107 {
		return nil, fmt.Errorf("managed MySQL secure local socket is not configured")
	}
	st, err := os.Lstat(socket)
	if err != nil || st.Mode()&os.ModeSocket == 0 {
		return nil, errors.New("managed MySQL secure local socket is unavailable")
	}
	b, err = json.Marshal(managedMySQLSocket{Socket: socket, Binary: binary, PID: pid})
	if err != nil {
		return nil, errors.New("cannot prepare managed MySQL socket identity")
	}
	// Preserve the driver Unix authentication semantics for caching_sha2_password.
	cfg.Net = "unix"
	cfg.Addr = managedMySQLSocketPrefix + base64.RawURLEncoding.EncodeToString(b)
	return &localMySQLIdentity{port: portNumber, version: installed.Version}, nil
}
