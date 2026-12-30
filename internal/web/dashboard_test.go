package web

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sephriot/code-reviewer/internal/config"
	"github.com/sephriot/code-reviewer/internal/db"
	gh "github.com/sephriot/code-reviewer/internal/github"
)

type fakeWebGitHub struct {
	commentErr  error
	submittedID int64
	head        string
	submissions []gh.ReviewSubmission
}

func (f *fakeWebGitHub) GetPRDetails(context.Context, string, string, int) (*gh.PRSummary, error) {
	return &gh.PRSummary{State: db.PRStateOpen, CommitSHA: f.head}, nil
}

func (f *fakeWebGitHub) SubmitReview(_ context.Context, _, _ string, _ int, submission gh.ReviewSubmission) (int64, error) {
	f.submissions = append(f.submissions, submission)
	return f.submittedID, nil
}

func (f *fakeWebGitHub) CreateReviewComment(context.Context, string, string, int, gh.ReviewComment) error {
	return f.commentErr
}

func (f *fakeWebGitHub) GetFileContent(context.Context, string, string, string, string, int, int) (string, int, error) {
	return "", 0, nil
}

func TestDashboardQueueShowsFilteredPR(t *testing.T) {
	d, err := db.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { d.Close() })

	prID, err := d.UpsertPR(db.PullRequest{
		Repo: "org/filtered", PRNumber: 42, Title: "draft pr", Author: "alice",
		CommitSHA: "abc", State: db.PRStateOpen, IsAssigned: true, FilteredReason: "draft",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.CreateReviewRequest(prID, "abc"); err != nil {
		t.Fatal(err)
	}

	s := New(&config.Config{}, d, nil, nil)
	rr := httptest.NewRecorder()
	s.dashboard(rr, httptest.NewRequest(http.MethodGet, "/", nil))

	body := rr.Body.String()
	if rr.Code != http.StatusOK {
		t.Fatalf("status %d body %s", rr.Code, body)
	}
	if !strings.Contains(body, "org/filtered#42") {
		t.Fatalf("queue missing filtered PR label; body:\n%s", body)
	}
	if !strings.Contains(body, `href="/org/filtered/pull/42/"`) {
		t.Fatal("queue missing GitHub-style PR link")
	}
	if strings.Contains(body, ">#0</a>") {
		t.Fatalf("queue rendered #0; body:\n%s", body)
	}
	if !strings.Contains(body, `id="mute-notifications"`) {
		t.Fatalf("dashboard missing mute checkbox; body:\n%s", body)
	}
}

func TestPRLineChangesAppearOnDashboardAndDetail(t *testing.T) {
	d, err := db.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	additions, deletions := 24, 7
	prID, err := d.UpsertPR(db.PullRequest{
		Repo: "org/repo", PRNumber: 1, Title: "change", Author: "alice",
		CommitSHA: "abc", State: db.PRStateOpen, IsAssigned: true,
		Additions: &additions, Deletions: &deletions,
	})
	if err != nil {
		t.Fatal(err)
	}
	s := New(&config.Config{}, d, nil, nil)
	for _, path := range []string{"/", "/pr/" + strconv.FormatInt(prID, 10)} {
		rr := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		if path == "/" {
			s.dashboard(rr, req)
			if !strings.Contains(rr.Body.String(), `href="/org/repo/pull/1/"`) {
				t.Fatal("dashboard missing GitHub-style PR link")
			}
		} else {
			s.prDetail(rr, req)
		}
		if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `31 lines changed (<span class="added">+24</span>, <span class="deleted">-7</span>)`) {
			t.Fatalf("%s: status %d body %s", path, rr.Code, rr.Body.String())
		}
	}
}

func TestDashboardSearchKeepsQueueVisible(t *testing.T) {
	d, err := db.Open(filepath.Join(t.TempDir(), "search.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	for i, author := range []string{"alice", "bob"} {
		id, err := d.UpsertPR(db.PullRequest{Repo: "org/repo", PRNumber: i + 1, Author: author, Title: "Update docs", CommitSHA: "abc", State: db.PRStateOpen, IsAssigned: true})
		if err != nil {
			t.Fatal(err)
		}
		if author == "bob" {
			if _, err := d.CreateReviewRequest(id, "abc"); err != nil {
				t.Fatal(err)
			}
		}
	}
	handler := New(&config.Config{}, d, nil, nil).handler()
	for query, want := range map[string]string{"@ALICE+docs+repo%231": "1 of 2", "@alice+missing": "No matching pull requests."} {
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/?q="+query, nil))
		body := rr.Body.String()
		if rr.Code != 200 || !strings.Contains(body, want) || !strings.Contains(body, "org/repo#2") || strings.Contains(body, ">bob</span>") {
			t.Fatalf("search %q: %d %s", query, rr.Code, body)
		}
	}
}

func TestFilteredShowsReviewedExternally(t *testing.T) {
	d, err := db.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { d.Close() })

	reviewID := int64(70)
	_, err = d.UpsertPR(db.PullRequest{
		Repo: "org/filt", PRNumber: 7, Title: "filtered reviewed", Author: "alice",
		CommitSHA: "sha7", State: db.PRStateOpen, IsAssigned: true, FilteredReason: "author",
		EffectiveReviewID: &reviewID, EffectiveReviewState: db.EffectiveReviewStateCommented,
	})
	if err != nil {
		t.Fatal(err)
	}

	s := New(&config.Config{}, d, nil, nil)
	rr := httptest.NewRecorder()
	s.filteredPRs(rr, httptest.NewRequest(http.MethodGet, "/filtered", nil))

	body := rr.Body.String()
	if rr.Code != http.StatusOK {
		t.Fatalf("status %d body %s", rr.Code, body)
	}
	if !strings.Contains(body, "reviewed_externally") {
		t.Fatalf("filtered page missing reviewed_externally badge; body:\n%s", body)
	}
}

func TestHistoryShowsReviewedExternallyForOpenPR(t *testing.T) {
	d, err := db.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { d.Close() })

	reviewID := int64(80)
	_, err = d.UpsertPR(db.PullRequest{
		Repo: "org/hist", PRNumber: 8, Title: "externally reviewed open", Author: "bob",
		CommitSHA: "sha8", State: db.PRStateOpen,
		EffectiveReviewID: &reviewID, EffectiveReviewState: db.EffectiveReviewStateCommented,
	})
	if err != nil {
		t.Fatal(err)
	}
	s := New(&config.Config{}, d, nil, nil)
	rr := httptest.NewRecorder()
	s.historyPage(rr, httptest.NewRequest(http.MethodGet, "/history", nil))

	body := rr.Body.String()
	if rr.Code != http.StatusOK {
		t.Fatalf("status %d body %s", rr.Code, body)
	}
	if !strings.Contains(body, "reviewed_externally") {
		t.Fatalf("history missing reviewed_externally badge; body:\n%s", body)
	}
}

func TestPRDetailShowsLatestOutcomeWhenPublished(t *testing.T) {
	d, err := db.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { d.Close() })

	reviewID := int64(90)
	prID, err := d.UpsertPR(db.PullRequest{
		Repo: "org/detail", PRNumber: 9, Title: "externally reviewed", Author: "carol",
		CommitSHA: "sha9", State: db.PRStateOpen, IsAssigned: true,
		EffectiveReviewID: &reviewID, EffectiveReviewState: db.EffectiveReviewStateCommented,
	})
	if err != nil {
		t.Fatal(err)
	}
	s := New(&config.Config{}, d, nil, nil)
	rr := httptest.NewRecorder()
	s.prDetail(rr, httptest.NewRequest(http.MethodGet, "/pr/"+strconv.FormatInt(prID, 10), nil))

	body := rr.Body.String()
	if rr.Code != http.StatusOK {
		t.Fatalf("status %d body %s", rr.Code, body)
	}
	if !strings.Contains(body, `class="outcome-badge reviewed_externally"`) {
		t.Fatalf("PR detail missing reviewed_externally header badge; body:\n%s", body)
	}
}

func TestFilteredAndHistoryIncludeGitHubLink(t *testing.T) {
	d, err := db.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { d.Close() })

	_, err = d.UpsertPR(db.PullRequest{
		Repo: "org/filt", PRNumber: 11, Title: "filtered", Author: "alice",
		CommitSHA: "s1", State: db.PRStateOpen, IsAssigned: true, FilteredReason: "author",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.UpsertPR(db.PullRequest{
		Repo: "org/hist", PRNumber: 12, Title: "history", Author: "bob",
		CommitSHA: "s2", State: db.PRStateMerged, NeedsReview: false,
	}); err != nil {
		t.Fatal(err)
	}
	s := New(&config.Config{}, d, nil, nil)

	frr := httptest.NewRecorder()
	s.filteredPRs(frr, httptest.NewRequest(http.MethodGet, "/filtered", nil))
	fbody := frr.Body.String()
	if frr.Code != http.StatusOK {
		t.Fatalf("filtered status %d", frr.Code)
	}
	if !strings.Contains(fbody, `class="gh-link"`) || !strings.Contains(fbody, "https://github.com/org/filt/pull/11") {
		t.Fatalf("filtered missing GitHub link; body:\n%s", fbody)
	}
	if !strings.Contains(fbody, `href="/org/filt/pull/11/"`) {
		t.Fatal("filtered missing GitHub-style PR link")
	}

	hrr := httptest.NewRecorder()
	s.historyPage(hrr, httptest.NewRequest(http.MethodGet, "/history", nil))
	hbody := hrr.Body.String()
	if hrr.Code != http.StatusOK {
		t.Fatalf("history status %d", hrr.Code)
	}
	if !strings.Contains(hbody, `class="gh-link"`) || !strings.Contains(hbody, "https://github.com/org/hist/pull/12") {
		t.Fatalf("history missing GitHub link; body:\n%s", hbody)
	}
	if !strings.Contains(hbody, `href="/org/hist/pull/12/"`) {
		t.Fatal("history missing GitHub-style PR link")
	}
}

func TestDashboardUsesExactGitHubReviewIDForProvenance(t *testing.T) {
	d, err := db.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })

	githubReviewID := int64(123)
	prID, err := d.UpsertPR(db.PullRequest{
		Repo: "org/repo", PRNumber: 13, Title: "correlated", Author: "alice",
		CommitSHA: "sha13", State: db.PRStateOpen, IsAssigned: true,
		EffectiveReviewID: &githubReviewID, EffectiveReviewState: db.EffectiveReviewStateApproved,
	})
	if err != nil {
		t.Fatal(err)
	}
	requestID, err := d.CreateReviewRequest(prID, "sha13")
	if err != nil {
		t.Fatal(err)
	}
	localReviewID, err := d.CreateReview(db.Review{
		PullRequestID: prID, ReviewRequestID: requestID,
		Outcome: db.ReviewOutcomeApproveWithComments, CommitSHA: "sha13",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.PublishReview(localReviewID, githubReviewID); err != nil {
		t.Fatal(err)
	}

	server := New(&config.Config{}, d, nil, nil)
	recorder := httptest.NewRecorder()
	server.dashboard(recorder, httptest.NewRequest(http.MethodGet, "/", nil))
	body := recorder.Body.String()
	if !strings.Contains(body, `class="badge published"`) {
		t.Fatal("missing publication badge for current commit")
	}
	if !strings.Contains(body, db.ReviewOutcomeApproveWithComments) {
		t.Fatalf("dashboard missing correlated app outcome; body:\n%s", body)
	}
	if strings.Contains(body, "approved_externally") {
		t.Fatalf("correlated review labeled external; body:\n%s", body)
	}
}

func TestPRDetailShowsRequestReviewAfterLocalDraft(t *testing.T) {
	d, err := db.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	prID, err := d.UpsertPR(db.PullRequest{
		Repo: "org/repo", PRNumber: 16, Title: "drafted", Author: "alice",
		CommitSHA: "sha16", State: db.PRStateOpen, IsAssigned: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	requestID, err := d.CreateReviewRequest(prID, "sha16")
	if err != nil {
		t.Fatal(err)
	}
	draftID, err := d.CreateReview(db.Review{
		PullRequestID: prID, ReviewRequestID: requestID,
		Outcome: db.ReviewOutcomeChangesRequested, CommitSHA: "sha16",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.UpdateReviewRequestStatus(requestID, db.ReviewRequestStatusDone); err != nil {
		t.Fatal(err)
	}

	server := New(&config.Config{}, d, nil, nil)
	recorder := httptest.NewRecorder()
	server.prDetail(recorder, httptest.NewRequest(http.MethodGet, "/pr/"+strconv.FormatInt(prID, 10), nil))
	body := recorder.Body.String()
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d; body=%s", recorder.Code, body)
	}
	if _, err := d.AddReviewComment(db.ReviewComment{ReviewID: draftID, File: "f", Line: 1, Message: "fix"}); err != nil {
		t.Fatal(err)
	}
	checkView := func(view, want string) {
		t.Helper()
		w := httptest.NewRecorder()
		server.dashboard(w, httptest.NewRequest(http.MethodGet, "/?q=alice&view="+view, nil))
		if w.Code != 200 || !strings.Contains(w.Body.String(), want) {
			t.Fatalf("%s: %d %s", view, w.Code, w.Body.String())
		}
	}
	checkView("drafts", "1 unpublished inline comment")
	checkView("published", "No matching pull requests")
	if _, err := d.CreateManualReviewRequest(prID); err != nil {
		t.Fatal(err)
	}
	checkView("drafts", "No matching pull requests")
	checkView("queue", "drafted")
	if strings.Contains(body, "Publish comments only") {
		t.Fatal("no inline comments to publish")
	}
	if !strings.Contains(body, "Request Review") {
		t.Fatalf("PR detail missing Request Review button; body:\n%s", body)
	}
}

func TestManualRetryAllowsFilteredOpenPR(t *testing.T) {
	d, err := db.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	prID, err := d.UpsertPR(db.PullRequest{
		Repo: "org/repo", PRNumber: 14, Title: "filtered", Author: "alice",
		CommitSHA: "sha14", State: db.PRStateOpen, IsAssigned: true, FilteredReason: "author",
	})
	if err != nil {
		t.Fatal(err)
	}

	server := New(&config.Config{}, d, nil, nil)
	wakeups := 0
	server.SetQueueWakeup(func() { wakeups++ })
	recorder := httptest.NewRecorder()
	server.handler().ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/api/pr/"+strconv.FormatInt(prID, 10)+"/review", nil))
	if wakeups != 1 {
		t.Fatalf("queue wakeups = %d, want 1", wakeups)
	}
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", recorder.Code, recorder.Body.String())
	}
	requests, err := d.ListReviewRequests()
	if err != nil {
		t.Fatal(err)
	}
	if len(requests) != 1 || requests[0].PullRequestID != prID {
		t.Fatalf("filtered open PR should queue manually: %#v", requests)
	}
}

func TestPRDetailShowsRequestReviewForExternallyReviewed(t *testing.T) {
	d, err := db.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	ghID := int64(501)
	prID, err := d.UpsertPR(db.PullRequest{
		Repo: "org/repo", PRNumber: 17, Title: "external", Author: "alice",
		CommitSHA: "sha17", State: db.PRStateOpen, IsAssigned: true,
		EffectiveReviewID: &ghID, EffectiveReviewState: db.EffectiveReviewStateApproved,
	})
	if err != nil {
		t.Fatal(err)
	}

	server := New(&config.Config{}, d, nil, nil)
	recorder := httptest.NewRecorder()
	server.prDetail(recorder, httptest.NewRequest(http.MethodGet, "/pr/"+strconv.FormatInt(prID, 10), nil))
	body := recorder.Body.String()
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d; body=%s", recorder.Code, body)
	}
	if !strings.Contains(body, "Request Review") {
		t.Fatalf("PR detail missing Request Review button for externally reviewed open PR; body:\n%s", body)
	}
}

func TestPublishReviewStoresGitHubReviewID(t *testing.T) {
	d, err := db.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	prID, err := d.UpsertPR(db.PullRequest{
		Repo: "org/repo", PRNumber: 15, Title: "publish", Author: "alice",
		CommitSHA: "sha15", State: db.PRStateOpen, IsAssigned: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	requestID, err := d.CreateReviewRequest(prID, "sha15")
	if err != nil {
		t.Fatal(err)
	}
	reviewID, err := d.CreateReview(db.Review{
		PullRequestID: prID, ReviewRequestID: requestID,
		Outcome: db.ReviewOutcomeChangesRequested, CommitSHA: "sha15",
	})
	if err != nil {
		t.Fatal(err)
	}

	if err := d.UpdateReviewRequestStatus(requestID, db.ReviewRequestStatusDone); err != nil {
		t.Fatal(err)
	}
	commentID, err := d.AddReviewComment(db.ReviewComment{ReviewID: reviewID, File: "a.go", Line: 1, Message: "fix"})
	if err != nil {
		t.Fatal(err)
	}
	server := New(&config.Config{}, d, &fakeWebGitHub{submittedID: 555, head: "sha15", commentErr: context.DeadlineExceeded}, nil)
	handler := server.handler()
	path := "/api/review/" + strconv.FormatInt(reviewID, 10) + "/publish"
	failed := httptest.NewRecorder()
	handler.ServeHTTP(failed, httptest.NewRequest(http.MethodPost, path+"-comments", nil))
	comment, err := d.GetReviewComment(commentID)
	if failed.Code != http.StatusBadGateway || err != nil || comment == nil || comment.Published {
		t.Fatalf("comment failure: status %d, comment %+v, error %v", failed.Code, comment, err)
	}
	invalid := httptest.NewRecorder()
	handler.ServeHTTP(invalid, httptest.NewRequest(http.MethodPost, path+"/extra", nil))
	if invalid.Code != http.StatusNotFound {
		t.Fatalf("unexpected publish path returned %d, want 404", invalid.Code)
	}
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, path, nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d; body=%s", recorder.Code, recorder.Body.String())
	}
	comment, err = d.GetReviewComment(commentID)
	if err != nil || comment == nil || !comment.Published {
		t.Fatalf("comment after full review: %+v, %v", comment, err)
	}
	review, err := d.GetReview(reviewID)
	if err != nil {
		t.Fatal(err)
	}
	if review.GitHubReviewID == nil || *review.GitHubReviewID != 555 {
		t.Fatalf("published review = %#v, want GitHub ID 555", review)
	}
}

func TestPRDetailKeepsPublishedReviewReadOnly(t *testing.T) {
	d, err := db.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	prID, err := d.UpsertPR(db.PullRequest{
		Repo: "org/repo", PRNumber: 15, Title: "publish", Author: "alice",
		CommitSHA: "sha15", State: db.PRStateOpen, IsAssigned: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	requestID, err := d.CreateReviewRequest(prID, "sha15")
	if err != nil {
		t.Fatal(err)
	}
	if claimed, err := d.ClaimReviewRequest(requestID); err != nil || !claimed {
		t.Fatalf("claim = %v, err = %v", claimed, err)
	}
	const threadID = "9a7dfafb-92c7-41e7-9e45-37831255d7d1"
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	dir := filepath.Join(home, "sessions", time.Now().AddDate(0, 0, -1).Format("2006/01/02"))
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	session := `{"type":"turn_context","payload":{"model":"review-model","effort":"medium"}}
{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"total_tokens":401973}}}}
{"type":"event_msg","payload":{"type":"task_complete","duration_ms":73277}}
{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"total_tokens":502111}}}}
{"type":"event_msg","payload":{"type":"task_complete","duration_ms":2000}}`
	if err := os.WriteFile(filepath.Join(dir, "rollout-test-"+threadID+".jsonl"), []byte(session), 0600); err != nil {
		t.Fatal(err)
	}
	reviewID, saved, err := d.SaveReviewResult(requestID, db.Review{
		Outcome: db.ReviewOutcomeChangesRequested, Summary: "Review summary",
		GeneralComment: "Review body", CodexThreadID: threadID,
	}, []db.ReviewComment{{File: "main.go", Line: 7, Message: "Inline feedback"}}, db.ReviewRequestStatusDone)
	if err != nil || !saved {
		t.Fatalf("review saved = %v, err = %v", saved, err)
	}
	comments, err := d.ListReviewComments(reviewID)
	if err != nil || len(comments) != 1 {
		t.Fatalf("review comments = %v, err = %v", comments, err)
	}
	commentID := comments[0].ID
	handler := New(&config.Config{}, d, nil, nil).handler()
	edit := func(path, body string, want int) {
		t.Helper()
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest(http.MethodPut, path, strings.NewReader(body)))
		if w.Code != want {
			t.Fatalf("%s: %d %s", path, w.Code, w.Body.String())
		}
	}
	inline := "/api/inline-comment/" + strconv.FormatInt(commentID, 10)
	general := "/api/review/" + strconv.FormatInt(reviewID, 10) + "/general-comment"
	edit(inline, `{"message":"Inline feedback edited"}`, 200)
	edit(general, `{"comment":"Review body edited"}`, 200)
	if err := d.PublishReview(reviewID, 555); err != nil {
		t.Fatal(err)
	}
	edit(inline, `{"message":"overwrite"}`, 409)
	edit(general, `{"comment":"overwrite"}`, 409)
	deleted := httptest.NewRecorder()
	handler.ServeHTTP(deleted, httptest.NewRequest(http.MethodDelete, inline, nil))
	if deleted.Code != 409 {
		t.Fatalf("published comment delete: %d", deleted.Code)
	}

	server := New(&config.Config{}, d, nil, nil)
	recorder := httptest.NewRecorder()
	server.prDetail(recorder, httptest.NewRequest(http.MethodGet, "/pr/"+strconv.FormatInt(prID, 10), nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d; body = %s", recorder.Code, recorder.Body.String())
	}
	body := recorder.Body.String()
	for _, want := range []string{"Review summary", "Review body", "Inline feedback", "review-model", "medium effort", "1m13s", "401,973 tokens", "<code>codex resume " + threadID + "</code>", `class="review-card outcome-changes_requested is-published"`, `class="published-badge">Published</span>`, `data-review-id="` + strconv.FormatInt(reviewID, 10) + `" disabled`, `data-comment-id="` + strconv.FormatInt(commentID, 10) + `" disabled`} {
		if !strings.Contains(body, want) {
			t.Errorf("published review page missing %q", want)
		}
	}
	if strings.Contains(body, "Publish full review") || strings.Contains(body, "Publish this inline comment") || strings.Contains(body, "Delete this inline comment") {
		t.Error("published review still has publish controls")
	}
}

func TestEffectiveReviewLabelsMapUncorrelatedGitHubStates(t *testing.T) {
	d, err := db.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	server := New(&config.Config{}, d, nil, nil)

	tests := []struct {
		state string
		want  string
	}{
		{db.EffectiveReviewStateApproved, "approved_externally"},
		{db.EffectiveReviewStateChangesRequested, "changes_requested_externally"},
	}
	for i, test := range tests {
		reviewID := int64(600 + i)
		prID, err := d.UpsertPR(db.PullRequest{
			Repo: "org/labels", PRNumber: 20 + i, Title: "label", Author: "alice",
			CommitSHA: "sha-label", State: db.PRStateOpen, IsAssigned: true,
			EffectiveReviewID: &reviewID, EffectiveReviewState: test.state,
		})
		if err != nil {
			t.Fatal(err)
		}
		pr, err := d.GetPR(prID)
		if err != nil {
			t.Fatal(err)
		}
		got, err := server.currentReviewLabel(*pr)
		if err != nil {
			t.Fatal(err)
		}
		if got != test.want {
			t.Errorf("state %q label = %q, want %q", test.state, got, test.want)
		}
	}
}

func TestDashboardMarksOldApprovalOutdated(t *testing.T) {
	d, err := db.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	reviewID := int64(900)
	_, err = d.UpsertPR(db.PullRequest{
		Repo: "org/repo", PRNumber: 90, Title: "updated", Author: "alice",
		CommitSHA: "new", State: db.PRStateOpen, IsAssigned: true, IsOutdated: true,
		EffectiveReviewID: &reviewID, EffectiveReviewState: db.EffectiveReviewStateApproved,
	})
	if err != nil {
		t.Fatal(err)
	}
	server := New(&config.Config{}, d, nil, nil)
	recorder := httptest.NewRecorder()
	server.dashboard(recorder, httptest.NewRequest(http.MethodGet, "/", nil))
	body := recorder.Body.String()
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", recorder.Code, body)
	}
	if !strings.Contains(body, "Reviewed previous commits") || strings.Contains(body, "approved_externally") {
		t.Fatalf("old approval must be labeled outdated: %s", body)
	}
	if dashboardOutcomeRank("review_outdated") != 0 {
		t.Fatal("outdated approval must stay with PRs needing attention")
	}
}

func TestSnippetRejectsInvalidLineBeforeGitHub(t *testing.T) {
	s := New(&config.Config{}, nil, nil, nil)
	rr := httptest.NewRecorder()
	s.apiSnippet(rr, httptest.NewRequest(http.MethodGet, "/api/snippet?repo=o/r&sha=abc&file=x&line=0", nil))
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rr.Code)
	}
}

func TestEventStreamFlushesBeforeFirstReview(t *testing.T) {
	s := New(&config.Config{}, nil, nil, nil)
	srv := httptest.NewServer(http.HandlerFunc(s.sseHandler))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatal(resp.Header)
	}
}
