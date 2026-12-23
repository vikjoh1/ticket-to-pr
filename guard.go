package main

// agentctl guard: PreToolUse hook that blocks dangerous tool calls by ticket-to-pr's agents (orchestrator and subagents).
//
// Claude Code runs it before every tool call with the call as JSON on stdin. Exit 2 blocks the call and
// tells the agent why. Every block is appended to <work_dir>/guard.jsonl, which agentctl and the board show.
//
// This is a second line behind settings.json (which decides which commands may run at all). It catches
// what the allow list lets through: secrets, writes outside the worktree, publishing, unsafe git, inline code.

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const home = `(?:~|\$HOME|\$\{HOME\}|/home/[^/\s]+|/Users/[^/\s]+|/root)`

var (
	// Credentials and personal config. Matched in file paths and anywhere in a shell command.
	// Ignores case: ~/.SSH is ~/.ssh on macOS.
	secretPaths = regexp.MustCompile(`(?i)` + home + `/\.(?:ssh|aws|azure|kube|docker|gnupg|npmrc|pypirc|cargo/credentials|netrc|git-credentials|config/gh|claude|(?:ba|z)sh_history)` +
		`|/proc/[^/\s]+/environ|config\.local\.toml|\bid_(?:rsa|ed25519|ecdsa)\b`)
	// Secrets in content the agent writes into the repo.
	secretText = regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----|\bgh[pousr]_[A-Za-z0-9]{30,}|\bgithub_pat_\w{30,}` +
		`|\bAKIA[0-9A-Z]{16}\b|\bxox[abp]-[\w-]{20,}|\bAccountKey=[A-Za-z0-9+/=]{40,}|\bsk-ant-[\w-]{20,}`)
	// A word in command position, not an argument.
	cmdPos = "(?:^\\s*|[;&|(`\\n]\\s*|\\bxargs\\s+|\\bexec\\s+)"

	gitPush   = regexp.MustCompile(`\bgit\s+push\b`)
	allowPush = regexp.MustCompile(`^\s+-u\s+origin\s+HEAD\s*(?:$|[;&|\n])`) // the rest of the command after "git push"
)

type bashRule struct {
	re  *regexp.Regexp
	why string
}

var bashRules = []bashRule{
	{secretPaths, "touches credentials or personal config"},
	{regexp.MustCompile(`\bgh\s+auth\b|\b(?:printenv|env)\b\s*(?:$|[|;&>])|\bset\s*(?:$|[|;&>])|\bexport\s+-p\b`),
		"reads tokens or the environment"},
	{regexp.MustCompile(`\b(?:npm|pnpm|yarn)\s+(?:publish|login|adduser|logout|token|owner|dist-tag|unpublish|deprecate)\b` +
		`|\b(?:npm|pnpm)\s+config\s+set\b`),
		"publishes packages or changes registry auth"},
	{regexp.MustCompile(`\bcargo\s+(?:[-+]\S+\s+)*(?:publish|login|logout|owner|yank|install)\b|\buv\s+(?:-\S+\s+)*(?:publish|auth|tool|pip|python|self)\b`),
		"publishes or installs packages outside the repo, or changes registry auth"},
	{regexp.MustCompile(`\buvx\b|\buv\s+run\s[^;&|\n]*--with\b|\bnpx\s+(?:-y|--yes)\b|\bpnpm\s+dlx\b|\bnpm\s+exec\b`),
		"downloads and runs a package that is not in the repo"},
	{regexp.MustCompile(`\bnode\s+(?:--?[\w-]+(?:=\S*)?\s+)*(?:-e|--eval|-p|--print)\b`),
		"runs inline code, which bypasses the command allow list"},
	{regexp.MustCompile(`\bpython[\d.]*\s+(?:-[A-Za-z]+\s+)*-(?:[A-Za-z]*c\b|\s|$)`),
		"runs inline code, which bypasses the command allow list"},
	// Copilot's shell(go) rule allows every go subcommand; these write outside the worktree or fetch code.
	{regexp.MustCompile(cmdPos + `go\s+(?:install|get|env\s+-[wu]|clean\s+(?:\S+\s+)*-modcache)\b|` + cmdPos + `go\s+run\s+(?:\S+\s+)*\S+@`),
		"writes outside the worktree or downloads code (go install/get/env -w/clean -modcache, go run pkg@v)"},
	{regexp.MustCompile(`\bgit\s+(?:config|remote|filter-branch|filter-repo|update-ref|reflog\s+expire|gc\s+--prune)\b|--no-verify\b`),
		unsafeGit},
	{regexp.MustCompile(`\bgh\s+(?:pr\s+(?:merge|close|edit|review|ready)|issue\s+(?:edit|close|delete|transfer|lock)|run\s+(?:rerun|cancel|delete)|api|repo|release|secret|variable|workflow)\b`),
		"a GitHub action only a human may take (merge, edit or close, API calls, repo settings)"},
	{regexp.MustCompile(`\bgit\s+(?:reset\s+--hard|checkout\s+(?:main|master)\b|push\s+(?:-f|--force))`),
		unsafeGit},
	{regexp.MustCompile(`\brm\s+(?:-\w*\s+)*(?:/|~|\$HOME|\.\.)`),
		"deletes outside the worktree"},
	{regexp.MustCompile(cmdPos + `(?:sudo|su|chown|crontab|systemctl|docker|kubectl|az|ssh|scp|nc|ncat|curl|wget)\b`),
		"system or network command"},
}

const unsafeGit = "unsafe git: only `git push -u origin HEAD` may push, no hooks skipped, no config or remote changes"

// resolve is filepath.Abs plus symlinks resolved for the part of the path that exists, like Python's Path.resolve().
func resolve(p string) string {
	p, _ = filepath.Abs(p)
	if real, err := filepath.EvalSymlinks(p); err == nil {
		return real
	}
	parent := filepath.Dir(p)
	if parent == p {
		return p
	}
	return filepath.Join(resolve(parent), filepath.Base(p))
}

func within(p, root string) bool {
	rel, err := filepath.Rel(root, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, "../")
}

func str(m map[string]any, key string) string {
	s, _ := m[key].(string)
	return s
}

// violation is why the call must be blocked, or "". cwd is the run's worktree.
func violation(tool string, inp map[string]any, cwd string) string {
	switch tool {
	case "Read", "Edit", "Write", "MultiEdit", "NotebookEdit", "Glob", "Grep":
		path := str(inp, "file_path")
		for _, k := range []string{"notebook_path", "path"} {
			if path == "" {
				path = str(inp, k)
			}
		}
		if path == "" {
			path = cwd
		}
		if secretPaths.MatchString(expandUser(path)) {
			return path + ": credentials or personal config"
		}
		if tool == "Read" || tool == "Glob" || tool == "Grep" {
			return ""
		}
		real := expandUser(path)
		if !filepath.IsAbs(real) {
			real = filepath.Join(cwd, real)
		}
		real = resolve(real)
		allowed := false
		for _, root := range []string{resolve(cwd), resolve(filepath.Join(appRoot, "lessons")), resolve("/tmp")} {
			allowed = allowed || within(real, root)
		}
		if !allowed {
			return path + ": writes are only allowed in the worktree, lessons/ and /tmp"
		}
		if content, _ := json.Marshal(inp); secretText.Match(content) {
			return path + ": the content contains what looks like a secret or token"
		}
	case "Bash":
		cmd := str(inp, "command")
		quoted := "`" + cut(cmd, 200) + "`: "
		for _, r := range bashRules {
			if r.re.MatchString(cmd) {
				return quoted + r.why
			}
		}
		for _, m := range gitPush.FindAllStringIndex(cmd, -1) {
			if !allowPush.MatchString(cmd[m[1]:]) {
				return quoted + unsafeGit
			}
		}
	case "WebFetch":
		if secretText.MatchString(str(inp, "url")) {
			return "the URL contains what looks like a secret"
		}
	}
	return ""
}

// readsOwnOutput is true for a Read or Grep of this session's saved command output. Claude Code writes long output to
// <transcript path without .jsonl>/tool-results/, which is under ~/.claude and so would count as personal config.
func readsOwnOutput(tool string, inp map[string]any, transcript string) bool {
	path := str(inp, "file_path")
	if tool == "Grep" {
		path = str(inp, "path")
	}
	session, ok := strings.CutSuffix(transcript, ".jsonl")
	if !ok || (tool != "Read" && tool != "Grep") || !filepath.IsAbs(path) || !filepath.IsAbs(session) {
		return false
	}
	return within(resolve(path), filepath.Join(resolve(session), "tool-results"))
}

// guardMain returns the hook's exit code. Anything unexpected blocks (exit 2): exit 1 would let the call through.
func guardMain(stdin io.Reader) (code int) {
	defer func() {
		if r := recover(); r != nil {
			fmt.Fprintf(os.Stderr, "guard error, blocking to be safe: %v\n", r)
			code = 2
		}
	}()
	fail := func(err error) int {
		fmt.Fprintf(os.Stderr, "guard error, blocking to be safe: %v\n", err)
		return 2
	}
	var call struct {
		ToolName   string         `json:"tool_name"`
		ToolInput  map[string]any `json:"tool_input"`
		Cwd        string         `json:"cwd"`
		Transcript string         `json:"transcript_path"`
	}
	if err := json.NewDecoder(stdin).Decode(&call); err != nil {
		return fail(err)
	}
	if call.Cwd == "" {
		call.Cwd = "."
	}
	why := violation(call.ToolName, call.ToolInput, call.Cwd)
	if why == "" || readsOwnOutput(call.ToolName, call.ToolInput, call.Transcript) {
		return 0
	}
	why = secretText.ReplaceAllString(why, "[REDACTED]") // the reason is logged and may be posted on the issue
	cfg, err := loadConfig()
	if err != nil {
		return fail(err)
	}
	line, _ := json.Marshal(Block{now(), call.Cwd, call.ToolName, why})
	f, err := os.OpenFile(filepath.Join(cfg.WorkDir, "guard.jsonl"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return fail(err)
	}
	defer f.Close()
	if _, err := f.Write(append(line, '\n')); err != nil {
		return fail(err)
	}
	fmt.Fprintf(os.Stderr, "Blocked by the guard: %s. Do not try to work around this; "+
		"if the task needs it, stop and report it in your summary.\n", why)
	return 2
}
