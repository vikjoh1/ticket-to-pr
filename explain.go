package main

// The board's "Explain" page: a PR's changed files on a map of the repo, and the agent's explanation of what changed.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

const explainMaxDiff = 150_000 // shortcut: bigger diffs are cut, and the agent reads the rest from the checkout; raise if PRs often hit it

var shaRe = regexp.MustCompile(`^[0-9a-f]{40}$`)

type PRInfo struct {
	Number     int    `json:"number"`
	Title      string `json:"title"`
	URL        string `json:"url"`
	Body       string `json:"body"`
	HeadRefOid string `json:"headRefOid"`
	Files      []struct {
		Path      string `json:"path"`
		Additions int    `json:"additions"`
		Deletions int    `json:"deletions"`
	} `json:"files"`
}

// One explanation is generated at a time per PR commit; failures are kept until the page is reloaded.
var (
	explainMu      sync.Mutex
	explainRunning = map[string]bool{}
	explainErrors  = map[string]string{}
)

func explainCache(workDir string, c *Card, sha string) string {
	_, name, _ := strings.Cut(c.Repo, "/")
	return filepath.Join(workDir, "explain", fmt.Sprintf("%s-%d-%s.json", name, c.Number, sha))
}

// explainCard is the card for key if it has a PR the page can explain.
func explainCard(workDir, key string) (*Card, error) {
	board, err := loadBoard(filepath.Join(workDir, "board.json"))
	if err != nil {
		return nil, err
	}
	c := board[key]
	if c == nil || !prURLRe.MatchString(c.PRURL) {
		return nil, errors.New("no such ticket with a PR")
	}
	return c, nil
}

// explainData fetches the PR, its diff and the repo's file list at the PR's head, and starts the explanation if needed.
func explainData(workDir, agent string, c *Card) (map[string]any, error) {
	out, err := run("gh", "pr", "view", c.PRURL, "--json", "number,title,url,body,headRefOid,files")
	if err != nil {
		return nil, err
	}
	var pr PRInfo
	if err := json.Unmarshal([]byte(out), &pr); err != nil {
		return nil, err
	}
	if !shaRe.MatchString(pr.HeadRefOid) {
		return nil, fmt.Errorf("unexpected head commit %q", pr.HeadRefOid)
	}
	diff, err := run("gh", "pr", "diff", c.PRURL)
	if err != nil {
		return nil, err
	}
	tree, err := run("gh", "api", fmt.Sprintf("repos/%s/git/trees/%s?recursive=1", c.Repo, pr.HeadRefOid),
		"--jq", `.tree[] | select(.type == "blob") | .path`)
	if err != nil {
		return nil, err
	}

	cache := explainCache(workDir, c, pr.HeadRefOid)
	explainMu.Lock()
	delete(explainErrors, cache) // a reload retries a failed explanation
	_, statErr := os.Stat(cache)
	if os.IsNotExist(statErr) && !explainRunning[cache] {
		explainRunning[cache] = true
		go generateExplanation(workDir, agent, c, pr, diff, cache)
	}
	explainMu.Unlock()
	return map[string]any{"ticket": c, "pr": pr, "diff": diff, "tree": strings.Fields(tree)}, nil
}

func generateExplanation(workDir, agent string, c *Card, pr PRInfo, diff, cache string) {
	err := func() error {
		template, err := os.ReadFile(filepath.Join(appRoot, "prompts", "explain.md"))
		if err != nil {
			return err
		}
		schema, err := os.ReadFile(filepath.Join(appRoot, "explain.schema.json"))
		if err != nil {
			return err
		}
		if len(diff) > explainMaxDiff {
			diff = diff[:explainMaxDiff] + "\n[diff cut here: read the remaining changed files in the checkout]"
		}
		prompt := renderPrompt(string(template), map[string]string{
			"TICKET": c.Title, "PR_TITLE": pr.Title, "PR_BODY": pr.Body, "DIFF": diff,
		})
		// The run's worktree gives the agent the surrounding code; without it, it works from the diff alone.
		dir := filepath.Join(workDir, "runs", fmt.Sprintf("%s-%d", strings.SplitN(c.Repo, "/", 2)[1], c.Number))
		if _, err := os.Stat(dir); err != nil {
			dir = os.TempDir()
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		// Read-only tools only, and no settings, hooks, instructions or MCP servers from the target repo: the diff is untrusted input.
		cmd := exec.CommandContext(ctx, "claude", "-p", "--model", "sonnet", "--tools", "Read,Grep,Glob",
			"--allowedTools", "Read,Grep,Glob", "--setting-sources", "", "--strict-mcp-config", "--no-session-persistence",
			"--max-budget-usd", "1", "--output-format", "json", "--json-schema", string(schema))
		if agent == agentCodex {
			cmd = codexCommand(ctx, "default", prompt, true, true)
		} else if agent == agentCopilot {
			prompt += resultInstruction(string(schema)) // no --json-schema: the reply ends with the JSON instead
			cmd = exec.CommandContext(ctx, "copilot", "--available-tools", "view", "grep", "glob", "--allow-tool=read",
				"--disable-builtin-mcps", "--no-custom-instructions", "--no-ask-user", "--no-auto-update",
				"--max-ai-credits", fmt.Sprint(copilotMinCredits), "--output-format", "json")
		}
		cmd.Dir = dir
		cmd.Stdin = strings.NewReader(prompt) // stdin, not an argument: a big diff exceeds the argument size limit
		var stderr strings.Builder
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			return fmt.Errorf("%s: %v %s", agent, err, strings.TrimSpace(stderr.String()))
		}
		var res struct {
			IsError bool            `json:"is_error"`
			Result  string          `json:"result"`
			Out     json.RawMessage `json:"structured_output"`
		}
		if agent == agentCodex {
			if !json.Valid(out) {
				return fmt.Errorf("invalid Codex explanation")
			}
			res.Out = out
		} else if agent == agentCopilot {
			res.Result = copilotReply(out)
			res.Out = lastJSONObject(res.Result)
		} else if err := json.Unmarshal(out, &res); err != nil {
			return err
		}
		if res.IsError || len(res.Out) == 0 {
			return fmt.Errorf("%s returned no explanation: %s", agent, cut(res.Result, 300))
		}
		if err := os.MkdirAll(filepath.Dir(cache), 0o755); err != nil {
			return err
		}
		tmp := cache + ".tmp"
		if err := os.WriteFile(tmp, res.Out, 0o644); err != nil {
			return err
		}
		return os.Rename(tmp, cache)
	}()
	explainMu.Lock()
	defer explainMu.Unlock()
	delete(explainRunning, cache)
	if err != nil {
		fmt.Fprintf(os.Stderr, "explain %s: %v\n", cache, err)
		explainErrors[cache] = err.Error()
	}
}

// explainResult is the explanation's state for one PR commit: generating, ready (with the explanation) or failed.
func explainResult(workDir string, c *Card, sha string) map[string]any {
	cache := explainCache(workDir, c, sha)
	if data, err := os.ReadFile(cache); err == nil {
		return map[string]any{"state": "ready", "explanation": json.RawMessage(data)}
	}
	explainMu.Lock()
	defer explainMu.Unlock()
	if explainRunning[cache] {
		return map[string]any{"state": "generating"}
	}
	if e, ok := explainErrors[cache]; ok {
		return map[string]any{"state": "failed", "error": e}
	}
	return map[string]any{"state": "failed", "error": "not started: reload the page"}
}

func explainRoutes(mux *http.ServeMux, cfg *Config, send func(http.ResponseWriter, []byte, string)) {
	sendJSON := func(w http.ResponseWriter, v any, err error) {
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		body, err := json.Marshal(v)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		send(w, body, "application/json")
	}
	mux.HandleFunc("GET /explain", func(w http.ResponseWriter, r *http.Request) {
		page, err := os.ReadFile(filepath.Join(appRoot, "explain.html"))
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		send(w, page, "text/html; charset=utf-8")
	})
	mux.HandleFunc("GET /api/explain", func(w http.ResponseWriter, r *http.Request) {
		c, err := explainCard(cfg.WorkDir, r.URL.Query().Get("t"))
		if err != nil {
			http.Error(w, err.Error(), 404)
			return
		}
		data, err := explainData(cfg.WorkDir, cfg.Agent, c)
		sendJSON(w, data, err)
	})
	mux.HandleFunc("GET /api/explain/result", func(w http.ResponseWriter, r *http.Request) {
		c, err := explainCard(cfg.WorkDir, r.URL.Query().Get("t"))
		sha := r.URL.Query().Get("sha")
		if err == nil && !shaRe.MatchString(sha) {
			err = errors.New("bad sha")
		}
		if err != nil {
			http.Error(w, err.Error(), 404)
			return
		}
		sendJSON(w, explainResult(cfg.WorkDir, c, sha), nil)
	})
}
