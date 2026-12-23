package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// Snapshot the entire proposed change, including new files, without staging it in the user's index.
func worktreeTree(wt string) (string, error) {
	dir, err := os.MkdirTemp("", "ticket-index-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	var tree []byte
	for _, args := range [][]string{{"read-tree", "HEAD"}, {"add", "-A", "--", "."}, {"write-tree"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = wt
		cmd.Env = append(os.Environ(), "GIT_INDEX_FILE="+filepath.Join(dir, "index"))
		tree, err = cmd.Output()
		if err != nil {
			return "", err
		}
	}
	return string(tree), nil
}

func publishChange(t Ticket, wt, branch, title, summary, reviewedTree string, review *ReviewWork) (string, error) {
	git := func(args ...string) (string, error) { return runIn(wt, append([]string{"git"}, args...)...) }
	head, err := git("symbolic-ref", "--short", "HEAD")
	if err != nil || strings.TrimSpace(head) != branch || branch == "" || strings.HasPrefix(branch, "-") {
		return "", fmt.Errorf("unexpected checkout branch")
	}
	base, err := git("symbolic-ref", "--short", "refs/remotes/origin/HEAD")
	if err != nil || strings.TrimSpace(base) == "origin/"+branch {
		return "", fmt.Errorf("refusing to publish to the default branch")
	}
	if _, err = git("merge-base", "--is-ancestor", "origin/"+branch, "HEAD"); err != nil {
		return "", err
	}
	if _, err = git("add", "-A", "--", "."); err != nil {
		return "", err
	}
	tree, err := git("write-tree")
	if err != nil || tree != reviewedTree {
		return "", fmt.Errorf("checkout changed after review")
	}
	names, err := git("diff", "--cached", "--name-only", "-z", "--diff-filter=ACMRT", "origin/"+branch)
	if err != nil {
		return "", err
	}
	for _, name := range strings.Split(names, "\x00") {
		file := strings.ToLower(filepath.Base(name))
		if secretPaths.MatchString(name) || file == "auth.json" || file == ".netrc" || file == ".npmrc" ||
			file == ".env" || (strings.HasPrefix(file, ".env.") && file != ".env.example") ||
			strings.HasSuffix(file, ".pem") || strings.HasSuffix(file, ".key") {
			return "", fmt.Errorf("sensitive path in changes")
		}
	}
	patch, err := git("diff", "--cached", "--no-ext-diff", "--no-textconv", "-U0", "origin/"+branch)
	if err != nil {
		return "", err
	}
	if secretText.MatchString(patch) {
		return "", fmt.Errorf("possible secret in changes")
	}
	staged, err := git("diff", "--cached", "--name-only")
	if err != nil {
		return "", err
	}
	subject := fmt.Sprintf("%s (#%d)", cut(strings.TrimSpace(title), 120), t.Number)
	if staged != "" {
		if _, err = git("commit", "-m", subject); err != nil {
			return "", err
		}
	}
	if committed, err := git("rev-parse", "HEAD^{tree}"); err != nil || committed != reviewedTree {
		return "", fmt.Errorf("commit differs from reviewed tree")
	}
	if review == nil {
		files, err := git("diff", "--name-only", "origin/HEAD...HEAD")
		if err != nil || files == "" {
			return "", fmt.Errorf("no changes for a pull request")
		}
	}
	if _, err = git("push", "-u", "origin", "HEAD:refs/heads/"+branch); err != nil {
		return "", err
	}
	if review != nil {
		_, err = run("gh", "pr", "comment", review.PRURL, "--body", "🤖 ticket-to-pr addressed review feedback:\n\n"+summary)
		return review.PRURL, err
	}
	url, err := run("gh", "pr", "create", "-R", t.Repo, "--head", branch, "--title", subject, "--body", summary)
	if err != nil {
		return "", err
	}
	url = strings.TrimSpace(url)
	if !prURLRe.MatchString(url) || !strings.HasPrefix(strings.ToLower(url), "https://github.com/"+strings.ToLower(t.Repo)+"/pull/") {
		return "", fmt.Errorf("unexpected PR URL")
	}
	return url, nil
}
