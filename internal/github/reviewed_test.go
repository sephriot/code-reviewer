package github

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	gogh "github.com/google/go-github/v68/github"
)

func TestGetEffectiveReviewUsesLatestAuthenticatedUserReview(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("page") == "" {
			w.Header().Set("Link", `<`+r.URL.Path+`?page=2>; rel="next"`)
			_ = json.NewEncoder(w).Encode([]*gogh.PullRequestReview{
				reviewFixture(1, "alice", "APPROVED", "2026-07-01T10:00:00Z"),
				reviewFixture(2, "bob", "CHANGES_REQUESTED", "2026-07-03T10:00:00Z"),
			})
			return
		}
		_ = json.NewEncoder(w).Encode([]*gogh.PullRequestReview{
			reviewFixture(3, "alice", "CHANGES_REQUESTED", "2026-07-02T10:00:00Z"),
		})
	}))
	defer srv.Close()

	client := testClient(t, srv, "alice")
	review, err := client.GetEffectiveReview(context.Background(), "acme", "repo", 1)
	if err != nil {
		t.Fatal(err)
	}
	if review == nil || review.ID != 3 || review.State != ReviewStateChangesRequested || review.CommitSHA != "reviewed-sha" {
		t.Fatalf("effective review = %#v, want id=3 changes_requested", review)
	}
}

func TestGetEffectiveReviewDropsDismissedOrPendingLatestReview(t *testing.T) {
	for _, state := range []string{"DISMISSED", "PENDING"} {
		t.Run(state, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode([]*gogh.PullRequestReview{
					reviewFixture(1, "alice", "APPROVED", "2026-07-01T10:00:00Z"),
					reviewFixture(2, "alice", state, "2026-07-02T10:00:00Z"),
				})
			}))
			defer srv.Close()

			client := testClient(t, srv, "alice")
			review, err := client.GetEffectiveReview(context.Background(), "acme", "repo", 1)
			if err != nil {
				t.Fatal(err)
			}
			if review != nil {
				t.Fatalf("effective review = %#v, want nil", review)
			}
		})
	}
}

func TestGetEffectiveReviewTreatsHigherIDPendingReviewWithoutSubmittedTimeAsLatest(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode([]*gogh.PullRequestReview{
			reviewFixture(10, "alice", "APPROVED", "2026-07-01T10:00:00Z"),
			{
				ID:    gogh.Int64(11),
				User:  &gogh.User{Login: gogh.String("alice")},
				State: gogh.String("PENDING"),
			},
		})
	}))
	defer srv.Close()

	client := testClient(t, srv, "alice")
	review, err := client.GetEffectiveReview(context.Background(), "acme", "repo", 1)
	if err != nil {
		t.Fatal(err)
	}
	if review != nil {
		t.Fatalf("effective review = %#v, want nil after pending review", review)
	}
}

func TestSubmitReviewReturnsGitHubReviewID(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(&gogh.PullRequestReview{ID: gogh.Int64(987)})
	}))
	defer srv.Close()

	client := testClient(t, srv, "alice")
	id, err := client.SubmitReview(context.Background(), "acme", "repo", 1, ReviewSubmission{
		Outcome: "approve_without_comments",
	})
	if err != nil {
		t.Fatal(err)
	}
	if id != 987 {
		t.Fatalf("review id = %d, want 987", id)
	}
}

func TestSubmitReviewPublishesChangesRequestedEvent(t *testing.T) {
	var event, commit string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body gogh.PullRequestReviewRequest
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		event = body.GetEvent()
		commit = body.GetCommitID()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(&gogh.PullRequestReview{ID: gogh.Int64(988)})
	}))
	defer srv.Close()

	client := testClient(t, srv, "alice")
	if _, err := client.SubmitReview(context.Background(), "acme", "repo", 1, ReviewSubmission{
		Outcome:  "changes_requested",
		CommitID: "reviewed-head",
	}); err != nil {
		t.Fatal(err)
	}
	if event != "REQUEST_CHANGES" || commit != "reviewed-head" {
		t.Fatalf("event = %q, commit = %q", event, commit)
	}
}

func TestSubmitReviewIncludesOffDiffCommentInBody(t *testing.T) {
	const file = "worker.go"
	const patch = "@@ -449,2 +453,3 @@\n context\n-old\n+replacement\n+added\n@@ -458 +464,4 @@\n context\n+more\n+more\n+last"
	var posted gogh.PullRequestReviewRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/repo/pulls/1/files":
			_ = json.NewEncoder(w).Encode([]gogh.CommitFile{{Filename: gogh.String(file), Patch: gogh.String(patch)}})
		case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/repo/pulls/1/reviews":
			if err := json.NewDecoder(r.Body).Decode(&posted); err != nil {
				t.Error(err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			for _, comment := range posted.Comments {
				switch comment.GetLine() {
				case 453, 455, 467:
				default:
					w.WriteHeader(http.StatusUnprocessableEntity)
					_, _ = w.Write([]byte(`{"errors":[{"message":"Line could not be resolved"}]}`))
					return
				}
			}
			_ = json.NewEncoder(w).Encode(&gogh.PullRequestReview{ID: gogh.Int64(989)})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := testClient(t, srv, "alice")
	id, err := client.SubmitReview(context.Background(), "acme", "repo", 1, ReviewSubmission{
		Outcome:  "changes_requested",
		Body:     "Review summary",
		CommitID: "reviewed-head",
		Comments: []ReviewComment{
			{File: file, Line: 467, Message: "Later hunk feedback"},
			{File: file, Line: 450, Message: "Off-diff feedback"},
			{File: file, Line: 455, Message: "Added line feedback"},
			{File: file, Line: 453, Message: "Context line feedback"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if id != 989 || posted.GetEvent() != "REQUEST_CHANGES" || posted.GetCommitID() != "reviewed-head" {
		t.Fatalf("review id = %d, event = %q, commit = %q", id, posted.GetEvent(), posted.GetCommitID())
	}
	if body := posted.GetBody(); !strings.HasPrefix(body, "Review summary") ||
		!strings.Contains(body, "worker.go:450") || !strings.Contains(body, "Off-diff feedback") {
		t.Fatalf("review body = %q, want summary and off-diff feedback with its location", body)
	}
	if len(posted.Comments) != 3 {
		t.Fatalf("got %d inline comments, want 3", len(posted.Comments))
	}
	for i, line := range []int{467, 455, 453} {
		comment := posted.Comments[i]
		if comment.GetPath() != file || comment.GetLine() != line || comment.GetSide() != "RIGHT" {
			t.Errorf("inline comment %d = %v, want %s:%d on the right", i, comment, file, line)
		}
	}
}

func reviewFixture(id int64, login, state, submitted string) *gogh.PullRequestReview {
	at, _ := time.Parse(time.RFC3339, submitted)
	return &gogh.PullRequestReview{
		CommitID:    gogh.String("reviewed-sha"),
		ID:          gogh.Int64(id),
		User:        &gogh.User{Login: gogh.String(login)},
		State:       gogh.String(state),
		SubmittedAt: &gogh.Timestamp{Time: at},
	}
}
