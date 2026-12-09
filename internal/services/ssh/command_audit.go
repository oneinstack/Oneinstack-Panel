package ssh

import (
	"bufio"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Readline disables PTY ECHO even while reading a normal shell command. A
// dedicated shell-to-Panel pipe avoids confusing that mode with a password
// prompt. The managed shell waits for persistence before running each command;
// passwords read by child programs never pass through this channel.
func terminalCommandAudit(command *exec.Cmd, session *TerminalSession) (func(), error) {
	commands, childCommands, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	childAcknowledgements, acknowledgements, err := os.Pipe()
	if err != nil {
		commands.Close()
		childCommands.Close()
		return nil, err
	}
	command.ExtraFiles = []*os.File{childCommands, childAcknowledgements}
	command.Env = append(command.Env, "ONEINSTACK_TERMINAL_AUDIT=pipe")
	close := func() {
		commands.Close()
		childCommands.Close()
		childAcknowledgements.Close()
		acknowledgements.Close()
	}
	go func() {
		defer commands.Close()
		defer acknowledgements.Close()
		scanner := bufio.NewScanner(commands)
		scanner.Buffer(make([]byte, 4096), 128<<10)
		var pending uint64
		for scanner.Scan() {
			err := auditTerminalFrame(session, scanner.Text(), &pending)
			if err != nil {
				_, _ = io.WriteString(acknowledgements, "DENIED\n")
				return
			}
			if _, err := io.WriteString(acknowledgements, "OK\n"); err != nil {
				return
			}
		}
	}()
	return close, nil
}

func auditTerminalFrame(session *TerminalSession, frame string, pending *uint64) error {
	fields := strings.Split(frame, "\t")
	if len(fields) != 4 {
		return errors.New("invalid terminal audit frame")
	}
	id, err := strconv.ParseUint(fields[1], 10, 64)
	if err != nil || id == 0 {
		return errors.New("invalid terminal command id")
	}
	decode := func(value string, limit int) (string, error) {
		data, err := base64.StdEncoding.DecodeString(value)
		if err != nil || len(data) > limit || !utf8.Valid(data) {
			return "", errors.New("invalid terminal audit payload")
		}
		return string(data), nil
	}
	switch fields[0] {
	case "submit":
		if *pending != 0 {
			return errors.New("terminal command completion is missing")
		}
		directory, err := decode(fields[2], 4096)
		if err != nil {
			return err
		}
		command, err := decode(fields[3], terminalReadLimit)
		if err != nil {
			return err
		}
		if err := session.auditCommandSubmit(id, directory, command); err != nil {
			return err
		}
		*pending = id
	case "complete":
		if *pending != id {
			return errors.New("terminal command completion does not match")
		}
		exitCode, err := strconv.Atoi(fields[2])
		if err != nil || exitCode < 0 || exitCode > 255 {
			return errors.New("invalid terminal exit code")
		}
		directory, err := decode(fields[3], 4096)
		if err != nil {
			return err
		}
		outcome := "success"
		if exitCode != 0 {
			outcome = "failure"
		}
		if err := session.manager.appendAudit(session, "terminal.command.complete", outcome,
			fmt.Sprintf("commandId=%d exitCode=%d cwd=%s", id, exitCode, terminalAuditDirectory(directory))); err != nil {
			return err
		}
		*pending = 0
	default:
		return errors.New("unsupported terminal audit frame")
	}
	return nil
}
