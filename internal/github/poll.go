package github

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"
)

// The calls the poller makes to see what changed. All are reads. The lists and the check runs ask
// GitHub "has this changed?" (an ETag), because an unchanged answer costs nothing against the
// rate limit.

// PageSize is how many pull requests or issues one list page holds.
const PageSize = 50

type etagged struct {
	etag string
	body []byte
}

const maxEtags = 500

func etagKey(token, path string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:6]) + path
}

func (c *Client) cached(key string) (etagged, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.etags[key]
	return e, ok && e.etag != ""
}

func (c *Client) keep(key string, e etagged) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.etags == nil || len(c.etags) >= maxEtags {
		c.etags = map[string]etagged{}
	}
	c.etags[key] = e
}

// Listed is one entry of a list of pull requests or issues.
type Listed struct {
	Number    int
	Kind      string // "pr" or "issue"
	Open      bool
	Merged    bool
	Title     string
	Body      string
	Author    string
	Draft     bool
	HeadSHA   string
	Base      string
	Labels    []string
	Reviewers []string // users whose review is requested (pull requests)
	Updated   time.Time
}

type listedJSON struct {
	Number      int       `json:"number"`
	State       string    `json:"state"`
	Title       string    `json:"title"`
	Body        string    `json:"body"`
	Draft       bool       `json:"draft"`
	MergedAt    *time.Time `json:"merged_at"`
	UpdatedAt   time.Time  `json:"updated_at"`
	PullRequest *struct{} `json:"pull_request"`
	User        struct {
		Login string `json:"login"`
	} `json:"user"`
	Labels []struct {
		Name string `json:"name"`
	} `json:"labels"`
	Reviewers []struct {
		Login string `json:"login"`
	} `json:"requested_reviewers"`
	Head struct {
		SHA string `json:"sha"`
	} `json:"head"`
	Base struct {
		Ref string `json:"ref"`
	} `json:"base"`
}

func (j listedJSON) listed(kind string) Listed {
	l := Listed{Number: j.Number, Kind: kind, Open: j.State == "open", Merged: j.MergedAt != nil, Title: j.Title, Body: j.Body, Author: j.User.Login,
		Draft: j.Draft, HeadSHA: j.Head.SHA, Base: j.Base.Ref, Updated: j.UpdatedAt}
	for _, x := range j.Labels {
		l.Labels = append(l.Labels, x.Name)
	}
	for _, x := range j.Reviewers {
		l.Reviewers = append(l.Reviewers, x.Login)
	}
	return l
}

// ListPulls lists pull requests, the most recently updated first, one page at a time from 1.
// state is "open" or "all".
func (c *Client) ListPulls(ctx context.Context, token, name, state string, page int) ([]Listed, error) {
	var raw []listedJSON
	path := fmt.Sprintf("/repos/%s/pulls?state=%s&sort=updated&direction=desc&per_page=%d&page=%d", name, state, PageSize, page)
	if _, err := c.fetch(ctx, token, path, &raw, true); err != nil {
		return nil, err
	}
	out := make([]Listed, len(raw))
	for i, j := range raw {
		out[i] = j.listed("pr")
	}
	return out, nil
}

// ListIssues lists issues updated since a time, the most recently updated first, one page at a
// time from 1; state is "open" or "all". GitHub mixes pull requests in (their Kind is "pr"), and a
// full page means there may be more.
func (c *Client) ListIssues(ctx context.Context, token, name, state string, since time.Time, page int) ([]Listed, error) {
	var raw []listedJSON
	path := fmt.Sprintf("/repos/%s/issues?state=%s&sort=updated&direction=desc&per_page=%d&page=%d", name, state, PageSize, page)
	if !since.IsZero() {
		path += "&since=" + url.QueryEscape(since.UTC().Format(time.RFC3339))
	}
	if _, err := c.fetch(ctx, token, path, &raw, true); err != nil {
		return nil, err
	}
	out := make([]Listed, len(raw))
	for i, j := range raw {
		out[i] = j.listed("issue")
		if j.PullRequest != nil {
			out[i].Kind = "pr"
		}
	}
	return out, nil
}

// RepoComment is a comment on any issue or pull request of a repository.
type RepoComment struct {
	ID          int64
	Number      int // the issue or pull request it is on
	Author      string
	Body        string
	Updated     time.Time
	Association string
}

// RepoComments lists the comments on a repository's issues and pull requests that were created or
// edited since a time, oldest first, 100 to a page from page 1.
func (c *Client) RepoComments(ctx context.Context, token, name string, since time.Time, page int) ([]RepoComment, error) {
	path := fmt.Sprintf("/repos/%s/issues/comments?sort=created&direction=asc&per_page=100&page=%d", name, page)
	if !since.IsZero() {
		path += "&since=" + url.QueryEscape(since.UTC().Format(time.RFC3339))
	}
	return c.repoComments(ctx, token, path)
}

// LatestComment is the newest comment of a repository's issues and pull requests, or nil when there
// is none.
func (c *Client) LatestComment(ctx context.Context, token, name string) (*RepoComment, error) {
	cs, err := c.repoComments(ctx, token, "/repos/"+name+"/issues/comments?sort=created&direction=desc&per_page=1")
	if err != nil || len(cs) == 0 {
		return nil, err
	}
	return &cs[0], nil
}

func (c *Client) repoComments(ctx context.Context, token, path string) ([]RepoComment, error) {
	var raw []struct {
		ID          int64     `json:"id"`
		Body        string    `json:"body"`
		Association string    `json:"author_association"`
		IssueURL    string    `json:"issue_url"`
		UpdatedAt   time.Time `json:"updated_at"`
		User        struct {
			Login string `json:"login"`
		} `json:"user"`
	}
	if _, err := c.fetch(ctx, token, path, &raw, true); err != nil {
		return nil, err
	}
	var out []RepoComment
	for _, x := range raw {
		var n int
		if i := strings.LastIndex(x.IssueURL, "/"); i >= 0 {
			fmt.Sscanf(x.IssueURL[i+1:], "%d", &n)
		}
		out = append(out, RepoComment{ID: x.ID, Number: n, Author: x.User.Login, Body: x.Body, Updated: x.UpdatedAt, Association: x.Association})
	}
	return out, nil
}

// Review is a review submitted on a pull request.
type Review struct {
	Author    string
	State     string
	Submitted time.Time
}

// Reviews lists a pull request's reviews, oldest first, up to 100.
func (c *Client) Reviews(ctx context.Context, token, name string, number int) ([]Review, error) {
	var raw []struct {
		State       string    `json:"state"`
		SubmittedAt time.Time `json:"submitted_at"`
		User        struct {
			Login string `json:"login"`
		} `json:"user"`
	}
	if _, err := c.fetch(ctx, token, fmt.Sprintf("/repos/%s/pulls/%d/reviews?per_page=100", name, number), &raw, true); err != nil {
		return nil, err
	}
	out := make([]Review, len(raw))
	for i, x := range raw {
		out[i] = Review{x.User.Login, x.State, x.SubmittedAt}
	}
	return out, nil
}

// CIState reads the check runs of a commit: "pending" while any has not completed; once all have,
// "failed" if one failed, was cancelled or timed out, otherwise "passed"; "none" when the commit has
// no check runs. Commit statuses of the older kind are not read.
func (c *Client) CIState(ctx context.Context, token, name, sha string) (string, error) {
	if !refRE.MatchString(sha) {
		return "", fmt.Errorf("%q is not a commit", sha)
	}
	var r struct {
		CheckRuns []struct {
			Status     string `json:"status"`
			Conclusion string `json:"conclusion"`
		} `json:"check_runs"`
	}
	if _, err := c.fetch(ctx, token, fmt.Sprintf("/repos/%s/commits/%s/check-runs?per_page=100", name, sha), &r, true); err != nil {
		return "", err
	}
	state := "none"
	for _, run := range r.CheckRuns {
		switch {
		case run.Status != "completed":
			return "pending", nil
		case run.Conclusion == "failure" || run.Conclusion == "cancelled" || run.Conclusion == "timed_out" ||
			run.Conclusion == "action_required" || run.Conclusion == "startup_failure":
			state = "failed"
		case state == "none":
			state = "passed"
		}
	}
	return state, nil
}

// PRGate holds live GitHub mergeability & CI status for a pull request's head commit.
type PRGate struct {
	State               string // "open" or "closed"
	Merged              bool   // true when the PR has already been merged on GitHub
	Draft               bool   // true when the PR was converted back to draft
	HeadSHA             string // live head commit SHA from GitHub
	Mergeable           *bool
	MergeableState      string // "clean", "dirty", "blocked", "unstable", "behind", "unknown"
	MaintainerCanModify bool   // true when fork author allows maintainer edits (or same-repo branch)
	CanPush             bool   // true when the bot's GitHub token has write/push permission on the repo
	CIState             string // "passed", "failed", "pending", "awaiting_approval", "none"
	CIURL               string // direct GitHub Actions run URL (for failed/awaiting/latest run), if available
	AwaitingApproval    int    // count of GitHub Actions workflow runs awaiting maintainer approval
	PendingRuns         int    // count of queued / in_progress workflow runs
	FailedRuns          int    // count of failed workflow runs
}

// mergeableRetryWait is how long PRMergeGate pauses before re-reading a pull request whose
// mergeable field is temporarily null/"unknown" right after the base branch advances.
var mergeableRetryWait = 1500 * time.Millisecond

// PRMergeGate checks GitHub for merge conflicts, check-runs, and Actions workflow runs (including
// fork PR workflows awaiting maintainer approval) on pull request number at headSHA.
func (c *Client) PRMergeGate(ctx context.Context, token, name string, number int, headSHA string) (*PRGate, error) {
	pr, err := c.PullRequest(ctx, token, name, number)
	if err != nil {
		return nil, err
	}
	// GitHub computes mergeable lazily after pushes to the base branch, returning mergeable=null /
	// mergeable_state="unknown" on the first GET while kicking off background calculation (~1-2s).
	// Retry up to twice so conflicted PRs are not misclassified as clean or awaiting CI approval.
	for attempt := 0; attempt < 2 && strings.EqualFold(strings.TrimSpace(pr.State), "open") && !pr.Merged && !pr.Draft &&
		(pr.Mergeable == nil || strings.EqualFold(strings.TrimSpace(pr.MergeableState), "unknown")); attempt++ {
		if mergeableRetryWait > 0 {
			select {
			case <-ctx.Done():
				break
			case <-time.After(mergeableRetryWait):
			}
		}
		if ctx.Err() != nil {
			break
		}
		if next, rerr := c.PullRequest(ctx, token, name, number); rerr == nil && next != nil {
			pr = next
		} else {
			break
		}
	}
	sha := headSHA
	if pr.HeadSHA != "" {
		sha = pr.HeadSHA
	}
	g := &PRGate{
		State:               strings.ToLower(strings.TrimSpace(pr.State)),
		Merged:              pr.Merged,
		Draft:               pr.Draft,
		HeadSHA:             pr.HeadSHA,
		Mergeable:           pr.Mergeable,
		MergeableState:      strings.ToLower(strings.TrimSpace(pr.MergeableState)),
		MaintainerCanModify: pr.MaintainerCanModify,
		CanPush:             pr.CanPush,
		CIState:             "none",
	}
	if g.State == "closed" || g.Merged {
		return g, nil
	}
	if sha != "" && refRE.MatchString(sha) {
		if ci, err := c.CIState(ctx, token, name, sha); err == nil && ci != "" {
			g.CIState = ci
		}
		// Check Actions workflow runs for fork-PR "action_required" (awaiting approval) or running/failed workflows.
		var ar struct {
			WorkflowRuns []struct {
				Status     string `json:"status"`
				Conclusion string `json:"conclusion"`
				HTMLURL    string `json:"html_url"`
			} `json:"workflow_runs"`
		}
		if _, err := c.fetch(ctx, token, fmt.Sprintf("/repos/%s/actions/runs?head_sha=%s&per_page=30", name, sha), &ar, true); err == nil {
			var failURL, awaitURL, pendURL, passURL string
			for _, run := range ar.WorkflowRuns {
				switch run.Status {
				case "action_required":
					g.AwaitingApproval++
					if awaitURL == "" {
						awaitURL = run.HTMLURL
					}
				case "queued", "in_progress", "waiting", "pending", "requested":
					g.PendingRuns++
					if pendURL == "" {
						pendURL = run.HTMLURL
					}
				case "completed":
					switch run.Conclusion {
					case "action_required":
						g.AwaitingApproval++
						if awaitURL == "" {
							awaitURL = run.HTMLURL
						}
					case "failure", "timed_out", "startup_failure":
						g.FailedRuns++
						if failURL == "" {
							failURL = run.HTMLURL
						}
					case "success":
						if passURL == "" {
							passURL = run.HTMLURL
						}
						if g.CIState == "none" {
							g.CIState = "passed"
						}
					}
				}
			}
			switch {
			case g.FailedRuns > 0:
				g.CIState = "failed"
				g.CIURL = failURL
			case g.AwaitingApproval > 0 && g.CIState != "failed":
				g.CIState = "awaiting_approval"
				g.CIURL = awaitURL
			case g.PendingRuns > 0 && g.CIState != "failed":
				g.CIState = "pending"
				g.CIURL = pendURL
			case passURL != "":
				g.CIURL = passURL
			}
		}
	}
	return g, nil
}

// Role is a user's role on a repository: admin, maintain, write, triage, read, or none for a user
// with no access (or no such user).
func (c *Client) Role(ctx context.Context, token, name, user string) (string, error) {
	if !loginRE.MatchString(user) {
		return "none", nil
	}
	var r struct {
		Permission string `json:"permission"`
		RoleName   string `json:"role_name"`
	}
	if _, err := c.get(ctx, token, fmt.Sprintf("/repos/%s/collaborators/%s/permission", name, url.PathEscape(user)), &r); err != nil {
		if errors.Is(err, ErrNoRepo) {
			return "none", nil
		}
		return "", err
	}
	if r.RoleName != "" {
		return r.RoleName, nil
	}
	return r.Permission, nil
}

// DefaultBranch is the branch a repository's pull requests target unless told otherwise.
func (c *Client) DefaultBranch(ctx context.Context, token, name string) (string, error) {
	var r struct {
		DefaultBranch string `json:"default_branch"`
	}
	if _, err := c.get(ctx, token, "/repos/"+name, &r); err != nil {
		return "", err
	}
	return r.DefaultBranch, nil
}
