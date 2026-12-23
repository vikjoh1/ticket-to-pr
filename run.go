package main

// agentctl run: picks one eligible ticket from the project board and turns it into a PR.
// Meant to be started by cron; one ticket per invocation.

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

var stateLabels = []string{"bot-working", "bot-needs-info", "bot-failed", "bot-pr-ready"}

const maxGuardBlocks = 3 // this many guard blocks in one run stops it

type Item struct {
	Content struct {
		Type       string `json:"type"`
		Repository string `json:"repository"`
		Number     int    `json:"number"`
	} `json:"content"`
	Labels []string `json:"labels"`
}

type Ticket struct {
	Repo   string
	Number int
}

func contains(list []string, s string) bool {
	return slices.Contains(list, s)
}

// selectTickets is the board items that are issues with the label in an allowed repo.
func selectTickets(items []Item, label string, repos []string) []Ticket {
	var out []Ticket
	for _, i := range items {
		if i.Content.Type == "Issue" && contains(i.Labels, label) && contains(repos, i.Content.Repository) {
			out = append(out, Ticket{i.Content.Repository, i.Content.Number})
		}
	}
	return out
}

// labeledBy is who most recently added the label. The trust check: anyone who can label can steer the agent.
func labeledBy(t Ticket, label string) (string, error) {
	labelJSON, _ := json.Marshal(label)
	out, err := run("gh", "api", fmt.Sprintf("repos/%s/issues/%d/events", t.Repo, t.Number), "--paginate", "--jq",
		fmt.Sprintf(`.[] | select(.event == "labeled" and .label.name == %s) | .actor.login`, labelJSON))
	if err != nil {
		return "", err
	}
	logins := strings.Fields(out)
	if len(logins) == 0 {
		return "", nil
	}
	return logins[len(logins)-1], nil
}

// setState leaves exactly one state label (state) on the issue and removes the trigger label.
func setState(t Ticket, state string, cfg *Config) error {
	remove := []string{cfg.TriggerLabel}
	for _, l := range stateLabels {
		if l != state {
			remove = append(remove, l)
		}
	}
	_, err := run("gh", "issue", "edit", fmt.Sprint(t.Number), "-R", t.Repo,
		"--remove-label", strings.Join(remove, ","), "--add-label", state)
	return err
}

var placeholder = regexp.MustCompile(`\{\{(\w+)\}\}`)

// renderPrompt fills {{NAME}} in one pass, so placeholder-like text inside the ticket is never substituted.
func renderPrompt(template string, values map[string]string) string {
	return placeholder.ReplaceAllStringFunc(template, func(m string) string {
		if v, ok := values[m[2:len(m)-2]]; ok {
			return v
		}
		return m
	})
}

type Content struct {
	Type  string         `json:"type"`
	ID    string         `json:"id"`
	Name  string         `json:"name"`
	Text  string         `json:"text"`
	Input map[string]any `json:"input"`
}

type Event struct {
	Type            string          `json:"type"`
	ParentToolUseID string          `json:"parent_tool_use_id"`
	Message         json.RawMessage `json:"message"` // user messages can carry a plain string, so decode only assistant ones
	StructuredOut   *Result         `json:"structured_output"`
	Result          any             `json:"result"`
	TotalCostUSD    *float64        `json:"total_cost_usd"`
}

type Result struct {
	Status       string       `json:"status"`
	PRURL        string       `json:"pr_url"`
	Summary      string       `json:"summary"`
	Dependencies []Dependency `json:"dependencies"`
}

// Dependency is a change another repo needs before the ticket can go on. agentctl, not the agent, opens it as an issue.
type Dependency struct {
	Repo  string `json:"repo"`
	Title string `json:"title"`
	Body  string `json:"body"`
}

const maxDependencies = 3

// validDependencies keeps the dependencies agentctl may open: in another allowed repo, with a title, at most maxDependencies.
// The trust check: the agent's answer is steered by the ticket text, so it can't pick where issues get created.
func validDependencies(deps []Dependency, t Ticket, cfg *Config) []Dependency {
	var out []Dependency
	for _, d := range deps {
		if d.Repo != t.Repo && contains(cfg.AllowedRepos, d.Repo) && strings.TrimSpace(d.Title) != "" && len(out) < maxDependencies {
			out = append(out, d)
		}
	}
	return out
}

// openDependencies creates each dependency as an issue on the project board and links them on the ticket.
func openDependencies(deps []Dependency, t Ticket, issueURL string, cfg *Config) {
	var links []string
	for _, d := range validDependencies(deps, t, cfg) {
		url, err := run("gh", "issue", "create", "-R", d.Repo, "--title", d.Title,
			"--body", fmt.Sprintf("%s\n\nBlocks %s\n\n🤖 Opened by ticket-to-pr.", d.Body, issueURL))
		if err != nil {
			logf("could not open dependency in %s: %v", d.Repo, err)
			continue
		}
		url = strings.TrimSpace(url)
		if _, err := run("gh", "project", "item-add", fmt.Sprint(cfg.ProjectNumber), "--owner", cfg.ProjectOwner, "--url", url); err != nil {
			logf("could not add %s to the board: %v", url, err)
		}
		links = append(links, fmt.Sprintf("- %s: %s", d.Title, url))
	}
	if len(links) > 0 {
		run("gh", "issue", "comment", fmt.Sprint(t.Number), "-R", t.Repo, "--body",
			"🤖 ticket-to-pr opened the changes this ticket waits for:\n"+strings.Join(links, "\n"))
		logf("opened %d dependency ticket(s):\n%s", len(links), strings.Join(links, "\n"))
	}
}

// describe is the board lines [who, text] for one stream-json event.
//
// agents maps an Agent tool call id to the subagent it started; subagent events carry that id
// as parent_tool_use_id, which is how we know who is acting.
func describe(e Event, agents map[string]string) [][2]string {
	if e.Type != "assistant" {
		return nil
	}
	who, ok := agents[e.ParentToolUseID]
	if !ok {
		who = "orchestrator"
	}
	var msg struct{ Content []Content }
	if json.Unmarshal(e.Message, &msg) != nil {
		return nil
	}
	var lines [][2]string
	for _, c := range msg.Content {
		switch {
		case c.Type == "tool_use" && c.Name == "Agent":
			sub := str(c.Input, "subagent_type")
			if i := strings.LastIndex(sub, ":"); i >= 0 {
				sub = sub[i+1:] // plugin agents are "ticket-to-pr:builder": the board knows them as "builder"
			}
			if sub == "" {
				sub = "agent"
			}
			agents[c.ID] = sub
			lines = append(lines, [2]string{who, "→ " + sub + ": " + str(c.Input, "description")})
		case c.Type == "tool_use":
			detail := ""
			for _, k := range []string{"command", "file_path", "pattern", "skill", "description"} {
				if detail = str(c.Input, k); detail != "" {
					break
				}
			}
			lines = append(lines, [2]string{who, cut(strings.TrimSpace(c.Name+" "+detail), 200)})
		case c.Type == "text" && strings.TrimSpace(c.Text) != "":
			first, _, _ := strings.Cut(strings.TrimSpace(c.Text), "\n")
			lines = append(lines, [2]string{who, cut(strings.TrimSpace(first), 200)})
		}
	}
	return lines
}

func boardItems(cfg *Config) ([]Item, error) {
	out, err := run("gh", "project", "item-list", fmt.Sprint(cfg.ProjectNumber), "--owner", cfg.ProjectOwner,
		"--format", "json", "--limit", "1000")
	if err != nil {
		return nil, err
	}
	var data struct{ Items []Item }
	return data.Items, json.Unmarshal([]byte(out), &data)
}

func pickTicket(cfg *Config, items []Item) (*Ticket, error) {
	for _, t := range selectTickets(items, cfg.TriggerLabel, cfg.AllowedRepos) {
		who, err := labeledBy(t, cfg.TriggerLabel)
		if err != nil {
			return nil, err
		}
		if contains(cfg.AllowedLabelers, who) {
			return &t, nil
		}
		logf("skip %s#%d: '%s' added by '%s', not in allowed_labelers", t.Repo, t.Number, cfg.TriggerLabel, who)
	}
	return nil, nil
}

type Feedback struct {
	Author string `json:"author"`
	At     string `json:"at"`
	Where  string `json:"where"`
	Body   string `json:"body"`
}

type PR struct {
	Number      int    `json:"number"`
	URL         string `json:"url"`
	State       string `json:"state"`
	HeadRefName string `json:"headRefName"`
	Comments    []struct {
		Author    struct{ Login string } `json:"author"`
		CreatedAt string                 `json:"createdAt"`
		Body      string                 `json:"body"`
	} `json:"comments"`
	Reviews []Review `json:"reviews"`
}

type Review struct {
	Author      struct{ Login string } `json:"author"`
	SubmittedAt string                 `json:"submittedAt"`
	State       string                 `json:"state"`
	Body        string                 `json:"body"`
}

type InlineComment struct {
	Login     string `json:"login"`
	CreatedAt string `json:"created_at"`
	Path      string `json:"path"`
	Line      *int   `json:"line"`
	Body      string `json:"body"`
}

// newFeedback is PR comments, review bodies and inline comments by allowed users after since, oldest first.
//
// Only allowed users: like the trigger label, a comment steers the agent. The bot's own comments start with 🤖.
func newFeedback(pr PR, inline []InlineComment, allowed []string, since time.Time) []Feedback {
	var found []Feedback
	for _, c := range pr.Comments {
		found = append(found, Feedback{c.Author.Login, c.CreatedAt, "", c.Body})
	}
	for _, r := range pr.Reviews {
		found = append(found, Feedback{r.Author.Login, r.SubmittedAt, "", r.Body})
	}
	for _, c := range inline {
		line := "?"
		if c.Line != nil {
			line = fmt.Sprint(*c.Line)
		}
		found = append(found, Feedback{c.Login, c.CreatedAt, c.Path + ":" + line, c.Body})
	}
	var out []Feedback
	for _, f := range found {
		at, err := time.Parse(time.RFC3339, f.At)
		if err == nil && contains(allowed, f.Author) && strings.TrimSpace(f.Body) != "" &&
			!strings.HasPrefix(strings.TrimLeft(f.Body, " \t\r\n"), "🤖") && at.After(since) {
			out = append(out, f)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].At < out[j].At })
	return out
}

// approved is true if the latest approving-or-blocking review approves. reviewDecision is empty in repos without required reviews.
func approved(reviews []Review) bool {
	sorted := append([]Review(nil), reviews...)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].SubmittedAt < sorted[j].SubmittedAt })
	decision := ""
	for _, r := range sorted {
		if r.State == "APPROVED" || r.State == "CHANGES_REQUESTED" {
			decision = r.State
		}
	}
	return decision == "APPROVED"
}

type ReviewWork struct {
	Ticket
	PRURL    string
	Feedback []Feedback
	Branch   string
}

// pickPRFeedback is the first bot-pr-ready ticket whose open PR got new feedback since agentctl last started on it.
func pickPRFeedback(cfg *Config, items []Item) (*ReviewWork, error) {
	cards, err := loadBoard(filepath.Join(cfg.WorkDir, "board.json"))
	if err != nil {
		return nil, err
	}
	for _, t := range selectTickets(items, "bot-pr-ready", cfg.AllowedRepos) {
		card := cards[fmt.Sprintf("%s#%d", t.Repo, t.Number)]
		if card == nil {
			continue // another person's agentctl made this PR (or this work dir is new): leave its feedback to them
		}
		// GitHub unlinks the issue's branch once a PR is opened from it, so use the branch agentctl recorded.
		branch := card.Branch
		if branch == "" {
			linked, err := linkedBranches(t)
			if err != nil {
				return nil, err
			}
			if len(linked) == 0 {
				continue
			}
			branch = linked[0]
		}
		out, err := run("gh", "pr", "view", branch, "-R", t.Repo, "--json", "number,url,state,headRefName,comments,reviews")
		var pr PR
		if err != nil || json.Unmarshal([]byte(out), &pr) != nil {
			continue
		}
		if pr.State != "OPEN" || approved(pr.Reviews) {
			continue
		}
		out, err = run("gh", "api", fmt.Sprintf("repos/%s/pulls/%d/comments", t.Repo, pr.Number), "--paginate",
			"--jq", ".[] | {login: .user.login, created_at, path, line: (.line // .original_line), body}")
		if err != nil {
			return nil, err
		}
		var inline []InlineComment
		for line := range strings.SplitSeq(strings.TrimSpace(out), "\n") {
			var c InlineComment
			if line != "" && json.Unmarshal([]byte(line), &c) == nil {
				inline = append(inline, c)
			}
		}
		// The last successful run's start, so feedback posted while it ran is still picked up next time.
		var since time.Time
		if card.FeedbackHandled != "" {
			since, _ = time.ParseInLocation("2006-01-02T15:04:05", card.FeedbackHandled, time.Local)
		}
		if fb := newFeedback(pr, inline, append(append([]string{}, cfg.AllowedLabelers...), cfg.ReviewBots...), since); len(fb) > 0 {
			return &ReviewWork{t, pr.URL, fb, pr.HeadRefName}, nil
		}
	}
	return nil, nil
}

// Branches are named feat/<number>-<title>, or fix/... when a label matches bug/fix.

var (
	titleJunk  = regexp.MustCompile(`[\[\]()#/^:%?*\\@{}|"¤]`)
	dashes     = regexp.MustCompile(`-{2,}`)
	titleEdges = regexp.MustCompile(`^[-.]+|[-.]+$`)
	bugLabel   = regexp.MustCompile(`(?i)bug|fix`)
)

func sanitizeTitle(title string) string {
	title = strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(title), "↳"))
	title = strings.ReplaceAll(strings.ToLower(title), " ", "-")
	title = titleJunk.ReplaceAllString(title, "-")
	title = dashes.ReplaceAllString(title, "-")
	return titleEdges.ReplaceAllString(title, "")
}

func branchName(number int, title string, labels []string) string {
	kind := "feat"
	for _, l := range labels {
		if bugLabel.MatchString(l) {
			kind = "fix"
		}
	}
	return fmt.Sprintf("%s/%d-%s", kind, number, sanitizeTitle(title))
}

func linkedBranches(t Ticket) ([]string, error) {
	out, err := run("gh", "issue", "develop", "--list", fmt.Sprint(t.Number), "--repo", t.Repo)
	if err != nil {
		return nil, err
	}
	var branches []string
	for line := range strings.SplitSeq(out, "\n") {
		if strings.TrimSpace(line) != "" {
			name, _, _ := strings.Cut(line, "\t")
			branches = append(branches, name)
		}
	}
	return branches, nil
}

// createBranch returns the issue's linked branch, creating it on the remote from base if it has none.
func createBranch(t Ticket, base string) (string, error) {
	existing, err := linkedBranches(t)
	if err != nil {
		return "", err
	}
	if len(existing) > 0 {
		return existing[0], nil
	}
	out, err := run("gh", "issue", "view", fmt.Sprint(t.Number), "--repo", t.Repo, "--json", "title,labels")
	if err != nil {
		return "", err
	}
	var issue struct {
		Title  string
		Labels []struct{ Name string }
	}
	if err := json.Unmarshal([]byte(out), &issue); err != nil {
		return "", err
	}
	var labels []string
	for _, l := range issue.Labels {
		labels = append(labels, l.Name)
	}
	name := branchName(t.Number, issue.Title, labels)
	_, err = run("gh", "issue", "develop", fmt.Sprint(t.Number), "--repo", t.Repo, "--branch-repo", t.Repo,
		"--base", base, "--name", name)
	return name, err
}

func repoName(repo string) string {
	_, name, _ := strings.Cut(repo, "/")
	return name
}

// prepareWorktree makes a worktree on the issue's branch (created from the default branch, linked to the issue).
//
// A re-run reuses the issue's existing linked branch, including anything already pushed to it. It keeps the old worktree
// if a failed run left unpushed work there, and makes a fresh one otherwise.
// Pass branch to use an existing remote branch as-is (a PR's branch).
var prepareWorktree = func(t Ticket, workDir, branch string) (string, string, error) {
	cache := filepath.Join(workDir, "repos", repoName(t.Repo))
	wt := filepath.Join(workDir, "runs", fmt.Sprintf("%s-%d", repoName(t.Repo), t.Number))
	git := func(args ...string) (string, error) { return run(append([]string{"git", "-C", cache}, args...)...) }
	if _, err := os.Stat(cache); os.IsNotExist(err) {
		if _, err := run("gh", "repo", "clone", t.Repo, cache, "--", "--quiet"); err != nil {
			return "", "", err
		}
	}
	if _, err := git("remote", "set-head", "origin", "--auto"); err != nil {
		return "", "", err
	}
	base, err := git("symbolic-ref", "--short", "refs/remotes/origin/HEAD")
	if err != nil {
		return "", "", err
	}
	if branch == "" {
		if branch, err = createBranch(t, strings.TrimPrefix(strings.TrimSpace(base), "origin/")); err != nil {
			return "", "", err
		}
	}
	if _, err := git("fetch", "--quiet", "--prune", "origin"); err != nil {
		return "", "", err
	}
	if unpushedWork(wt, branch) {
		logf("continuing the unpushed work in %s (delete that folder to start over)", wt)
		return wt, branch, nil
	}
	git("worktree", "remove", "--force", wt) // fails harmlessly if there is none
	if _, err := git("worktree", "prune"); err != nil {
		return "", "", err
	}
	_, err = git("worktree", "add", "--quiet", "-B", branch, wt, "origin/"+branch)
	return wt, branch, err
}

// unpushedWork is true if wt is on branch with commits or changes the remote lacks, and the remote has nothing wt lacks.
func unpushedWork(wt, branch string) bool {
	git := func(args ...string) (string, error) { return run(append([]string{"git", "-C", wt}, args...)...) }
	if head, err := git("symbolic-ref", "--short", "HEAD"); err != nil || strings.TrimSpace(head) != branch {
		return false
	}
	if _, err := git("merge-base", "--is-ancestor", "origin/"+branch, "HEAD"); err != nil {
		return false // someone pushed since: start from their version
	}
	ahead, err := git("rev-list", "origin/"+branch+"..HEAD")
	dirty, err2 := git("status", "--porcelain")
	return err == nil && err2 == nil && ahead+dirty != ""
}

// otherRepos fetches the other allowed repos and checks out their default branch, for the agent to read.
// It returns one "- repo: path" line each; a repo that fails to sync is left out.
func otherRepos(t Ticket, cfg *Config) string {
	var lines []string
	for _, r := range cfg.AllowedRepos {
		if r == t.Repo {
			continue
		}
		dir := filepath.Join(cfg.WorkDir, "repos", repoName(r))
		var err error
		if _, statErr := os.Stat(dir); os.IsNotExist(statErr) {
			_, err = run("gh", "repo", "clone", r, dir, "--", "--quiet")
		}
		for _, args := range [][]string{{"fetch", "--quiet", "--prune", "origin"}, {"remote", "set-head", "origin", "--auto"},
			{"checkout", "--quiet", "--force", "--detach", "origin/HEAD"}} {
			if err == nil {
				_, err = run(append([]string{"git", "-C", dir}, args...)...)
			}
		}
		if err != nil {
			logf("skipping %s for reading: %v", r, err)
			continue
		}
		lines = append(lines, fmt.Sprintf("- %s: %s", r, dir))
	}
	if len(lines) == 0 {
		return "(none)"
	}
	return strings.Join(lines, "\n")
}

// checkConfig is why agentctl run can't start with these settings, or nil.
func checkConfig(cfg *Config) error {
	switch {
	case cfg.Agent != agentClaude && cfg.Agent != agentCopilot:
		return fmt.Errorf("agent must be %q or %q, not %q: run agentctl setup", agentClaude, agentCopilot, cfg.Agent)
	case cfg.ProjectOwner == "" || cfg.ProjectNumber == 0 || len(cfg.AllowedRepos) == 0:
		return errors.New("project_owner, project_number and allowed_repos must be set in config.local.toml: run agentctl setup")
	case len(cfg.AllowedLabelers) == 0 || cfg.OrchestratorModel == "":
		return errors.New("allowed_labelers and orchestrator_model must be set in config.local.toml: run agentctl setup")
	case cfg.Agent == agentClaude && cfg.MaxBudgetUSD == nil:
		return errors.New("max_budget_usd must be set in config.local.toml for claude: run agentctl setup")
	case cfg.Agent == agentCopilot && cfg.MaxAICredits < copilotMinCredits:
		return fmt.Errorf("max_ai_credits must be at least %d in config.local.toml for copilot: run agentctl setup", copilotMinCredits)
	}
	// Checkouts, logs and lessons are stored by repo name without the owner.
	seen := map[string]string{}
	for _, r := range cfg.AllowedRepos {
		name := strings.ToLower(repoName(r))
		if name == "" {
			return fmt.Errorf("allowed_repos: %q must be owner/name", r)
		}
		if other := seen[name]; other != "" {
			return fmt.Errorf("allowed_repos: %s and %s have the same name, which is not supported", other, r)
		}
		seen[name] = r
	}
	return nil
}

func runMain() error {
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	if err := checkConfig(cfg); err != nil {
		return err
	}
	for _, d := range []string{"repos", "runs", "logs"} {
		if err := os.MkdirAll(filepath.Join(cfg.WorkDir, d), 0o755); err != nil {
			return err
		}
	}
	lock, err := os.OpenFile(filepath.Join(cfg.WorkDir, ".lock"), os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer lock.Close() // keeps the lock held until we return
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		logf("another run is active")
		return nil
	}

	items, err := boardItems(cfg)
	if err != nil {
		return err
	}
	// only shown on the board: an error here does not matter
	os.WriteFile(filepath.Join(cfg.WorkDir, "last-poll"), []byte(now()), 0o644)
	review, err := pickPRFeedback(cfg, items) // finishing open PRs comes before new tickets
	if err != nil {
		return err
	}
	var t *Ticket
	if review != nil {
		t = &review.Ticket
	} else if t, err = pickTicket(cfg, items); err != nil {
		return err
	}
	if t == nil {
		logf("nothing to do")
		return nil
	}

	for _, label := range stateLabels {
		run("gh", "label", "create", label, "-R", t.Repo) // fails harmlessly if it exists
	}
	if err := setState(*t, "bot-working", cfg); err != nil {
		return err
	}
	if review != nil {
		logf("claimed %s#%d for PR feedback on %s", t.Repo, t.Number, review.PRURL)
	} else {
		logf("claimed %s#%d", t.Repo, t.Number)
	}

	board := filepath.Join(cfg.WorkDir, "board.json")
	key := fmt.Sprintf("%s#%d", t.Repo, t.Number)
	crashed := func() {
		boardUpdate(board, key, func(c *Card) { c.Status, c.Agent, c.PID = "failed", "", nil }, "agentctl", "crashed, see cron log")
	}
	defer func() {
		if r := recover(); r != nil {
			crashed()
			panic(r)
		}
	}()
	if err := workOn(*t, cfg, board, key, review); err != nil {
		crashed()
		return err
	}
	return nil
}

func workOn(t Ticket, cfg *Config, board, key string, review *ReviewWork) error {
	name := repoName(t.Repo)
	ticket, err := run("gh", "issue", "view", fmt.Sprint(t.Number), "-R", t.Repo, "--json", "number,title,body,url,labels,comments")
	if err != nil {
		return err
	}
	var issue struct{ Title, URL string }
	if err := json.Unmarshal([]byte(ticket), &issue); err != nil {
		return err
	}
	started := now()
	limit := float64(cfg.MaxAICredits)
	if cfg.Agent != agentCopilot {
		limit, _ = strconv.ParseFloat(fmt.Sprint(cfg.MaxBudgetUSD), 64) // int or float in the TOML
	}
	upd := func(set func(*Card), activity ...string) error { return boardUpdate(board, key, set, activity...) }
	if err := upd(func(c *Card) {
		*c = Card{
			Repo: t.Repo, Number: t.Number, Title: issue.Title, URL: issue.URL, Status: "working", Agent: "agentctl",
			Started: started, Branch: c.Branch, FeedbackHandled: c.FeedbackHandled, Limit: limit,
		} // a new run starts a fresh card and feed
	}, "agentctl", "creating branch and worktree"); err != nil {
		return err
	}
	reviewBranch := ""
	if review != nil {
		reviewBranch = review.Branch
	}
	wt, branch, err := prepareWorktree(t, cfg.WorkDir, reviewBranch)
	if err != nil {
		return err
	}
	upd(func(c *Card) { c.Branch = branch })

	tmpl, err := os.ReadFile(filepath.Join(appRoot, "prompts", "orchestrator.md"))
	if err != nil {
		return err
	}
	template := string(tmpl)
	values := map[string]string{
		"REPO": t.Repo, "NUMBER": fmt.Sprint(t.Number), "BRANCH": branch, "TICKET_JSON": ticket,
		"LESSONS_FILE": filepath.Join(appRoot, "lessons", fmt.Sprintf("%s-%s-%d.md", time.Now().Format("2006-01-02"), name, t.Number)),
		"OTHER_REPOS":  otherRepos(t, cfg),
	}
	if review != nil {
		upd(func(c *Card) { c.PRURL = review.PRURL }, "agentctl", fmt.Sprintf("addressing %d PR comment(s)", len(review.Feedback)))
		fb, err := os.ReadFile(filepath.Join(appRoot, "prompts", "pr-feedback.md"))
		if err != nil {
			return err
		}
		template += "\n" + string(fb)
		var buf bytes.Buffer
		enc := json.NewEncoder(&buf)
		enc.SetEscapeHTML(false)
		enc.SetIndent("", " ")
		enc.Encode(review.Feedback)
		values["PR_URL"], values["PR_FEEDBACK_JSON"] = review.PRURL, strings.TrimSpace(buf.String())
	}
	prompt := renderPrompt(template, values)

	schema, err := os.ReadFile(filepath.Join(appRoot, "result.schema.json"))
	if err != nil {
		return err
	}
	outPath := filepath.Join(cfg.WorkDir, "logs", fmt.Sprintf("%s-%d-%s.jsonl", name, t.Number, time.Now().Format("20060102T150405")))
	logf("running in %s, log: %s", wt, outPath)
	logFile, err := os.Create(outPath)
	if err != nil {
		return err
	}
	defer logFile.Close()
	errFile, err := os.Create(strings.TrimSuffix(outPath, ".jsonl") + ".stderr")
	if err != nil {
		return err
	}
	defer errFile.Close()

	// One JSON event per line feeds the live board.
	cmd, err := agentCommand(cfg, prompt, string(schema))
	if err != nil {
		return err
	}
	cmd.Dir = wt
	cmd.Env = append(os.Environ(), "AGENTCTL_DIR="+appRoot) // the guard hook finds this binary with it
	cmd.Stderr = errFile
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	// Ctrl-C or a kill of agentctl stops the agent too, and the run then ends as failed below.
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigs)
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() {
		for s := range sigs {
			cmd.Process.Signal(s)
		}
	}()
	pid := cmd.Process.Pid
	upd(func(c *Card) { c.PID, c.Log = &pid, outPath }) // agentctl uses pid to stop the run

	var out runOutput
	agents := map[string]string{}
	var blocks []Block
	runCard := &Card{Repo: t.Repo, Number: t.Number, Started: started}
	reader := bufio.NewReader(stdout)
	for {
		line, readErr := reader.ReadBytes('\n')
		if len(line) > 0 {
			logFile.Write(line)
			credits := out.credits
			if lines, ok := out.event(cfg.Agent, line, agents); ok {
				for _, l := range lines {
					upd(func(c *Card) { c.Agent = l[0] }, l[0], l[1])
				}
				if out.credits != credits { // copilot reports spend as it goes: feed the board's budget meter
					upd(func(c *Card) { c.Credits = out.credits })
				}
				// A blocked call comes back to the agent as a tool result event, so this runs right after each block.
				all := guardBlocks(cfg.WorkDir, runCard)
				fresh := all[min(len(blocks), len(all)):]
				for _, b := range fresh {
					upd(nil, "guard", cut(fmt.Sprintf("blocked %s: %s", b.Tool, b.Reason), 200))
				}
				if len(blocks) < maxGuardBlocks && maxGuardBlocks <= len(blocks)+len(fresh) {
					upd(nil, "guard", fmt.Sprintf("%d blocks: stopping the run", maxGuardBlocks))
					cmd.Process.Signal(syscall.SIGTERM)
				}
				blocks = append(blocks, fresh...)
			}
		}
		if readErr == io.EOF {
			break
		} else if readErr != nil {
			return readErr
		}
	}
	waitErr := cmd.Wait()
	stopSignal := ""
	var exitErr *exec.ExitError
	if errors.As(waitErr, &exitErr) {
		ws := exitErr.Sys().(syscall.WaitStatus)
		switch {
		case ws.Signaled():
			stopSignal = ws.Signal().String()
		case ws.ExitStatus() > 128: // the agent handles SIGTERM itself and exits 128+signal
			stopSignal = syscall.Signal(ws.ExitStatus() - 128).String()
		}
		logf("%s exited %d %s", cfg.Agent, ws.ExitStatus(), stopSignal)
	} else if waitErr != nil {
		return waitErr
	}

	result := Result{Status: "failed"}
	if out.result != nil {
		result = *out.result
		if result.Status == "" {
			result.Status = "failed"
		}
	}
	if result.Summary == "" {
		result.Summary = out.text
	}
	if result.Summary == "" {
		result.Summary = "no output, see " + outPath
	}
	if stopSignal != "" {
		result.Summary = fmt.Sprintf("stopped: %s ended by %s (agentctl stop?)", cfg.Agent, stopSignal)
	}
	// GitHub unlinks the branch once a PR exists, so only bot-pr-ready finds a failed feedback run's branch and comments again.
	retryLabel := cfg.TriggerLabel
	if review != nil {
		retryLabel = "bot-pr-ready"
	}
	if len(blocks) >= maxGuardBlocks {
		var list []string
		for _, b := range blocks {
			list = append(list, fmt.Sprintf("- %s %s: %s", b.At[min(11, len(b.At)):], b.Tool, b.Reason))
		}
		result = Result{Status: "failed", Summary: fmt.Sprintf("Stopped: the safety guard blocked %d tool calls in this run, "+
			"so it was ended before finishing. Check whether the ticket asks for something unsafe or the agent went off track, "+
			"then fix the ticket (or the guard, if a block was wrong) and add `%s` again.\n\nBlocked calls:\n%s",
			len(blocks), retryLabel, strings.Join(list, "\n"))}
	}
	cost := costText(out.costUSD, out.credits)
	issueURL := fmt.Sprintf("https://github.com/%s/issues/%d", t.Repo, t.Number)
	upd(func(c *Card) {
		c.Status, c.Agent, c.PID, c.Cost, c.Credits, c.PRURL, c.Summary = result.Status, "", nil, out.costUSD, out.credits, result.PRURL, result.Summary
	}, "agentctl", "finished: "+result.Status)

	switch result.Status {
	case "pr_ready":
		// Feedback posted before this run started is handled; a failed or killed run handles nothing.
		upd(func(c *Card) { c.FeedbackHandled = started })
		if err := setState(t, "bot-pr-ready", cfg); err != nil {
			return err
		}
		logf("PR ready for human review: %s\nTicket: %s (cost %s)\n%s", result.PRURL, issueURL, cost, result.Summary)
	case "needs_info":
		if err := setState(t, "bot-needs-info", cfg); err != nil {
			return err
		}
		openDependencies(result.Dependencies, t, issueURL, cfg)
		logf("needs more info on %s (questions posted on the ticket)", issueURL)
	default:
		if err := setState(t, "bot-failed", cfg); err != nil {
			return err
		}
		if unpushedWork(wt, branch) {
			result.Summary += fmt.Sprintf("\n\nThe unpushed work is kept on the machine that ran this. "+
				"Add `%s` again and the next run there continues from it.", retryLabel)
		}
		run("gh", "issue", "comment", fmt.Sprint(t.Number), "-R", t.Repo, "--body", "🤖 ticket-to-pr failed: "+result.Summary)
		logf("failed on %s (cost %s)\n%s", issueURL, cost, result.Summary)
	}
	logf("done %s#%d: %s %s", t.Repo, t.Number, result.Status, result.PRURL)
	return nil
}
