# ticket-to-pr

Turn issues from your personal GitHub project into pull requests with Codex, Claude Code or GitHub Copilot CLI. Add the `bot` label to pick what to work on. You review and merge each PR.

## Installation and setup

### 1. Prerequisites
Install these first:
- [Go](https://go.dev/dl/) 1.25 or newer, to build `agentctl`
- [GitHub CLI](https://cli.github.com/) (`gh`), logged in (`gh auth login`) with the `repo` and `project` scopes (`gh auth refresh -s project`)
- One coding agent, logged in:
  - [Codex CLI](https://developers.openai.com/codex/noninteractive/) (`npm install -g @openai/codex`, then `codex login`),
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
1. asks which agent you use: `claude`, `copilot` or `codex`;
2. checks the tools and logins above, and offers to fix what it can (the gh `project` scope, your git identity);
3. asks for your settings and writes them to `config.local.toml` (git-ignored):
   - **project board**: its owner and number, and the repos the bot may work in.
   - Set **allowed labelers** to your GitHub username so only issues you label `bot` are eligible.
   - **orchestrator model**: for Codex use `default` or a model ID, for Claude `opus` (default), `sonnet` or a full model id; for Copilot a Copilot model id (default `claude-opus-5.5`) or `auto`.
   - **run limits**: for Codex a timeout in minutes (default 45), for Claude in USD (default 10); for Copilot in AI credits (default 1000, at least 30).
4. for Claude, asks for a token for the board's Explain page (run `claude setup-token` in another terminal and paste it) and writes it to `.env` (git-ignored, readable only by you). Copilot uses your gh token. Codex uses a separate login for Explain (see below).
5. runs the self-check and links `~/.local/bin/agentctl` to this folder, unless another `agentctl` is already there;
6. builds and starts the board in Docker on http://localhost:8766.

Run it again any time to change settings, or to switch agents: each question shows your current value, and Enter keeps it.

#### Using Codex

Choose `codex` during setup. To switch an existing installation manually, edit these keys in `config.local.toml`, keeping your GitHub project and repository settings.

```toml
agent = "codex"
orchestrator_model = "default"
codex_timeout_minutes = 45
```

Check the host login with `codex login status`. Use a recent Codex CLI (tested flags with 0.180.0). The default model is selected by the CLI with user configuration disabled. The timeout limits the Codex process. It does not cap spending. The board and CLI show reported input plus output tokens, including cached input.

For **Explain** in Docker, run `docker compose exec board codex login --device-auth` once after starting the board. The login lives in a separate Docker volume. Use `docker compose exec board codex logout` to remove it. Host runs work independently of this login. Explain uses the CLI default model in read-only mode with a ten-minute timeout.

If an older board reports that `/home/board/.codex/profile` does not exist, run `GH_TOKEN=$(gh auth token) docker compose up -d board` from this repo. Compose creates the private profile after mounting the existing login volume. Check `docker compose exec board codex login status` and sign in if needed. Reload the PR explanation page to retry.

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
Every provider uses the same Go controller. Each role starts a fresh CLI session in the same worktree. Go supplies the role instructions, issue, reviewed lessons, feedback and previous reports. The configured model is used for every role.

1. **Scout** checks the issue against the code, identifies risks and records baseline checks.
2. **Orchestrator** verifies the findings and writes the spec and plan. For new work, the host posts the plan before starting the builder. Unclear or high-stakes changes stop for clarification.
3. **Builder** implements the plan and reports test evidence.
4. **Tester** independently runs checks. A fixable failure goes back to the builder. An unavailable check stops the run.
5. **Reviewer** checks the tested change. A request for changes starts another build and test round. Three rounds is the limit.
6. **agentctl** verifies the reviewed files, checks for common secret patterns, commits and pushes, then opens a PR with the spec, changes, tests and review verdict. Review feedback follows the same stages and updates the existing PR. You merge it.

The scout, planner and reviewer must leave the checkout unchanged. Go checks snapshots including untracked files. A missing, malformed or out-of-order verdict stops the run. Role reports can include lesson notes for manual promotion.

## Layout
| Path | What |
|---|---|
| `agentctl` (`*.go`) | The whole tool, one Go binary. `agentctl run`: the loop, one ticket per run, guarded by a lock. `agentctl board`: the live board. `agentctl guard`: the safety hook. Build with `go build -o agentctl .` |
| `config.toml` | Defaults. Your own settings (board, repos, agent, allowed labelers, model, spending limit) are in `config.local.toml` (git-ignored), written by `agentctl setup`. Any key there overrides `config.toml`. |
| `agent.go` | Starts the selected agent and translates its JSON events into board activity and usage. |
| `workflow.go`, `stage.go` | Stage order, role instructions, verdicts, retry limits and usage accounting. |
| `codex.go` | Codex command and event adapter. |
| `publish.go` | Git snapshots, publication checks, commits, pushes and PRs. |
| `agentctl` status/show/stop | `agentctl` lists runs (a `working` run whose agent process is gone shows `dead`), `agentctl show 218` (or the PR number, or `all`) shows recent activity, `agentctl stop 218` stops a run (ticket ends up `bot-failed`). |
| `github_cards.go` | Syncs issue cards from GitHub using the bot’s state labels. |
| `board.html` | The live board page, served by `agentctl board` on http://localhost:8766 |
| `replay.go`, `replay.html` | The Replay page: turns a run's log into steps and plays them. |
| `prompts/stage.md`, `prompts/orchestrator.md`, `result.schema.json` | Common stage instructions, planner role and structured report format. |
| `plugin/agents/` | scout, builder, tester, reviewer subagents. The scout (read-only) checks the ticket against the code before anything is built, and finds and runs the repo's check commands, which the others then use. |
| `plugin/skills/lessons/` | Go loads the reviewed notes from `repos/<repo name>.md` for all stages. |
| `guard.go` | Claude and Copilot pre-tool hook. Blocks are logged and three blocks across stages stop a run. Codex uses its CLI sandbox. |
| `settings.json` | Claude tool rules and source of the Copilot tool allowlist. |
| `lessons/` | Notes the bot writes after a run. They are not used until you copy the useful ones into `plugin/skills/lessons/repos/`. |

## Using it
- Watch live on http://localhost:8766 (the board, started by `agentctl setup`). Columns: Working, Needs info, PR ready, Failed. Each card shows the active agent and its last actions; it refreshes every 2 seconds. The **Agents & skills** tab shows the prompts, subagents, skills and reviewed lessons the bot runs on.
- The board checks GitHub about once a minute for open issues with a `bot-*` state label in `allowed_repos`. Cards loaded from GitHub show the issue title, status, PR and the account that last applied `bot-working` (👤). The live feed, cost, Explain and Replay are available only on the machine that ran the ticket.
- Add the `bot` label to an issue on the board.
- **Explain changes ✨** (PR-ready and Failed cards with a PR): a map of the repo with the PR's changed files highlighted, your agent's explanation grouped by functional change (before, after, how, what to check), and the diff of whatever you click. The agent (read-only tools; Claude: Sonnet, max $1; Copilot: its default model, max 30 AI credits; Codex: default model, ten-minute timeout) runs on the first open and is cached in `explain/` per PR commit.
- **Replay ▶** shows the recorded stages, activity, reports and outcome for each new run across all three providers. Legacy Claude logs still support detailed replay.
- `bot-needs-info`: answer the questions on the issue, then add `bot` again.
- Questions another allowed repo can answer, the bot answers itself by reading that repo (read-only checkouts in `<work_dir>/repos/`). If that repo needs a change first, agentctl (not the agent) opens an issue there with a "Blocks <ticket>" line, adds it to the board without the `bot` label, and comments the link on the ticket. At most 3 per run.
- `bot-pr-ready`: review the PR. Comments, reviews and inline comments from `allowed_labelers` and `review_bots` (Copilot's inline comments) posted after the last run are picked up on the next run (before new tickets), unless the PR is approved: the bot pushes fixes to the same PR and replies with a 🤖 comment. Merge when happy.
- `bot-failed`: read the comment and the log in `~/.ticket-to-pr/logs/`, then fix the ticket or ticket-to-pr and add `bot` again (`bot-pr-ready` if the run was addressing PR feedback). On the same machine the next run continues from the unpushed work in `<work_dir>/runs/`, unless someone pushed to the branch since. Delete that ticket's folder there to start over.
- Branches are named `feat/<number>-<title>`, or `fix/...` when a label contains bug or fix. Re-running a ticket reuses its linked branch.

## Reset one ticket

To start an open issue over, preview the recorded local state, then run the interactive command.

```sh
agentctl reset dotfiles#1 --dry-run
agentctl reset dotfiles#1
```

Type `dotfiles#1` at the confirmation prompt. Enter cancels. The preview runs offline. After confirmation, the command checks GitHub and the working tree. It refuses active runs, merged PRs, unexpected branches, local changes (including ignored files) and mismatched remote tips.

Reset closes the recorded PR, deletes the ticket branch locally and on GitHub, removes the worktree, clears bot labels and removes the local card, run logs and cached explanations. The issue stays open on the project with its comments. Lesson notes and a recovery ref under `refs/ticket-to-pr/reset/<issue number>/<commit>` remain in the local installation. If a step fails, inspect the error and retry. A partial reset can already have changed GitHub.

To queue the issue again, add the trigger label and run `agentctl run`.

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
Place a reviewed `SKILL.md` under `plugin/skills/<name>/`. The host supplies these instructions to all providers. Keep them short and omit secrets.

## Claude and Copilot tool permissions
The bot may run npm, pnpm, node, Go, Python (`pytest`, `uv`, `ruff`, `mypy`), Cargo and `make` commands. For anything else, add the command to `allow` in `settings.json`, and block what it must never do (publish, run inline code) in `guard.go`. `make` and `uv run` run whatever the target repo defines, as `pnpm` scripts do, so only allow repos you trust.

## Provider requirements

Use a trusted checkout and a dedicated OS account for unattended runs. Logs may contain command output. The controller checks CLI capabilities before claiming work. Tool restrictions and usage accounting depend on the provider.

- **Codex** uses read-only mode for scout, planner and reviewer, and workspace-write for builder and tester. The timeout covers the combined workflow. The sandbox may allow reads of local files.
- **Claude** uses structured output, the plugin guard and a shared dollar budget.
- **Copilot** needs a CLI supporting JSON events, plugins, unattended execution and `--max-ai-credits`. Each stage receives the remaining credits. If fewer than 30 remain, the next stage cannot start. Copilot returns the report as a final JSON object.

Runs finish without waiting for remote CI. Check the PR and CI results before merging.

## Optional Kubernetes access

The host runs scoped `kubectl` requests for Codex, Claude and Copilot. The integration starts disabled. Add a section like this to `config.local.toml`, replacing the context and repository with your own. The repository must also appear in the top-level `allowed_repos`.

```toml
[kubernetes]
enabled = false
context = "homelab"
kubeconfig = "~/.kube/ticket-to-pr.yaml"
mode = "flux"
allowed_repos = ["me/homelab"]
allowed_namespaces = ["media", "monitoring"]
allowed_deployments = ["media/fileshare"]
allow_read = true
allow_logs = false
allow_write = true
```

1. Check the context with `kubectl config get-contexts`. The target namespaces must already exist. Review the generated permissions with `agentctl kube setup --dry-run`. This preview works offline.
2. Run `agentctl kube setup` from the host with an account that can provision the permissions. Confirm the printed context. Setup applies the `ticket-to-pr` namespace and ServiceAccount, plus a Role and RoleBinding in each configured namespace. It requests a one-hour token, writes a dedicated mode-0600 kubeconfig and enables the integration after a pod access check.
3. Check access with `agentctl kube status`. Renew with `agentctl kube login`. Runs use the dedicated credential and check access before claiming a ticket in an enabled repo. Other repos continue independently. Setup and renewal use the operator's kubeconfig. Never point the bot at an admin kubeconfig.
4. Label an issue and run `agentctl run`. For example, ask it to investigate a failing pod in media, check events, update the application manifest and validate the fix.

Each stage can ask the host for up to two batches of four requests. Supported reads cover pods, services, events, workloads and HelmReleases. Describe returns selected status fields. Client validation accepts one namespaced application manifest in the checkout. Optional pod logs are limited to 60 lines and 8192 bytes. Results go to the model as untrusted text. Redaction is best effort. Leave logs disabled if workloads may log sensitive data.

Only the builder can request a live write. Each operation requires typing the exact action and target on the controlling terminal. Declining or running without a terminal results in a request for clarification. A live change takes effect **before PR review** and is not rolled back by a failed run or `agentctl reset`. Use this for tickets involving a repository change. A restart alone does not produce a PR.

- In `flux` mode, keep persistent changes in Git for Flux to deploy after merge. The only permitted live write is a restart of a listed Deployment.
- In `direct` mode the builder can also request server-side apply of a listed apps/v1 Deployment. Review the printed object carefully before approving. The host applies those same bytes.
- The host has no operations for deleting resources, reading Secrets, executing inside pods or changing RBAC during a run. Kubernetes grants Deployment patch permission at the resource level. Anyone with the token can change the named workload's pod template. Use a dedicated machine or account and trusted repos. Processes running as the same OS user may be able to read local credentials. The command restrictions are not OS isolation.

Set `enabled = false` to stop brokered access. To change granted permissions, rerun setup. Remove stale `ticket-to-pr` RoleBindings and Roles from namespaces you remove. Disabling the integration alone leaves cluster permissions in place.
