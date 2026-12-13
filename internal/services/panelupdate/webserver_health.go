package panelupdate

import (
	"bufio"
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// ephemeralPortFloor keeps transient client/container ports out of the check.
// Anything below it is a service someone deliberately listens on, including
// 80/443 and the Panel port.
const ephemeralPortFloor = 32768

// listeningPorts snapshots the TCP ports in LISTEN state. ss is preferred;
// netstat is the fallback for hosts without iproute2. A host with neither tool
// yields an empty baseline, which skips the check instead of failing the update.
func listeningPorts(ctx context.Context, runner CommandRunner) ([]int, error) {
	if runner == nil {
		return nil, nil
	}
	for _, probe := range []Command{
		{Name: "ss", Args: []string{"-H", "-ltn"}},
		{Name: "netstat", Args: []string{"-ltn"}},
	} {
		output, err := runner.Run(ctx, probe)
		if err == nil {
			return parseListeningPorts(string(output)), nil
		}
	}
	return nil, nil
}

// parseListeningPorts reads the local-address column of ss/netstat output.
// Both put Local Address:Port in field 4; ss puts LISTEN first, netstat last.
func parseListeningPorts(output string) []int {
	seen := make(map[int]struct{})
	scanner := bufio.NewScanner(strings.NewReader(output))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || !strings.Contains(strings.ToUpper(line), "LISTEN") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 4 {
			continue
		}
		local := fields[3]
		index := strings.LastIndex(local, ":")
		if index < 0 {
			continue
		}
		port, err := strconv.Atoi(local[index+1:])
		if err != nil || port <= 0 || port > 65535 || port >= ephemeralPortFloor {
			continue
		}
		seen[port] = struct{}{}
	}
	ports := make([]int, 0, len(seen))
	for port := range seen {
		ports = append(ports, port)
	}
	sort.Ints(ports)
	return ports
}

// verifyListeningPorts fails the update when a port that was listening before
// the switch no longer listens. This catches the "update killed the web server"
// class where the Panel itself is healthy but every site returns nothing.
func (m *Manager) verifyListeningPorts(ctx context.Context, baseline []int) error {
	if len(baseline) == 0 {
		return nil
	}
	current, err := listeningPorts(ctx, m.runner)
	if err != nil {
		return fmt.Errorf("inspect listening ports: %w", err)
	}
	present := make(map[int]struct{}, len(current))
	for _, port := range current {
		present[port] = struct{}{}
	}
	missing := make([]string, 0, len(baseline))
	for _, port := range baseline {
		if _, ok := present[port]; !ok {
			missing = append(missing, strconv.Itoa(port))
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("%w: ports no longer listening after update: %s", ErrHealthCheckFailed, strings.Join(missing, ","))
	}
	return nil
}
