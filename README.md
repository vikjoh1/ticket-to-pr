# ticket-to-pr

Turn issues from your personal GitHub project into pull requests with Claude Code or GitHub Copilot CLI. Add the `bot` label to pick what to work on. You review and merge each PR.

## Installation and setup

### 1. Prerequisites
Install these first:
- [Go](https://go.dev/dl/) 1.25 or newer, to build `agentctl`
- [GitHub CLI](https://cli.github.com/) (`gh`), logged in (`gh auth login`) with the `repo` and `project` scopes (`gh auth refresh -s project`)
- One coding agent, logged in:
  - [Claude Code](https://docs.claude.com/en/docs/claude-code) (`claude`), with your Claude subscription, or
  - [GitHub Copilot CLI](https://docs.github.com/copilot/how-tos/copilot-cli) (`copilot`, `npm install -g @github/copilot`, then `copilot login`), with your Copilot plan
- Docker with Compose v2, for the board
- A [GitHub project board](https://docs.github.com/en/issues/planning-and-tracking-with-projects) on your personal account. You can track issues from multiple repos, such as `homelab`, `dotfiles` and `cronjobs`, on one board.
- Whatever your target repos need to build and test (Node.js, Python, ...)
- Your git identity (`git config --global user.name` and `user.email`): the bot commits as you

### 2. Install
```sh
git clone <this repo's URL> ticket-to-pr
cd ticket-to-pr
go build -o agentctl .
./agentctl setup
```

Setup links `agentctl` into `~/.local/bin`, which lets you run `agentctl` from anywhere. `~/.local/bin` must be on your `PATH`: if `agentctl` says "command not found", add it in your shell profile.

`agentctl setup` is an interactive wizard. It:
1. asks which agent you use: `claude` or `copilot`;
2. checks the tools and logins above, and offers to fix what it can (the gh `project` scope, your git identity);
3. asks for your settings and writes them to `config.local.toml` (git-ignored):
   - **project board**: its owner and number, and the repos the bot may work in.
   - Set **allowed labelers** to your GitHub username so only issues you label `bot` are eligible.
   - **orchestrator model**: for Claude `opus` (default), `sonnet` or a full model id; for Copilot a Copilot model id (default `claude-opus-5.5`) or `auto`.
   - **spending limit per run**: for Claude in USD (default 10); for Copilot in AI credits (default 1000, at least 30).
4. for Claude, asks for a token for the board's Explain page (run `claude setup-token` in another terminal and paste it) and writes it to `.env` (git-ignored, readable only by you). Copilot signs in with your gh token instead;
5. runs the self-check and links `~/.local/bin/agentctl` to this folder, unless another `agentctl` is already there;
6. builds and starts the board in Docker on http://localhost:8766.

Run it again any time to change settings, or to switch agents: each question shows your current value, and Enter keeps it.

### 3. Try it
1. Add the `bot` label to an issue on your project board, in one of your `allowed_repos`.
2. Run `agentctl run`. It works on one ticket and ends with a PR, questions on the issue, or a failure comment.
3. Follow it on the board, or with `agentctl` (all tickets) and `agentctl show <ticket>`.

### Update
```sh
git pull && go build -o agentctl .
GH_TOKEN=$(gh auth token) docker compose up -d --build
```

### The board by hand
`agentctl setup` does this for you. `agentctl run` runs on your machine; only the board runs in Docker.
1. `cp .env.example .env && chmod 600 .env` and fill in `BOARD_USER=<uid>:<gid>` (`id -u`/`id -g`), and for Claude `CLAUDE_CODE_OAUTH_TOKEN` from `claude setup-token`. The board reads your `config.local.toml` (mounted read-only) to know which agent explains PRs, so create that first.
2. `mkdir -p ~/.ticket-to-pr` (if it is missing, Docker creates it as root and `agentctl run` fails with "permission denied"), then `GH_TOKEN=$(gh auth token) docker compose up -d --build` and open http://localhost:8766. Without `GH_TOKEN`, the board cannot sync issues from GitHub or detect merged PRs.
3. Stop it with `docker compose down`.

The board shares the host's process view (`pid: host`) to tell live runs from dead ones.

## How it works
```
you ─▶ agentctl run ─▶ pick ticket (label `bot`, allowed repo, labeled by an allowed user)
                             ─▶ label `bot-working`, branch (feat/N-title or fix/N-title) linked to the issue, fresh worktree
                             ─▶ claude -p or copilot -p prompts/orchestrator.md (agent.go)
                                  scout ─▶ spec ─▶ (unclear? read the other repos, comment questions,
                                        list needed changes there, stop ─▶ agentctl opens them as issues)
                                  plan (posted on the issue) ─▶ builder ─▶ tester ─▶ reviewer  (loop ≤3)
                                  commit, push, gh pr create, write lessons/
                             ─▶ label bot-pr-ready | bot-needs-info | bot-failed, result printed to the terminal
```

## Layout
| Path | What |
|---|---|
| `agentctl` (`*.go`) | The whole tool, one Go binary. `agentctl run`: the loop, one ticket per run, guarded by a lock. `agentctl board`: the live board. `agentctl guard`: the safety hook. Build with `go build -o agentctl .` |
| `config.toml` | Defaults. Your own settings (board, repos, agent, allowed labelers, model, spending limit) are in `config.local.toml` (git-ignored), written by `agentctl setup`. Any key there overrides `config.toml`. |
| `agent.go` | The two agents: how a run starts `claude` or `copilot`, and how their JSON events become board lines, the result and the cost. |
| `agentctl` status/show/stop | `agentctl` lists runs (a `working` run whose agent process is gone shows `dead`), `agentctl show 218` (or the PR number, or `all`) shows recent activity, `agentctl stop 218` stops a run (ticket ends up `bot-failed`). |
| `github_cards.go` | Syncs issue cards from GitHub using the bot’s state labels. |
| `board.html` | The live board page, served by `agentctl board` on http://localhost:8766 |
| `replay.go`, `replay.html` | The Replay page: turns a run's log into steps and plays them. |
| `prompts/orchestrator.md` | The process the orchestrator follows. |
| `plugin/agents/` | scout, builder, tester, reviewer subagents. The scout (read-only) checks the ticket against the code before anything is built, and finds and runs the repo's check commands, which the others then use. |
| `plugin/skills/lessons/` | The skill the orchestrator uses at the start of each run. Reviewed lessons are in `repos/<repo name>.md`; the guard keeps the bot from changing them. |
| `guard.go` | Watcher: a PreToolUse hook (wired in `plugin/hooks/hooks.json`, which both agents load) that checks every tool call of the orchestrator and subagents and blocks credential access (reading the run's own saved command output is allowed), writes outside the worktree, publishing, merging, editing or closing on GitHub, rerunning, cancelling or deleting workflow runs, `gh api`, unsafe git, inline `node -e`, downloaded packages (`npx -y`, `go install`, `go get`) and system/network commands. Blocks are logged to `guard.jsonl` and shown by `agentctl` and on the board. After 3 blocks in one run agentctl stops it, labels the ticket `bot-failed` and comments the blocked calls and reasons on the issue. |
| `settings.json` | Tool allow/deny list for the bot. Claude uses it as is; for Copilot, `agent.go` turns the allow list into `--allow-tool` rules. Copilot's rules are coarser (`gh pr` also allows `gh pr merge`), so the guard enforces what must never run, for both agents. |
| `lessons/` | Notes the bot writes after a run. They are not used until you copy the useful ones into `plugin/skills/lessons/repos/`. |

## Using it
- Watch live on http://localhost:8766 (the board, started by `agentctl setup`). Columns: Working, Needs info, PR ready, Failed. Each card shows the active agent and its last actions; it refreshes every 2 seconds. The **Agents & skills** tab shows the prompts, subagents, skills and reviewed lessons the bot runs on.
- The board checks GitHub about once a minute for open issues with a `bot-*` state label in `allowed_repos`. Cards loaded from GitHub show the issue title, status, PR and the account that last applied `bot-working` (👤). The live feed, cost, Explain and Replay are available only on the machine that ran the ticket.
- Add the `bot` label to an issue on the board.
- **Explain changes ✨** (PR-ready and Failed cards with a PR): a map of the repo with the PR's changed files highlighted, your agent's explanation grouped by functional change (before, after, how, what to check), and the diff of whatever you click. The agent (read-only tools; Claude: Sonnet, max $1; Copilot: its default model, max 30 AI credits) runs on the first open and is cached in `explain/` per PR commit.
- **Replay ▶** (finished cards, Claude runs only): plays a past run back in 20 to 60 seconds from its log in `<work_dir>/logs/`: which agent was working, each edit as a diff, command output, verdicts and guard blocks. Pick an older run top right. It only reads the log: no agent runs and nothing changes. It shows code and command output from the target repo, so check the run before you share your screen.
- `bot-needs-info`: answer the questions on the issue, then add `bot` again.
- Questions another allowed repo can answer, the bot answers itself by reading that repo (read-only checkouts in `<work_dir>/repos/`). If that repo needs a change first, agentctl (not the agent) opens an issue there with a "Blocks <ticket>" line, adds it to the board without the `bot` label, and comments the link on the ticket. At most 3 per run.
- `bot-pr-ready`: review the PR. Comments, reviews and inline comments from `allowed_labelers` and `review_bots` (Copilot's inline comments) posted after the last run are picked up on the next run (before new tickets), unless the PR is approved: the bot pushes fixes to the same PR and replies with a 🤖 comment. Merge when happy.
- `bot-failed`: read the comment and the log in `~/.ticket-to-pr/logs/`, then fix the ticket or ticket-to-pr and add `bot` again (`bot-pr-ready` if the run was addressing PR feedback). On the same machine the next run continues from the unpushed work in `<work_dir>/runs/`, unless someone pushed to the branch since. Delete that ticket's folder there to start over.
- Branches are named `feat/<number>-<title>`, or `fix/...` when a label contains bug or fix. Re-running a ticket reuses its linked branch.

## Adding a lesson
The bot reads one lessons file per repo at the start of each run. Only you can change these files.

1. Open `plugin/skills/lessons/repos/<repo name>.md`. Use the repo name without the owner, for example `my-app.md`. Create the file if the repo has none.
2. Add one bullet per lesson. Say what happens and what to do about it, with the exact command or file path:
   ```
   - `pnpm check` already fails on main. Check only the changed files: `pnpm exec biome check <files>`.
   ```
3. Delete bullets that are no longer true.
4. Commit the file.

The next `agentctl run` on that repo uses the lesson. You don't need to rebuild `agentctl`.

The bot writes its own notes to `lessons/<date>-<repo name>-<ticket>.md`. It does not read them in later runs. Check each note against the repo, then copy the useful ones into the repo's lessons file.

Lessons steer the bot, so never paste in text you have not read. Leave out secrets, and leave out facts about a single ticket.

## Adding a skill
Put a folder with a `SKILL.md` in `plugin/skills/` (frontmatter: `name` and a `description` that says which code it is for). The scout, builder and reviewer load the one that fits the code. Read a skill before you add it: like lessons, it steers the bot. Skip skills that mostly run commands the guard blocks (`docker`, `kubectl`, `curl`): 3 guard blocks stop a run.

## Other languages
The bot may run npm, pnpm, node, Go, Python (`pytest`, `uv`, `ruff`, `mypy`), Cargo and `make` commands. For anything else, add the command to `allow` in `settings.json`, and block what it must never do (publish, run inline code) in `guard.go`. `make` and `uv run` run whatever the target repo defines, as `pnpm` scripts do, so only allow repos you trust.

## Claude or Copilot
Both agents load `plugin/` (the scout, builder, tester and reviewer subagents, the skills, and the guard hook) and follow the same prompts. Differences with Copilot:
- No result schema: the prompt asks for the result as a JSON line at the end of the final reply.
- The limit is in AI credits (`max_ai_credits`), and the board shows a run's cost as `N AIC` instead of dollars.
- Subagents' `model:` lines (`plugin/agents/*.md`) name Claude models; Copilot runs them on its own default model.
- Your own Copilot plugins, hooks and instructions in `~/.copilot` load too (Claude runs leave out your personal settings).

## Not in this version
Claude runs with MCP servers disabled (`--strict-mcp-config`). Each run handles one ticket and finishes without waiting for remote CI. You choose which lessons to promote to the lessons skill.
