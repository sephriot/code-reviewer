package web

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"log"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/dustin/go-humanize"
	"github.com/sephriot/code-reviewer/internal/config"
	"github.com/sephriot/code-reviewer/internal/db"
	gh "github.com/sephriot/code-reviewer/internal/github"
	"github.com/sephriot/code-reviewer/internal/notify"
	"github.com/sephriot/code-reviewer/internal/review"
)

//go:embed templates/*.html static/*
var content embed.FS

type QueueCanceller interface {
	CancelRequest(id int64) error
}

type githubAPI interface {
	GetPRDetails(context.Context, string, string, int) (*gh.PRSummary, error)
	SubmitReview(context.Context, string, string, int, gh.ReviewSubmission) (int64, error)
	CreateReviewComment(context.Context, string, string, int, gh.ReviewComment) error
	GetFileContent(context.Context, string, string, string, string, int, int) (string, int, error)
}

type Server struct {
	cfg    *config.Config
	d      *db.DB
	gh     githubAPI
	runner *review.Runner

	canceller QueueCanceller
	notifier  *notify.Notifier
	wakeQueue func()
	reviewMu  sync.Mutex

	events chan review.ReviewEvent
	subs   map[chan review.ReviewEvent]struct{}
	subsMu sync.RWMutex
}

func New(cfg *config.Config, d *db.DB, gh githubAPI, runner *review.Runner) *Server {
	s := &Server{
		cfg:    cfg,
		d:      d,
		gh:     gh,
		runner: runner,
		events: make(chan review.ReviewEvent, 100),
		subs:   make(map[chan review.ReviewEvent]struct{}),
	}
	go s.broadcastLoop()
	return s
}

func (s *Server) SetQueueCanceller(c QueueCanceller) {
	s.canceller = c
}

func (s *Server) SetQueueWakeup(wake func()) {
	s.wakeQueue = wake
}

func (s *Server) SetNotifier(n *notify.Notifier) {
	s.notifier = n
}

func (s *Server) OnEvent(event review.ReviewEvent) {
	s.events <- event
}

func (s *Server) Subscribe() chan review.ReviewEvent {
	ch := make(chan review.ReviewEvent, 10)
	s.subsMu.Lock()
	s.subs[ch] = struct{}{}
	s.subsMu.Unlock()
	return ch
}

func (s *Server) Unsubscribe(ch chan review.ReviewEvent) {
	s.subsMu.Lock()
	delete(s.subs, ch)
	s.subsMu.Unlock()
	close(ch)
}

func (s *Server) broadcastLoop() {
	for event := range s.events {
		s.subsMu.RLock()
		for ch := range s.subs {
			select {
			case ch <- event:
			default:
			}
		}
		s.subsMu.RUnlock()
	}
}

func (s *Server) handler() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("/", s.dashboard)
	mux.HandleFunc("/pr/", s.prDetail)
	mux.HandleFunc("/analytics", s.analyticsPage)
	mux.HandleFunc("/history", s.historyPage)
	mux.HandleFunc("/filtered", s.filteredPRs)
	mux.HandleFunc("/events", s.sseHandler)

	mux.HandleFunc("/api/pr/", s.apiPR)
	mux.HandleFunc("/api/review/", s.apiReview)
	mux.HandleFunc("/api/review-request/", s.apiReviewRequest)
	mux.HandleFunc("/api/inline-comment/", s.apiInlineComment)
	mux.HandleFunc("/api/snippet", s.apiSnippet)
	mux.HandleFunc("/api/analytics", s.apiAnalytics)
	mux.HandleFunc("/api/notifications/mute", s.apiMuteNotifications)

	staticFS, _ := fs.Sub(content, "static")
	mux.Handle("/static/", http.StripPrefix("/static/", http.FileServer(http.FS(staticFS))))
	return mux
}

func (s *Server) Serve(ctx context.Context) error {
	addr := fmt.Sprintf("%s:%d", s.cfg.WebHost, s.cfg.WebPort)
	srv := &http.Server{Addr: addr, Handler: s.handler()}

	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		srv.Shutdown(shutdownCtx)
	}()

	return srv.ListenAndServe()
}

func (s *Server) render(w http.ResponseWriter, name string, data interface{}) {
	t := template.New("")
	t.Funcs(template.FuncMap{
		"safe":         func(s string) template.HTML { return template.HTML(s) },
		"formatTokens": humanize.Comma,
		"formatDuration": func(ms int64) time.Duration {
			d := time.Duration(ms) * time.Millisecond
			if d < time.Second {
				return d
			}
			return d.Round(time.Second)
		},
		"formatCost": func(cost float64) string {
			if cost > 0 && cost < 0.01 {
				return "<$0.01"
			}
			return fmt.Sprintf("$%.2f", cost)
		},
		"formatTime":         func(t time.Time) string { return t.Format("2006-01-02 15:04") },
		"formatOutcome":      formatOutcome,
		"formatFilter":       formatFilter,
		"formatStatus":       formatStatus,
		"shortSHA":           shortSHA,
		"showHistorySummary": showHistorySummary,
	})
	t, err := t.ParseFS(content, "templates/base.html", "templates/"+name)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	if err := t.ExecuteTemplate(w, "base", data); err != nil {
		log.Printf("web: template error: %v", err)
	}
}

func (s *Server) respondJSON(w http.ResponseWriter, data interface{}) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(data)
}

func (s *Server) apiMuteNotifications(w http.ResponseWriter, r *http.Request) {
	if s.notifier == nil {
		http.Error(w, "mute unavailable", http.StatusServiceUnavailable)
		return
	}
	switch r.Method {
	case http.MethodGet:
		s.respondJSON(w, map[string]bool{"muted": s.notifier.Muted()})
	case http.MethodPost:
		var body struct {
			Muted *bool `json:"muted"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Muted == nil {
			http.Error(w, "invalid json: muted bool required", http.StatusBadRequest)
			return
		}
		s.notifier.SetMuted(*body.Muted)
		s.respondJSON(w, map[string]bool{"muted": s.notifier.Muted()})
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func matchesPR(pr db.PullRequest, terms []string, outcome, extra string) bool {
	if len(terms) == 0 {
		return true
	}
	text := strings.ToLower(fmt.Sprintf("%s#%d @%s %s %s %s", pr.Repo, pr.PRNumber, pr.Author, pr.Title, outcome, extra))
	for _, term := range terms {
		if !strings.Contains(text, term) {
			return false
		}
	}
	return true
}

func (s *Server) dashboard(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		s.githubPRDetail(w, r)
		return
	}

	prs, err := s.d.ListDashboardPRs()
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}

	requests, err := s.d.ListReviewRequests()
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	publishedReviews, err := s.d.ListPublishedReviews()
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}

	prMap := make(map[int64]db.PullRequest)
	outcomeMap := make(map[int64]string)
	publishedMap := make(map[int64]bool)
	publishedOutcomeMap := make(map[int64]string)
	for _, pr := range prs {
		prMap[pr.ID] = pr
	}
	for _, published := range publishedReviews {
		pr, ok := prMap[published.PullRequestID]
		if !ok || published.CommitSHA == "" || published.CommitSHA != pr.CommitSHA {
			continue
		}
		publishedMap[published.PullRequestID] = true
		if _, found := publishedOutcomeMap[published.PullRequestID]; !found {
			publishedOutcomeMap[published.PullRequestID] = published.Outcome
		}
	}
	for _, pr := range prs {
		label, err := s.currentReviewLabel(pr)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		if label == "" {
			label = publishedOutcomeMap[pr.ID]
		}
		if label != "" {
			outcomeMap[pr.ID] = label
		}
	}
	drafts, err := s.d.DashboardDrafts()
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	active := map[int64]string{}
	for _, rr := range requests {
		if pr, ok := prMap[rr.PullRequestID]; ok && rr.CommitSHA == pr.CommitSHA {
			active[pr.ID] = rr.Status
		}
	}
	query := strings.TrimSpace(r.URL.Query().Get("q"))
	total := len(prs)
	if query != "" {
		terms := strings.Fields(strings.ToLower(query))
		prs = slices.DeleteFunc(prs, func(pr db.PullRequest) bool {
			return !matchesPR(pr, terms, formatOutcome(outcomeMap[pr.ID]), formatOutcome(drafts[pr.ID].Outcome))
		})
	}
	view := r.URL.Query().Get("view")
	counts := map[string]int{"": len(prs)}
	prs = slices.DeleteFunc(prs, func(pr db.PullRequest) bool {
		matches := view == ""
		for key, match := range map[string]bool{
			"drafts":    drafts[pr.ID].ID != 0,
			"queue":     active[pr.ID] != "",
			"outdated":  pr.IsOutdated,
			"published": publishedMap[pr.ID],
		} {
			if match {
				counts[key]++
				matches = matches || view == key
			}
		}
		return !matches
	})
	sort.SliceStable(prs, func(i, j int) bool {
		return dashboardOutcomeRank(outcomeMap[prs[i].ID]) < dashboardOutcomeRank(outcomeMap[prs[j].ID])
	})
	// Queue lookup must not depend on current PR placement.
	for _, rr := range requests {
		if _, ok := prMap[rr.PullRequestID]; ok {
			continue
		}
		pr, err := s.d.GetPR(rr.PullRequestID)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		if pr != nil {
			prMap[pr.ID] = *pr
		}
	}
	s.render(w, "dashboard.html", map[string]interface{}{
		"Query":    query,
		"TotalPRs": total,
		"Drafts":   drafts, "Active": active, "View": view, "Counts": counts,
		"Views":        []struct{ Key, Label string }{{"", "All"}, {"drafts", "Drafts ready"}, {"queue", "Queued or running"}, {"outdated", "Outdated"}, {"published", "Published"}},
		"PRs":          prs,
		"Requests":     requests,
		"PRMap":        prMap,
		"OutcomeMap":   outcomeMap,
		"PublishedMap": publishedMap,
	})
}

func (s *Server) prDetail(w http.ResponseWriter, r *http.Request) {
	idStr := strings.TrimPrefix(r.URL.Path, "/pr/")
	if idStr == "" {
		http.NotFound(w, r)
		return
	}

	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return
	}

	pr, err := s.d.GetPR(id)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if pr == nil {
		http.NotFound(w, r)
		return
	}
	s.renderPRDetail(w, r, pr)
}

func (s *Server) githubPRDetail(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/"), "/"), "/")
	if len(parts) != 4 || parts[0] == "" || parts[1] == "" || parts[2] != "pull" {
		http.NotFound(w, r)
		return
	}
	for _, digit := range parts[3] {
		if digit < '0' || digit > '9' {
			http.NotFound(w, r)
			return
		}
	}
	number, err := strconv.Atoi(parts[3])
	if err != nil || number <= 0 {
		http.NotFound(w, r)
		return
	}
	pr, err := s.d.GetPRByRepoAndNumber(parts[0]+"/"+parts[1], number)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if pr == nil {
		http.NotFound(w, r)
		return
	}
	s.renderPRDetail(w, r, pr)
}

func (s *Server) renderPRDetail(w http.ResponseWriter, req *http.Request, pr *db.PullRequest) {
	type reviewWithComments struct {
		Review   db.Review
		Comments []db.ReviewComment
		Editable bool
		Prompt   string
	}

	draftID, err := s.d.CurrentDraftReviewID(pr.ID)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	requests, err := s.d.ListReviewRequestsForPR(pr.ID)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	prompts := make(map[int64]string)
	var activeFollowUp *db.ReviewRequest
	local := isLocalUI(req)
	for _, request := range requests {
		if request.ParentReviewID == nil {
			continue
		}
		if local {
			prompts[request.ID] = request.FollowUpPrompt
		} else {
			request.FollowUpPrompt = ""
		}
		if request.CommitSHA == pr.CommitSHA && (request.Status == db.ReviewRequestStatusPending || request.Status == db.ReviewRequestStatusInProgress) {
			activeFollowUp = &request
		}
	}
	reviews, err := s.d.ListReviewsForPR(pr.ID)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	var reviewList []reviewWithComments
	for _, r := range reviews {
		comments, err := s.d.ListReviewComments(r.ID)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		if r.Usage.Effort == "" && r.CodexThreadID != "" {
			if usage := review.CodexSessionUsage(r.CodexThreadID, r.CreatedAt); usage != nil {
				if r.Usage.Tool == "" {
					r.Usage = *usage
				} else {
					r.Usage.Effort = usage.Effort
				}
			}
		}
		reviewList = append(reviewList, reviewWithComments{Review: r, Comments: comments, Editable: r.ID == draftID, Prompt: prompts[r.ReviewRequestID]})
	}

	latestOutcome, err := s.currentReviewLabel(*pr)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	canRequestReview, err := s.d.CanQueueReview(pr.ID)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}

	s.render(w, "pr_detail.html", map[string]interface{}{
		"PR":               pr,
		"Reviews":          reviewList,
		"LatestOutcome":    latestOutcome,
		"CanRequestReview": canRequestReview,
		"ActiveFollowUp":   activeFollowUp,
		"CanFollowUp":      local,
	})
}

func (s *Server) historyPage(w http.ResponseWriter, r *http.Request) {
	prs, err := s.d.ListHistoryPRs()
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	published, err := s.d.ListPublishedReviews()
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}

	feed := BuildHistoryFeed(prs, published)
	for i := range feed {
		label, err := s.currentReviewLabel(feed[i].PR)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		if label != "" {
			feed[i].Outcome = label
		}
	}
	values := r.URL.Query()
	query := strings.TrimSpace(values.Get("q"))
	terms := strings.Fields(strings.ToLower(query))
	state := values.Get("state")
	outcome := values.Get("outcome")
	publishedOnly := values.Get("published") == "1"
	feed = slices.DeleteFunc(feed, func(item HistoryFeedItem) bool {
		return state != "" && item.PR.State != state ||
			outcome != "" && item.Outcome != outcome ||
			publishedOnly && !item.Published ||
			!matchesPR(item.PR, terms, formatOutcome(item.Outcome), item.Summary)
	})
	page := 1
	if raw := values.Get("page"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil {
			page = n
		}
	}
	items, meta := PaginateFeed(feed, page, 10)
	s.render(w, "history.html", map[string]interface{}{
		"Query":         query,
		"State":         state,
		"Outcome":       outcome,
		"Outcomes":      outcomeLabels,
		"PublishedOnly": publishedOnly,
		"Items":         items,
		"Meta":          meta,
	})
}

func (s *Server) analyticsPage(w http.ResponseWriter, r *http.Request) {
	s.render(w, "analytics.html", nil)
}

func (s *Server) filteredPRs(w http.ResponseWriter, r *http.Request) {
	prs, err := s.d.ListFilteredPRs()
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}

	outcomeMap := make(map[int64]string)
	for _, pr := range prs {
		label, err := s.currentReviewLabel(pr)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		if label != "" {
			outcomeMap[pr.ID] = label
		}
	}

	s.render(w, "filtered.html", map[string]interface{}{
		"PRs":        prs,
		"OutcomeMap": outcomeMap,
	})
}

func (s *Server) sseHandler(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming not supported", 500)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	ch := s.Subscribe()
	defer s.Unsubscribe(ch)
	flusher.Flush()

	ctx := r.Context()
	for {
		select {
		case <-ctx.Done():
			return
		case event, ok := <-ch:
			if !ok {
				return
			}
			data, _ := json.Marshal(event)
			if _, err := fmt.Fprintf(w, "data: %s\n\n", data); err != nil {
				return
			}
			flusher.Flush()
			if ctx.Err() != nil {
				return
			}
		}
	}
}

func (s *Server) apiPR(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/pr/"), "/")
	rawID, action, _ := strings.Cut(path, "/")
	prID, err := strconv.ParseInt(rawID, 10, 64)
	if err != nil || prID <= 0 {
		http.NotFound(w, r)
		return
	}

	switch {
	case action == "review" && r.Method == "POST":
		s.requestReview(w, r, prID)
	case action == "" && (r.Method == http.MethodGet || r.Method == http.MethodHead):
		s.getPR(w, prID)
	default:
		http.NotFound(w, r)
	}
}

func (s *Server) getPR(w http.ResponseWriter, prID int64) {
	pr, err := s.d.GetPR(prID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if pr == nil {
		http.Error(w, "not found", 404)
		return
	}
	reviews, err := s.d.ListReviewsForPR(prID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	comments := []db.ReviewComment{}
	if len(reviews) > 0 {
		comments, err = s.d.ListReviewComments(reviews[0].ID)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	}
	s.respondJSON(w, map[string]interface{}{
		"pr":       pr,
		"reviews":  reviews,
		"comments": comments,
	})
}

func (s *Server) requestReview(w http.ResponseWriter, r *http.Request, prID int64) {
	s.reviewMu.Lock()
	defer s.reviewMu.Unlock()
	rrID, err := s.d.CreateManualReviewRequest(prID)
	if err != nil {
		if errors.Is(err, db.ErrReviewNotEligible) || errors.Is(err, db.ErrActiveReviewRequestExists) {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		http.Error(w, err.Error(), 500)
		return
	}
	s.respondJSON(w, map[string]interface{}{"review_request_id": rrID})
	if s.wakeQueue != nil {
		s.wakeQueue()
	}
}

func (s *Server) apiReviewRequest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodDelete {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	idStr := strings.TrimPrefix(r.URL.Path, "/api/review-request/")
	idStr = strings.Trim(idStr, "/")
	rrID, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil || rrID <= 0 {
		http.NotFound(w, r)
		return
	}
	if s.canceller == nil {
		log.Printf("web: cancel request %d: canceller unavailable", rrID)
		http.Error(w, "queue cancel unavailable", http.StatusServiceUnavailable)
		return
	}
	log.Printf("web: DELETE /api/review-request/%d", rrID)
	if err := s.canceller.CancelRequest(rrID); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			log.Printf("web: cancel request %d: not found", rrID)
			http.NotFound(w, r)
			return
		}
		log.Printf("web: cancel request %d failed: %v", rrID, err)
		http.Error(w, err.Error(), 500)
		return
	}
	log.Printf("web: cancel request %d ok", rrID)
	s.respondJSON(w, map[string]string{"status": "removed"})
}

func (s *Server) apiReview(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/review/"), "/")
	rawID, action, _ := strings.Cut(path, "/")
	reviewID, err := strconv.ParseInt(rawID, 10, 64)
	if err != nil || reviewID <= 0 {
		http.NotFound(w, r)
		return
	}

	if action == "publish" || action == "publish-comments" {
		s.reviewMu.Lock()
		defer s.reviewMu.Unlock()
	}
	rv, err := s.d.GetReview(reviewID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if rv == nil {
		http.Error(w, "not found", 404)
		return
	}

	switch {
	case action == "follow-up":
		s.requestFollowUp(w, r, rv)
	case action == "publish" && r.Method == "POST":
		s.publishReview(w, r, rv)
	case action == "publish-comments" && r.Method == "POST":
		s.publishReviewComments(w, r, rv)
	case action == "general-comment" && r.Method == "PUT":
		var body struct {
			Comment string `json:"comment"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "bad request", 400)
			return
		}
		s.reviewMu.Lock()
		err := s.d.UpdateReviewGeneralComment(reviewID, body.Comment)
		s.reviewMu.Unlock()
		s.respondDraftEdit(w, err, "updated")
	case action == "" && r.Method == http.MethodDelete:
		http.Error(w, "not implemented", 501)
	case action == "" && (r.Method == http.MethodGet || r.Method == http.MethodHead):
		s.respondJSON(w, rv)
	default:
		http.NotFound(w, r)
	}
}

func isLocalUI(r *http.Request) bool {
	host := r.Host
	if name, _, err := net.SplitHostPort(host); err == nil {
		host = name
	}
	hostIP, _ := netip.ParseAddr(strings.Trim(host, "[]"))
	remote, _, _ := net.SplitHostPort(r.RemoteAddr)
	remoteIP, _ := netip.ParseAddr(remote)
	return (strings.EqualFold(host, "localhost") || hostIP.Unmap().IsLoopback()) && remoteIP.Unmap().IsLoopback()
}

func (s *Server) requestFollowUp(w http.ResponseWriter, r *http.Request, rv *db.Review) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !isLocalUI(r) {
		http.Error(w, "Follow-ups are available from the local web UI only.", http.StatusForbidden)
		return
	}
	if mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); mediaType != "application/json" {
		http.Error(w, "expected application/json", http.StatusUnsupportedMediaType)
		return
	}
	var body struct {
		Prompt string `json:"prompt"`
	}
	payload, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<10))
	if err != nil || json.Unmarshal(payload, &body) != nil {
		http.Error(w, "invalid follow-up request", http.StatusBadRequest)
		return
	}
	prompt := strings.TrimSpace(body.Prompt)
	if prompt == "" || utf8.RuneCountInString(prompt) > 4000 {
		http.Error(w, "Enter a follow-up prompt of 1 to 4,000 characters.", http.StatusBadRequest)
		return
	}

	s.reviewMu.Lock()
	id, err := s.d.CreateFollowUpRequest(rv.PullRequestID, rv.ID, prompt)
	s.reviewMu.Unlock()
	if errors.Is(err, db.ErrReviewNotEligible) {
		http.Error(w, "A follow-up requires the current unpublished review and an idle queue for this PR.", http.StatusConflict)
		return
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	s.respondJSON(w, map[string]int64{"request_id": id})
	if s.wakeQueue != nil {
		s.wakeQueue()
	}
}

func (s *Server) respondDraftEdit(w http.ResponseWriter, err error, status string) {
	if errors.Is(err, db.ErrReviewNotEligible) {
		http.Error(w, "This feedback is no longer editable. Refresh the review.", http.StatusConflict)
		return
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.respondJSON(w, map[string]string{"status": status})
}

func (s *Server) apiInlineComment(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/inline-comment/"), "/")
	rawID, action, _ := strings.Cut(path, "/")
	id, err := strconv.ParseInt(rawID, 10, 64)
	if err != nil || id <= 0 {
		http.NotFound(w, r)
		return
	}

	if action == "publish" {
		if r.Method != "POST" {
			http.Error(w, "method not allowed", 405)
			return
		}
		s.publishInlineComment(w, r, id)
		return
	}
	if action != "" {
		http.NotFound(w, r)
		return
	}

	switch r.Method {
	case "DELETE":
		s.reviewMu.Lock()
		err := s.d.DeleteReviewComment(id)
		s.reviewMu.Unlock()
		s.respondDraftEdit(w, err, "deleted")
	case "PUT":
		var body struct {
			Message string `json:"message"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "bad request", 400)
			return
		}
		s.reviewMu.Lock()
		err := s.d.UpdateReviewComment(id, body.Message)
		s.reviewMu.Unlock()
		s.respondDraftEdit(w, err, "updated")
	default:
		http.Error(w, "method not allowed", 405)
	}
}

func (s *Server) publishInlineComment(w http.ResponseWriter, r *http.Request, commentID int64) {
	s.reviewMu.Lock()
	defer s.reviewMu.Unlock()
	c, err := s.d.GetReviewComment(commentID)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	if c == nil {
		http.Error(w, "comment not found", 404)
		return
	}
	if c.Published {
		s.respondJSON(w, map[string]string{"status": "already_published"})
		return
	}

	rv, err := s.d.GetReview(c.ReviewID)
	if err != nil || rv == nil {
		http.Error(w, "review not found", 404)
		return
	}
	pr, owner, repo := s.reviewToPublish(w, r, rv)
	if pr == nil {
		return
	}
	if err := s.gh.CreateReviewComment(context.Background(), owner, repo, pr.PRNumber, gh.ReviewComment{
		File:     c.File,
		Line:     c.Line,
		Message:  c.Message,
		CommitID: rv.CommitSHA,
	}); err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	if err := s.d.PublishReviewComment(c.ID); err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	s.respondJSON(w, map[string]string{"status": "published"})
}

func (s *Server) reviewToPublish(w http.ResponseWriter, r *http.Request, rv *db.Review) (*db.PullRequest, string, string) {
	draftID, err := s.d.CurrentDraftReviewID(rv.PullRequestID)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return nil, "", ""
	}
	if draftID != rv.ID {
		http.Error(w, "Only the current unpublished review can be published when no review is running or queued.", http.StatusConflict)
		return nil, "", ""
	}
	pr, err := s.d.GetPR(rv.PullRequestID)
	if err != nil || pr == nil {
		http.Error(w, "PR not found", 404)
		return nil, "", ""
	}
	owner, repo, ok := strings.Cut(pr.Repo, "/")
	if !ok {
		http.Error(w, "invalid repo", 500)
		return nil, "", ""
	}
	current, err := s.gh.GetPRDetails(r.Context(), owner, repo, pr.PRNumber)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return nil, "", ""
	}
	if current == nil || current.CommitSHA != rv.CommitSHA || current.State != db.PRStateOpen || current.Draft {
		http.Error(w, "The pull request changed on GitHub. Refresh the review before publishing.", http.StatusConflict)
		return nil, "", ""
	}
	return pr, owner, repo
}

func (s *Server) publishReview(w http.ResponseWriter, r *http.Request, rv *db.Review) {
	pr, owner, repo := s.reviewToPublish(w, r, rv)
	if pr == nil {
		return
	}

	comments, err := s.d.ListReviewComments(rv.ID)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	var ghComments []gh.ReviewComment
	for _, c := range comments {
		if c.Published {
			continue
		}
		ghComments = append(ghComments, gh.ReviewComment{
			File:    c.File,
			Line:    c.Line,
			Message: c.Message,
		})
	}

	githubReviewID, err := s.gh.SubmitReview(context.Background(), owner, repo, pr.PRNumber, gh.ReviewSubmission{
		Outcome:  rv.Outcome,
		Body:     rv.GeneralComment,
		CommitID: rv.CommitSHA,
		Comments: ghComments,
	})
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}

	if err := s.d.PublishReview(rv.ID, githubReviewID); err != nil {
		log.Printf("web: saving GitHub review %d: %v", githubReviewID, err)
		http.Error(w, fmt.Sprintf("GitHub accepted review %d, but local status could not be saved. Check GitHub before retrying.", githubReviewID), http.StatusInternalServerError)
		return
	}
	s.respondJSON(w, map[string]string{"status": "published"})
}

func (s *Server) currentReviewLabel(pr db.PullRequest) (string, error) {
	if pr.EffectiveReviewID == nil {
		return "", nil
	}
	if pr.IsOutdated {
		return "review_outdated", nil
	}
	local, err := s.d.GetReviewByGitHubID(*pr.EffectiveReviewID)
	if err != nil {
		return "", err
	}
	if local != nil && local.PullRequestID == pr.ID {
		return local.Outcome, nil
	}
	switch pr.EffectiveReviewState {
	case db.EffectiveReviewStateCommented:
		return "reviewed_externally", nil
	case db.EffectiveReviewStateApproved:
		return "approved_externally", nil
	case db.EffectiveReviewStateChangesRequested:
		return "changes_requested_externally", nil
	default:
		return "", nil
	}
}

func dashboardOutcomeRank(outcome string) int {
	switch outcome {
	case db.ReviewOutcomeApproveWithoutComments, db.ReviewOutcomeApproveWithComments, "approved_externally":
		return 1
	default:
		return 0
	}
}

func (s *Server) publishReviewComments(w http.ResponseWriter, r *http.Request, rv *db.Review) {
	pr, owner, repo := s.reviewToPublish(w, r, rv)
	if pr == nil {
		return
	}

	comments, err := s.d.ListReviewComments(rv.ID)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	failed := 0
	for _, c := range comments {
		if c.Published {
			continue
		}
		err := s.gh.CreateReviewComment(context.Background(), owner, repo, pr.PRNumber, gh.ReviewComment{
			File:     c.File,
			Line:     c.Line,
			Message:  c.Message,
			CommitID: rv.CommitSHA,
		})
		if err != nil {
			failed++
			log.Printf("web: failed to post comment: %v", err)
			continue
		}
		if err := s.d.PublishReviewComment(c.ID); err != nil {
			http.Error(w, "GitHub accepted a comment but its status could not be saved. Check GitHub before retrying.", http.StatusInternalServerError)
			return
		}
	}
	if failed > 0 {
		http.Error(w, fmt.Sprintf("Could not confirm publication of %d inline comments. Check GitHub before retrying.", failed), http.StatusBadGateway)
		return
	}
	s.respondJSON(w, map[string]string{"status": "comments_published"})
}

func (s *Server) apiAnalytics(w http.ResponseWriter, r *http.Request) {
	period := r.URL.Query().Get("period")
	groupBy := r.URL.Query().Get("group")

	days := 30
	switch period {
	case "7d":
		days = 7
	case "30d":
		days = 30
	case "quarter":
		days = 90
	case "year":
		days = 365
	case "all":
		days = 365 * 10
	}
	since := time.Now().AddDate(0, 0, -days)

	result := map[string]interface{}{
		"period": period,
		"group":  groupBy,
		"since":  since,
	}
	timing, err := s.d.ReviewTimingAnalytics(s.cfg.GithubUsername, since, time.Now())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	result["review_timing"] = timing
	models, efforts, err := s.d.ReviewUsageByModel(since)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	result["models"] = models
	result["efforts"] = efforts

	if groupBy == "outcome" || groupBy == "" {
		outcomes := []string{
			db.ReviewOutcomeApproveWithoutComments,
			db.ReviewOutcomeApproveWithComments,
			db.ReviewOutcomeChangesRequested,
			db.ReviewOutcomeHumanReview,
			db.ReviewOutcomeToolFailed,
			db.ReviewOutcomeReviewedExternally,
		}
		bucket := db.TrendBucketDay
		switch period {
		case "quarter", "year", "all":
			bucket = db.TrendBucketWeek
		}
		rows, err := s.d.ReviewsByOutcomeOverTime(since, bucket)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		counts := map[string]int{}
		for _, outcome := range outcomes {
			counts[outcome] = 0
		}
		total := 0
		for _, row := range rows {
			total += row.Count
			if _, known := counts[row.Outcome]; known {
				counts[row.Outcome] += row.Count
			}
		}
		published, err := s.d.CountPublishedReviewsSince(since)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		result["data"] = counts
		result["total"] = total
		result["published"] = published
		result["trends"] = db.FillTrendBuckets(since, time.Now(), bucket, rows)

		authors, err := s.d.ReviewsByAuthorStats(since, 15)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		result["authors"] = authors
	}

	s.respondJSON(w, result)
}

func (s *Server) apiSnippet(w http.ResponseWriter, r *http.Request) {
	repo := r.URL.Query().Get("repo")
	sha := r.URL.Query().Get("sha")
	file := r.URL.Query().Get("file")
	lineStr := r.URL.Query().Get("line")

	if repo == "" || sha == "" || file == "" || lineStr == "" {
		http.Error(w, "missing params", 400)
		return
	}

	line, err := strconv.Atoi(lineStr)
	if err != nil || line < 1 {
		http.Error(w, "invalid line", 400)
		return
	}

	parts := strings.Split(repo, "/")
	if len(parts) != 2 {
		http.Error(w, "invalid repo", 400)
		return
	}

	content, startLine, err := s.gh.GetFileContent(r.Context(), parts[0], parts[1], sha, file, line, 5)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}

	s.respondJSON(w, map[string]any{
		"content":     content,
		"start_line":  startLine,
		"target_line": line,
	})
}
