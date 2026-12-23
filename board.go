package main

// board.json (one card per ticket, written by agentctl run) and the live board that serves it.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	boardActivityLines = 50
	boardPort          = 8766
	prCheckInterval    = 60 * time.Second
)

// Card is one ticket on the board. Keep the JSON field names: existing board.json files must still load.
type Card struct {
	Workflow        bool       `json:"workflow,omitempty"`
	Round           int        `json:"round,omitempty"`
	Activity        [][]string `json:"activity,omitempty"` // [time, who, text]
	Repo            string     `json:"repo,omitempty"`
	Number          int        `json:"number,omitempty"`
	Title           string     `json:"title,omitempty"`
	URL             string     `json:"url,omitempty"`
	Status          string     `json:"status,omitempty"`
	Agent           string     `json:"agent,omitempty"`
	Started         string     `json:"started,omitempty"`
	Updated         string     `json:"updated,omitempty"`
	Provider        string     `json:"provider,omitempty"`
	Tokens          int64      `json:"tokens,omitempty"`
	Cost            *float64   `json:"cost"`              // claude, in USD
	Credits         *float64   `json:"credits,omitempty"` // copilot, in AI credits
	Limit           float64    `json:"limit,omitempty"`   // the run's spending limit, in the unit of Cost or Credits
	PRURL           string     `json:"pr_url,omitempty"`
	Summary         string     `json:"summary,omitempty"`
	Branch          string     `json:"branch,omitempty"`
	FeedbackHandled string     `json:"feedback_handled,omitempty"`
	PID             *int       `json:"pid"`
	Log             string     `json:"log,omitempty"`
	Review          string     `json:"review,omitempty"`  // served only: PR review state
	Blocked         []Block    `json:"blocked,omitempty"` // served only: this run's guard blocks
	Owner           string     `json:"owner,omitempty"`   // served only: whose agentctl it is, on cards that come from GitHub (github_cards.go)
}

type Block struct {
	At     string `json:"at"`
	Cwd    string `json:"cwd"`
	Tool   string `json:"tool"`
	Reason string `json:"reason"`
}

func loadBoard(path string) (map[string]*Card, error) {
	board := map[string]*Card{}
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return board, nil
	}
	if err != nil {
		return nil, err
	}
	return board, json.Unmarshal(data, &board)
}

// boardUpdate changes one ticket's card: set edits its fields, activity (who, text) appends a feed line.
// Only one run happens at a time (the lock), so there are no write races.
func boardUpdate(path, key string, set func(*Card), activity ...string) error {
	board, err := loadBoard(path)
	if err != nil {
		return err
	}
	c := board[key]
	if c == nil {
		c = &Card{}
		board[key] = c
	}
	if set != nil {
		set(c)
	}
	c.Updated = now()
	if len(activity) == 2 {
		c.Activity = append(c.Activity, []string{now(), activity[0], activity[1]})
		if len(c.Activity) > boardActivityLines {
			c.Activity = c.Activity[len(c.Activity)-boardActivityLines:]
		}
	}
	return saveBoard(path, board)
}

func saveBoard(path string, board map[string]*Card) error {
	data, err := json.MarshalIndent(board, "", " ")
	if err != nil {
		return err
	}
	tmp := strings.TrimSuffix(path, filepath.Ext(path)) + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path) // atomic, so the board never reads half a file
}

// guardBlocks is the calls the guard blocked in this card's run (its worktree, since it started), oldest first.
func guardBlocks(workDir string, c *Card) []Block {
	if c.Repo == "" {
		return nil
	}
	_, name, _ := strings.Cut(c.Repo, "/")
	wt := filepath.Join(workDir, "runs", fmt.Sprintf("%s-%d", name, c.Number))
	f, err := os.Open(filepath.Join(workDir, "guard.jsonl"))
	if err != nil {
		return nil
	}
	defer f.Close()
	// shortcut: rereads the whole log each time; rotate guard.jsonl if it ever grows large.
	var blocks []Block
	sc := bufio.NewScanner(f)
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		var b Block
		if json.Unmarshal(sc.Bytes(), &b) == nil && filepath.Base(b.Cwd) == filepath.Base(wt) && b.At >= c.Started {
			blocks = append(blocks, b)
		}
	}
	return blocks
}

// pr_url comes from the agent's output: only pass real GitHub PR URLs to gh.
var prURLRe = regexp.MustCompile(`^https://github\.com/[\w.-]+/[\w.-]+/pull/\d+$`)

type prCheck struct {
	at     time.Time
	review string
}

var (
	prCacheMu sync.Mutex
	prCache   = map[string]prCheck{}
)

// prReview is APPROVED / CHANGES_REQUESTED / PENDING for an open PR, MERGED / CLOSED otherwise, "" if unknown.
func prReview(url string) string {
	if !prURLRe.MatchString(url) {
		return ""
	}
	prCacheMu.Lock()
	last := prCache[url]
	prCacheMu.Unlock()
	if time.Since(last.at) < prCheckInterval {
		return last.review
	}
	review := last.review // keep the last known value if the check fails; try again next interval
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var errb bytes.Buffer
	cmd := exec.CommandContext(ctx, "gh", "pr", "view", url, "--json", "state,reviewDecision")
	cmd.Stderr = &errb
	out, err := cmd.Output()
	var pr struct{ State, ReviewDecision string }
	if err == nil {
		err = json.Unmarshal(out, &pr)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "PR status check failed for %s: %v %s\n", url, err, strings.TrimSpace(errb.String()))
	} else if review = pr.State; pr.State == "OPEN" {
		review = pr.ReviewDecision
		if review == "" {
			review = "PENDING"
		}
	}
	prCacheMu.Lock()
	prCache[url] = prCheck{time.Now(), review}
	prCacheMu.Unlock()
	return review
}

func boardWithReviews(cfg *Config) ([]byte, error) {
	board, err := loadBoard(filepath.Join(cfg.WorkDir, "board.json"))
	if err != nil {
		return nil, err
	}
	mergeGitHubCards(board, cachedGitHubCards(cfg.AllowedRepos))
	for _, c := range board {
		if c.Owner == "" {
			c.Blocked = guardBlocks(cfg.WorkDir, c)
		}
		if c.Status != "working" { // a failed feedback run still has a PR that can be merged or closed
			c.Review = prReview(c.PRURL)
		}
	}
	return json.Marshal(board)
}

type Doc struct {
	Path string `json:"path"` // relative to appRoot
	Text string `json:"text"`
}

// agentDocs is the markdown that steers the agents: prompts, subagents, and skills with their lessons.
// A skill's references/ are left out: its SKILL.md names them.
func agentDocs() ([]Doc, error) {
	docs := []Doc{}
	for _, dir := range []string{"plugin/agents", "plugin/skills", "prompts"} {
		err := fs.WalkDir(os.DirFS(appRoot), dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || filepath.Ext(path) != ".md" || strings.Contains(path, "/references/") {
				return err
			}
			text, err := os.ReadFile(filepath.Join(appRoot, path))
			docs = append(docs, Doc{path, string(text)})
			return err
		})
		if err != nil {
			return nil, err
		}
	}
	return docs, nil
}

func boardMain() error {
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	// Localhost only: the board shows ticket text and repo activity.
	addr := fmt.Sprintf("127.0.0.1:%d", boardPort)
	fmt.Printf("Board: http://localhost:%d\n", boardPort)
	return http.ListenAndServe(addr, boardMux(cfg))
}

func boardMux(cfg *Config) *http.ServeMux {
	send := func(w http.ResponseWriter, body []byte, contentType string) {
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("Cache-Control", "no-store")
		w.Write(body)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		page, err := os.ReadFile(filepath.Join(appRoot, "board.html")) // read each time, so edits show on reload
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		send(w, page, "text/html; charset=utf-8")
	})
	mux.HandleFunc("GET /api/board", func(w http.ResponseWriter, r *http.Request) {
		body, err := boardWithReviews(cfg)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		if poll, err := os.ReadFile(filepath.Join(cfg.WorkDir, "last-poll")); err == nil {
			w.Header().Set("X-Last-Poll", string(poll)) // a header keeps the body the plain board map
		}
		send(w, body, "application/json")
	})
	mux.HandleFunc("GET /api/docs", func(w http.ResponseWriter, r *http.Request) {
		docs, err := agentDocs() // read each time, so edits show on reload
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		body, err := json.Marshal(docs)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		send(w, body, "application/json")
	})
	explainRoutes(mux, cfg, send)
	replayRoutes(mux, cfg, send)
	return mux
}
