package main

import (
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestResetTicket(t *testing.T) {
	root := t.TempDir()
	const repo = "me/dotfiles"
	const key = repo + "#1"
	const branch = "feat/1-backup"
	cfg := &Config{WorkDir: root, AllowedRepos: []string{repo}, TriggerLabel: "bot"}
	board := filepath.Join(root, "board.json")
	c := &Card{Repo: repo, Number: 1, Status: "pr_ready", Branch: branch, PRURL: "https://github.com/me/dotfiles/pull/42"}
	other := &Card{Repo: repo, Number: 10, Status: "pr_ready"}
	if err := saveBoard(board, map[string]*Card{key: c, repo + "#10": other}); err != nil {
		t.Fatal(err)
	}
	write := func(path, body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0700); err != nil {
			t.Fatal(err)
		}
	}
	runReset := func(name, answer string, dry bool) error {
		return resetTicket(cfg, name, dry, strings.NewReader(answer), io.Discard)
	}
	if err := runReset("dotfiles#1", "dotfiles#1\n", true); err != nil {
		t.Fatal(err)
	}
	if err := runReset(key, "\n", false); err != nil {
		t.Fatal(err)
	}
	if err := runReset("42", "dotfiles#1\n", false); err == nil {
		t.Fatal("PR number accepted as issue")
	}
	t.Setenv("HOME", root)
	git := func(dir string, args ...string) string {
		t.Helper()
		out, err := runIn(dir, append([]string{"git"}, args...)...)
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(out)
	}
	cache := filepath.Join(root, "repos", "dotfiles")
	wt := filepath.Join(root, "runs", "dotfiles-1")
	remote := filepath.Join(root, "remote.git")
	git(root, "init", "--bare", "-b", "main", remote)
	git(root, "clone", remote, cache)
	git(cache, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "--allow-empty", "-m", "init")
	git(cache, "push", "origin", "HEAD:main", "HEAD:"+branch)
	git(cache, "worktree", "add", "-b", branch, wt, "origin/"+branch)
	head := git(wt, "rev-parse", "HEAD")
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("REAL_GIT", real)
	t.Setenv("PATH", root+string(os.PathListSeparator)+os.Getenv("PATH"))
	write(filepath.Join(root, "git"), `#!/bin/sh
case "$1" in
 remote) echo git@github.com:me/dotfiles.git; exit 0 ;;
 ls-remote) exec "$REAL_GIT" ls-remote --heads origin "$4" ;;
esac
exec "$REAL_GIT" "$@"
`)
	write(filepath.Join(root, "gh"), `#!/bin/sh
case "$1 $2" in
 "issue view") echo '{"state":"OPEN","labels":[{"name":"bot-pr-ready"},{"name":"personal"}]}' ;;
 "repo view") echo main ;;
 "pr view") printf '{"state":"%s","headRefName":"feat/1-backup","isCrossRepository":false}\n' "$PR_STATE" ;;
 "pr list") echo '[{"url":"https://github.com/me/dotfiles/pull/42"}]' ;;
 "pr close"|"issue edit") echo "$*" >> "$HOME/changes" ;;
 *) exit 5 ;;
esac
`)
	saved := filepath.Join(root, "logs", "dotfiles-10-20261223T142847.jsonl")
	write(saved, "other")
	paths := []string{filepath.Join(root, "logs", "dotfiles-1-20261223T142847.jsonl"), filepath.Join(root, "logs", "dotfiles-1-20261223T142847.123456789.stderr"), explainCache(root, c, strings.Repeat("a", 40))}
	for _, f := range paths {
		write(f, "old")
	}
	confirm := func() error { return runReset("dotfiles#1", "dotfiles#1\n", false) }
	t.Setenv("PR_STATE", "MERGED")
	if err := confirm(); err == nil || !strings.Contains(err.Error(), "merged") {
		t.Fatalf("merged: %v", err)
	}
	t.Setenv("PR_STATE", "OPEN")
	dirty := filepath.Join(wt, "unsaved")
	write(dirty, "test")
	if err := confirm(); err == nil || !strings.Contains(err.Error(), "not clean") {
		t.Fatalf("dirty: %v", err)
	}
	if err := os.Remove(dirty); err != nil {
		t.Fatal(err)
	}
	git(wt, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "--allow-empty", "-m", "work")
	if err := confirm(); err == nil || !strings.Contains(err.Error(), "remote tip") {
		t.Fatalf("diverged: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "changes")); !os.IsNotExist(err) {
		t.Fatal("GitHub modified before checks passed")
	}
	git(wt, "push", "origin", "HEAD")
	tip := git(wt, "rev-parse", "HEAD")
	if err := confirm(); err != nil {
		t.Fatal(err)
	}
	for _, f := range append(paths, wt) {
		if _, err := os.Stat(f); !os.IsNotExist(err) {
			t.Fatalf("still present: %s", f)
		}
	}
	if _, err := os.Stat(saved); err != nil {
		t.Fatal(err)
	}
	b, err := loadBoard(board)
	if err != nil || len(b) != 1 || b[repo+"#10"] == nil {
		t.Fatal(b, err)
	}
	if git(cache, "branch", "--list", branch) != "" || git(remote, "branch", "--list", branch) != "" || git(remote, "rev-parse", "main") != head || git(cache, "rev-parse", "refs/ticket-to-pr/reset/1/"+tip) != tip {
		t.Fatal("incorrect branch cleanup")
	}
	changes, err := os.ReadFile(filepath.Join(root, "changes"))
	if err != nil || string(changes) != "pr close "+c.PRURL+"\nissue edit 1 -R me/dotfiles --remove-label bot-pr-ready\n" {
		t.Fatal(string(changes), err)
	}
}
