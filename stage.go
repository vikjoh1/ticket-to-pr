package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// All providers must return the verdict of the role that actually ran.
func stageResult(role string, out runOutput, provider string) (Result, error) {
	r, err := out.report(provider)
	if err != nil {
		return Result{}, err
	}
	if r == nil || out.failed || strings.TrimSpace(r.Summary) == "" || r.PRURL != "" {
		return Result{}, fmt.Errorf("missing or invalid stage report")
	}
	data, _ := json.Marshal(r)
	if secretText.Match(data) || len(data) > 48000 {
		return Result{}, fmt.Errorf("unsafe or oversized report")
	}
	allowed := map[string][]string{
		"scout": {"scouted"}, "orchestrator": {"planned"}, "builder": {"built"},
		"tester": {"pass", "fail", "blocked"}, "reviewer": {"approved", "changes_required"},
	}
	if r.Status != "kubectl" && r.Status != "failed" && r.Status != "needs_info" && !contains(allowed[role], r.Status) {
		return Result{}, fmt.Errorf("unexpected verdict")
	}
	if r.Status == "blocked" || r.Status == "fail" && strings.Contains(strings.ToLower(r.Summary), "could not run") {
		r.Status = "failed"
	}
	if r.Status == "pass" && testerFail.MatchString(r.Summary) {
		r.Status = "fail"
	}
	if r.Status == "pass" && !out.command {
		return Result{}, fmt.Errorf("test pass lacks command evidence")
	}
	if r.Status == "approved" && strings.Contains(r.Summary, "CHANGES_REQUIRED") {
		r.Status = "changes_required"
	}
	return *r, nil
}

func (w *workflow) record(who, kind, text, status string) {
	event := struct {
		Type      string     `json:"type"`
		Timestamp time.Time  `json:"timestamp"`
		Step      ReplayStep `json:"step"`
	}{"workflow", time.Now(), ReplayStep{Who: who, Kind: kind, Text: secretText.ReplaceAllString(text, "[REDACTED]"), Status: status}}
	json.NewEncoder(w.log).Encode(event)
}

func (w *workflow) remaining() (Config, error) {
	cfg := *w.cfg
	switch cfg.Agent {
	case agentClaude:
		limit, err := strconv.ParseFloat(fmt.Sprint(cfg.MaxBudgetUSD), 64)
		if w.total.costUSD != nil {
			limit -= *w.total.costUSD
		}
		if err != nil || limit <= 0 {
			return cfg, fmt.Errorf("Claude budget exhausted")
		}
		cfg.MaxBudgetUSD = limit
	case agentCopilot:
		if w.total.credits != nil {
			cfg.MaxAICredits -= int(math.Ceil(*w.total.credits))
		}
		if cfg.MaxAICredits < copilotMinCredits {
			return cfg, fmt.Errorf("insufficient Copilot credits for another stage")
		}
	}
	return cfg, nil
}

func (w *workflow) charge(out runOutput) error {
	add := func(dst **float64, n *float64) error {
		if n == nil || *n < 0 {
			return fmt.Errorf("missing usage for the stage")
		}
		if *dst == nil {
			*dst = new(float64)
		}
		**dst += *n
		return nil
	}
	switch w.cfg.Agent {
	case agentClaude:
		return add(&w.total.costUSD, out.costUSD)
	case agentCopilot:
		return add(&w.total.credits, out.credits)
	default:
		w.total.codex.tokens += out.codex.tokens
		return nil
	}
}

func (w *workflow) session(ctx context.Context, role string) Result {
	fail := func(err error) Result {
		fmt.Fprintln(w.stderr, role, err)
		return failure(role + ": " + err.Error())
	}
	if ctx.Err() != nil {
		return fail(ctx.Err())
	}
	cfg, err := w.remaining()
	if err != nil {
		return fail(err)
	}
	prompt, err := w.prompt(role)
	if err != nil {
		return fail(fmt.Errorf("cannot load stage instructions"))
	}
	schema, err := os.ReadFile(filepath.Join(appRoot, "result.schema.json"))
	if err != nil {
		return fail(fmt.Errorf("cannot load stage schema"))
	}
	readOnly := role != "builder" && role != "tester"
	var before string
	if readOnly {
		before, err = worktreeTree(w.wt)
		if err != nil {
			return fail(fmt.Errorf("cannot snapshot worktree"))
		}
	}
	head, err := runIn(w.wt, "git", "rev-parse", "HEAD")
	if err != nil {
		return fail(fmt.Errorf("cannot read branch head"))
	}
	cmd, err := agentCommand(ctx, &cfg, prompt, string(schema), readOnly)
	if err != nil {
		return fail(fmt.Errorf("cannot configure provider"))
	}
	cmd.Dir = w.wt
	cmd.Stderr = w.stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fail(err)
	}
	w.record(role, "say", "Starting "+role, "")
	if err = cmd.Start(); err != nil {
		return fail(fmt.Errorf("cannot start %s", cfg.Agent))
	}
	w.update(func(c *Card) { c.Agent = role }, "orchestrator", "→ "+role)
	var out runOutput
	agents := map[string]string{}
	scan := bufio.NewScanner(stdout)
	scan.Buffer(nil, 64<<20)
	for scan.Scan() {
		line := scan.Bytes()
		w.log.Write(append(line, '\n'))
		lines, ok := out.event(cfg.Agent, line, agents)
		if !ok {
			continue
		}
		for _, l := range lines {
			text := secretText.ReplaceAllString(l[1], "[REDACTED]")
			w.update(nil, role, text)
			if cfg.Agent != agentClaude {
				w.record(role, "say", text, "")
			}
		}
		blocks := guardBlocks(cfg.WorkDir, &Card{Repo: w.t.Repo, Number: w.t.Number, Started: w.started})
		for w.blocks < len(blocks) {
			b := blocks[w.blocks]
			w.record("guard", "say", b.Reason, "guard")
			w.update(nil, "guard", cut("blocked "+b.Tool+": "+b.Reason, 200))
			w.blocks++
		}
		if w.blocks >= maxGuardBlocks {
			cmd.Cancel()
			break
		}
	}
	if scan.Err() != nil {
		cmd.Cancel()
	}
	waitErr := cmd.Wait()
	usageErr := w.charge(out)
	w.update(func(c *Card) {
		c.Cost = w.total.costUSD
		c.Credits = w.total.credits
		c.Tokens = w.total.codex.tokens
	})
	if ctx.Err() != nil {
		return fail(ctx.Err())
	}
	if w.blocks >= maxGuardBlocks {
		return fail(fmt.Errorf("stopped after %d guard blocks", w.blocks))
	}
	if waitErr != nil || scan.Err() != nil {
		return fail(fmt.Errorf("%s stopped or failed, see local log", cfg.Agent))
	}
	if usageErr != nil {
		return fail(usageErr)
	}
	if now, err := runIn(w.wt, "git", "rev-parse", "HEAD"); err != nil || head != now {
		return fail(fmt.Errorf("stage changed HEAD"))
	}
	if readOnly {
		if after, err := worktreeTree(w.wt); err != nil || before != after {
			return fail(fmt.Errorf("read-only stage changed the checkout"))
		}
	}
	result, err := stageResult(role, out, cfg.Agent)
	if err != nil {
		return fail(err)
	}
	if result.Status == "kubectl" {
		return result
	}
	w.reports[role] = result.Status + "\n" + result.Summary
	if strings.TrimSpace(result.Lessons) != "" && !contains(w.lessons, result.Lessons) {
		w.lessons = append(w.lessons, result.Lessons)
	}
	w.record(role, "report", result.Summary, result.Status)
	w.update(nil, role, result.Status+": "+cut(result.Summary, 180))
	return result
}
