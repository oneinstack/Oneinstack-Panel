package safe

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"oneinstack/internal/models"
)

// The RHEL/CentOS layout has no netfilter-persistent; a host with
// iptables-save and /etc/sysconfig must expose the sysconfig persistence mode
// instead of being reported as read-only.
func TestIPTablesPersistenceSysconfig(t *testing.T) {
	dir := t.TempDir()
	original := sysconfigIPTablesPath
	sysconfigIPTablesPath = filepath.Join(dir, "iptables")
	t.Cleanup(func() { sysconfigIPTablesPath = original })

	runner := &fakeRunner{paths: map[string]bool{"iptables-save": true}}
	if got := iptablesPersistence(runner); got != iptablesPersistenceSysconfig {
		t.Fatalf("iptablesPersistence = %q, want %q", got, iptablesPersistenceSysconfig)
	}
}

func TestIPTablesPersistencePrefersNetfilter(t *testing.T) {
	runner := &fakeRunner{paths: map[string]bool{
		"netfilter-persistent": true,
		"iptables-save":        true,
	}}
	if got := iptablesPersistence(runner); got != iptablesPersistenceNetfilter {
		t.Fatalf("iptablesPersistence = %q, want %q", got, iptablesPersistenceNetfilter)
	}
}

func TestIPTablesPersistenceUnavailable(t *testing.T) {
	runner := &fakeRunner{paths: map[string]bool{"iptables-save": true}}
	original := sysconfigIPTablesPath
	sysconfigIPTablesPath = filepath.Join(t.TempDir(), "missing", "iptables")
	t.Cleanup(func() { sysconfigIPTablesPath = original })

	if got := iptablesPersistence(runner); got != "" {
		t.Fatalf("iptablesPersistence = %q, want empty", got)
	}
	service := NewService(nil, runner, 8089)
	if _, err := service.ruleOperations(&models.IptablesRule{Protocol: "tcp", Ports: "80", IPs: "1.2.3.4"}); err == nil {
		t.Fatal("ruleOperations accepted a host without any iptables persistence")
	}
}

// A CentOS host must be able to manage rules: the operation path may only
// require a persistence mechanism, not netfilter-persistent specifically.
func TestRuleOperationsAcceptsSysconfigPersistence(t *testing.T) {
	dir := t.TempDir()
	original := sysconfigIPTablesPath
	sysconfigIPTablesPath = filepath.Join(dir, "iptables")
	t.Cleanup(func() { sysconfigIPTablesPath = original })

	runner := &fakeRunner{paths: map[string]bool{"iptables": true, "iptables-save": true}}
	service := NewService(nil, runner, 8089)
	operations, err := service.ruleOperations(&models.IptablesRule{Backend: BackendIPTables, Protocol: "tcp", Ports: "80", IPs: "1.2.3.4", Strategy: "accept"})
	if err != nil {
		t.Fatalf("ruleOperations: %v", err)
	}
	if len(operations) != 1 || operations[0].name != "iptables" {
		t.Fatalf("unexpected operations: %#v", operations)
	}
}

func TestSaveIPTablesSysconfigWritesRules(t *testing.T) {
	dir := t.TempDir()
	original := sysconfigIPTablesPath
	sysconfigIPTablesPath = filepath.Join(dir, "iptables")
	t.Cleanup(func() { sysconfigIPTablesPath = original })

	const dump = "*filter\n:INPUT ACCEPT [0:0]\n-A INPUT -p tcp -m comment --comment oneinstack:x -j ACCEPT\nCOMMIT\n"
	runner := &fakeRunner{
		paths:   map[string]bool{"iptables-save": true},
		outputs: map[string]string{"iptables-save": dump},
	}
	if err := saveIPTablesSysconfig(context.Background(), runner); err != nil {
		t.Fatalf("saveIPTablesSysconfig: %v", err)
	}
	content, err := os.ReadFile(sysconfigIPTablesPath)
	if err != nil {
		t.Fatalf("read saved rules: %v", err)
	}
	if string(content) != dump {
		t.Fatalf("saved rules = %q, want %q", content, dump)
	}
	info, err := os.Stat(sysconfigIPTablesPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0644 {
		t.Fatalf("saved rules mode = %o, want 644", info.Mode().Perm())
	}
	for _, command := range runner.commands {
		if command.name == iptablesPersistenceNetfilter {
			t.Fatal("sysconfig host invoked netfilter-persistent")
		}
	}
}

func TestPersistUsesSysconfigOnCentOS(t *testing.T) {
	dir := t.TempDir()
	original := sysconfigIPTablesPath
	sysconfigIPTablesPath = filepath.Join(dir, "iptables")
	t.Cleanup(func() { sysconfigIPTablesPath = original })

	runner := &fakeRunner{
		paths:   map[string]bool{"iptables-save": true},
		outputs: map[string]string{"iptables-save": "*filter\nCOMMIT\n"},
	}
	service := NewService(nil, runner, 8089)
	if err := service.persist(context.Background(), BackendIPTables); err != nil {
		t.Fatalf("persist: %v", err)
	}
	content, err := os.ReadFile(sysconfigIPTablesPath)
	if err != nil || !strings.Contains(string(content), "COMMIT") {
		t.Fatalf("rules were not persisted: %v %q", err, content)
	}
}
