package db

import (
	"database/sql"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

var ErrNotFound = errors.New("not found")
var ErrActiveReviewRequestExists = errors.New("active review request already exists")
var ErrReviewNotEligible = errors.New("pull request is not eligible for review")

const prSelectColumns = `id, repo, pr_number, title, author, commit_sha, draft, state, needs_review, is_outdated, created_at, updated_at, deleted_at, filtered_reason, gh_updated_at, is_assigned, effective_review_id, effective_review_state, additions, deletions`
const requestSelectColumns = `id, pull_request_id, status, commit_sha, parent_review_id, follow_up_prompt, created_at, updated_at, deleted_at`

type scanTime time.Time

func (t *scanTime) Scan(value interface{}) error {
	if value == nil {
		*t = scanTime(time.Time{})
		return nil
	}
	var s string
	switch v := value.(type) {
	case string:
		s = v
	case []byte:
		s = string(v)
	default:
		return fmt.Errorf("cannot scan %T into scanTime", value)
	}
	parsed, err := time.Parse("2006-01-02 15:04:05", s)
	if err != nil {
		return err
	}
	*t = scanTime(parsed)
	return nil
}

type nullScanTime struct {
	Time  time.Time
	Valid bool
}

func (t *nullScanTime) Scan(value interface{}) error {
	if value == nil {
		t.Valid = false
		return nil
	}
	t.Valid = true
	return (*scanTime)(&t.Time).Scan(value)
}

type DB struct {
	*sql.DB
}

type RequestStatusChange struct {
	ID     int64
	Status string
}

type ReconciliationChange struct {
	PR        PullRequest
	Cancel    []RequestStatusChange
	CreateSHA string
}

type ReconciliationResult struct {
	PullRequestID    int64
	CreatedRequestID int64
	CanceledIDs      []int64
}

func Open(path string) (*DB, error) {
	db, err := sql.Open("sqlite", path+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(ON)")
	if err != nil {
		return nil, fmt.Errorf("open db: %w", err)
	}
	db.SetMaxOpenConns(1)
	if err := migrate(db); err != nil {
		return nil, fmt.Errorf("migrate: %w", err)
	}
	return &DB{db}, nil
}

func migrate(db *sql.DB) error {
	schema := `
	CREATE TABLE IF NOT EXISTS review_timing (
		username TEXT NOT NULL,
		repo TEXT NOT NULL,
		pr_number INTEGER NOT NULL,
		direction TEXT NOT NULL CHECK(direction IN ('given', 'received')),
		opened_at TEXT NOT NULL,
		reviewed_at TEXT,
		gh_updated_at TEXT NOT NULL,
		PRIMARY KEY(username, repo, pr_number, direction)
	);
	CREATE TABLE IF NOT EXISTS review_timing_sync (
		username TEXT PRIMARY KEY,
		backfill_since TEXT NOT NULL,
		backfill_before TEXT NOT NULL,
		last_synced_at TEXT,
		last_error TEXT NOT NULL DEFAULT ''
	);
	CREATE TABLE IF NOT EXISTS pull_requests (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		repo TEXT NOT NULL,
		pr_number INTEGER NOT NULL,
		title TEXT NOT NULL DEFAULT '',
		author TEXT NOT NULL DEFAULT '',
		commit_sha TEXT NOT NULL DEFAULT '',
		draft INTEGER NOT NULL DEFAULT 0,
		state TEXT NOT NULL DEFAULT 'open',
		needs_review INTEGER NOT NULL DEFAULT 1,
		is_outdated INTEGER NOT NULL DEFAULT 0,
		is_assigned INTEGER NOT NULL DEFAULT 1,
		effective_review_id INTEGER,
		effective_review_state TEXT,
		additions INTEGER,
		deletions INTEGER,
		created_at TEXT NOT NULL DEFAULT (datetime('now')),
		updated_at TEXT NOT NULL DEFAULT (datetime('now')),
		deleted_at TEXT
	);

	CREATE UNIQUE INDEX IF NOT EXISTS idx_pr_repo_number ON pull_requests(repo, pr_number);

	CREATE TABLE IF NOT EXISTS review_requests (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		pull_request_id INTEGER NOT NULL REFERENCES pull_requests(id),
		status TEXT NOT NULL DEFAULT 'pending',
		commit_sha TEXT NOT NULL DEFAULT '',
		created_at TEXT NOT NULL DEFAULT (datetime('now')),
		updated_at TEXT NOT NULL DEFAULT (datetime('now')),
		deleted_at TEXT
	);

	CREATE TABLE IF NOT EXISTS reviews (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		pull_request_id INTEGER NOT NULL REFERENCES pull_requests(id),
		review_request_id INTEGER NOT NULL REFERENCES review_requests(id),
		outcome TEXT NOT NULL,
		summary TEXT NOT NULL DEFAULT '',
		general_comment TEXT NOT NULL DEFAULT '',
		published INTEGER NOT NULL DEFAULT 0,
		github_review_id INTEGER,
		created_at TEXT NOT NULL DEFAULT (datetime('now')),
		updated_at TEXT NOT NULL DEFAULT (datetime('now')),
		deleted_at TEXT
	);

	CREATE TABLE IF NOT EXISTS review_comments (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		review_id INTEGER NOT NULL REFERENCES reviews(id),
		file TEXT NOT NULL DEFAULT '',
		line INTEGER NOT NULL DEFAULT 0,
		message TEXT NOT NULL DEFAULT '',
		published INTEGER NOT NULL DEFAULT 0,
		created_at TEXT NOT NULL DEFAULT (datetime('now')),
		updated_at TEXT NOT NULL DEFAULT (datetime('now')),
		deleted_at TEXT
	);
	`
	_, err := db.Exec(schema)
	if err != nil {
		return err
	}
	// add columns if missing (idempotent)
	db.Exec("ALTER TABLE reviews ADD COLUMN commit_sha TEXT NOT NULL DEFAULT ''")
	db.Exec("ALTER TABLE pull_requests ADD COLUMN filtered_reason TEXT")
	db.Exec("ALTER TABLE review_comments ADD COLUMN published INTEGER NOT NULL DEFAULT 0")
	db.Exec("ALTER TABLE pull_requests ADD COLUMN gh_updated_at TEXT")
	db.Exec("ALTER TABLE pull_requests ADD COLUMN is_assigned INTEGER NOT NULL DEFAULT 1")
	db.Exec("ALTER TABLE pull_requests ADD COLUMN effective_review_id INTEGER")
	db.Exec("ALTER TABLE pull_requests ADD COLUMN effective_review_state TEXT")
	db.Exec("ALTER TABLE pull_requests ADD COLUMN additions INTEGER")
	db.Exec("ALTER TABLE pull_requests ADD COLUMN deletions INTEGER")
	db.Exec("ALTER TABLE reviews ADD COLUMN github_review_id INTEGER")
	db.Exec("ALTER TABLE review_requests ADD COLUMN commit_sha TEXT NOT NULL DEFAULT ''")
	for _, statement := range []string{
		"ALTER TABLE reviews ADD COLUMN tool TEXT NOT NULL DEFAULT ''",
		"ALTER TABLE reviews ADD COLUMN model TEXT NOT NULL DEFAULT ''",
		"ALTER TABLE reviews ADD COLUMN effort TEXT NOT NULL DEFAULT ''",
		"ALTER TABLE reviews ADD COLUMN duration_ms INTEGER NOT NULL DEFAULT 0",
		"ALTER TABLE reviews ADD COLUMN tokens INTEGER NOT NULL DEFAULT 0",
		"ALTER TABLE reviews ADD COLUMN cost_usd REAL",
		"ALTER TABLE reviews ADD COLUMN codex_thread_id TEXT NOT NULL DEFAULT ''",
		"ALTER TABLE review_requests ADD COLUMN parent_review_id INTEGER REFERENCES reviews(id)",
		"ALTER TABLE review_requests ADD COLUMN follow_up_prompt TEXT NOT NULL DEFAULT ''",
	} {
		if _, err := db.Exec(statement); err != nil && !strings.Contains(err.Error(), "duplicate column name") {
			return err
		}
	}
	if _, err := db.Exec(`UPDATE review_requests SET status = 'canceled', updated_at = datetime('now') WHERE status IN ('pending', 'in_progress') AND commit_sha = ''`); err != nil {
		return err
	}
	if _, err := db.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS idx_reviews_github_review_id ON reviews(github_review_id) WHERE github_review_id IS NOT NULL`); err != nil {
		return err
	}
	if _, err := db.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS idx_active_review_request_pr_sha ON review_requests(pull_request_id, commit_sha) WHERE deleted_at IS NULL AND status IN ('pending', 'in_progress')`); err != nil {
		return err
	}
	// Closed/merged was briefly mis-tagged as filtered_reason='state'; clear it.
	if res, err := db.Exec("UPDATE pull_requests SET filtered_reason = NULL WHERE filtered_reason = 'state'"); err != nil {
		return err
	} else if n, _ := res.RowsAffected(); n > 0 {
		log.Printf("db: cleared filtered_reason=state on %d PRs (moved to history)", n)
	}
	res, err := db.Exec("UPDATE review_requests SET status = 'pending', updated_at = datetime('now') WHERE status = 'in_progress'")
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		log.Printf("db: reset %d orphaned in_progress review_requests to pending", n)
	}

	return nil
}

func scanPR(row *sql.Row) (PullRequest, error) {
	var pr PullRequest
	var draft int
	var needsReview int
	var outdated int
	var createdAt scanTime
	var updatedAt scanTime
	var deletedAt nullScanTime
	var filteredReason *string
	var ghUpdatedAt nullScanTime
	var isAssigned int
	var effectiveReviewID sql.NullInt64
	var effectiveReviewState *string
	err := row.Scan(
		&pr.ID, &pr.Repo, &pr.PRNumber, &pr.Title, &pr.Author,
		&pr.CommitSHA, &draft, &pr.State, &needsReview, &outdated,
		&createdAt, &updatedAt, &deletedAt, &filteredReason, &ghUpdatedAt,
		&isAssigned, &effectiveReviewID, &effectiveReviewState, &pr.Additions, &pr.Deletions,
	)
	pr.Draft = draft == 1
	pr.NeedsReview = needsReview == 1
	pr.IsOutdated = outdated == 1
	pr.IsAssigned = isAssigned == 1
	pr.CreatedAt = time.Time(createdAt)
	pr.UpdatedAt = time.Time(updatedAt)
	if deletedAt.Valid {
		pr.DeletedAt = &deletedAt.Time
	}
	if filteredReason != nil {
		pr.FilteredReason = *filteredReason
	}
	if ghUpdatedAt.Valid {
		pr.GhUpdatedAt = ghUpdatedAt.Time
	}
	if effectiveReviewID.Valid {
		pr.EffectiveReviewID = &effectiveReviewID.Int64
	}
	if effectiveReviewState != nil {
		pr.EffectiveReviewState = *effectiveReviewState
	}
	return pr, err
}

func scanPRs(rows *sql.Rows) ([]PullRequest, error) {
	var prs []PullRequest
	for rows.Next() {
		var pr PullRequest
		var draft int
		var needsReview int
		var outdated int
		var createdAt scanTime
		var updatedAt scanTime
		var deletedAt nullScanTime
		var filteredReason *string
		var ghUpdatedAt nullScanTime
		var isAssigned int
		var effectiveReviewID sql.NullInt64
		var effectiveReviewState *string
		err := rows.Scan(
			&pr.ID, &pr.Repo, &pr.PRNumber, &pr.Title, &pr.Author,
			&pr.CommitSHA, &draft, &pr.State, &needsReview, &outdated,
			&createdAt, &updatedAt, &deletedAt, &filteredReason, &ghUpdatedAt,
			&isAssigned, &effectiveReviewID, &effectiveReviewState, &pr.Additions, &pr.Deletions,
		)
		if err != nil {
			return nil, err
		}
		pr.Draft = draft == 1
		pr.NeedsReview = needsReview == 1
		pr.IsOutdated = outdated == 1
		pr.IsAssigned = isAssigned == 1
		pr.CreatedAt = time.Time(createdAt)
		pr.UpdatedAt = time.Time(updatedAt)
		if deletedAt.Valid {
			pr.DeletedAt = &deletedAt.Time
		}
		if filteredReason != nil {
			pr.FilteredReason = *filteredReason
		}
		if ghUpdatedAt.Valid {
			pr.GhUpdatedAt = ghUpdatedAt.Time
		}
		if effectiveReviewID.Valid {
			pr.EffectiveReviewID = &effectiveReviewID.Int64
		}
		if effectiveReviewState != nil {
			pr.EffectiveReviewState = *effectiveReviewState
		}
		prs = append(prs, pr)
	}
	return prs, rows.Err()
}

func (d *DB) UpsertPR(pr PullRequest) (int64, error) {
	var existingID int64
	err := d.QueryRow("SELECT id FROM pull_requests WHERE repo = ? AND pr_number = ? AND deleted_at IS NULL", pr.Repo, pr.PRNumber).Scan(&existingID)
	if err == sql.ErrNoRows {
		res, err := d.Exec(`INSERT INTO pull_requests (repo, pr_number, title, author, commit_sha, draft, state, needs_review, is_outdated, filtered_reason, gh_updated_at, is_assigned, effective_review_id, effective_review_state, additions, deletions) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			pr.Repo, pr.PRNumber, pr.Title, pr.Author, pr.CommitSHA, boolToInt(pr.Draft), pr.State, boolToInt(pr.NeedsReview), boolToInt(pr.IsOutdated), nullableStr(pr.FilteredReason), nullableTime(pr.GhUpdatedAt), boolToInt(pr.IsAssigned), pr.EffectiveReviewID, nullableStr(pr.EffectiveReviewState), pr.Additions, pr.Deletions)
		if err != nil {
			return 0, err
		}
		return res.LastInsertId()
	}
	if err != nil {
		return 0, err
	}
	if !pr.GhUpdatedAt.IsZero() {
		_, err = d.Exec(`UPDATE pull_requests SET title=?, author=?, commit_sha=?, draft=?, state=?, needs_review=?, is_outdated=?, filtered_reason=?, gh_updated_at=?, is_assigned=?, effective_review_id=?, effective_review_state=?, additions=?, deletions=?, updated_at=datetime('now') WHERE id=?`,
			pr.Title, pr.Author, pr.CommitSHA, boolToInt(pr.Draft), pr.State, boolToInt(pr.NeedsReview), boolToInt(pr.IsOutdated), nullableStr(pr.FilteredReason), nullableTime(pr.GhUpdatedAt), boolToInt(pr.IsAssigned), pr.EffectiveReviewID, nullableStr(pr.EffectiveReviewState), pr.Additions, pr.Deletions, existingID)
	} else {
		_, err = d.Exec(`UPDATE pull_requests SET title=?, author=?, commit_sha=?, draft=?, state=?, needs_review=?, is_outdated=?, filtered_reason=?, is_assigned=?, effective_review_id=?, effective_review_state=?, additions=?, deletions=?, updated_at=datetime('now') WHERE id=?`,
			pr.Title, pr.Author, pr.CommitSHA, boolToInt(pr.Draft), pr.State, boolToInt(pr.NeedsReview), boolToInt(pr.IsOutdated), nullableStr(pr.FilteredReason), boolToInt(pr.IsAssigned), pr.EffectiveReviewID, nullableStr(pr.EffectiveReviewState), pr.Additions, pr.Deletions, existingID)
	}
	return existingID, err
}

func (d *DB) GetPRByRepoAndNumber(repo string, number int) (*PullRequest, error) {
	row := d.QueryRow("SELECT "+prSelectColumns+" FROM pull_requests WHERE repo = ? AND pr_number = ? AND deleted_at IS NULL", repo, number)
	pr, err := scanPR(row)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &pr, nil
}

func (d *DB) GetPR(id int64) (*PullRequest, error) {
	row := d.QueryRow("SELECT "+prSelectColumns+" FROM pull_requests WHERE id = ? AND deleted_at IS NULL", id)
	pr, err := scanPR(row)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &pr, nil
}

func (d *DB) ListOpenPRs() ([]PullRequest, error) {
	rows, err := d.Query("SELECT " + prSelectColumns + " FROM pull_requests WHERE state = 'open' AND deleted_at IS NULL ORDER BY COALESCE(gh_updated_at, updated_at) DESC")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanPRs(rows)
}

func (d *DB) ListDashboardPRs() ([]PullRequest, error) {
	rows, err := d.Query("SELECT " + prSelectColumns + " FROM pull_requests WHERE state = 'open' AND is_assigned = 1 AND filtered_reason IS NULL AND deleted_at IS NULL ORDER BY COALESCE(gh_updated_at, updated_at) DESC")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanPRs(rows)
}

func (d *DB) ListFilteredPRs() ([]PullRequest, error) {
	rows, err := d.Query("SELECT " + prSelectColumns + " FROM pull_requests WHERE state = 'open' AND is_assigned = 1 AND filtered_reason IS NOT NULL AND deleted_at IS NULL ORDER BY COALESCE(gh_updated_at, updated_at) DESC")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanPRs(rows)
}

func (d *DB) ListHistoryPRs() ([]PullRequest, error) {
	rows, err := d.Query("SELECT " + prSelectColumns + " FROM pull_requests WHERE deleted_at IS NULL AND (state != 'open' OR is_assigned = 0) ORDER BY COALESCE(gh_updated_at, updated_at) DESC")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanPRs(rows)
}

func (d *DB) ListOpenActivePRs() ([]PullRequest, error) {
	rows, err := d.Query("SELECT " + prSelectColumns + " FROM pull_requests WHERE state = 'open' AND is_assigned = 1 AND filtered_reason IS NULL AND deleted_at IS NULL ORDER BY COALESCE(gh_updated_at, updated_at) DESC")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanPRs(rows)
}

func (d *DB) ListPRsByState(state string) ([]PullRequest, error) {
	rows, err := d.Query("SELECT "+prSelectColumns+" FROM pull_requests WHERE state = ? AND deleted_at IS NULL ORDER BY COALESCE(gh_updated_at, updated_at) DESC", state)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanPRs(rows)
}

func (d *DB) ListClosedPRs() ([]PullRequest, error) {
	return d.ListPRsByState(PRStateClosed)
}

func (d *DB) SoftDeletePR(id int64) error {
	now := time.Now().UTC().Format("2006-01-02 15:04:05")
	_, err := d.Exec("UPDATE pull_requests SET deleted_at = ?, updated_at = ? WHERE id = ?", now, now, id)
	return err
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func nullableStr(s string) interface{} {
	if s == "" {
		return nil
	}
	return s
}

func nullableTime(t time.Time) interface{} {
	if t.IsZero() {
		return nil
	}
	return t.UTC().Format("2006-01-02 15:04:05")
}

func (d *DB) CreateReviewRequest(prID int64, commitSHA string) (int64, error) {
	if commitSHA == "" {
		return 0, fmt.Errorf("create review request: commit SHA is required")
	}
	res, err := d.Exec("INSERT INTO review_requests (pull_request_id, status, commit_sha) VALUES (?, 'pending', ?)", prID, commitSHA)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE constraint failed") {
			return 0, ErrActiveReviewRequestExists
		}
		return 0, err
	}
	return res.LastInsertId()
}

func (d *DB) CanQueueReview(prID int64) (bool, error) {
	var count int
	err := d.QueryRow(`
		SELECT COUNT(*)
		FROM pull_requests pr
		WHERE pr.id = ?
			AND pr.state = 'open'
			AND pr.commit_sha != ''
			AND pr.deleted_at IS NULL
			AND NOT EXISTS (
				SELECT 1 FROM review_requests rr
				WHERE rr.pull_request_id = pr.id
					AND rr.commit_sha = pr.commit_sha
					AND rr.status IN ('pending', 'in_progress')
					AND rr.deleted_at IS NULL
			)`,
		prID,
	).Scan(&count)
	if err != nil {
		return false, err
	}
	return count == 1, nil
}

func (d *DB) CreateManualReviewRequest(prID int64) (int64, error) {
	res, err := d.Exec(`
		INSERT INTO review_requests (pull_request_id, status, commit_sha)
		SELECT pr.id, 'pending', pr.commit_sha
		FROM pull_requests pr
		WHERE pr.id = ?
			AND pr.state = 'open'
			AND pr.commit_sha != ''
			AND pr.deleted_at IS NULL
			AND NOT EXISTS (
				SELECT 1 FROM review_requests rr
				WHERE rr.pull_request_id = pr.id
					AND rr.commit_sha = pr.commit_sha
					AND rr.status IN ('pending', 'in_progress')
					AND rr.deleted_at IS NULL
			)`,
		prID,
	)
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

func (d *DB) ApplyReconciliation(change ReconciliationChange) (ReconciliationResult, error) {
	tx, err := d.Begin()
	if err != nil {
		return ReconciliationResult{}, err
	}
	defer tx.Rollback()

	pr := change.PR
	_, err = tx.Exec(`
		INSERT INTO pull_requests (
			repo, pr_number, title, author, commit_sha, draft, state,
			needs_review, is_outdated, filtered_reason, gh_updated_at,
			is_assigned, effective_review_id, effective_review_state, additions, deletions
		) VALUES (?, ?, ?, ?, ?, ?, ?, 0, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(repo, pr_number) DO UPDATE SET
			title = excluded.title,
			author = excluded.author,
			commit_sha = excluded.commit_sha,
			draft = excluded.draft,
			state = excluded.state,
			needs_review = 0,
			is_outdated = excluded.is_outdated,
			filtered_reason = excluded.filtered_reason,
			gh_updated_at = excluded.gh_updated_at,
			is_assigned = excluded.is_assigned,
			effective_review_id = excluded.effective_review_id,
			effective_review_state = excluded.effective_review_state,
			additions = excluded.additions,
			deletions = excluded.deletions,
			updated_at = datetime('now')
		WHERE
			pull_requests.title IS NOT excluded.title OR
			pull_requests.author IS NOT excluded.author OR
			pull_requests.commit_sha IS NOT excluded.commit_sha OR
			pull_requests.draft IS NOT excluded.draft OR
			pull_requests.state IS NOT excluded.state OR
			pull_requests.needs_review != 0 OR
			pull_requests.is_outdated != excluded.is_outdated OR
			pull_requests.filtered_reason IS NOT excluded.filtered_reason OR
			pull_requests.gh_updated_at IS NOT excluded.gh_updated_at OR
			pull_requests.is_assigned IS NOT excluded.is_assigned OR
			pull_requests.effective_review_id IS NOT excluded.effective_review_id OR
			pull_requests.effective_review_state IS NOT excluded.effective_review_state OR
			pull_requests.additions IS NOT excluded.additions OR
			pull_requests.deletions IS NOT excluded.deletions`,
		pr.Repo, pr.PRNumber, pr.Title, pr.Author, pr.CommitSHA,
		boolToInt(pr.Draft), pr.State, boolToInt(pr.IsOutdated), nullableStr(pr.FilteredReason),
		nullableTime(pr.GhUpdatedAt), boolToInt(pr.IsAssigned),
		pr.EffectiveReviewID, nullableStr(pr.EffectiveReviewState), pr.Additions, pr.Deletions,
	)
	if err != nil {
		return ReconciliationResult{}, err
	}

	var result ReconciliationResult
	if err := tx.QueryRow(
		"SELECT id FROM pull_requests WHERE repo = ? AND pr_number = ? AND deleted_at IS NULL",
		pr.Repo, pr.PRNumber,
	).Scan(&result.PullRequestID); err != nil {
		return ReconciliationResult{}, err
	}

	for _, cancellation := range change.Cancel {
		res, err := tx.Exec(
			"UPDATE review_requests SET status = ?, updated_at = datetime('now') WHERE id = ? AND deleted_at IS NULL AND status IN ('pending', 'in_progress')",
			cancellation.Status, cancellation.ID,
		)
		if err != nil {
			return ReconciliationResult{}, err
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return ReconciliationResult{}, err
		}
		if affected != 1 {
			return ReconciliationResult{}, fmt.Errorf("cancel review request %d: %w", cancellation.ID, ErrNotFound)
		}
		result.CanceledIDs = append(result.CanceledIDs, cancellation.ID)
	}

	if change.CreateSHA != "" {
		res, err := tx.Exec(
			"INSERT INTO review_requests (pull_request_id, status, commit_sha) VALUES (?, 'pending', ?)",
			result.PullRequestID, change.CreateSHA,
		)
		if err != nil {
			if strings.Contains(err.Error(), "UNIQUE constraint failed") {
				return ReconciliationResult{}, ErrActiveReviewRequestExists
			}
			return ReconciliationResult{}, err
		}
		result.CreatedRequestID, err = res.LastInsertId()
		if err != nil {
			return ReconciliationResult{}, err
		}
	}

	if err := tx.Commit(); err != nil {
		return ReconciliationResult{}, err
	}
	return result, nil
}

func (d *DB) GetPendingRequestByPR(prID int64) (*ReviewRequest, error) {
	return scanReviewRequest(d.QueryRow("SELECT "+requestSelectColumns+" FROM review_requests WHERE pull_request_id = ? AND deleted_at IS NULL AND status IN ('pending', 'in_progress') ORDER BY created_at ASC, id ASC LIMIT 1", prID))
}

func (d *DB) GetNextPendingReviewRequest() (*ReviewRequest, error) {
	return scanReviewRequest(d.QueryRow("SELECT " + requestSelectColumns + " FROM review_requests WHERE status = 'pending' AND deleted_at IS NULL AND NOT EXISTS (SELECT 1 FROM review_requests WHERE status = 'in_progress' AND deleted_at IS NULL) ORDER BY created_at ASC, id ASC LIMIT 1"))
}

func (d *DB) ResetStaleReviewRequests(timeout time.Duration) (int64, error) {
	buffer := 5 * time.Minute
	threshold := timeout + buffer
	modifier := fmt.Sprintf("-%d seconds", int64(threshold.Seconds()))
	res, err := d.Exec("UPDATE review_requests SET status = 'pending', updated_at = datetime('now') WHERE status = 'in_progress' AND deleted_at IS NULL AND updated_at < datetime('now', ?)", modifier)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func (d *DB) UpdateReviewRequestStatus(id int64, status string) error {
	_, err := d.Exec("UPDATE review_requests SET status = ?, updated_at = datetime('now') WHERE id = ?", status, id)
	return err
}

func (d *DB) ClaimReviewRequest(id int64) (bool, error) {
	res, err := d.Exec(
		"UPDATE review_requests SET status = 'in_progress', updated_at = datetime('now') WHERE id = ? AND status = 'pending' AND deleted_at IS NULL",
		id,
	)
	if err != nil {
		return false, err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return affected == 1, nil
}

func (d *DB) CancelActiveReviewRequest(id int64, status string) error {
	res, err := d.Exec(
		"UPDATE review_requests SET status = ?, updated_at = datetime('now') WHERE id = ? AND deleted_at IS NULL AND status IN ('pending', 'in_progress')",
		status, id,
	)
	if err != nil {
		return err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if affected != 1 {
		return ErrNotFound
	}
	return nil
}

func (d *DB) GetReviewRequest(id int64) (*ReviewRequest, error) {
	row := d.QueryRow("SELECT "+requestSelectColumns+" FROM review_requests WHERE id = ? AND deleted_at IS NULL AND status IN ('pending', 'in_progress')", id)
	return scanReviewRequest(row)
}

func (d *DB) GetReviewRequestIncludingTerminal(id int64) (*ReviewRequest, error) {
	row := d.QueryRow("SELECT "+requestSelectColumns+" FROM review_requests WHERE id = ? AND deleted_at IS NULL", id)
	return scanReviewRequest(row)
}

func scanReviewRequest(scanner interface{ Scan(...any) error }) (*ReviewRequest, error) {
	var rr ReviewRequest
	var createdAt scanTime
	var updatedAt scanTime
	var deletedAt nullScanTime
	err := scanner.Scan(&rr.ID, &rr.PullRequestID, &rr.Status, &rr.CommitSHA, &rr.ParentReviewID, &rr.FollowUpPrompt, &createdAt, &updatedAt, &deletedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	rr.CreatedAt = time.Time(createdAt)
	rr.UpdatedAt = time.Time(updatedAt)
	if deletedAt.Valid {
		rr.DeletedAt = &deletedAt.Time
	}
	return &rr, nil
}

func (d *DB) SetReviewRequestStatusForSHA(prID int64, commitSHA, status string) error {
	_, err := d.Exec(
		"UPDATE review_requests SET status = ?, updated_at = datetime('now') WHERE pull_request_id = ? AND commit_sha = ? AND deleted_at IS NULL AND status IN ('pending', 'in_progress')",
		status, prID, commitSHA,
	)
	return err
}

func (d *DB) SoftDeleteReviewRequest(id int64) error {
	now := time.Now().UTC().Format("2006-01-02 15:04:05")
	res, err := d.Exec(
		"UPDATE review_requests SET deleted_at = ?, updated_at = ? WHERE id = ? AND deleted_at IS NULL AND status != 'done'",
		now, now, id,
	)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func (d *DB) ListReviewRequests() ([]ReviewRequest, error) {
	rows, err := d.Query("SELECT " + requestSelectColumns + " FROM review_requests WHERE deleted_at IS NULL AND status IN ('pending', 'in_progress') ORDER BY created_at DESC")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanReviewRequests(rows)
}

func (d *DB) ListReviewRequestsForPR(prID int64) ([]ReviewRequest, error) {
	rows, err := d.Query(
		"SELECT "+requestSelectColumns+" FROM review_requests WHERE pull_request_id = ? AND deleted_at IS NULL ORDER BY created_at ASC, id ASC",
		prID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanReviewRequests(rows)
}

func scanReviewRequests(rows *sql.Rows) ([]ReviewRequest, error) {
	var rrs []ReviewRequest
	for rows.Next() {
		rr, err := scanReviewRequest(rows)
		if err != nil {
			return nil, err
		}
		rrs = append(rrs, *rr)
	}
	return rrs, rows.Err()
}

func (d *DB) HasCompletedReviewForSHA(prID int64, commitSHA string) (bool, error) {
	var count int
	err := d.QueryRow(`
		SELECT COUNT(*)
		FROM reviews
		WHERE pull_request_id = ?
			AND commit_sha = ?
			AND outcome NOT IN (?, ?)
			AND deleted_at IS NULL`,
		prID, commitSHA, ReviewOutcomeToolFailed, ReviewOutcomeReviewedExternally,
	).Scan(&count)
	if err != nil {
		return false, err
	}
	return count > 0, nil
}

func (d *DB) ReviewRequestEligible(requestID int64) (bool, error) {
	var count int
	err := d.QueryRow(`
		SELECT COUNT(*)
		FROM review_requests rr
		JOIN pull_requests pr ON pr.id = rr.pull_request_id
		WHERE rr.id = ?
			AND rr.deleted_at IS NULL
			AND rr.status IN ('pending', 'in_progress')
			AND rr.commit_sha = pr.commit_sha
			AND pr.state = 'open'
			AND pr.deleted_at IS NULL`,
		requestID,
	).Scan(&count)
	if err != nil {
		return false, err
	}
	return count == 1, nil
}

func (d *DB) SaveReviewResult(
	requestID int64,
	review Review,
	comments []ReviewComment,
	terminalStatus string,
) (int64, bool, error) {
	tx, err := d.Begin()
	if err != nil {
		return 0, false, err
	}
	defer tx.Rollback()

	var prID int64
	var commitSHA string
	var status string
	err = tx.QueryRow(
		"SELECT pull_request_id, commit_sha, status FROM review_requests WHERE id = ? AND deleted_at IS NULL",
		requestID,
	).Scan(&prID, &commitSHA, &status)
	if err == sql.ErrNoRows {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	if status != ReviewRequestStatusInProgress {
		return 0, false, nil
	}

	var eligible int
	err = tx.QueryRow(`
		SELECT COUNT(*)
		FROM pull_requests pr
		WHERE pr.id = ?
			AND pr.commit_sha = ?
			AND pr.state = 'open'
			AND pr.deleted_at IS NULL`,
		prID, commitSHA,
	).Scan(&eligible)
	if err != nil {
		return 0, false, err
	}
	if eligible != 1 {
		return 0, false, nil
	}

	review.PullRequestID, review.ReviewRequestID, review.CommitSHA = prID, requestID, commitSHA
	reviewID, err := insertReview(tx.Exec, review)
	if err != nil {
		return 0, false, err
	}
	for _, comment := range comments {
		if _, err := tx.Exec(
			"INSERT INTO review_comments (review_id, file, line, message) VALUES (?, ?, ?, ?)",
			reviewID, comment.File, comment.Line, comment.Message,
		); err != nil {
			return 0, false, err
		}
	}
	res, err := tx.Exec(
		"UPDATE review_requests SET status = ?, updated_at = datetime('now') WHERE id = ? AND status = 'in_progress' AND deleted_at IS NULL",
		terminalStatus, requestID,
	)
	if err != nil {
		return 0, false, err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return 0, false, err
	}
	if affected != 1 {
		return 0, false, nil
	}
	if err := tx.Commit(); err != nil {
		return 0, false, err
	}
	return reviewID, true, nil
}

func (d *DB) CreateReview(r Review) (int64, error) {
	return insertReview(d.Exec, r)
}

func insertReview(exec func(string, ...any) (sql.Result, error), r Review) (int64, error) {
	res, err := exec(`INSERT INTO reviews (pull_request_id, review_request_id, outcome, commit_sha, summary, general_comment, codex_thread_id, tool, model, effort, duration_ms, tokens, cost_usd) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.PullRequestID, r.ReviewRequestID, r.Outcome, r.CommitSHA, r.Summary, r.GeneralComment, r.CodexThreadID,
		r.Usage.Tool, r.Usage.Model, r.Usage.Effort, r.Usage.DurationMS, r.Usage.Tokens, r.Usage.CostUSD)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

const reviewColumns = "id, pull_request_id, review_request_id, outcome, commit_sha, summary, general_comment, published, created_at, updated_at, deleted_at, github_review_id, codex_thread_id, tool, model, effort, duration_ms, tokens, cost_usd"

func (d *DB) scanReview(scanner func(dest ...interface{}) error) (Review, error) {
	var r Review
	var createdAt scanTime
	var updatedAt scanTime
	var deletedAt nullScanTime
	var githubReviewID sql.NullInt64
	err := scanner(&r.ID, &r.PullRequestID, &r.ReviewRequestID, &r.Outcome, &r.CommitSHA, &r.Summary, &r.GeneralComment, &r.Published, &createdAt, &updatedAt, &deletedAt, &githubReviewID, &r.CodexThreadID,
		&r.Usage.Tool, &r.Usage.Model, &r.Usage.Effort, &r.Usage.DurationMS, &r.Usage.Tokens, &r.Usage.CostUSD)
	if err != nil {
		return r, err
	}
	r.CreatedAt = time.Time(createdAt)
	r.UpdatedAt = time.Time(updatedAt)
	if deletedAt.Valid {
		r.DeletedAt = &deletedAt.Time
	}
	if githubReviewID.Valid {
		r.GitHubReviewID = &githubReviewID.Int64
	}
	return r, nil
}

func (d *DB) GetReview(id int64) (*Review, error) {
	r, err := d.scanReview(d.QueryRow("SELECT "+reviewColumns+" FROM reviews WHERE id = ? AND deleted_at IS NULL", id).Scan)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}

func (d *DB) GetReviewByRequestID(requestID int64) (*Review, error) {
	r, err := d.scanReview(d.QueryRow("SELECT "+reviewColumns+" FROM reviews WHERE review_request_id = ? AND deleted_at IS NULL ORDER BY created_at DESC LIMIT 1", requestID).Scan)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}

func (d *DB) GetLatestReviewByPR(prID int64) (*Review, error) {
	r, err := d.scanReview(d.QueryRow("SELECT "+reviewColumns+" FROM reviews WHERE pull_request_id = ? AND deleted_at IS NULL ORDER BY created_at DESC LIMIT 1", prID).Scan)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}

func (d *DB) ListReviewsForPR(prID int64) ([]Review, error) {
	rows, err := d.Query("SELECT "+reviewColumns+" FROM reviews WHERE pull_request_id = ? AND deleted_at IS NULL ORDER BY created_at DESC, id DESC", prID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var reviews []Review
	for rows.Next() {
		r, err := d.scanReview(rows.Scan)
		if err != nil {
			return nil, err
		}
		reviews = append(reviews, r)
	}
	return reviews, rows.Err()
}

func (d *DB) PublishReview(id, githubReviewID int64) error {
	tx, err := d.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.Exec("UPDATE reviews SET published = 1, github_review_id = ?, updated_at = datetime('now') WHERE id = ? AND deleted_at IS NULL", githubReviewID, id)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return ErrNotFound
	}
	if _, err := tx.Exec("UPDATE review_comments SET published = 1, updated_at = datetime('now') WHERE review_id = ? AND published = 0 AND deleted_at IS NULL", id); err != nil {
		return err
	}
	return tx.Commit()
}

func (d *DB) GetReviewByGitHubID(githubReviewID int64) (*Review, error) {
	r, err := d.scanReview(d.QueryRow("SELECT "+reviewColumns+" FROM reviews WHERE github_review_id = ? AND deleted_at IS NULL", githubReviewID).Scan)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}

func (d *DB) ListPublishedReviews() ([]PublishedReviewView, error) {
	rows, err := d.Query("SELECT r.id, r.pull_request_id, r.review_request_id, r.commit_sha, r.outcome, r.summary, r.general_comment, r.published, r.created_at, r.updated_at, r.deleted_at, p.repo, p.pr_number, p.title, p.author FROM reviews r JOIN pull_requests p ON r.pull_request_id = p.id WHERE r.published = 1 AND r.deleted_at IS NULL ORDER BY r.created_at DESC, r.id DESC")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var views []PublishedReviewView
	for rows.Next() {
		var v PublishedReviewView
		var createdAt scanTime
		var updatedAt scanTime
		var deletedAt nullScanTime
		err := rows.Scan(&v.ID, &v.PullRequestID, &v.ReviewRequestID, &v.CommitSHA, &v.Outcome, &v.Summary, &v.GeneralComment, &v.Published, &createdAt, &updatedAt, &deletedAt, &v.Repo, &v.PRNumber, &v.PRTitle, &v.PRAuthor)
		if err != nil {
			return nil, err
		}
		v.CreatedAt = time.Time(createdAt)
		v.UpdatedAt = time.Time(updatedAt)
		if deletedAt.Valid {
			v.DeletedAt = &deletedAt.Time
		}
		views = append(views, v)
	}
	return views, rows.Err()
}

func (d *DB) AddReviewComment(c ReviewComment) (int64, error) {
	res, err := d.Exec("INSERT INTO review_comments (review_id, file, line, message) VALUES (?, ?, ?, ?)",
		c.ReviewID, c.File, c.Line, c.Message)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func (d *DB) ListReviewComments(reviewID int64) ([]ReviewComment, error) {
	rows, err := d.Query("SELECT id, review_id, file, line, message, published, created_at, updated_at, deleted_at FROM review_comments WHERE review_id = ? AND deleted_at IS NULL ORDER BY created_at ASC", reviewID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var comments []ReviewComment
	for rows.Next() {
		var c ReviewComment
		var published int
		var createdAt scanTime
		var updatedAt scanTime
		var deletedAt nullScanTime
		err := rows.Scan(&c.ID, &c.ReviewID, &c.File, &c.Line, &c.Message, &published, &createdAt, &updatedAt, &deletedAt)
		if err != nil {
			return nil, err
		}
		c.Published = published != 0
		c.CreatedAt = time.Time(createdAt)
		c.UpdatedAt = time.Time(updatedAt)
		if deletedAt.Valid {
			c.DeletedAt = &deletedAt.Time
		}
		comments = append(comments, c)
	}
	return comments, rows.Err()
}

func (d *DB) GetReviewComment(id int64) (*ReviewComment, error) {
	var c ReviewComment
	var published int
	var createdAt scanTime
	var updatedAt scanTime
	var deletedAt nullScanTime
	err := d.QueryRow(
		"SELECT id, review_id, file, line, message, published, created_at, updated_at, deleted_at FROM review_comments WHERE id = ? AND deleted_at IS NULL",
		id,
	).Scan(&c.ID, &c.ReviewID, &c.File, &c.Line, &c.Message, &published, &createdAt, &updatedAt, &deletedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	c.Published = published != 0
	c.CreatedAt = time.Time(createdAt)
	c.UpdatedAt = time.Time(updatedAt)
	if deletedAt.Valid {
		c.DeletedAt = &deletedAt.Time
	}
	return &c, nil
}

func (d *DB) PublishReviewComment(id int64) error {
	_, err := d.Exec("UPDATE review_comments SET published = 1, updated_at = datetime('now') WHERE id = ? AND deleted_at IS NULL", id)
	return err
}

const editableComment = `
	WHERE id = ? AND deleted_at IS NULL AND published = 0
	AND EXISTS (SELECT 1 ` + currentDraftReview + ` AND r.id = review_comments.review_id)`

func (d *DB) editDraft(query string, args ...any) error {
	res, err := d.Exec(query, args...)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err == nil && n == 0 {
		return ErrReviewNotEligible
	}
	return err
}

func (d *DB) DeleteReviewComment(id int64) error {
	return d.editDraft("UPDATE review_comments SET deleted_at = datetime('now'), updated_at = datetime('now')"+editableComment, id)
}

func (d *DB) UpdateReviewComment(id int64, message string) error {
	return d.editDraft("UPDATE review_comments SET message = ?, updated_at = datetime('now')"+editableComment, message, id)
}

func (d *DB) UpdateReviewGeneralComment(id int64, comment string) error {
	return d.editDraft(`UPDATE reviews SET general_comment = ?, updated_at = datetime('now')
		WHERE id = ? AND EXISTS (SELECT 1 `+currentDraftReview+` AND r.id = reviews.id)`, comment, id)
}

func (d *DB) CountReviewsByAuthorSince(author string, since time.Time) (int, error) {
	var count int
	err := d.QueryRow("SELECT COUNT(*) FROM reviews r JOIN pull_requests p ON r.pull_request_id = p.id WHERE p.author = ? AND r.created_at >= ? AND r.deleted_at IS NULL", author, timingTimestamp(since)).Scan(&count)
	return count, err
}

func (d *DB) CountReviewsByRepoSince(repo string, since time.Time) (int, error) {
	var count int
	err := d.QueryRow("SELECT COUNT(*) FROM reviews r JOIN pull_requests p ON r.pull_request_id = p.id WHERE p.repo = ? AND r.created_at >= ? AND r.deleted_at IS NULL", repo, timingTimestamp(since)).Scan(&count)
	return count, err
}

func (d *DB) CountReviewsSince(since time.Time) (int, error) {
	var count int
	err := d.QueryRow("SELECT COUNT(*) FROM reviews WHERE created_at >= ? AND deleted_at IS NULL", timingTimestamp(since)).Scan(&count)
	return count, err
}

func (d *DB) CountPublishedReviewsSince(since time.Time) (int, error) {
	var count int
	err := d.QueryRow("SELECT COUNT(*) FROM reviews WHERE published = 1 AND created_at >= ? AND deleted_at IS NULL", timingTimestamp(since)).Scan(&count)
	return count, err
}
