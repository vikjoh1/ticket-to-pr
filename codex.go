package main

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// Codex edits the checkout. Only agentctl publishes the resulting diff.
func codexCommand(ctx context.Context, model, prompt string, explain, readOnly bool) *exec.Cmd {
	sandbox, schema := "workspace-write", "result.schema.json"
	if readOnly {
		sandbox = "read-only"
	}
	if explain {
		sandbox, schema = "read-only", "explain.schema.json"
	}
	args := []string{"exec", "--ephemeral", "--no-subagents", "--ignore-user-config", "--web-search", "disabled",
		"--sandbox", sandbox, "--output-schema", filepath.Join(appRoot, schema)}
	if explain {
		args = append(args, "--skip-git-repo-check")
	} else {
		args = append(args, "--json")
	}
	if model != "" && model != "default" {
		args = append(args, "--model", model)
	}
	cmd := exec.CommandContext(ctx, agentCodex, append(args, "-")...)
	cmd.Stdin = strings.NewReader(prompt)
	// The npm launcher can spawn a native child that holds the JSON stream open.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 5 * time.Second
	cmd.Env = []string{"KUBECONFIG=" + os.DevNull}
	for _, kv := range os.Environ() {
		key, _, _ := strings.Cut(kv, "=")
		switch key {
		case "PATH", "HOME", "USER", "LOGNAME", "LANG", "LC_ALL", "TMPDIR", "CODEX_HOME", "XDG_RUNTIME_DIR", "XDG_CONFIG_HOME", "DBUS_SESSION_BUS_ADDRESS", "SSL_CERT_FILE", "SSL_CERT_DIR":
			cmd.Env = append(cmd.Env, kv)
		}
	}
	return cmd
}

type codexStream struct {
	reply                      string
	completed, failed, command bool
	tokens                     int64
}

func (s *codexStream) event(line []byte) ([][2]string, bool) {
	var e struct {
		Type  string
		Item  struct{ Type, Text, Command string }
		Usage struct {
			Input  int64 `json:"input_tokens"`
			Output int64 `json:"output_tokens"`
		}
	}
	if json.Unmarshal(line, &e) != nil {
		return nil, false
	}
	var activity string
	switch e.Type {
	case "turn.started":
		s.completed = false
		s.reply = ""
		activity = "Working on the ticket"
	case "turn.completed":
		s.completed = true
		s.tokens += e.Usage.Input + e.Usage.Output
	case "turn.failed", "error":
		s.failed = true
		activity = "Turn failed"
	case "item.started":
		if e.Item.Type == "command_execution" {
			s.command = true
			activity = e.Item.Command
		}
	case "item.completed":
		switch e.Item.Type {
		case "agent_message":
			s.reply = e.Item.Text
			activity = e.Item.Text
		case "file_change":
			activity = "Updated files"
		}
	}
	if activity == "" {
		return nil, true
	}
	return [][2]string{{agentCodex, cut(secretText.ReplaceAllString(activity, "[redacted]"), 200)}}, true
}
