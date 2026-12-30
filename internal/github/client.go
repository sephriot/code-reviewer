package github

import (
	"context"
	"errors"
	"fmt"
	"log"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/go-github/v68/github"
	"golang.org/x/oauth2"
)

type PRSummary struct {
	Owner     string
	Repo      string
	Number    int
	Title     string
	Author    string
	CommitSHA string
	Additions *int
	Deletions *int
	Draft     bool
	State     string
	UpdatedAt time.Time
}

type ReviewSubmission struct {
	Outcome  string
	Body     string
	CommitID string
	Comments []ReviewComment
}

type ReviewComment struct {
	File     string
	Line     int
	Message  string
	CommitID string
}

type AssignmentSnapshot struct {
	PRs      []PRSummary
	Complete bool
}

type ReviewState string

const (
	ReviewStateCommented        ReviewState = "commented"
	ReviewStateApproved         ReviewState = "approved"
	ReviewStateChangesRequested ReviewState = "changes_requested"
)

type EffectiveReview struct {
	CommitSHA string
	ID        int64
	State     ReviewState
}

type Client struct {
	*github.Client
	username string
}

func New(token, username string) *Client {
	ts := oauth2.StaticTokenSource(&oauth2.Token{AccessToken: token})
	tc := oauth2.NewClient(context.Background(), ts)
	return &Client{
		Client:   github.NewClient(tc),
		username: username,
	}
}

func (c *Client) ListReviewAssignments(ctx context.Context) (AssignmentSnapshot, error) {
	snapshot := AssignmentSnapshot{Complete: true}
	var discoveryErrors []error

	direct, complete, err := c.searchPRSummariesDetailed(
		ctx,
		fmt.Sprintf("is:open is:pr review-requested:%s", c.username),
		"search direct review assignments",
	)
	snapshot.PRs = append(snapshot.PRs, direct...)
	if err != nil {
		discoveryErrors = append(discoveryErrors, err)
	}
	if err != nil || !complete {
		snapshot.Complete = false
	}

	teams, err := c.listUserTeams(ctx)
	if err != nil {
		snapshot.Complete = false
		discoveryErrors = append(discoveryErrors, err)
	}
	for _, team := range teams {
		teamPRs, complete, err := c.searchPRSummariesDetailed(
			ctx,
			fmt.Sprintf("is:open is:pr team-review-requested:%s/%s", team.Organization.GetLogin(), team.GetSlug()),
			fmt.Sprintf("search review assignments for %s/%s", team.Organization.GetLogin(), team.GetSlug()),
		)
		snapshot.PRs = append(snapshot.PRs, teamPRs...)
		if err != nil {
			discoveryErrors = append(discoveryErrors, err)
		}
		if err != nil || !complete {
			snapshot.Complete = false
		}
	}

	deduplicated := make(map[string]PRSummary, len(snapshot.PRs))
	for _, pr := range snapshot.PRs {
		key := strings.ToLower(fmt.Sprintf("%s/%s#%d", pr.Owner, pr.Repo, pr.Number))
		deduplicated[key] = pr
	}
	snapshot.PRs = snapshot.PRs[:0]
	for _, pr := range deduplicated {
		snapshot.PRs = append(snapshot.PRs, pr)
	}
	sort.Slice(snapshot.PRs, func(i, j int) bool {
		left := fmt.Sprintf("%s/%s#%d", snapshot.PRs[i].Owner, snapshot.PRs[i].Repo, snapshot.PRs[i].Number)
		right := fmt.Sprintf("%s/%s#%d", snapshot.PRs[j].Owner, snapshot.PRs[j].Repo, snapshot.PRs[j].Number)
		return left < right
	})
	return snapshot, errors.Join(discoveryErrors...)
}

func (c *Client) searchPRSummariesDetailed(ctx context.Context, query, errLabel string) ([]PRSummary, bool, error) {
	opts := &github.SearchOptions{
		Sort:  "updated",
		Order: "desc",
		ListOptions: github.ListOptions{
			PerPage: 100,
		},
	}
	var all []PRSummary
	complete := true
	for {
		result, resp, err := c.Search.Issues(ctx, query, opts)
		if err != nil {
			return all, false, fmt.Errorf("%s: %w", errLabel, err)
		}
		complete = complete && !result.GetIncompleteResults()
		all = append(all, prIssuesToSummaries(result.Issues)...)
		if resp == nil || resp.NextPage == 0 {
			return all, complete, nil
		}
		opts.Page = resp.NextPage
	}
}

func (c *Client) listUserTeams(ctx context.Context) ([]*github.Team, error) {
	opts := &github.ListOptions{PerPage: 100}
	var all []*github.Team
	for {
		teams, resp, err := c.Teams.ListUserTeams(ctx, opts)
		if err != nil {
			return all, fmt.Errorf("list authenticated user teams: %w", err)
		}
		for _, team := range teams {
			if team.Organization == nil || team.Organization.GetLogin() == "" || team.GetSlug() == "" {
				return all, fmt.Errorf("list authenticated user teams: team is missing organization or slug")
			}
			all = append(all, team)
		}
		if resp == nil || resp.NextPage == 0 {
			return all, nil
		}
		opts.Page = resp.NextPage
	}
}

func prIssuesToSummaries(issues []*github.Issue) []PRSummary {
	var summaries []PRSummary
	for _, issue := range issues {
		if issue.PullRequestLinks == nil {
			continue
		}
		repoFull := issue.GetRepositoryURL()
		owner, repo := parseRepoURL(repoFull)
		summaries = append(summaries, PRSummary{
			Owner:     owner,
			Repo:      repo,
			Number:    issue.GetNumber(),
			Title:     issue.GetTitle(),
			Author:    issue.GetUser().GetLogin(),
			CommitSHA: "",
			Draft:     false,
			State:     "open",
			UpdatedAt: issue.GetUpdatedAt().Time,
		})
	}
	return summaries
}

// NormalizePRState maps GitHub PR fields to our stored state.
// GitHub only returns open|closed; merged PRs are closed with merged=true.
func NormalizePRState(ghState string, merged bool) string {
	if merged {
		return "merged"
	}
	if ghState == "" {
		return "open"
	}
	return ghState
}

func (c *Client) GetPRDetails(ctx context.Context, owner, repo string, number int) (*PRSummary, error) {
	pr, _, err := c.PullRequests.Get(ctx, owner, repo, number)
	if err != nil {
		return nil, fmt.Errorf("get PR %s/%s#%d: %w", owner, repo, number, err)
	}
	sha := ""
	if pr.Head != nil {
		sha = pr.Head.GetSHA()
	}
	return &PRSummary{
		Owner:     owner,
		Repo:      repo,
		Number:    pr.GetNumber(),
		Title:     pr.GetTitle(),
		Author:    pr.GetUser().GetLogin(),
		CommitSHA: sha,
		Additions: pr.Additions,
		Deletions: pr.Deletions,
		Draft:     pr.GetDraft(),
		State:     NormalizePRState(pr.GetState(), pr.GetMerged()),
		UpdatedAt: pr.GetUpdatedAt().Time,
	}, nil
}

func (c *Client) GetEffectiveReview(ctx context.Context, owner, repo string, number int) (*EffectiveReview, error) {
	opts := &github.ListOptions{PerPage: 100}
	var latest *github.PullRequestReview
	for {
		reviews, resp, err := c.PullRequests.ListReviews(ctx, owner, repo, number, opts)
		if err != nil {
			return nil, fmt.Errorf("list reviews for %s/%s#%d: %w", owner, repo, number, err)
		}
		for _, r := range reviews {
			if !strings.EqualFold(r.GetUser().GetLogin(), c.username) {
				continue
			}
			if latest == nil || reviewAfter(r, latest) {
				latest = r
			}
		}
		if resp == nil || resp.NextPage == 0 {
			break
		}
		opts.Page = resp.NextPage
	}

	if latest == nil {
		return nil, nil
	}
	var state ReviewState
	switch strings.ToUpper(latest.GetState()) {
	case "COMMENTED":
		state = ReviewStateCommented
	case "APPROVED":
		state = ReviewStateApproved
	case "CHANGES_REQUESTED":
		state = ReviewStateChangesRequested
	default:
		return nil, nil
	}
	return &EffectiveReview{ID: latest.GetID(), State: state, CommitSHA: latest.GetCommitID()}, nil
}

func reviewAfter(left, right *github.PullRequestReview) bool {
	leftTime := left.GetSubmittedAt().Time
	rightTime := right.GetSubmittedAt().Time
	if leftTime.IsZero() || rightTime.IsZero() {
		return left.GetID() > right.GetID()
	}
	if leftTime.Equal(rightTime) {
		return left.GetID() > right.GetID()
	}
	return leftTime.After(rightTime)
}

func (c *Client) SubmitReview(ctx context.Context, owner, repo string, number int, submission ReviewSubmission) (int64, error) {
	var event string
	switch submission.Outcome {
	case "approve_without_comments", "approve_with_comments":
		event = "APPROVE"
	case "changes_requested":
		event = "REQUEST_CHANGES"
	case "human_review":
		event = "COMMENT"
	case "tool_failed":
		event = "COMMENT"
	default:
		event = "COMMENT"
	}

	review := &github.PullRequestReviewRequest{
		Body:  &submission.Body,
		Event: &event,
	}
	if submission.CommitID != "" {
		review.CommitID = &submission.CommitID
	}
	if err := c.addReviewComments(ctx, owner, repo, number, review, submission.Comments); err != nil {
		return 0, err
	}

	created, _, err := c.PullRequests.CreateReview(ctx, owner, repo, number, review)
	if err != nil {
		return 0, fmt.Errorf("submit review for %s/%s#%d: %w", owner, repo, number, err)
	}
	log.Printf("submitted review for %s/%s#%d (event=%s, comments=%d)", owner, repo, number, event, len(submission.Comments))
	return created.GetID(), nil
}

func (c *Client) addReviewComments(ctx context.Context, owner, repo string, number int, review *github.PullRequestReviewRequest, comments []ReviewComment) error {
	if len(comments) == 0 {
		return nil
	}

	patches := make(map[string]string)
	opts := &github.ListOptions{PerPage: 100}
	for {
		files, resp, err := c.PullRequests.ListFiles(ctx, owner, repo, number, opts)
		if err != nil {
			return fmt.Errorf("list changed files for %s/%s#%d: %w", owner, repo, number, err)
		}
		for _, file := range files {
			patches[file.GetFilename()] = file.GetPatch()
		}
		if resp.NextPage == 0 {
			break
		}
		opts.Page = resp.NextPage
	}

	var body strings.Builder
	body.WriteString(review.GetBody())
	for _, comment := range comments {
		if !patchContainsRightLine(patches[comment.File], comment.Line) {
			if body.Len() > 0 {
				body.WriteString("\n\n")
			}
			fmt.Fprintf(&body, "**`%s:%d`**\n\n%s", comment.File, comment.Line, comment.Message)
			continue
		}
		review.Comments = append(review.Comments, &github.DraftReviewComment{
			Path: &comment.File,
			Body: &comment.Message,
			Line: &comment.Line,
			Side: github.String("RIGHT"),
		})
	}
	review.Body = github.String(body.String())
	return nil
}

var hunkHeader = regexp.MustCompile(`^@@ -[0-9]+(?:,[0-9]+)? \+([0-9]+)(?:,[0-9]+)? @@`)

func patchContainsRightLine(patch string, target int) bool {
	nextLine := 0
	for line := range strings.SplitSeq(patch, "\n") {
		if line == "" {
			continue
		}
		switch line[0] {
		case '@':
			nextLine = 0
			if match := hunkHeader.FindStringSubmatch(line); match != nil {
				start, err := strconv.Atoi(match[1])
				if err == nil {
					nextLine = start
				}
			}
		case ' ', '+':
			if nextLine > 0 {
				if nextLine == target {
					return true
				}
				nextLine++
			}
		}
	}
	return false
}

func (c *Client) CreatePRComment(ctx context.Context, owner, repo string, number int, body string) error {
	comment := &github.IssueComment{
		Body: &body,
	}
	_, _, err := c.Issues.CreateComment(ctx, owner, repo, number, comment)
	if err != nil {
		return fmt.Errorf("create comment on %s/%s#%d: %w", owner, repo, number, err)
	}
	return nil
}

func (c *Client) CreateReviewComment(ctx context.Context, owner, repo string, number int, comment ReviewComment) error {
	if comment.CommitID == "" {
		return fmt.Errorf("create review comment on %s/%s#%d: commit_id is required", owner, repo, number)
	}
	body := comment.Message
	_, _, err := c.PullRequests.CreateComment(ctx, owner, repo, number, &github.PullRequestComment{
		Body:     &body,
		Path:     &comment.File,
		Line:     &comment.Line,
		Side:     github.String("RIGHT"),
		CommitID: &comment.CommitID,
	})
	if err != nil {
		return fmt.Errorf("create review comment on %s/%s#%d: %w", owner, repo, number, err)
	}
	return nil
}

func parseRepoURL(url string) (string, string) {
	parts := strings.Split(strings.TrimPrefix(url, "https://api.github.com/repos/"), "/")
	if len(parts) >= 2 {
		return parts[0], parts[1]
	}
	return "", ""
}

func (c *Client) GetFileContent(ctx context.Context, owner, repo, commitSHA, path string, line int, contextLines int) (content string, startLine int, err error) {
	opts := &github.RepositoryContentGetOptions{Ref: commitSHA}
	fileContent, _, _, err := c.Repositories.GetContents(ctx, owner, repo, path, opts)
	if err != nil {
		return "", 0, fmt.Errorf("get %s/%s/%s @ %s: %w", owner, repo, path, commitSHA, err)
	}
	if fileContent == nil {
		return "", 0, fmt.Errorf("%s is not a file", path)
	}
	decoded, err := fileContent.GetContent()
	if err != nil {
		return "", 0, fmt.Errorf("decode %s/%s/%s: %w", owner, repo, path, err)
	}
	lines := strings.Split(strings.TrimSuffix(decoded, "\n"), "\n")
	if decoded == "" || line < 1 || line > len(lines) {
		return "", 0, fmt.Errorf("line %d outside %s", line, path)
	}
	start := max(0, line-1-contextLines)
	end := min(len(lines), line+contextLines)
	return strings.Join(lines[start:end], "\n"), start + 1, nil
}
