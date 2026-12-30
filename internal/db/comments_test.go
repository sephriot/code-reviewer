package db

import (
	"testing"
	"time"
)

func TestReviewCommentPublishedRoundTrip(t *testing.T) {
	d := openTestDB(t)
	prID := mustUpsert(t, d, PullRequest{Repo: "o/r", PRNumber: 1, Title: "t", Author: "a", CommitSHA: "1", State: PRStateOpen})
	reviewID := mustReviewAt(t, d, prID, ReviewOutcomeHumanReview, time.Date(2026, 7, 10, 12, 0, 0, 0, time.UTC))

	id, err := d.AddReviewComment(ReviewComment{ReviewID: reviewID, File: "a.go", Line: 10, Message: "fix me"})
	if err != nil {
		t.Fatal(err)
	}

	got, err := d.GetReviewComment(id)
	if err != nil {
		t.Fatal(err)
	}
	if got == nil {
		t.Fatal("expected comment")
	}
	if got.Published {
		t.Fatalf("new comment should be unpublished, got %+v", got)
	}

	if err := d.PublishReviewComment(id); err != nil {
		t.Fatal(err)
	}

	got, err = d.GetReviewComment(id)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Published {
		t.Fatalf("expected published, got %+v", got)
	}

	list, err := d.ListReviewComments(reviewID)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || !list[0].Published {
		t.Fatalf("list published: %+v", list)
	}
}

func TestGetReviewCommentMissing(t *testing.T) {
	d := openTestDB(t)
	got, err := d.GetReviewComment(99999)
	if err != nil {
		t.Fatal(err)
	}
	if got != nil {
		t.Fatalf("expected nil, got %+v", got)
	}
}

func TestPublishReviewRollsBackOnCommentFailure(t *testing.T) {
	d := openTestDB(t)
	prID := mustUpsert(t, d, PullRequest{Repo: "o/r", PRNumber: 1, CommitSHA: "abc", State: PRStateOpen})
	id := mustReviewAt(t, d, prID, ReviewOutcomeChangesRequested, time.Now())
	if _, err := d.AddReviewComment(ReviewComment{ReviewID: id, File: "x", Line: 1, Message: "fix"}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`CREATE TRIGGER reject_update BEFORE UPDATE ON review_comments BEGIN SELECT RAISE(ABORT, 'failed'); END`); err != nil {
		t.Fatal(err)
	}
	if err := d.PublishReview(id, 55); err == nil {
		t.Fatal("expected comment update failure")
	}
	r, err := d.GetReview(id)
	if err != nil || r == nil || r.Published || r.GitHubReviewID != nil {
		t.Fatalf("review after rollback: %+v, %v", r, err)
	}
}
