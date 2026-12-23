// agentctl: ticket-to-pr in one binary.
//
//	agentctl                          all tickets, newest first
//	agentctl show TICKET|all [-n 20]  one ticket (or every ticket): fields, last activity lines, guard blocks, log files
//	agentctl stop TICKET              stops the agent run; agentctl run then marks the ticket bot-failed
//	agentctl reset TICKET [--dry-run]  preview or confirm cleanup for one issue
//	agentctl run                      picks one ticket and turns it into a PR
//	agentctl setup                    interactive first-time setup: settings, CLI link, board
//	agentctl board                    live board on http://localhost:8766
//	agentctl guard                    PreToolUse hook that blocks dangerous tool calls (settings.json)
//
// TICKET is "owner/repo#N", "repo#N", just N, or the PR number.
package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
)

// appRoot is the folder holding config.toml, prompts/, plugin/ and lessons/: where the real binary lives.
var appRoot = func() string {
	exe, err := os.Executable()
	if err != nil {
		return "."
	}
	if real, err := filepath.EvalSymlinks(exe); err == nil {
		exe = real
	}
	return filepath.Dir(exe)
}()

type Config struct {
	Kubernetes          Kubernetes `toml:"kubernetes"`
	ProjectOwner        string     `toml:"project_owner"`
	ProjectNumber       int        `toml:"project_number"`
	TriggerLabel        string     `toml:"trigger_label"`
	AllowedLabelers     []string   `toml:"allowed_labelers"`
	ReviewBots          []string   `toml:"review_bots"`
	AllowedRepos        []string   `toml:"allowed_repos"`
	OrchestratorModel   string     `toml:"orchestrator_model"`
	Agent               string     `toml:"agent"` // "claude" (default), "copilot" or "codex"
	CodexTimeoutMinutes int        `toml:"codex_timeout_minutes"`
	MaxBudgetUSD        any        `toml:"max_budget_usd"` // claude: int or float in the file
	MaxAICredits        int        `toml:"max_ai_credits"` // copilot
	WorkDir             string     `toml:"work_dir"`
}

// loadConfig reads config.toml, then config.local.toml on top of it (only the keys it sets).
func loadConfig() (*Config, error) {
	cfg := &Config{}
	if _, err := toml.DecodeFile(filepath.Join(appRoot, "config.toml"), cfg); err != nil {
		return nil, err
	}
	local := filepath.Join(appRoot, "config.local.toml")
	if _, err := os.Stat(local); err == nil {
		if _, err := toml.DecodeFile(local, cfg); err != nil {
			return nil, err
		}
	}
	cfg.WorkDir = expandUser(cfg.WorkDir)
	if cfg.Agent == "" {
		cfg.Agent = agentClaude
	}
	return cfg, nil
}

func expandUser(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		home, _ := os.UserHomeDir()
		return home + p[1:]
	}
	return p
}

func now() string { return time.Now().Format("2006-01-02T15:04:05") }

func logf(format string, a ...any) { fmt.Printf(now()+" "+format+"\n", a...) }

// CmdError is a failed command with its stderr, like Python's CalledProcessError.
type CmdError struct {
	Args   []string
	Stderr string
	Err    error
}

func (e *CmdError) Error() string {
	head := e.Args
	if len(head) > 4 {
		head = head[:4]
	}
	return fmt.Sprintf("command failed: %s...: %v\n%s", strings.Join(head, " "), e.Err, e.Stderr)
}

// run runs a command and returns its stdout. dir "" means the current folder.
func runIn(dir string, args ...string) (string, error) {
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Dir = dir
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return out.String(), &CmdError{args, errb.String(), err}
	}
	return out.String(), nil
}

func run(args ...string) (string, error) { return runIn("", args...) }

// cut shortens s to n characters (not bytes).
func cut(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n])
	}
	return s
}

const usage = `usage: agentctl [status | show TICKET|all [-n N] | stop TICKET | reset TICKET [--dry-run] | kube setup [--dry-run] | kube login | kube status | run | setup | board | guard]
TICKET is "owner/repo#N", "repo#N", just N, or the PR number.`

func main() {
	args := os.Args[1:]
	cmd := "status"
	if len(args) > 0 {
		cmd, args = args[0], args[1:]
	}
	if cmd == "guard" {
		os.Exit(guardMain(os.Stdin)) // before anything else: it must fail closed
	}
	var err error
	switch cmd {
	case "status":
		err = cmdStatus()
	case "show", "stop":
		ticket, n, perr := parseTicketArgs(args)
		if perr != nil {
			fmt.Fprintln(os.Stderr, perr, "\n"+usage)
			os.Exit(2)
		}
		if cmd == "show" {
			err = cmdShow(ticket, n)
		} else {
			err = cmdStop(ticket)
		}
	case "kube":
		err = cmdKube(args)
	case "reset":
		err = cmdReset(args, os.Stdin, os.Stdout)
	case "run":
		err = runMain()
	case "setup":
		err = setupMain()
	case "board":
		err = boardMain()
	case "-h", "--help", "help":
		fmt.Println(usage)
	default:
		fmt.Fprintln(os.Stderr, usage)
		os.Exit(2)
	}
	if err != nil {
		var ce *CmdError
		if errors.As(err, &ce) {
			logf("%v", ce)
		} else {
			fmt.Fprintln(os.Stderr, err)
		}
		os.Exit(1)
	}
}

// parseTicketArgs takes TICKET and an optional "-n N" in any order.
func parseTicketArgs(args []string) (ticket string, n int, err error) {
	n = 20
	for i := 0; i < len(args); i++ {
		switch a := args[i]; {
		case a == "-n" && i+1 < len(args):
			if n, err = strconv.Atoi(args[i+1]); err != nil {
				return "", 0, fmt.Errorf("-n needs a number, got %q", args[i+1])
			}
			i++
		case ticket == "" && !strings.HasPrefix(a, "-"):
			ticket = a
		default:
			return "", 0, fmt.Errorf("unexpected argument %q", a)
		}
	}
	if ticket == "" {
		return "", 0, errors.New("missing TICKET")
	}
	return ticket, n, nil
}
