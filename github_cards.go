package main

// Build board cards from GitHub issue labels and their history.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// Fetch the 100 most recently updated open issues matching the search.
const githubQuery = `query($q: String!) {
  viewer { login }
  search(query: $q, type: ISSUE, first: 100) { nodes { ... on Issue {
    number title url repository { nameWithOwner } labels(first: 50) { nodes { name } }
    timelineItems(itemTypes: LABELED_EVENT, last: 50) { nodes { ... on LabeledEvent {
      createdAt label { name } actor { login ... on User { name } } } } }
    closedByPullRequestsReferences(last: 1, includeClosedPrs: true) { nodes { url } }
  } } }
}`

type githubData struct {
	Data struct {
		Viewer struct{ Login string }
		Search struct {
			Nodes []struct {
				Number     int
				Title, URL string
				Repository struct{ NameWithOwner string }
				Labels     struct{ Nodes []struct{ Name string } }

				TimelineItems struct {
					Nodes []struct {
						CreatedAt time.Time
						Label     struct{ Name string }
						Actor     struct{ Login, Name string }
					}
				}
				ClosedByPullRequestsReferences struct{ Nodes []struct{ URL string } }
			}
		}
	}
}

// githubCard is a ticket as GitHub sees it. mine: the last run on it was by the user the board is logged in as.
type githubCard struct {
	Card
	mine bool
}

// githubCards is a card per ticket with a state label, owned by whoever's agentctl last claimed it (bot-working).
func githubCards(d githubData) map[string]githubCard {
	cards := map[string]githubCard{}
	for _, n := range d.Data.Search.Nodes {
		c := githubCard{Card: Card{Repo: n.Repository.NameWithOwner, Number: n.Number, Title: n.Title, URL: n.URL}}
		label := ""
		for _, l := range n.Labels.Nodes {
			if contains(stateLabels, l.Name) {
				label = l.Name
			}
		}
		for _, e := range n.TimelineItems.Nodes { // oldest first
			at := e.CreatedAt.Local().Format("2006-01-02T15:04:05") // like now()
			if e.Label.Name == "bot-working" {
				c.Started, c.Owner, c.mine = at, e.Actor.Name, e.Actor.Login == d.Data.Viewer.Login
				if c.Owner == "" {
					c.Owner = e.Actor.Login
				}
			}
			if e.Label.Name == label {
				c.Updated = at
			}
		}
		if label == "" || c.Owner == "" {
			continue // labeled by hand, never claimed by an agentctl
		}
		c.Status = strings.ReplaceAll(strings.TrimPrefix(label, "bot-"), "-", "_")
		if prs := n.ClosedByPullRequestsReferences.Nodes; c.Status == "pr_ready" && len(prs) > 0 {
			c.PRURL = prs[0].URL
		}
		cards[fmt.Sprintf("%s#%d", c.Repo, c.Number)] = c
	}
	return cards
}

// mergeGitHubCards preserves the local feed and cost unless a different account
// claimed the issue after the local run started.
func mergeGitHubCards(board map[string]*Card, remote map[string]githubCard) {
	for key, t := range remote {
		if local := board[key]; local == nil || !t.mine && t.Started > local.Started {
			c := t.Card // a copy: the remote card is cached, and the board fills in the served-only fields
			board[key] = &c
		}
	}
}

var (
	githubMu    sync.Mutex
	githubAt    time.Time
	githubCache map[string]githubCard
)

// cachedGitHubCards refreshes at most once per prCheckInterval and keeps the last successful result on error.
func cachedGitHubCards(repos []string) map[string]githubCard {
	githubMu.Lock()
	defer githubMu.Unlock()
	if len(repos) == 0 || time.Since(githubAt) < prCheckInterval { // without repos the search would cover all of GitHub
		return githubCache
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	q := "is:issue is:open sort:updated-desc label:" + strings.Join(stateLabels, ",") + " repo:" + strings.Join(repos, " repo:")
	var errb bytes.Buffer
	cmd := exec.CommandContext(ctx, "gh", "api", "graphql", "-f", "query="+githubQuery, "-f", "q="+q)
	cmd.Stderr = &errb
	out, err := cmd.Output()
	var d githubData
	if err == nil {
		err = json.Unmarshal(out, &d)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "could not read issues from GitHub: %v %s\n", err, strings.TrimSpace(errb.String()))
	} else {
		githubCache = githubCards(d)
	}
	githubAt = time.Now()
	return githubCache
}
