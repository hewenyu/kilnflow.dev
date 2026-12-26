package web

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"

	"github.com/hewenyu/kilnflow.dev/internal/server/ai"
)

const (
	aiReviewsPath     = "/ai/reviews"
	aiReviewsPageSize = 50
)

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
	State      string
	Repo       string
	Repos      []string
	NextBefore int64
	Runs       []aiReviewView
}

type aiReviewDetailPage struct {
	Run      aiReviewView
	Attempts []aiAttemptView
	CanRerun bool
}

func toAIReviewView(r *ai.Run) aiReviewView {
	started := ""
	if r.StartedAt != nil {
		started = r.StartedAt.UTC().Format(time.RFC3339)
	}
	finished := ""
	if r.FinishedAt != nil {
		finished = r.FinishedAt.UTC().Format(time.RFC3339)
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
		SummaryMarkdown: r.SummaryMarkdown,
		ReviewURL:       r.ReviewURL,
		ReviewState:     r.PRReviewState(),
		Epoch:           r.Epoch,
		AttemptCount:    r.AttemptCount,
		CreatedAt:       r.CreatedAt.UTC().Format(time.RFC3339),
		StartedAt:       started,
		FinishedAt:      finished,
		Report:          json.RawMessage(r.ReportJSON),
	}
}

func (d *Dashboard) pageAIReviews(w http.ResponseWriter, r *http.Request, _ *session) {
	if d.admin == nil || !d.admin.AIEnabled() {
		d.renderPage(w, r, "ai_reviews", message(msgNavAIReviews), &aiReviewsPage{State: "all", Runs: []aiReviewView{}}, http.StatusOK)
		return
	}
	q := r.URL.Query()
	state := q.Get("state")
	switch state {
	case "", "all", "active", "succeeded", "failed", "cancelled":
	default:
		state = "all"
	}
	if state == "" {
		state = "all"
	}
	repo := strings.TrimSpace(q.Get("repo"))
	beforeID, _ := parseOptionalInt(q.Get("before"))
	if beforeID < 0 {
		beforeID = 0
	}
	runs, err := d.admin.ListAIReviews(r.Context(), repo, ai.ListFilter{
		State: state, BeforeID: beforeID, Limit: aiReviewsPageSize + 1, OmitDetails: true,
	})
	if connect.CodeOf(err) == connect.CodeNotFound {
		runs = nil
	} else if err != nil {
		d.serverError(w, r, err)
		return
	}
	var nextBefore int64
	if len(runs) > aiReviewsPageSize {
		runs = runs[:aiReviewsPageSize]
		nextBefore = runs[len(runs)-1].ID
	}
	views := make([]aiReviewView, 0, len(runs))
	for _, run := range runs {
		views = append(views, toAIReviewView(run))
	}
	page := &aiReviewsPage{State: state, Repo: repo, NextBefore: nextBefore, Runs: views}
	if d.db != nil {
		repos, err := d.activeRepos(r.Context())
		if err != nil {
			d.serverError(w, r, err)
			return
		}
		page.Repos = repos
	}
	d.renderPage(w, r, "ai_reviews", message(msgNavAIReviews), page, http.StatusOK)
}

func (d *Dashboard) pageAIReview(w http.ResponseWriter, r *http.Request, se *session) {
	id := pathID(r)
	if id <= 0 || d.admin == nil || !d.admin.AIEnabled() {
		d.notFound(w, r, "")
		return
	}
	run, atts, err := d.admin.GetAIReview(r.Context(), id)
	if connect.CodeOf(err) == connect.CodeNotFound {
		d.notFound(w, r, "")
		return
	}
	if err != nil {
		d.serverError(w, r, err)
		return
	}
	var canRerun bool
	if se.Admin() {
		canRerun, err = d.admin.CanRerunAIReview(r.Context(), run)
		if err != nil {
			d.serverError(w, r, err)
			return
		}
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
		Run:      toAIReviewView(run),
		Attempts: attViews,
		CanRerun: canRerun,
	}, http.StatusOK)
}

func (d *Dashboard) postAIReviewTrigger(w http.ResponseWriter, r *http.Request, se *session) {
	if d.admin == nil || !d.admin.AIEnabled() {
		d.notFound(w, r, "")
		return
	}
	repo := strings.TrimSpace(r.PostFormValue("repo"))
	rawPR := strings.TrimPrefix(strings.TrimSpace(r.PostFormValue("pr")), "#")
	ref := strings.TrimSpace(r.PostFormValue("ref"))
	var pr int
	if rawPR != "" {
		n, err := strconv.Atoi(rawPR)
		if err != nil || n <= 0 {
			d.flashMsg(w, r, aiReviewsPath, message(msgAIReviewTriggerBad))
			return
		}
		pr = n
	}
	if repo == "" || (pr == 0 && ref == "") || (pr > 0 && ref != "") {
		d.flashMsg(w, r, aiReviewsPath, message(msgAIReviewTriggerBad))
		return
	}
	run, err := d.admin.TriggerAIReview(r.Context(), repo, pr, ref, se.Login)
	if err != nil {
		if isAIReviewClientErr(err) {
			d.flashMsg(w, r, aiReviewsPath, d.failureFlash(r, err, msgAIReviewTriggerFail, msgAIReviewTriggerFailRef))
			return
		}
		d.serverError(w, r, err)
		return
	}
	d.flashMsg(w, r, aiReviewsPath+"/"+strconv.FormatInt(run.ID, 10), message(msgAIReviewTriggerFlash, intArg(argID, run.ID)))
}

func (d *Dashboard) postAIReviewRerun(w http.ResponseWriter, r *http.Request, se *session) {
	id := pathID(r)
	if id <= 0 || d.admin == nil || !d.admin.AIEnabled() {
		d.notFound(w, r, "")
		return
	}
	back := aiReviewsPath + "/" + strconv.FormatInt(id, 10)
	next, err := d.admin.RerunAIReview(r.Context(), id, se.Login)
	if connect.CodeOf(err) == connect.CodeNotFound {
		d.notFound(w, r, "")
		return
	}
	if isAIReviewClientErr(err) {
		d.flashMsg(w, r, back, d.failureFlash(r, err, msgAIReviewRerunFailed, msgAIReviewRerunFailedRef))
		return
	}
	if err != nil {
		d.serverError(w, r, err)
		return
	}
	d.flashMsg(w, r, aiReviewsPath+"/"+strconv.FormatInt(next.ID, 10), message(msgAIReviewRerunFlash, intArg(argID, next.ID)))
}

func (d *Dashboard) postAIReviewCancel(w http.ResponseWriter, r *http.Request, se *session) {
	id := pathID(r)
	if id <= 0 || d.admin == nil || !d.admin.AIEnabled() {
		d.notFound(w, r, "")
		return
	}
	back := aiReviewsPath + "/" + strconv.FormatInt(id, 10)
	if _, err := d.admin.CancelAIReview(r.Context(), id, se.Login, "Dashboard 手动取消"); err != nil {
		if connect.CodeOf(err) == connect.CodeNotFound {
			d.notFound(w, r, "")
			return
		}
		if isAIReviewClientErr(err) {
			d.flashMsg(w, r, back, d.failureFlash(r, err, msgAIReviewCancelFailed, msgAIReviewCancelFailedRef))
			return
		}
		d.serverError(w, r, err)
		return
	}
	d.flashMsg(w, r, back, message(msgAIReviewCancelFlash))
}

func (d *Dashboard) postAIReviewReconcile(w http.ResponseWriter, r *http.Request, se *session) {
	id := pathID(r)
	if id <= 0 || d.admin == nil || !d.admin.AIEnabled() {
		d.notFound(w, r, "")
		return
	}
	back := aiReviewsPath + "/" + strconv.FormatInt(id, 10)
	republish := r.PostFormValue("action") == "republish"
	if _, err := d.admin.ReconcileAIReview(r.Context(), id, republish, se.Login); err != nil {
		if connect.CodeOf(err) == connect.CodeNotFound {
			d.notFound(w, r, "")
			return
		}
		if isAIReviewClientErr(err) {
			d.flashMsg(w, r, back, d.failureFlash(r, err, msgAIReviewReconcileFail, msgAIReviewReconcileFailRef))
			return
		}
		d.serverError(w, r, err)
		return
	}
	d.flashMsg(w, r, back, message(msgAIReviewReconcileOk))
}

func isAIReviewClientErr(err error) bool {
	code := connect.CodeOf(err)
	return code == connect.CodeFailedPrecondition || code == connect.CodeInvalidArgument || code == connect.CodeNotFound
}
