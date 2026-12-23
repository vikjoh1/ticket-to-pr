package main

import (
	"context"

	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCodexCommand(t *testing.T) {
	t.Setenv("GH_TOKEN", "test-only")
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "test-only")
	for _, explain := range []bool{false, true} {
		model, sandbox, schema := "default", "workspace-write", "result.schema.json"
		if explain {
			model, sandbox, schema = "test-model", "read-only", "explain.schema.json"
		}
		cmd := codexCommand(context.Background(), model, "issue contents", explain, explain)
		args := strings.Join(cmd.Args, " ")
		if !strings.Contains(args, "--sandbox "+sandbox) || !strings.Contains(args, schema) || strings.Contains(args, "issue contents") ||
			strings.Contains(args, "--json") == explain || strings.Contains(args, "--model") != explain || strings.Contains(strings.Join(cmd.Env, " "), "test-only") {
			t.Fatalf("unexpected command or environment: %s", args)
		}
	}
}

func TestCodexRejectsIncompleteRuns(t *testing.T) {
	for _, tc := range []struct {
		s codexStream
	}{
		{codexStream{reply: `{"status":"needs_info","summary":"question"}`}},
		{codexStream{completed: true, reply: "bad json"}},
		{codexStream{completed: true, reply: `{"status":"pr_ready","summary":"fake","pr_url":"https://example.com"}`}},
		{codexStream{completed: true, reply: `{"status":"ready","summary":"ok"}`}},
		{codexStream{completed: true, failed: true}},
	} {
		if r, err := stageResult("scout", runOutput{codex: tc.s}, agentCodex); err == nil {
			t.Fatal(r)
		}
	}
}

// Use real Git worktrees and a local bare remote. Neither CLI reaches the network.
func TestProviderWorkflow(t *testing.T) {
	for _, provider := range []string{agentCodex, agentClaude, agentCopilot} {
		t.Run(provider, func(t *testing.T) { checkWorkflow(t, provider) })
	}
}
func checkWorkflow(t *testing.T, provider string) {
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("PATH", root+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("GH_TOKEN", "test-only")
	write := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, name), []byte(body), 0700); err != nil {
			t.Fatal(err)
		}
	}
	write("gh", `#!/bin/sh
echo "$*" >> "$HOME/gh.log"
case "$1 $2" in
 "issue view") echo '{"title":"Add backup","number":1}' ;;
 "issue develop") echo feat/1-backup ;;
 "pr create") echo https://github.com/me/homelab/pull/42 ;;
 "issue comment"|"issue edit"|"pr comment") ;;
 *) exit 5 ;;
esac
`)
	script, err := os.ReadFile("test/provider.sh")
	if err != nil {
		t.Fatal(err)
	}
	write(provider, string(script))
	git := func(dir string, args ...string) string {
		t.Helper()
		out, err := runIn(dir, append([]string{"git"}, args...)...)
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(out)
	}
	remote, cache := filepath.Join(root, "remote.git"), filepath.Join(root, "repos", "homelab")
	git(root, "init", "-q", "--bare", "-b", "main", remote)
	git(root, "clone", "-q", remote, cache)
	git(cache, "config", "user.name", "Test")
	git(cache, "config", "user.email", "test@example.com")
	git(cache, "commit", "--allow-empty", "-m", "init")
	git(cache, "push", "origin", "HEAD:main", "HEAD:feat/1-backup")
	if err := os.Mkdir(filepath.Join(root, "logs"), 0700); err != nil {
		t.Fatal(err)
	}
	cfg := &Config{WorkDir: root, Agent: provider, MaxBudgetUSD: 10, MaxAICredits: 1000, OrchestratorModel: "default", CodexTimeoutMinutes: 1, TriggerLabel: "bot", AllowedRepos: []string{"me/homelab"}, AllowedLabelers: []string{"me"}, ProjectOwner: "me", ProjectNumber: 1}
	if err := checkConfig(cfg); err != nil {
		t.Fatal(err)
	}
	ticket := Ticket{"me/homelab", 1}
	const key = "me/homelab#1"
	const url = "https://github.com/me/homelab/pull/42"
	board := filepath.Join(root, "board.json")
	check := func(feedback, status, stages string) *Card {
		write("stages", "")
		t.Helper()
		var review *ReviewWork
		if feedback != "" {
			review = &ReviewWork{Ticket: ticket, Branch: "feat/1-backup", PRURL: url, Feedback: []Feedback{{Body: feedback}}}
		}
		if err := workOn(ticket, cfg, board, key, review); err != nil {
			t.Fatal(err)
		}
		cards, err := loadBoard(board)
		if err != nil {
			t.Fatal(err)
		}
		c := cards[key]
		if c == nil || c.Status != status || c.Provider != provider || status == "pr_ready" && c.PRURL != url {
			t.Fatalf("card: %+v", c)
		}
		got, _ := os.ReadFile(filepath.Join(root, "stages"))
		if strings.Join(strings.Fields(string(got)), " ") != stages {
			t.Fatalf("%s: got %s want %s", feedback, got, stages)
		}
		n := len(strings.Fields(stages))
		if provider == agentCodex && c.Tokens != int64(16*n) || provider == agentClaude && (c.Cost == nil || *c.Cost != float64(n)*0.25) || provider == agentCopilot && (c.Credits == nil || *c.Credits != float64(2*n)) {
			t.Fatalf("usage: %+v", c)
		}
		return c
	}
	const plan = "scout orchestrator"
	const happy = plan + " builder tester reviewer"
	c := check("", "pr_ready", happy)
	f, err := os.Open(c.Log)
	if err != nil {
		t.Fatal(err)
	}
	steps, err := replaySteps(f)
	f.Close()
	if err != nil || steps[len(steps)-1].Status != "pr_ready" {
		t.Fatalf("bad replay: %v", err)
	}
	if got := git(remote, "show", "feat/1-backup:backup"); got != "initial" {
		t.Fatal(got)
	}
	check("revise backup", "pr_ready", happy)
	if got := git(remote, "show", "feat/1-backup:backup"); got != "revision" {
		t.Fatal(got)
	}
	cfg.Kubernetes = testKube(t, root)
	write("kubectl", `#!/bin/sh
case "$*" in
 *"--namespace media "*"get pods") echo observed-pod ;;
 *) exit 5 ;;
esac
`)
	check("inspect cluster", "pr_ready", "scout "+happy)
	cfg.Kubernetes.Enabled = false
	check("question please", "needs_info", plan)
	check("skip workflow", "failed", "scout")
	check("retry test", "pr_ready", plan+" builder tester builder tester reviewer")
	check("retry review", "pr_ready", happy+" builder tester reviewer")
	check("cannot test", "failed", plan+" builder tester")
	check("always fail", "failed", plan+strings.Repeat(" builder tester", 3))
	check("tamper", "failed", happy)
	check("include key", "failed", happy)
	if got := git(remote, "ls-tree", "--name-only", "feat/1-backup"); got != "backup" {
		t.Fatal(got)
	}
	gh, _ := os.ReadFile(filepath.Join(root, "gh.log"))
	if strings.Count(string(gh), "ticket-to-pr plan:") != 1 || !strings.Contains(string(gh), "## Reviewer verdict") || strings.Count(string(gh), "pr create") != 1 || !strings.Contains(string(gh), "pr comment "+url) || !strings.Contains(string(gh), "issue comment 1 -R me/homelab --body 🤖 ticket-to-pr needs more info") {
		t.Fatal(string(gh))
	}
	if runs, err := replayRuns(root, c); err != nil || len(runs) != 11 {
		t.Fatalf("expected eleven separate run logs: %v %v", runs, err)
	}
	if provider != agentCodex {
		return
	}
	cachePath := filepath.Join(root, "explain", "test.json")
	generateExplanation(root, agentCodex, c, PRInfo{}, "diff", cachePath)
	if b, err := os.ReadFile(cachePath); err != nil || !strings.Contains(string(b), "check backup") {
		t.Fatal(err, string(b))
	}
}

func TestSharedBudget(t *testing.T) {
	w := workflow{cfg: &Config{Agent: agentClaude, MaxBudgetUSD: 1}}
	spent := 0.75
	if err := w.charge(runOutput{costUSD: &spent}); err != nil {
		t.Fatal(err)
	}
	if cfg, err := w.remaining(); err != nil || cfg.MaxBudgetUSD != 0.25 {
		t.Fatal(cfg, err)
	}
	w.cfg.Agent = agentCopilot
	w.cfg.MaxAICredits = 60
	spent = 30.25
	if err := w.charge(runOutput{credits: &spent}); err != nil {
		t.Fatal(err)
	}
	if _, err := w.remaining(); err == nil {
		t.Fatal("must not start another stage below the Copilot minimum")
	}
	if err := w.charge(runOutput{}); err == nil {
		t.Fatal("missing usage must not reset the budget")
	}
}

func TestWorkflowRejectsUnsupportedCLI(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	if err := os.WriteFile(filepath.Join(dir, "copilot"), []byte("#!/bin/sh\necho --output-format\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := checkProvider(agentCopilot); err == nil || !strings.Contains(err.Error(), "--max-ai-credits") {
		t.Fatal(err)
	}
}

func TestWorkflowGates(t *testing.T) {
	for _, tc := range []struct{ role, status, report string }{
		{"tester", "pass", "looks good"},
		{"scout", "approved", "looks good"},
		{"reviewer", "pr_ready", "already done"},
		{"orchestrator", "ready", "old single-agent response"},
		{"builder", "built", "ghp_" + strings.Repeat("x", 36)},
	} {
		if _, err := stageResult(tc.role, runOutput{result: &Result{Status: tc.status, Summary: tc.report}}, agentClaude); err == nil {
			t.Errorf("%s unexpectedly accepted %s", tc.role, tc.status)
		}
	}
}
