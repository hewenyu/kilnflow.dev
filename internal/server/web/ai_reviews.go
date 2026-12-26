package web

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/server/ai"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

const aiReviewsPath = "/ai/reviews"

type aiReviewView struct {
	ID              int64
	Repo            string
	Provider        string
	Model           string
	TriggerSource   string
	Sender          string
	PRNumber        int
	HeadRef         string
	HeadSHA         string
	BaseRef         string
	BaseSHA         string
	RulesCommit     string
	State           string
	StateReason     string
	ConfigError     string
	Verdict         string
	SummaryMarkdown string
	ReviewURL       string
	ReviewState     string
	Epoch           int64
	AttemptCount    int
	CreatedAt       string
	StartedAt       string
	FinishedAt      string
	Report          json.RawMessage
}

type aiAttemptView struct {
	ID            int64
	Number        int
	Epoch         int64
	Phase         string
	SessionID     string
	SessionURL    string
	OutcomeReason string
	Verdict       string
	StartedAt     string
	FinishedAt    string
}

type aiReviewsPage struct {
	State string
	Runs  []aiReviewView
}

type aiReviewDetailPage struct {
	Run      aiReviewView
	Attempts []aiAttemptView
}

func toAIReviewView(r *ai.Run, withDetail bool) aiReviewView {
	started := ""
	if r.StartedAt != nil {
		started = r.StartedAt.UTC().Format(time.RFC3339)
	}
	finished := ""
	if r.FinishedAt != nil {
		finished = r.FinishedAt.UTC().Format(time.RFC3339)
	}
	summary := ""
	var report json.RawMessage
	if withDetail {
		summary = r.SummaryMarkdown
		if len(r.ReportJSON) > 0 {
			report = json.RawMessage(r.ReportJSON)
		}
	}
	return aiReviewView{
		ID:              r.ID,
		Repo:            r.RepoName,
		Provider:        r.Provider,
		Model:           r.Model,
		TriggerSource:   r.TriggerSource,
		Sender:          r.Sender,
		PRNumber:        r.PRNumber,
		HeadRef:         r.HeadRef,
		HeadSHA:         r.HeadSHA,
		BaseRef:         r.BaseRef,
		BaseSHA:         r.BaseSHA,
		RulesCommit:     r.RulesCommit,
		State:           r.State,
		StateReason:     r.StateReason,
		ConfigError:     r.ConfigError,
		Verdict:         r.Verdict,
		SummaryMarkdown: summary,
		ReviewURL:       r.ReviewURL,
		ReviewState:     r.ReviewState,
		Epoch:           r.Epoch,
		AttemptCount:    r.AttemptCount,
		CreatedAt:       r.CreatedAt.UTC().Format(time.RFC3339),
		StartedAt:       started,
		FinishedAt:      finished,
		Report:          report,
	}
}

func (d *Dashboard) pageAIReviews(w http.ResponseWriter, r *http.Request, _ *session) {
	if d.ai == nil {
		d.renderPage(w, r, "ai_reviews", message(msgNavAIReviews), &aiReviewsPage{State: "all", Runs: []aiReviewView{}}, http.StatusOK)
		return
	}
	state := r.URL.Query().Get("state")
	switch state {
	case "", "all", "active", "succeeded", "failed", "cancelled":
	default:
		state = "all"
	}
	if state == "" {
		state = "all"
	}
	runs, err := d.ai.ListRuns(r.Context(), ai.ListFilter{State: state, Limit: 50})
	if err != nil {
		d.serverError(w, r, err)
		return
	}
	views := make([]aiReviewView, 0, len(runs))
	for _, run := range runs {
		views = append(views, toAIReviewView(run, false))
	}
	d.renderPage(w, r, "ai_reviews", message(msgNavAIReviews), &aiReviewsPage{State: state, Runs: views}, http.StatusOK)
}

func (d *Dashboard) pageAIReview(w http.ResponseWriter, r *http.Request, _ *session) {
	id := pathID(r)
	if id <= 0 || d.ai == nil {
		d.notFound(w, r, "")
		return
	}
	run, err := d.ai.GetRun(r.Context(), id)
	if errors.Is(err, ai.ErrNotFound) {
		d.notFound(w, r, "")
		return
	}
	if err != nil {
		d.serverError(w, r, err)
		return
	}
	atts, err := d.ai.ListAttempts(r.Context(), run.ID)
	if err != nil {
		d.serverError(w, r, err)
		return
	}
	attViews := make([]aiAttemptView, 0, len(atts))
	for _, a := range atts {
		fin := ""
		if a.FinishedAt != nil {
			fin = a.FinishedAt.UTC().Format(time.RFC3339)
		}
		attViews = append(attViews, aiAttemptView{
			ID:            a.ID,
			Number:        a.Number,
			Epoch:         a.Epoch,
			Phase:         a.Phase,
			SessionID:     a.SessionID,
			SessionURL:    a.SessionURL,
			OutcomeReason: a.OutcomeReason,
			Verdict:       a.Verdict,
			StartedAt:     a.StartedAt.UTC().Format(time.RFC3339),
			FinishedAt:    fin,
		})
	}
	d.renderPage(w, r, "ai_review", message(msgAIReviewTitle, intArg(argID, run.ID)), &aiReviewDetailPage{
		Run:      toAIReviewView(run, true),
		Attempts: attViews,
	}, http.StatusOK)
}

func (d *Dashboard) postAIReviewRerun(w http.ResponseWriter, r *http.Request, se *session) {
	id := pathID(r)
	if id <= 0 || d.ai == nil {
		d.notFound(w, r, "")
		return
	}
	back := aiReviewsPath + "/" + strconv.FormatInt(id, 10)
	next, err := d.ai.Rerun(r.Context(), ai.RerunRequest{RunID: id, Actor: se.Login})
	if errors.Is(err, ai.ErrNotFound) {
		d.notFound(w, r, "")
		return
	}
	if errors.Is(err, ai.ErrInvalidStat) || errors.Is(err, ai.ErrInvalidArg) {
		d.flashMsg(w, r, back, d.failureFlash(r, err, msgAIReviewRerunFailed, msgAIReviewRerunFailedRef))
		return
	}
	if err != nil {
		d.serverError(w, r, err)
		return
	}
	if err := store.Audit(r.Context(), d.db, se.Login, "ai.review.rerun", map[string]any{"orig_id": id, "ai_run_id": next.ID}); err != nil {
		d.log.Warn("记录审计日志失败", "err", err)
	}
	d.flashMsg(w, r, aiReviewsPath+"/"+strconv.FormatInt(next.ID, 10), message(msgAIReviewRerunFlash, intArg(argID, next.ID)))
}

func (d *Dashboard) postAIReviewCancel(w http.ResponseWriter, r *http.Request, se *session) {
	id := pathID(r)
	if id <= 0 || d.ai == nil {
		d.notFound(w, r, "")
		return
	}
	back := aiReviewsPath + "/" + strconv.FormatInt(id, 10)
	if _, err := d.ai.CancelRun(r.Context(), id, se.Login, "Dashboard 手动取消"); err != nil {
		if errors.Is(err, ai.ErrNotFound) {
			d.notFound(w, r, "")
			return
		}
		if errors.Is(err, ai.ErrInvalidStat) || errors.Is(err, ai.ErrInvalidArg) {
			d.flashMsg(w, r, back, d.failureFlash(r, err, msgAIReviewCancelFailed, msgAIReviewCancelFailedRef))
			return
		}
		d.serverError(w, r, err)
		return
	}
	if err := store.Audit(r.Context(), d.db, se.Login, "ai.review.cancel", map[string]any{"ai_run_id": id, "reason": "Dashboard 手动取消"}); err != nil {
		d.log.Warn("记录审计日志失败", "err", err)
	}
	d.flashMsg(w, r, back, message(msgAIReviewCancelFlash))
}
