//go:build linux

package system

import (
	"context"
	"errors"
	"fmt"
	"golang.org/x/sys/unix"
	"os"
	"strconv"
	"strings"
)

type linuxProcessHandle struct{ fd int }

func processStartToken(pid int32) (string, error) {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return "", ErrProcessNotAvailable
	}
	close := strings.LastIndexByte(string(data), ')')
	if close < 0 {
		return "", ErrProcessNotAvailable
	}
	fields := strings.Fields(string(data[close+1:]))
	if len(fields) < 20 {
		return "", ErrProcessNotAvailable
	}
	if _, err := strconv.ParseUint(fields[19], 10, 64); err != nil {
		return "", ErrProcessNotAvailable
	}
	return fields[19], nil
}
func openProcessHandle(expected ProcessIdentity) (processHandle, error) {
	fd, err := unix.PidfdOpen(int(expected.PID), 0)
	if errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EINVAL) {
		return nil, ErrProcessControlUnsupported
	}
	if err != nil {
		return nil, ErrProcessNotAvailable
	}
	current, err := processIdentity(context.Background(), expected.PID)
	if err != nil || current != expected {
		unix.Close(fd)
		return nil, ErrProcessIdentityChanged
	}
	return &linuxProcessHandle{fd: fd}, nil
}
func (h *linuxProcessHandle) Signal(force, stop, resume bool) error {
	signal := unix.SIGTERM
	if force {
		signal = unix.SIGKILL
	}
	if stop {
		signal = unix.SIGSTOP
	}
	if resume {
		signal = unix.SIGCONT
	}
	err := unix.PidfdSendSignal(h.fd, signal, nil, 0)
	if errors.Is(err, unix.ESRCH) {
		return nil
	}
	return err
}
func (h *linuxProcessHandle) Exited() bool {
	fds := []unix.PollFd{{Fd: int32(h.fd), Events: unix.POLLIN}}
	_, err := unix.Poll(fds, 0)
	return err == nil && fds[0].Revents&(unix.POLLIN|unix.POLLHUP) != 0
}
func (h *linuxProcessHandle) Close() error { return unix.Close(h.fd) }

func processControlCapability() (bool, string) {
	fd, err := unix.PidfdOpen(os.Getpid(), 0)
	if err != nil {
		return false, ErrProcessControlUnsupported.Error()
	}
	defer unix.Close(fd)
	// Signal 0 checks support and access without sending a signal.
	if err := unix.PidfdSendSignal(fd, 0, nil, 0); err != nil {
		return false, ErrProcessControlUnsupported.Error()
	}
	return true, ""
}
