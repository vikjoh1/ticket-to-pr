package main

// agent.go: the coding agent CLI a run uses, Claude Code, GitHub Copilot CLI or Codex.
// Claude and Copilot load plugin/ (agents, and the guard as a PreToolUse hook) and write one JSON event per line.

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

const (
	agentCodex   = "codex"
	agentClaude  = "claude"
	agentCopilot = "copilot"
)

// copilotMinCredits is the smallest --max-ai-credits Copilot accepts.
const copilotMinCredits = 30

// Refuse unsupported CLIs before changing any labels. Never silently drop a budget or structured output.
func checkProvider(agent string) error {
	args := []string{"--help"}
	required := []string{"--json-schema", "--max-budget-usd", "--plugin-dir", "--disallowedTools"}
	switch agent {
	case agentCodex:
		args = []string{"exec", "--help"}
		required = []string{"--json", "--output-schema", "--sandbox", "--no-subagents", "--ignore-user-config", "--web-search"}
	case agentCopilot:
		required = []string{"--output-format", "--max-ai-credits", "--plugin-dir", "--no-ask-user"}
	}
	help, err := exec.Command(agent, args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("cannot inspect %s CLI: %w", agent, err)
	}
	for _, flag := range required {
		if !strings.Contains(string(help), flag) {
			return fmt.Errorf("installed %s CLI lacks %s: update %s before running tickets", agent, flag, agent)
		}
	}
	return nil
}

// agentCommand is the run's agent process: the prompt, the plugin, the tool rules from settings.json and the budget.
func agentCommand(ctx context.Context, cfg *Config, prompt, schema string, readOnly bool) (*exec.Cmd, error) {
	if cfg.Agent == agentCodex {
		return codexCommand(ctx, cfg.OrchestratorModel, prompt, false, readOnly), nil
	}
	plugin := filepath.Join(appRoot, "plugin")
	repos := filepath.Join(cfg.WorkDir, "repos") // the other allowed repos, to read (the guard blocks writes there)
	if cfg.Agent == agentCopilot {
		allow, err := settingsAllow()
		if err != nil {
			return nil, err
		}
		// Copilot has no --json-schema: the prompt asks for the result as the reply's last line instead.
		args := []string{"--deny-tool=task", "--deny-tool=shell(gh)", "--model", cfg.OrchestratorModel,
			"--plugin-dir", plugin, "--add-dir", repos, "--disable-builtin-mcps", "--no-ask-user", "--no-auto-update",
			"--max-ai-credits", fmt.Sprint(cfg.MaxAICredits), "--output-format", "json"}
		for _, r := range copilotAllowRules(allow) {
			if readOnly && r == "write" {
				continue
			}
			args = append(args, "--allow-tool="+r)
		}
		cmd := exec.CommandContext(ctx, "copilot", args...)
		cmd.Stdin = strings.NewReader(prompt + resultInstruction(schema))
		cmd.Env = append(os.Environ(), "AGENTCTL_DIR="+appRoot, "KUBECONFIG="+os.DevNull)
		return cmd, nil
	}
	// --setting-sources project,local keeps your personal plugins, hooks and MCP servers out of the bot.
	denied := "Agent,Task"
	if readOnly {
		denied += ",Edit,Write,NotebookEdit"
	}
	cmd := exec.CommandContext(ctx, "claude", "-p", "--disallowedTools", denied, "--model", cfg.OrchestratorModel,
		"--plugin-dir", plugin, "--setting-sources", "project,local", "--settings", filepath.Join(appRoot, "settings.json"),
		"--strict-mcp-config", "--add-dir", repos,
		"--max-budget-usd", fmt.Sprint(cfg.MaxBudgetUSD), "--output-format", "stream-json", "--verbose",
		"--json-schema", schema)
	cmd.Stdin = strings.NewReader(prompt)
	cmd.Env = append(os.Environ(), "AGENTCTL_DIR="+appRoot, "KUBECONFIG="+os.DevNull)
	return cmd, nil
}

func resultInstruction(schema string) string {
	return "\n\nWhen you are done, end your final reply with one line that is only a JSON object (no code fence) " +
		"matching this JSON schema: " + strings.Join(strings.Fields(schema), " ")
}

// settingsAllow is the allow list in settings.json, the one source of the bot's tool rules.
func settingsAllow() ([]string, error) {
	data, err := os.ReadFile(filepath.Join(appRoot, "settings.json"))
	if err != nil {
		return nil, err
	}
	var s struct {
		Permissions struct{ Allow []string } `json:"permissions"`
	}
	return s.Permissions.Allow, json.Unmarshal(data, &s)
}

// copilotAllowRules turns Claude allow rules into Copilot ones. Copilot shell rules only know a command and,
// for git and gh, its first subcommand: "gh pr" allows "gh pr merge" too, so the guard blocks what must never run.
// Claude's deny list is not translated: a coarser Copilot deny would block allowed commands, and the guard covers it.
func copilotAllowRules(allow []string) []string {
	var rules []string
	add := func(r string) {
		for _, x := range rules {
			if x == r {
				return
			}
		}
		rules = append(rules, r)
	}
	for _, a := range allow {
		switch {
		case a == "Read" || a == "Glob" || a == "Grep":
			add("read")
		case a == "Edit" || a == "Write":
			add("write")
		case strings.HasPrefix(a, "Bash(") && strings.HasSuffix(a, ")"):
			words := strings.Fields(strings.TrimRight(a[len("Bash("):len(a)-1], "*"))
			if n := 1; len(words) > 0 {
				if len(words) > 1 && (words[0] == "git" || words[0] == "gh") {
					n = 2
				}
				add("shell(" + strings.Join(words[:n], " ") + ")")
			}
		} // Agent, Skill, TodoWrite, WebSearch: Copilot asks no permission for these
	}
	return rules
}

// runOutput collects what a run's events say about its end: the result, the last reply, the cost.
type runOutput struct {
	failed, command bool
	codex           codexStream
	result          *Result
	text            string   // the orchestrator's last reply
	costUSD         *float64 // claude
	credits         *float64 // copilot, in AI credits
}

// event reads one output line and returns its board lines; ok is false if the line is not JSON.
// agents maps who is acting: Claude's Agent tool call ids, or Copilot's subagent ids, to the subagent's name.
func (o *runOutput) event(agent string, line []byte, agents map[string]string) (lines [][2]string, ok bool) {
	if agent == agentCodex {
		lines, ok := o.codex.event(line)
		o.command = o.command || o.codex.command
		return lines, ok
	}
	if agent == agentCopilot {
		var e copilotEvent
		if json.Unmarshal(line, &e) != nil {
			return nil, false
		}
		return o.copilot(e, agents), true
	}
	var e Event
	if json.Unmarshal(line, &e) != nil {
		return nil, false
	}
	lines = describe(e, agents)
	if e.Type == "assistant" && !o.command {
		var msg struct{ Content []Content }
		if json.Unmarshal(e.Message, &msg) == nil {
			for _, c := range msg.Content {
				if c.Type == "tool_use" && c.Name == "Bash" && str(c.Input, "command") != "" {
					o.command = true
				}
			}
		}
	}
	if e.Type == "result" {
		o.failed = o.failed || e.IsError
		o.result, o.costUSD = e.StructuredOut, e.TotalCostUSD
		o.text, _ = e.Result.(string)
	}
	return lines, true
}

type copilotEvent struct {
	Type    string `json:"type"`
	AgentID string `json:"agentId"` // empty for the orchestrator
	Data    struct {
		Content          string         `json:"content"`
		ToolName         string         `json:"toolName"`
		Arguments        map[string]any `json:"arguments"`
		AgentDisplayName string         `json:"agentDisplayName"`
		TotalNanoAiu     *float64       `json:"totalNanoAiu"`
	} `json:"data"`
}

func (o *runOutput) copilot(e copilotEvent, agents map[string]string) [][2]string {
	who := "orchestrator"
	if e.AgentID != "" {
		if who = agents[e.AgentID]; who == "" {
			who = "agent"
		}
	}
	d := e.Data
	switch e.Type {
	case "subagent.started":
		agents[e.AgentID] = d.AgentDisplayName
	case "session.error":
		o.failed = true
	case "tool.execution_start":
		if d.ToolName == "bash" || d.ToolName == "shell" || d.ToolName == "powershell" {
			o.command = true
		}
		if d.ToolName == "task" {
			name := str(d.Arguments, "agent_type")
			name = name[strings.LastIndex(name, ":")+1:] // plugin agents are "ticket-to-pr:builder"
			return [][2]string{{who, "→ " + name + ": " + str(d.Arguments, "description")}}
		}
		detail := ""
		for _, k := range []string{"command", "path", "pattern", "description"} {
			if detail = str(d.Arguments, k); detail != "" {
				break
			}
		}
		return [][2]string{{who, cut(strings.TrimSpace(d.ToolName+" "+detail), 200)}}
	case "assistant.message":
		if strings.TrimSpace(d.Content) == "" {
			return nil
		}
		if e.AgentID == "" {
			o.text = d.Content
			o.result = nil
			if raw := lastJSONObject(d.Content); raw != nil {
				var r Result
				if json.Unmarshal(raw, &r) == nil && r.Status != "" {
					o.result = &r
				}
			}
		}
		first, _, _ := strings.Cut(strings.TrimSpace(d.Content), "\n")
		return [][2]string{{who, cut(strings.TrimSpace(first), 200)}}
	case "session.usage_checkpoint":
		if d.TotalNanoAiu != nil {
			c := *d.TotalNanoAiu / 1e9 // 10^9 nano AIU = 1 AI credit
			o.credits = &c
		}
	}
	return nil
}

// lastJSONObject is the last complete JSON object in s, such as a reply that ends with one, or nil.
func lastJSONObject(s string) json.RawMessage {
	end := strings.LastIndex(s, "}")
	for i := end; i >= 0; i-- {
		if s[i] == '{' && json.Valid([]byte(s[i:end+1])) {
			return json.RawMessage(s[i : end+1])
		}
	}
	return nil
}

// copilotReply is the orchestrator's last reply in Copilot's JSON output.
func copilotReply(out []byte) string {
	var o runOutput
	for _, line := range strings.Split(string(out), "\n") {
		var e copilotEvent
		if json.Unmarshal([]byte(line), &e) == nil {
			o.copilot(e, map[string]string{})
		}
	}
	return o.text
}

// costText is a run's cost for the terminal and agentctl: dollars for Claude, AI credits for Copilot.
func costText(usd, credits *float64) string {
	switch {
	case usd != nil:
		return fmt.Sprintf("$%.2f", *usd)
	case credits != nil:
		return fmt.Sprintf("%.0f AIC", *credits)
	}
	return "-"
}

// report extracts only the final response of the current provider session.
func (out runOutput) report(provider string) (*Result, error) {
	r := out.result
	if provider == agentCodex {
		if !out.codex.completed || out.codex.failed {
			return nil, fmt.Errorf("incomplete Codex turn")
		}
		r = &Result{}
		if err := json.Unmarshal([]byte(out.codex.reply), r); err != nil {
			return nil, fmt.Errorf("invalid Codex response")
		}
	}
	return r, nil
}
