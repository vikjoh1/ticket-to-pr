package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"syscall"
)

func cmdReset(args []string, in io.Reader, out io.Writer) error {
	var ticket string
	var dry bool
	for _, a := range args {
		switch {
		case a == "--dry-run" && !dry:
			dry = true
		case ticket == "" && !strings.HasPrefix(a, "-"):
			ticket = a
		default:
			return errors.New("usage: agentctl reset TICKET [--dry-run]")
		}
	}
	if ticket == "" || ticket == "all" {
		return errors.New("specify one issue, for example agentctl reset dotfiles#1")
	}
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	return resetTicket(cfg, ticket, dry, in, out)
}

func resetTicket(cfg *Config, ticket string, dry bool, in io.Reader, out io.Writer) error {
	path := filepath.Join(cfg.WorkDir, "board.json")
	board, err := loadBoard(path)
	if err != nil {
		return err
	}
	key, err := find(board, ticket)
	if err != nil {
		return err
	}
	c := board[key]
	// A PR number by itself must never select an issue for deletion.
	if c == nil || (ticket != key && ticket != shortKey(key) && ticket != fmt.Sprint(c.Number)) ||
		key != fmt.Sprintf("%s#%d", c.Repo, c.Number) || c.Number < 1 || !contains(cfg.AllowedRepos, c.Repo) ||
		!regexp.MustCompile(`^[\w.-]+/[\w.-]+$`).MatchString(c.Repo) || repoName(c.Repo) == "." || repoName(c.Repo) == ".." {
		return errors.New("reset requires an issue in an allowed repository")
	}
	if c.Status == "working" {
		return fmt.Errorf("stop %s before resetting it", key)
	}
	if !regexp.MustCompile(fmt.Sprintf(`^(feat|fix)/%d-[^/]+$`, c.Number)).MatchString(c.Branch) {
		return fmt.Errorf("refusing to reset an unrecognized ticket branch %q", c.Branch)
	}
	if c.PRURL != "" && (!prURLRe.MatchString(c.PRURL) || !strings.HasPrefix(c.PRURL, "https://github.com/"+c.Repo+"/pull/")) {
		return errors.New("PR does not belong to the ticket repository")
	}
	fmt.Fprintf(out, "Reset %s\n", key)
	if c.PRURL != "" {
		fmt.Fprintf(out, "  Close %s if open.\n", c.PRURL)
	}
	fmt.Fprintf(out, "  Remove %s locally and on origin, and remove its worktree.\n", c.Branch)
	fmt.Fprintf(out, "  Clear the board card, run logs, cached explanations and bot labels (including %s).\n", cfg.TriggerLabel)
	fmt.Fprintln(out, "  Keep the issue, comments, project membership, lesson notes and a local recovery ref.")
	if dry {
		fmt.Fprintln(out, "Preview only. GitHub has not been checked. No changes made.")
		return nil
	}
	fmt.Fprintf(out, "Type %s to confirm, or press Enter to cancel: ", shortKey(key))
	answer, err := bufio.NewReader(in).ReadString('\n')
	if err != nil || strings.TrimSpace(answer) != shortKey(key) {
		fmt.Fprintln(out, "Cancelled. No changes made.")
		return nil
	}

	// Re-read under the same lock used by run, after the human confirmation.
	lock, err := os.OpenFile(filepath.Join(cfg.WorkDir, ".lock"), os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return errors.New("another run or reset is active")
	}
	current, err := loadBoard(path)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(current[key], c) {
		return errors.New("ticket changed during confirmation, try again")
	}
	if err := clearTicket(cfg, c); err != nil {
		return fmt.Errorf("reset incomplete, board card retained: %w", err)
	}
	delete(current, key)
	if err := saveBoard(path, current); err != nil {
		return err
	}
	fmt.Fprintf(out, "Reset %s. Add %q to the issue again when ready to run.\n", key, cfg.TriggerLabel)
	return nil
}

func clearTicket(cfg *Config, c *Card) error {
	name := repoName(c.Repo)
	cache := filepath.Join(cfg.WorkDir, "repos", name)
	wt := filepath.Join(cfg.WorkDir, "runs", fmt.Sprintf("%s-%d", name, c.Number))
	git := func(args ...string) (string, error) {
		s, err := runIn(cache, append([]string{"git"}, args...)...)
		return strings.TrimSpace(s), err
	}
	if _, err := git("check-ref-format", "--branch", c.Branch); err != nil {
		return err
	}
	remote, err := git("remote", "get-url", "--push", "--all", "origin")
	if err != nil {
		return err
	}
	if !contains([]string{"https://github.com/" + c.Repo, "git@github.com:" + c.Repo, "ssh://git@github.com/" + c.Repo}, strings.TrimSuffix(remote, ".git")) {
		return errors.New("origin does not match the ticket repository")
	}
	ref := "refs/heads/" + c.Branch
	local, err := git("for-each-ref", "--format=%(objectname)", ref)
	if err != nil {
		return err
	}
	_, err = os.Lstat(wt)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	hasWT := err == nil
	if hasWT {
		head, err := runIn(wt, "git", "symbolic-ref", "HEAD")
		if err != nil || strings.TrimSpace(head) != ref {
			return errors.New("worktree is on a different branch")
		}
		dirty, err := runIn(wt, "git", "status", "--porcelain", "--untracked-files=all", "--ignored")
		if err != nil || dirty != "" {
			return fmt.Errorf("worktree is not clean, save your changes first: %s", wt)
		}
	}
	var issue struct {
		State  string
		Labels []struct{ Name string }
	}
	issueNum := fmt.Sprint(c.Number)
	raw, err := run("gh", "issue", "view", issueNum, "-R", c.Repo, "--json", "state,labels")
	if err != nil {
		return err
	}
	if json.Unmarshal([]byte(raw), &issue) != nil || issue.State != "OPEN" {
		return errors.New("issue must be open")
	}
	var labels []string
	for _, l := range issue.Labels {
		if l.Name == cfg.TriggerLabel || contains(stateLabels, l.Name) {
			labels = append(labels, l.Name)
		}
	}
	base, err := run("gh", "repo", "view", c.Repo, "--json", "defaultBranchRef", "--jq", ".defaultBranchRef.name")
	if err != nil {
		return err
	}
	if strings.TrimSpace(base) == "" || strings.TrimSpace(base) == c.Branch {
		return errors.New("cannot delete the default branch")
	}
	open := false
	if c.PRURL != "" {
		raw, err = run("gh", "pr", "view", c.PRURL, "--json", "state,headRefName,isCrossRepository")
		if err != nil {
			return err
		}
		var pr struct {
			State, HeadRefName string
			IsCrossRepository  bool
		}
		if json.Unmarshal([]byte(raw), &pr) != nil || pr.HeadRefName != c.Branch || pr.IsCrossRepository || (pr.State != "CLOSED" && pr.State != "OPEN") {
			return errors.New("PR is merged or does not match the ticket branch")
		}
		open = pr.State == "OPEN"
	}
	raw, err = run("gh", "pr", "list", "-R", c.Repo, "--head", c.Branch, "--state", "open", "--json", "url")
	if err != nil {
		return err
	}
	var pulls []struct{ URL string }
	if json.Unmarshal([]byte(raw), &pulls) != nil || len(pulls) > 1 || len(pulls) == 1 && (!open || pulls[0].URL != c.PRURL) {
		return errors.New("another pull request uses the ticket branch")
	}
	remoteHead, err := git("ls-remote", "--heads", remote, ref)
	if err != nil {
		return err
	}
	if remoteHead != "" && (local == "" || remoteHead != local+"\t"+ref) {
		return errors.New("remote tip differs from the local ticket branch, inspect before resetting")
	}
	if local != "" {
		// Preserve the commit outside refs/heads so a fresh worktree cannot reuse it.
		if _, err = git("update-ref", fmt.Sprintf("refs/ticket-to-pr/reset/%d/%s", c.Number, local), local); err != nil {
			return err
		}
	}
	if open {
		if _, err = run("gh", "pr", "close", c.PRURL); err != nil {
			return err
		}
	}
	if remoteHead != "" {
		if _, err = git("push", "--force-with-lease="+ref+":"+local, "origin", ":"+ref); err != nil {
			return err
		}
	}
	if len(labels) > 0 {
		if _, err = run("gh", "issue", "edit", issueNum, "-R", c.Repo, "--remove-label", strings.Join(labels, ",")); err != nil {
			return err
		}
	}
	if hasWT {
		if _, err = git("worktree", "remove", wt); err != nil {
			return err
		}
	}
	if local != "" {
		if _, err = git("branch", "-D", "--", c.Branch); err != nil {
			return err
		}
	}
	return removeTicketFiles(cfg.WorkDir, c)
}

func removeTicketFiles(dir string, c *Card) error {
	prefix := replayPrefix(c)
	for _, sub := range []string{"logs", "explain"} {
		files, err := os.ReadDir(filepath.Join(dir, sub))
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		for _, f := range files {
			suffix, ok := strings.CutPrefix(f.Name(), prefix)
			if !ok || f.IsDir() {
				continue
			}
			ext := filepath.Ext(suffix)
			stem := strings.TrimSuffix(suffix, ext)
			if sub == "logs" && (ext == ".jsonl" || ext == ".stderr") && replayRun.MatchString(stem) || sub == "explain" && ext == ".json" && shaRe.MatchString(stem) {
				if err := os.Remove(filepath.Join(dir, sub, f.Name())); err != nil {
					return err
				}
			}
		}
	}
	return nil
}
