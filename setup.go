package main

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"
)

// setup asks on stdin; one reader so buffered answers aren't lost between questions.
var setupIn = bufio.NewReader(os.Stdin)

func ok(s string)   { fmt.Printf("  \033[32m✓\033[0m %s\n", s) }
func warn(s string) { fmt.Printf("  \033[33m!\033[0m %s\n", s) }
func step(s string) { fmt.Printf("\n\033[1m%s\033[0m\n", s) }

// ask repeats the question until the answer (or def, if empty) matches re in full.
func ask(q, def, re string) string {
	valid := regexp.MustCompile(`^(?:` + re + `)$`)
	for {
		if def != "" {
			fmt.Printf("  %s [%s]: ", q, def)
		} else {
			fmt.Printf("  %s: ", q)
		}
		line, err := setupIn.ReadString('\n')
		if a := strings.TrimSpace(line); a != "" {
			def = a
		} else if err != nil {
			fmt.Println()
			fmt.Fprintln(os.Stderr, "no input: setup needs a terminal")
			os.Exit(1)
		}
		if valid.MatchString(def) {
			return def
		}
		warn("not valid, try again")
		def = ""
	}
}

func confirm(q string) bool { return strings.HasPrefix(strings.ToLower(ask(q, "Y", `[YyNn].*`)), "y") }

// askSecret reads a line with the terminal's echo off.
func askSecret(q string) string {
	stty := func(arg string) {
		cmd := exec.Command("stty", arg)
		cmd.Stdin = os.Stdin
		cmd.Run() // not a terminal: the answer just shows
	}
	fmt.Printf("  %s: ", q)
	stty("-echo")
	line, _ := setupIn.ReadString('\n')
	stty("echo")
	fmt.Println()
	return strings.TrimSpace(line)
}

// activeHasProject is true if the active gh account (the only one, on older gh) has the project scope.
func activeHasProject(status string) bool {
	for _, acct := range strings.Split(status, "Logged in to")[1:] {
		if !strings.Contains(acct, "Active account: false") {
			return strings.Contains(acct, "'project'")
		}
	}
	return false
}

func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func out(args ...string) string { o, _ := run(args...); return strings.TrimSpace(o) }

// interactive runs a command attached to the terminal (it may prompt).
func interactive(env []string, args ...string) error {
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.Dir = appRoot
	cmd.Env = append(os.Environ(), env...)
	return cmd.Run()
}

// copilotLoggedIn is true if Copilot CLI has a stored login or a token in the environment (which it prefers).
func copilotLoggedIn(home string) bool {
	for _, v := range []string{"COPILOT_GITHUB_TOKEN", "GH_TOKEN", "GITHUB_TOKEN"} {
		if os.Getenv(v) != "" {
			return true
		}
	}
	data, _ := os.ReadFile(filepath.Join(home, ".copilot", "config.json"))
	return regexp.MustCompile(`"lastLoggedInUser"\s*:\s*\{`).Match(data)
}

// updateSettings sets keys in the TOML file at path and keeps the other keys in it. Comments are lost.
func updateSettings(path string, set map[string]any) error {
	all := map[string]any{}
	if _, err := toml.DecodeFile(path, &all); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	for k, v := range set {
		all[k] = v
	}
	var b strings.Builder
	b.WriteString("# Your own settings, written by agentctl setup. Overrides config.toml (git-ignored).\n")
	if err := toml.NewEncoder(&b).Encode(all); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(b.String()), 0o644)
}

func setupMain() error {
	cfg, err := loadConfig() // your current settings are the defaults below
	if err != nil {
		return err
	}
	_, statErr := os.Stat(filepath.Join(appRoot, "config.local.toml"))
	configured := statErr == nil
	step("1/7 Agent")
	fmt.Println("  The coding agent that turns tickets into PRs: Claude Code, GitHub Copilot CLI or OpenAI Codex.")
	agent := ask("Agent (claude, copilot or codex)", cfg.Agent, agentClaude+"|"+agentCopilot+"|"+agentCodex)

	step("2/7 Tools")
	for _, t := range []string{"git", "gh", "go", agent, "docker", "stty"} {
		if _, err := exec.LookPath(t); err != nil {
			return fmt.Errorf("%s is not installed", t)
		}
	}
	if err := checkProvider(agent); err != nil {
		return err
	}
	if _, err := run("docker", "compose", "version"); err != nil {
		return errors.New("docker compose (v2) is not available")
	}
	ok("git, gh, go, " + agent + ", docker")
	home, _ := os.UserHomeDir()

	step("3/7 Logins")
	status, err := exec.Command("gh", "auth", "status").CombinedOutput() // older gh prints it to stderr
	if err != nil {
		return errors.New("gh is not logged in: run gh auth login")
	}
	if activeHasProject(string(status)) {
		ok("gh has the project scope")
	} else {
		warn("gh lacks the project scope (needed to read the board)")
		if !confirm("Run gh auth refresh -s project now?") || interactive(nil, "gh", "auth", "refresh", "-s", "project") != nil {
			return errors.New("add it with: gh auth refresh -s project")
		}
	}
	login := out("gh", "api", "user", "-q", ".login")
	ok("GitHub user: " + login)
	if agent == agentClaude && !strings.Contains(out("claude", "auth", "status"), `"loggedIn": true`) {
		return errors.New("claude is not logged in: run claude, then /login")
	}
	if agent == agentCopilot && !copilotLoggedIn(home) {
		return errors.New("copilot is not logged in: run copilot login")
	}
	if agent == agentCodex {
		if err := exec.Command("codex", "login", "status").Run(); err != nil {
			return errors.New("codex is not logged in: run codex login")
		}
	}
	ok(agent + " is logged in")
	for _, k := range []string{"name", "email"} {
		if v := out("git", "config", "--global", "user."+k); v != "" {
			ok(fmt.Sprintf("git user.%s: %s (the bot commits as you)", k, v))
		} else if _, err := run("git", "config", "--global", "user."+k, ask("git user."+k+" for the bot's commits (sets it globally)", "", `.+`)); err != nil {
			return err
		}
	}

	step("4/7 Settings (config.local.toml)")
	fmt.Println("  Press Enter to keep the value in brackets.")
	fmt.Println("  Use your GitHub username as the only allowed labeler so only you can queue tickets.")
	labelers := login
	if configured && len(cfg.AllowedLabelers) > 0 {
		labelers = strings.Join(cfg.AllowedLabelers, ", ")
	}
	labelers = ask("Allowed labelers, comma separated", labelers, `[\w-]+(\s*,\s*[\w-]+)*`)
	owner := cfg.ProjectOwner
	if owner == "" {
		owner = login
	}
	number := ""
	if cfg.ProjectNumber > 0 {
		number = fmt.Sprint(cfg.ProjectNumber)
	}
	settings := map[string]any{"agent": agent, "allowed_labelers": splitList(labelers)}
	settings["project_owner"] = ask("Project board owner (your GitHub username)", owner, `[\w-]+`)
	settings["project_number"], _ = strconv.Atoi(ask("Project board number (from its URL: .../projects/<number>)", number, `[1-9]\d*`))
	settings["allowed_repos"] = splitList(ask("Repos the bot may work in (owner/name), comma separated",
		strings.Join(cfg.AllowedRepos, ", "), `[\w-]+/[\w.-]+(\s*,\s*[\w-]+/[\w.-]+)*`))
	model := map[string]string{agentCodex: "default", agentClaude: "opus", agentCopilot: "claude-opus-5.5"}[agent]
	if configured && cfg.Agent == agent && cfg.OrchestratorModel != "" {
		model = cfg.OrchestratorModel
	}
	if agent == agentCodex {
		settings["orchestrator_model"] = ask("Codex model (default or a model ID)", model, `[\w.-]+`)
		settings["codex_timeout_minutes"], _ = strconv.Atoi(ask("Codex timeout per run in minutes (no spending cap)", fmt.Sprint(cfg.CodexTimeoutMinutes), `[1-9]\d{0,3}`))
	} else if agent == agentCopilot {
		settings["orchestrator_model"] = ask("Orchestrator model (a Copilot model id, or auto)", model, `[\w.-]+`)
		credits := "1000"
		if configured && cfg.MaxAICredits > 0 {
			credits = fmt.Sprint(cfg.MaxAICredits)
		}
		settings["max_ai_credits"], _ = strconv.Atoi(ask(fmt.Sprintf("Max AI credits per run (at least %d)", copilotMinCredits), credits, `[3-9]\d|\d{3,}`))
	} else {
		settings["orchestrator_model"] = ask("Orchestrator model (opus, sonnet or a full model id)", model, `[\w.-]+`)
		budget := "10"
		if configured && cfg.MaxBudgetUSD != nil {
			budget = fmt.Sprint(cfg.MaxBudgetUSD)
		}
		settings["max_budget_usd"], _ = strconv.ParseFloat(ask("Max spend per run, USD", budget, `\d+(\.\d+)?`), 64)
	}
	if err := updateSettings(filepath.Join(appRoot, "config.local.toml"), settings); err != nil {
		return err
	}
	ok("wrote config.local.toml")

	step("5/7 Board secrets (.env)")
	env := filepath.Join(appRoot, ".env")
	current, err := os.ReadFile(env)
	// a .env written for copilot has no Claude token: Claude's Explain page needs one
	keepable := err == nil && (agent != agentClaude || regexp.MustCompile(`(?m)^CLAUDE_CODE_OAUTH_TOKEN=\S`).Match(current))
	if !keepable || !confirm(".env exists. Keep it?") {
		token := ""
		if agent == agentClaude {
			fmt.Println("  The board's Explain page asks Claude about PRs. It needs a long-lived token:")
			fmt.Println("  run 'claude setup-token' in another terminal and paste the token here (input is hidden).")
			token = askSecret("CLAUDE_CODE_OAUTH_TOKEN")
			for !regexp.MustCompile(`^[\w-]+$`).MatchString(token) {
				warn("that doesn't look like a token, try again")
				token = askSecret("CLAUDE_CODE_OAUTH_TOKEN")
			}
		} else if agent == agentCopilot {
			fmt.Println("  The board's Explain page asks Copilot about PRs, signed in with your gh token: no token to paste.")
		}
		body := fmt.Sprintf("# Written by agentctl setup (git-ignored). GH_TOKEN is not stored here: pass it on docker compose up.\n"+
			"BOARD_USER=%d:%d\nCLAUDE_CODE_OAUTH_TOKEN=%s\n", os.Getuid(), os.Getgid(), token)
		os.Remove(env) // WriteFile keeps an existing file's mode: start fresh so it is 0600
		if err := os.WriteFile(env, []byte(body), 0o600); err != nil {
			return err
		}
		ok("wrote .env (only you can read it)")
	}

	step("6/7 CLI (agentctl)")
	if _, err := runIn(appRoot, "go", "test", "./..."); err != nil {
		return fmt.Errorf("self-check failed: %w", err)
	}
	ok("self-check passed")
	bin := filepath.Join(home, ".local", "bin")
	link := filepath.Join(bin, "agentctl")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		return err
	}
	target := filepath.Join(appRoot, "agentctl")
	if err := os.Symlink(target, link); err == nil {
		ok("linked ~/.local/bin/agentctl")
	} else if current, _ := os.Readlink(link); current == target {
		ok("~/.local/bin/agentctl links here")
	} else if errors.Is(err, os.ErrExist) {
		warn("~/.local/bin/agentctl already exists and is not this copy: left as it is. Run this one as " + target)
	} else {
		return err
	}
	if !strings.Contains(":"+os.Getenv("PATH")+":", ":"+bin+":") {
		warn("~/.local/bin is not on your PATH: add it in your shell profile")
	}

	step("7/7 Board (Docker)")
	// before Docker does: it creates a missing mount folder as root, and then agentctl run can't write there
	if err := os.MkdirAll(cfg.WorkDir, 0o755); err != nil {
		return err
	}
	if confirm("Build and start the board now?") {
		if err := interactive([]string{"GH_TOKEN=" + out("gh", "auth", "token")}, "docker", "compose", "up", "-d", "--build", "--remove-orphans"); err != nil {
			return err
		}
		ok("board running on http://localhost:8766")
	} else {
		warn("start it later with: GH_TOKEN=$(gh auth token) docker compose up -d --build")
	}

	step("Done")
	if agent == agentCodex {
		fmt.Println("  For Explain, sign in once after starting the board: docker compose exec board codex login --device-auth")
	}
	fmt.Println("  Label a ticket 'bot' on the project board, then run: agentctl run")
	fmt.Println("  See all tickets: agentctl    Stop a run: agentctl stop <ticket>")
	return nil
}
