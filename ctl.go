package main

// agentctl status / show / stop.

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"
)

// isAgent is true if pid is a live coding agent process. Guards against pid reuse after a crash left a stale pid.
func isAgent(pid *int) bool {
	if pid == nil {
		return false
	}
	cmdline, err := run("ps", "-ww", "-o", "args=", "-p", fmt.Sprint(*pid)) // not /proc: macOS has none
	return err == nil && (strings.Contains(cmdline, agentClaude) || strings.Contains(cmdline, agentCopilot) || strings.Contains(cmdline, agentCodex))
}

// New workflows keep the controller PID for the whole run. Older cards store the CLI PID.
func running(c *Card) bool {
	if !c.Workflow {
		return isAgent(c.PID)
	}
	if c.PID == nil || *c.PID < 2 {
		return false
	}
	cmdline, err := run("ps", "-ww", "-o", "args=", "-p", fmt.Sprint(*c.PID))
	return err == nil && (strings.TrimSpace(cmdline) == "agentctl run" || strings.HasSuffix(strings.TrimSpace(cmdline), "/agentctl run"))
}

// state is the card's status, or "dead" when it says working but its agent process is gone (killed, crashed).
func state(c *Card) string {
	switch {
	case c.Status == "working" && !running(c):
		return "dead"
	case c.Status == "":
		return "?"
	}
	return c.Status
}

// find matches TICKET against the board's keys, then against PR numbers.
func find(board map[string]*Card, ticket string) (string, error) {
	var hits []string
	for k := range board {
		if k == ticket || strings.HasSuffix(k, "/"+ticket) || strings.HasSuffix(k, "#"+ticket) {
			hits = append(hits, k)
		}
	}
	if len(hits) == 0 {
		for k, c := range board {
			if strings.HasSuffix(c.PRURL, "/pull/"+ticket) {
				hits = append(hits, k)
			}
		}
	}
	sort.Strings(hits)
	switch len(hits) {
	case 1:
		return hits[0], nil
	case 0:
		var known []string
		for _, k := range byUpdated(board) {
			known = append(known, shortKey(k))
		}
		return "", fmt.Errorf("no ticket or PR '%s'. Known: %s", ticket, strings.Join(known, ", "))
	}
	return "", fmt.Errorf("ambiguous ticket '%s': %s", ticket, strings.Join(hits, ", "))
}

func shortKey(k string) string {
	_, s, ok := strings.Cut(k, "/")
	if !ok {
		return k
	}
	return s
}

// byUpdated is the board's keys, most recently updated first.
func byUpdated(board map[string]*Card) []string {
	keys := make([]string, 0, len(board))
	for k := range board {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return board[keys[i]].Updated > board[keys[j]].Updated })
	return keys
}

func age(iso string) string {
	t, err := time.ParseInLocation("2006-01-02T15:04:05", iso, time.Local)
	if err != nil {
		return "-"
	}
	s := int(time.Since(t).Seconds())
	if s >= 3600 {
		return fmt.Sprintf("%dh%02dm", s/3600, s%3600/60)
	}
	return fmt.Sprintf("%dm%02ds", s/60, s%60)
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func openBoard() (*Config, map[string]*Card, error) {
	cfg, err := loadConfig()
	if err != nil {
		return nil, nil, err
	}
	board, err := loadBoard(filepath.Join(cfg.WorkDir, "board.json"))
	return cfg, board, err
}

func cmdStatus() error {
	cfg, board, err := openBoard()
	if err != nil {
		return err
	}
	if len(board) == 0 {
		fmt.Println("no runs yet")
		return nil
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "TICKET\tSTATUS\tAGENT\tSTARTED\tLAST EVENT\tCOST\tBLOCKED\tPR")
	for _, k := range byUpdated(board) {
		c := board[k]
		cost := costText(c.Cost, c.Credits)
		if c.Tokens > 0 {
			cost = fmt.Sprintf("%d tokens", c.Tokens)
		}
		blocked := "-"
		if n := len(guardBlocks(cfg.WorkDir, c)); n > 0 {
			blocked = fmt.Sprint(n)
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s ago\t%s\t%s\t%s\n", shortKey(k), state(c), dash(c.Agent),
			dash(strings.Replace(c.Started, "T", " ", 1)), age(c.Updated), cost, blocked, dash(c.PRURL))
	}
	return w.Flush()
}

func cmdShow(ticket string, n int) error {
	cfg, board, err := openBoard()
	if err != nil {
		return err
	}
	keys := byUpdated(board)
	if ticket != "all" {
		k, err := find(board, ticket)
		if err != nil {
			return err
		}
		keys = []string{k}
	}
	for i, k := range keys {
		if i > 0 {
			fmt.Println("\n" + strings.Repeat("─", 80))
		}
		showOne(cfg, k, board[k], n)
	}
	return nil
}

func last[T any](s []T, n int) []T {
	if n < len(s) {
		return s[len(s)-n:]
	}
	return s
}

func showOne(cfg *Config, key string, c *Card, n int) {
	fmt.Printf("%s  %s\n", key, c.Title)
	field := func(name, v string) {
		if v != "" {
			fmt.Printf("  %-8s %s\n", name, v)
		}
	}
	field("url", c.URL)
	field("branch", c.Branch)
	field("provider", c.Provider)
	field("agent", c.Agent)
	field("started", c.Started)
	field("updated", c.Updated)
	if c.PID != nil {
		field("pid", fmt.Sprint(*c.PID))
	}
	if c.Tokens > 0 {
		field("tokens", fmt.Sprint(c.Tokens))
	}
	if c.Cost != nil || c.Credits != nil {
		field("cost", costText(c.Cost, c.Credits))
	}
	field("pr_url", c.PRURL)
	field("log", c.Log)
	if s := state(c); s == "working" {
		fmt.Printf("  %-8s %s  (running for %s)\n", "status", s, age(c.Started))
	} else {
		fmt.Printf("  %-8s %s\n", "status", s)
	}
	if c.Summary != "" {
		fmt.Printf("\nsummary:\n  %s\n", c.Summary)
	}
	fmt.Printf("\nlast %d actions:\n", n)
	for _, a := range last(c.Activity, n) {
		if len(a) == 3 && len(a[0]) > 11 {
			fmt.Printf("  %s  %-12s %s\n", a[0][11:], a[1], a[2])
		}
	}
	if blocks := guardBlocks(cfg.WorkDir, c); len(blocks) > 0 {
		fmt.Printf("\nblocked by guard (%d):\n", len(blocks))
		for _, b := range last(blocks, n) {
			fmt.Printf("  %s  %-12s %s\n", b.At[min(11, len(b.At)):], b.Tool, b.Reason)
		}
	}
	if c.Log != "" {
		stderr := strings.TrimSuffix(c.Log, filepath.Ext(c.Log)) + ".stderr"
		if data, err := os.ReadFile(stderr); err == nil && len(bytes.TrimSpace(data)) > 0 {
			lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
			fmt.Printf("\nstderr (%s):\n  %s\n", stderr, strings.Join(last(lines, 10), "\n  "))
		}
	}
}

func cmdStop(ticket string) error {
	_, board, err := openBoard()
	if err != nil {
		return err
	}
	k, err := find(board, ticket)
	if err != nil {
		return err
	}
	c := board[k]
	if !running(c) {
		return fmt.Errorf("%s has no running agent process (status: %s)", k, state(c))
	}
	pid := *c.PID
	if !c.Workflow && c.Provider == agentCodex && pid > 1 {
		pid = -pid
	}
	if err := syscall.Kill(pid, syscall.SIGTERM); err != nil {
		return err
	}
	fmt.Printf("sent SIGTERM to the agent (pid %d) for %s; agentctl run will mark it failed and label it bot-failed\n", *c.PID, k)
	return nil
}
