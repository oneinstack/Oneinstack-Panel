package panelupdate

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
)

type listenRunner struct {
	ssOutput      string
	netstatOutput string
	ssPresent     bool
	netstatOnly   bool
}

func (r *listenRunner) Run(_ context.Context, command Command) ([]byte, error) {
	switch command.Name {
	case "ss":
		if !r.ssPresent {
			return nil, errors.New("not found")
		}
		return []byte(r.ssOutput), nil
	case "netstat":
		if !r.netstatOnly {
			return nil, errors.New("not found")
		}
		return []byte(r.netstatOutput), nil
	}
	return nil, errors.New("unexpected command")
}

func TestParseListeningPortsSSOutput(t *testing.T) {
	output := strings.Join([]string{
		"State Recv-Q Send-Q Local Address:Port Peer Address:Port Process",
		"LISTEN 0      511          0.0.0.0:80          0.0.0.0:*",
		"LISTEN 0      511             [::]:443             [::]:*",
		"LISTEN 0      4096       127.0.0.1:8089        0.0.0.0:*",
		"LISTEN 0      128          0.0.0.0:41234       0.0.0.0:*",
		"ESTAB  0      0          10.0.0.1:22         10.0.0.2:51234",
	}, "\n")
	want := []int{80, 443, 8089}
	if got := parseListeningPorts(output); !reflect.DeepEqual(got, want) {
		t.Fatalf("parseListeningPorts = %v, want %v (ephemeral ports must be skipped)", got, want)
	}
}

func TestParseListeningPortsNetstatOutput(t *testing.T) {
	output := strings.Join([]string{
		"Proto Recv-Q Send-Q Local Address           Foreign Address         State",
		"tcp        0      0 0.0.0.0:22              0.0.0.0:*               LISTEN",
		"tcp6       0      0 :::81                   :::*                    LISTEN",
	}, "\n")
	want := []int{22, 81}
	if got := parseListeningPorts(output); !reflect.DeepEqual(got, want) {
		t.Fatalf("parseListeningPorts = %v, want %v", got, want)
	}
}

func TestListeningPortsFallsBackToNetstat(t *testing.T) {
	runner := &listenRunner{
		netstatOnly:   true,
		netstatOutput: "tcp 0 0 0.0.0.0:80 0.0.0.0:* LISTEN\n",
	}
	ports, err := listeningPorts(context.Background(), runner)
	if err != nil {
		t.Fatalf("listeningPorts: %v", err)
	}
	if !reflect.DeepEqual(ports, []int{80}) {
		t.Fatalf("ports = %v, want [80]", ports)
	}
}

func TestVerifyListeningPortsPassesWhenAllPresent(t *testing.T) {
	manager := &Manager{runner: &listenRunner{
		ssPresent: true,
		ssOutput:  "LISTEN 0 511 0.0.0.0:80 0.0.0.0:*\nLISTEN 0 511 0.0.0.0:443 0.0.0.0:*\n",
	}}
	if err := manager.verifyListeningPorts(context.Background(), []int{80, 443}); err != nil {
		t.Fatalf("verifyListeningPorts: %v", err)
	}
}

func TestVerifyListeningPortsFailsOnMissingSitePort(t *testing.T) {
	manager := &Manager{runner: &listenRunner{
		ssPresent: true,
		// 80 survived, 443 disappeared: exactly the "80 all down" class.
		ssOutput: "LISTEN 0 511 0.0.0.0:80 0.0.0.0:*\n",
	}}
	err := manager.verifyListeningPorts(context.Background(), []int{80, 443})
	if err == nil {
		t.Fatal("expected a failure for the missing port")
	}
	if !errors.Is(err, ErrHealthCheckFailed) || !strings.Contains(err.Error(), "443") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestVerifyListeningPortsSkipsEmptyBaseline(t *testing.T) {
	manager := &Manager{runner: &listenRunner{ssPresent: true}}
	if err := manager.verifyListeningPorts(context.Background(), nil); err != nil {
		t.Fatalf("empty baseline must skip the check: %v", err)
	}
}
