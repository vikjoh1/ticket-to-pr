package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// A workflow owns the ticket, budget, log and worktree across fresh CLI sessions.
type workflow struct {
	cfg                                *Config
	t                                  Ticket
	wt, branch, title, ticket, started string
	review                             *ReviewWork
	update                             func(func(*Card), ...string) error
	total                              runOutput
	log, stderr                        *os.File
	values                             map[string]string
	reports                            map[string]string
	lessons                            []string
	blocks                             int
	observations                       []string
}

var verdicts = map[string]string{
	"scout":        "Return scouted with the readiness report, even for NO. The planner verifies it.",
	"orchestrator": "Return planned with the spec and plan, or needs_info with questions.",
	"builder":      "Return built with files changed and test evidence. If a bug cannot be reproduced, return needs_info with what you tried.",
	"tester":       "Return pass only after running the checks. Return fail for a fixable failure or blocked for a check you could not run.",
	"reviewer":     "Return approved for APPROVE, changes_required for CHANGES_REQUIRED. Include findings and supporting evidence.",
}

func failure(msg string) Result { return Result{Status: "failed", Summary: msg} }

func (w *workflow) run() Result {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if w.cfg.Agent == agentCodex {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(w.cfg.CodexTimeoutMinutes)*time.Minute)
		defer cancel()
	}
	path := filepath.Join(w.cfg.WorkDir, "logs", fmt.Sprintf("%s-%d-%s", repoName(w.t.Repo), w.t.Number, time.Now().Format("20060102T150405.000000000")))
	var err error
	w.log, err = os.OpenFile(path+".jsonl", os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return failure("Cannot create the run log.")
	}
	defer w.log.Close()
	w.stderr, err = os.OpenFile(path+".stderr", os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return failure("Cannot create the error log.")
	}
	defer w.stderr.Close()
	// Keep a stable stop target even between stage processes.
	pid := os.Getpid()
	w.update(func(c *Card) { c.Log = w.log.Name(); c.Workflow = true; c.PID = &pid })
	defer w.update(func(c *Card) { c.PID = nil })
	w.reports = map[string]string{}
	w.values = map[string]string{"REPO": w.t.Repo, "NUMBER": fmt.Sprint(w.t.Number), "BRANCH": w.branch, "TICKET_JSON": w.ticket,
		"OTHER_REPOS": otherRepos(w.t, w.cfg), "PR_FEEDBACK_JSON": "(none)", "FEEDBACK_RULES": ""}
	if w.review != nil {
		data, _ := json.Marshal(w.review.Feedback)
		rules, err := os.ReadFile(filepath.Join(appRoot, "prompts", "pr-feedback.md"))
		if err != nil {
			return failure("Cannot load feedback instructions.")
		}
		w.values["PR_FEEDBACK_JSON"] = string(data)
		w.values["FEEDBACK_RULES"] = string(rules)
		w.update(func(c *Card) { c.PRURL = w.review.PRURL }, "agentctl", "Addressing PR feedback")
	}
	lessons, err := os.ReadFile(filepath.Join(appRoot, "plugin", "skills", "lessons", "repos", repoName(w.t.Repo)+".md"))
	if err != nil && !os.IsNotExist(err) {
		return failure("Cannot read reviewed lessons.")
	}
	w.values["LESSONS"] = string(lessons)
	skills, err := filepath.Glob(filepath.Join(appRoot, "plugin", "skills", "*", "SKILL.md"))
	if err != nil {
		return failure("Cannot list skills.")
	}
	for _, path := range skills {
		if filepath.Base(filepath.Dir(path)) == "lessons" {
			continue
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return failure("Cannot read skill.")
		}
		w.values["LESSONS"] += "\n" + string(data)
	}
	result := w.pipeline(ctx)
	if result.Status == "needs_info" {
		if _, err := run("gh", "issue", "comment", fmt.Sprint(w.t.Number), "-R", w.t.Repo, "--body", "🤖 ticket-to-pr needs more info:\n\n"+result.Summary); err != nil {
			result = failure("Could not post the question to GitHub.")
		}
	}
	if len(w.lessons) > 0 {
		file := filepath.Join(appRoot, "lessons", fmt.Sprintf("%s-%s-%d.md", w.started[:10], repoName(w.t.Repo), w.t.Number))
		if err := appendLessons(file, w.lessons); err != nil {
			w.update(nil, "agentctl", "Could not save lesson notes")
		}
	}
	w.record("agentctl", "end", result.Summary, result.Status)
	return result
}

func appendLessons(path string, lessons []string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = fmt.Fprintln(f, strings.Join(lessons, "\n"))
	return err
}

func (w *workflow) prompt(role string) (string, error) {
	path := filepath.Join(appRoot, "plugin", "agents", role+".md")
	if role == "orchestrator" {
		path = filepath.Join(appRoot, "prompts", "orchestrator.md")
	}
	roleText, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	body := string(roleText)
	if strings.HasPrefix(body, "---\n") {
		_, body, _ = strings.Cut(body, "\n---\n")
	}
	if strings.TrimSpace(body) == "" {
		return "", fmt.Errorf("empty role %s", role)
	}
	template, err := os.ReadFile(filepath.Join(appRoot, "prompts", "stage.md"))
	if err != nil {
		return "", err
	}
	w.values["KUBERNETES"] = w.cfg.Kubernetes.instructions(w.t.Repo, role)
	observations, _ := json.Marshal(w.observations)
	w.values["OBSERVATIONS"] = string(observations)
	data, _ := json.Marshal(w.reports)
	w.values["ROLE"], w.values["VERDICT"], w.values["REPORTS"] = body, verdicts[role], string(data)
	return "Stage: " + role + "\n" + renderPrompt(string(template), w.values), nil
}

func (w *workflow) pipeline(ctx context.Context) Result {
	continuing := unpushedWork(w.wt, w.branch)
	if w.review == nil && !continuing {
		files, err := runIn(w.wt, "git", "diff", "--name-only", "origin/HEAD...HEAD")
		if err != nil {
			return failure("Cannot check earlier work.")
		}
		continuing = files != ""
	}
	scout := w.stage(ctx, "scout")
	if scout.Status != "scouted" {
		return scout
	}
	plan := w.stage(ctx, "orchestrator")
	if plan.Status != "planned" {
		return plan
	}
	if ctx.Err() != nil {
		return failure("Stopped before posting the plan.")
	}
	if w.review == nil && !continuing {
		if _, err := run("gh", "issue", "comment", fmt.Sprint(w.t.Number), "-R", w.t.Repo, "--body", "🤖 ticket-to-pr plan:\n\n"+plan.Summary); err != nil {
			return failure("Could not post the plan.")
		}
	}
	for round := 1; round <= 3; round++ {
		w.update(func(c *Card) { c.Round = round })
		build := w.stage(ctx, "builder")
		if build.Status != "built" {
			return build
		}
		delete(w.reports, "reviewer")
		tests := w.stage(ctx, "tester")
		switch tests.Status {
		case "fail":
			if round == 3 {
				return failure("Tests still failing after three rounds: " + tests.Summary)
			}
			continue
		case "pass":
		default:
			return tests
		}
		tree, err := worktreeTree(w.wt)
		if err != nil {
			return failure("Cannot snapshot the tested changes.")
		}
		review := w.stage(ctx, "reviewer")
		switch review.Status {
		case "changes_required":
			if round == 3 {
				return failure("Review still requires changes after three rounds: " + review.Summary)
			}
			continue
		case "approved":
		default:
			return review
		}
		if ctx.Err() != nil {
			return failure("Run stopped before publication.")
		}
		body := fmt.Sprintf("## Spec\n%s\n\n## What changed\n%s\n\n## How it was tested\n%s\n\n## Reviewer verdict\nAPPROVED: %s", plan.Summary, build.Summary, tests.Summary, review.Summary)
		if w.review != nil {
			body = build.Summary + "\n\n" + tests.Summary + "\n\n" + review.Summary
		}
		w.record("orchestrator", "say", "Publishing reviewed changes", "")
		w.update(func(c *Card) { c.Agent = "orchestrator" }, "orchestrator", "git commit, push and update GitHub")
		url, err := publishChange(w.t, w.wt, w.branch, w.title, body, tree, w.review)
		if err != nil {
			fmt.Fprintln(w.stderr, err)
			return failure("Publication failed. See the local error log.")
		}
		return Result{Status: "pr_ready", PRURL: url, Summary: build.Summary}
	}
	return failure("Round limit reached.")
}
