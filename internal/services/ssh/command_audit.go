package ssh

import (
	"bufio"
	"encoding/base64"
	"io"
	"os"
	"os/exec"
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
		for scanner.Scan() {
			line := scanner.Text()
			data, err := base64.StdEncoding.DecodeString(line)
			if err == nil && len(data) <= terminalReadLimit {
				err = session.auditCommand(string(data))
			}
			if err != nil || len(data) > terminalReadLimit {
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
