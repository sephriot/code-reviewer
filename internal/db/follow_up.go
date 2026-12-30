package db

import (
	"database/sql"
	"errors"
)

const currentDraftReview = `
	FROM reviews r
	JOIN pull_requests pr ON pr.id = r.pull_request_id
	WHERE pr.state = 'open' AND pr.draft = 0 AND pr.deleted_at IS NULL
		AND r.published = 0 AND r.id = (
			SELECT candidate.id
			FROM reviews candidate
			WHERE candidate.pull_request_id = pr.id
				AND candidate.commit_sha = pr.commit_sha AND pr.commit_sha <> ''
				AND candidate.deleted_at IS NULL
				AND candidate.outcome NOT IN ('tool_failed', 'reviewed_externally')
			ORDER BY candidate.created_at DESC, candidate.id DESC
			LIMIT 1
		)
		AND NOT EXISTS (
			SELECT 1 FROM review_requests active
			WHERE active.pull_request_id = pr.id AND active.commit_sha = pr.commit_sha
				AND active.deleted_at IS NULL AND active.status IN ('pending', 'in_progress')
		)`

func (d *DB) CurrentDraftReviewID(prID int64) (int64, error) {
	var id int64
	err := d.QueryRow("SELECT r.id "+currentDraftReview+" AND pr.id = ?", prID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return id, err
}

func (d *DB) CreateFollowUpRequest(prID, parentReviewID int64, prompt string) (int64, error) {
	res, err := d.Exec(`
		INSERT INTO review_requests (pull_request_id, status, commit_sha, parent_review_id, follow_up_prompt)
		SELECT pr.id, 'pending', pr.commit_sha, r.id, ?
	`+currentDraftReview+`
		AND pr.id = ? AND r.id = ?`, prompt, prID, parentReviewID)
	if err != nil {
		return 0, err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	if affected != 1 {
		return 0, ErrReviewNotEligible
	}
	return res.LastInsertId()
}

type DashboardDraft struct {
	ID       int64
	Outcome  string
	Comments int
}

func (d *DB) DashboardDrafts() (map[int64]DashboardDraft, error) {
	rows, err := d.Query(`SELECT pr.id, r.id, r.outcome,
		(SELECT COUNT(*) FROM review_comments c WHERE c.review_id = r.id AND c.published = 0 AND c.deleted_at IS NULL)
		` + currentDraftReview + ` AND pr.is_assigned = 1 AND pr.filtered_reason IS NULL`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	drafts := map[int64]DashboardDraft{}
	for rows.Next() {
		var id int64
		var draft DashboardDraft
		if err := rows.Scan(&id, &draft.ID, &draft.Outcome, &draft.Comments); err != nil {
			return nil, err
		}
		drafts[id] = draft
	}
	return drafts, rows.Err()
}
