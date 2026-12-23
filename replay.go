package main

// The board's Replay page: a finished run, read back from its log in logs/. It only reads: no agent runs.

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
)

const (
	replayMaxOutput = 2000  // characters of a command's output, from its end
	replayMaxText   = 20000 // characters of an edit, a file or a message
)

// ReplayStep is one thing an agent did. T and Done are seconds since the run's first step.
type ReplayStep struct {
	T      float64 `json:"t"`
	Done   float64 `json:"done"` // when its result came back
	Who    string  `json:"who"`
	Kind   string  `json:"kind"`         // say, agent (hands over to To), report, bash, edit, write, tool, end
	To     string  `json:"to,omitempty"` // agent only
	Text   string  `json:"text"`
	File   string  `json:"file,omitempty"`
	Old    string  `json:"old,omitempty"`
	New    string  `json:"new,omitempty"`
	Output string  `json:"output,omitempty"`
	Status string  `json:"status,omitempty"` // ok, failed, denied (needs approval), guard, changes (reviewer wants changes)
}

var (
	replayRun   = regexp.MustCompile(`^\d{8}T\d{6}(?:\.\d{9})?$`) // the timestamp in a log's file name
	testerFail  = regexp.MustCompile(`\bFAIL\b`)
	reviewerSay = regexp.MustCompile(`\bCHANGES_REQUIRED\b|\bAPPROVED?\b`)
)

// replayRuns is the ticket's logged runs, newest first, as the timestamps in their file names.
func replayRuns(workDir string, c *Card) ([]string, error) {
	files, err := os.ReadDir(filepath.Join(workDir, "logs"))
	if err != nil {
		return nil, err
	}
	var runs []string
	for _, f := range files {
		name, isLog := strings.CutSuffix(f.Name(), ".jsonl")
		stamp, mine := strings.CutPrefix(name, replayPrefix(c))
		if isLog && mine && replayRun.MatchString(stamp) {
			runs = append(runs, stamp)
		}
	}
	slices.Sort(runs)
	slices.Reverse(runs)
	return runs, nil
}

func replayPrefix(c *Card) string { return fmt.Sprintf("%s-%d-", repoName(c.Repo), c.Number) }

// blockText is a tool result's content: a string, or a list of text blocks.
func blockText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var parts []Content
	json.Unmarshal(raw, &parts)
	var out []string
	for _, p := range parts {
		if p.Text != "" {
			out = append(out, p.Text)
		}
	}
	return strings.Join(out, "\n")
}

// subagentReport is the report without the text Claude Code wraps around it, or "" if the agent was only started.
func subagentReport(s string) string {
	if strings.HasPrefix(s, "Async agent launched") {
		return ""
	}
	if _, after, ok := strings.Cut(s, "The report follows:\n"); ok {
		s = after
	}
	s, _, _ = strings.Cut(s, "\nagentId: ")
	s, _, _ = strings.Cut(s, "\n<usage>")
	return strings.TrimSpace(strings.ReplaceAll(s, "\n  ", "\n"))
}

// reportStatus is a tester's or reviewer's verdict, "" for the others.
func reportStatus(who, report string) string {
	switch {
	case who == "tester" && testerFail.MatchString(report):
		return "failed"
	case who == "reviewer" && reviewerSay.FindString(report) == "CHANGES_REQUIRED":
		return "changes"
	case who == "tester" || who == "reviewer" && reviewerSay.MatchString(report):
		return "ok"
	}
	return ""
}

// resultStatus tells a command that failed from one that never ran.
func resultStatus(tool, output string, isError bool) string {
	switch {
	case !isError:
		return "ok"
	case strings.Contains(output, "Blocked by the guard:"):
		return "guard"
	case tool == "Bash" && !strings.HasPrefix(output, "Exit code"):
		return "denied"
	}
	return "failed"
}

func lastChars(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return "…" + string(r[len(r)-n:])
}

// replaySteps reads a Claude stream-json log. Lines that are not JSON, such as a last line cut off by a crash, are skipped.
func replaySteps(log io.Reader) ([]*ReplayStep, error) {
	var unified bool
	var (
		steps  []*ReplayStep
		start  time.Time
		cwd    string
		result *Result
		reply  string
		byID   = map[string]*ReplayStep{} // tool call id -> its step
		tools  = map[string]string{}      // tool call id -> tool name
		agents = map[string]string{"": "orchestrator"}
	)
	short := func(s string) string { // the worktree's path is noise
		if cwd == "" {
			return s
		}
		return strings.ReplaceAll(s, cwd+"/", "")
	}
	reader := bufio.NewReader(log)
	for {
		line, readErr := reader.ReadBytes('\n')
		var e struct {
			Event
			Step      ReplayStep `json:"step"`
			Timestamp time.Time  `json:"timestamp"`
			Cwd       string     `json:"cwd"`
		}
		if json.Unmarshal(line, &e) == nil {
			if e.Type == "workflow" {
				unified = true
				if start.IsZero() {
					start = e.Timestamp
				}
				step := e.Step
				agents[""] = step.Who
				step.T = e.Timestamp.Sub(start).Seconds()
				step.Done = step.T
				if step.Kind == "end" {
					result = &Result{Status: step.Status, Summary: step.Text}
				} else {
					steps = append(steps, &step)
				}
			} else if e.Type == "system" && cwd == "" {
				cwd = e.Cwd
			}
			if !unified && e.Type == "result" {
				result = e.StructuredOut
				reply, _ = e.Result.(string)
			}
			var msg struct {
				Content []struct {
					Content
					ToolUseID string          `json:"tool_use_id"`
					Output    json.RawMessage `json:"content"`
					IsError   bool            `json:"is_error"`
				}
			}
			if (e.Type == "assistant" || e.Type == "user") && !e.Timestamp.IsZero() && json.Unmarshal(e.Message, &msg) == nil {
				if start.IsZero() {
					start = e.Timestamp
				}
				at := e.Timestamp.Sub(start).Seconds()
				who := agents[e.ParentToolUseID]
				if who == "" {
					who = "agent"
				}
				for _, c := range msg.Content {
					s := &ReplayStep{T: at, Done: at, Who: who}
					switch {
					case c.Type == "text" && e.Type == "assistant" && strings.TrimSpace(c.Text) != "":
						s.Kind, s.Text = "say", cut(short(strings.TrimSpace(c.Text)), replayMaxText)
					case c.Type == "tool_use" && c.Name != "StructuredOutput": // that one is the result, shown as the end step
						s.Text = short(str(c.Input, "command"))
						s.File = short(str(c.Input, "file_path"))
						switch c.Name {
						case "Agent":
							sub := str(c.Input, "subagent_type")
							s.Kind, s.To, s.Text = "agent", sub[strings.LastIndex(sub, ":")+1:], str(c.Input, "description")
							agents[c.ID] = s.To
						case "Bash":
							s.Kind = "bash"
						case "Edit":
							s.Kind, s.Text = "edit", s.File
							s.Old, s.New = cut(str(c.Input, "old_string"), replayMaxText), cut(str(c.Input, "new_string"), replayMaxText)
						case "Write":
							s.Kind, s.Text, s.New = "write", s.File, cut(str(c.Input, "content"), replayMaxText)
						default:
							s.Kind = "tool"
							for _, k := range []string{"file_path", "pattern", "skill", "description"} {
								if v := str(c.Input, k); v != "" {
									s.Text = short(v)
									break
								}
							}
							s.Text = strings.TrimSpace(c.Name + " " + s.Text)
						}
						byID[c.ID], tools[c.ID] = s, c.Name
					case c.Type == "tool_result" && byID[c.ToolUseID] != nil:
						call, out := byID[c.ToolUseID], blockText(c.Output)
						call.Done, call.Status = at, resultStatus(tools[c.ToolUseID], out, c.IsError)
						if call.Kind != "agent" {
							if call.Kind == "bash" || call.Status != "ok" {
								call.Output = lastChars(short(strings.TrimSpace(out)), replayMaxOutput)
							}
							continue
						}
						s.Who, s.Kind, s.Text = call.To, "report", cut(short(subagentReport(out)), replayMaxText)
						s.Status = reportStatus(call.To, s.Text)
						if s.Text == "" {
							continue
						}
					default:
						continue
					}
					steps = append(steps, s)
				}
			}
		}
		if readErr == io.EOF {
			break
		} else if readErr != nil {
			return nil, readErr
		}
	}
	if len(steps) == 0 {
		return nil, errors.New("no replay events in this log")
	}
	end := &ReplayStep{Who: "agentctl", Kind: "end", Status: "failed", Text: "The log ends here: the run was stopped or crashed before it gave a result."}
	if result != nil {
		end.Status, end.Text = result.Status, result.Summary
	} else if reply != "" {
		end.Text = reply
	}
	for _, s := range steps {
		end.T = max(end.T, s.T, s.Done)
	}
	end.Done = end.T
	steps = append(steps, end)
	for _, s := range steps { // replays get shown to others. Before JSON: there, the n of an escaped newline hides a token's start
		for _, text := range []*string{&s.Text, &s.Old, &s.New, &s.Output} {
			*text = secretText.ReplaceAllString(*text, "[REDACTED]")
		}
	}
	// Claude writes parallel calls slightly out of order. The end step has the latest time and stays last.
	sort.SliceStable(steps, func(i, j int) bool { return steps[i].T < steps[j].T })
	return steps, nil
}

// replayData is one run of a ticket on the board: the newest one if stamp is "".
func replayData(workDir, key, stamp string) (map[string]any, error) {
	board, err := loadBoard(filepath.Join(workDir, "board.json"))
	if err != nil {
		return nil, err
	}
	c := board[key]
	if c == nil {
		return nil, errors.New("no such ticket")
	}
	runs, err := replayRuns(workDir, c)
	if err != nil {
		return nil, err
	}
	if len(runs) == 0 {
		return nil, errors.New("no logged runs for this ticket")
	}
	if stamp == "" {
		stamp = runs[0]
	}
	if !contains(runs, stamp) { // also keeps paths out of the file name
		return nil, errors.New("no such run")
	}
	f, err := os.Open(filepath.Join(workDir, "logs", replayPrefix(c)+stamp+".jsonl"))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	steps, err := replaySteps(f)
	// On an error the page still gets the runs, so you can pick another one.
	data := map[string]any{"title": c.Title, "url": c.URL, "runs": runs, "run": stamp, "steps": steps}
	if err != nil {
		data["error"] = err.Error()
	}
	return data, nil
}

func replayRoutes(mux *http.ServeMux, cfg *Config, send func(http.ResponseWriter, []byte, string)) {
	mux.HandleFunc("GET /replay", func(w http.ResponseWriter, r *http.Request) {
		page, err := os.ReadFile(filepath.Join(appRoot, "replay.html"))
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		send(w, page, "text/html; charset=utf-8")
	})
	mux.HandleFunc("GET /api/replay", func(w http.ResponseWriter, r *http.Request) {
		data, err := replayData(cfg.WorkDir, r.URL.Query().Get("t"), r.URL.Query().Get("run"))
		if err != nil {
			http.Error(w, err.Error(), 404)
			return
		}
		body, err := json.Marshal(data)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		send(w, body, "application/json")
	})
}
